package server

// The Files panel of sites without a repository (ROUTES.md §4,
// PLANNING.md §4.2.1 and §9.9): the file map, uploads and deletes. Files
// are listed by name only; they are never opened, served or run here.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

const (
	// filesPerPage is the file map's page size.
	filesPerPage int = 1000
	// maxListedEntries caps the walk of one site folder.
	maxListedEntries int = 50_000
	// uploadTimeout is how long one upload may take (a slow connection
	// sending the largest allowed upload).
	uploadTimeout time.Duration = 60 * time.Minute
	// multipartOverhead and perFileOverhead allow for the multipart
	// framing around the files when capping the request body.
	multipartOverhead int64 = 1 << 20
	perFileOverhead   int64 = 2 << 10
	// staleStagingAge is when a staging folder counts as left over from an
	// upload that never finished (longer than any upload can take).
	staleStagingAge time.Duration = 6 * time.Hour
	// maxRejectedShown limits the list of refused paths.
	maxRejectedShown int = 25
	// maxShownPath shortens long refused paths in that list.
	maxShownPath int = 160
	// maxFieldBytes is the longest value of the small form fields.
	maxFieldBytes int64 = 16
	// auditTimeout bounds the audit entry written after a long upload.
	auditTimeout time.Duration = 10 * time.Second
)

// UploadLimits are the Files panel's limits (AUTOHOSTER_UPLOAD_*).
type UploadLimits struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxFiles      int
	// MinFreeBytes must stay free on the NAS after an upload (0 = no
	// reserve).
	MinFreeBytes int64
}

// defaultUploadLimits match the .env.example defaults.
var defaultUploadLimits UploadLimits = UploadLimits{
	MaxFileBytes:  100 << 20,
	MaxTotalBytes: 1 << 30,
	MaxFiles:      5000,
	MinFreeBytes:  1 << 30,
}

// withDefaults fills in limits that are not set.
func (l UploadLimits) withDefaults() UploadLimits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = defaultUploadLimits.MaxFileBytes
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = defaultUploadLimits.MaxTotalBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = defaultUploadLimits.MaxFiles
	}
	if l.MinFreeBytes < 0 {
		l.MinFreeBytes = 0
	}
	return l
}

// maxBody is the largest request body an upload may have.
func (l UploadLimits) maxBody() int64 {
	return l.MaxTotalBytes + multipartOverhead + int64(l.MaxFiles)*perFileOverhead
}

// view is the limits as shown in the panel.
func (l UploadLimits) view() components.UploadLimitsView {
	return components.UploadLimitsView{
		MaxFileBytes:  l.MaxFileBytes,
		MaxTotalBytes: l.MaxTotalBytes,
		MaxFiles:      l.MaxFiles,
		MaxFileText:   formatBytes(uint64(l.MaxFileBytes)),  // #nosec G115 -- positive
		MaxTotalText:  formatBytes(uint64(l.MaxTotalBytes)), // #nosec G115 -- positive
	}
}

// siteBusy allows one upload or delete per site at a time, so a delete
// can't run in the middle of a Replace all.
type siteBusy struct {
	mutex sync.Mutex
	held  map[uint64]bool
}

func newSiteBusy() *siteBusy {
	return &siteBusy{held: map[uint64]bool{}}
}

// acquire takes the site; false if it is taken.
func (b *siteBusy) acquire(siteID uint64) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.held[siteID] {
		return false
	}
	b.held[siteID] = true
	return true
}

// release gives the site back.
func (b *siteBusy) release(siteID uint64) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	delete(b.held, siteID)
}

var errFilesHaveRepo error = errors.New("the files of a site with a repository come from the repository")

// filesSite loads the logged-in account's site and refuses sites with a
// repository (400), so git-managed folders can't be changed by hand.
func (s *Server) filesSite(w http.ResponseWriter, r *http.Request) (authz.Site, bool) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return authz.Site{}, false
	}
	if site.RepoUrl.Valid {
		s.renderError(w, r, http.StatusBadRequest, errFilesHaveRepo)
		return authz.Site{}, false
	}
	return site, true
}

// ── the file map ───────────────────────────────────────────────────────────

// fileListing is a site folder, sorted for the file map.
type fileListing struct {
	rows      []components.FileRow
	files     int
	bytes     int64
	newest    time.Time // the latest change of any entry or of the folder itself
	truncated bool
}

// listFiles reads a site folder (names and times only, via Lstat).
func listFiles(ctx context.Context, dir *sitefs.SiteDir) (fileListing, error) {
	var listing fileListing
	var entries []sitefs.Entry
	var err error
	entries, err = dir.List(ctx, maxListedEntries)
	if errors.Is(err, sitefs.ErrTooManyEntries) {
		listing.truncated = true
	} else if err != nil {
		return fileListing{}, err
	}
	listing.newest, err = dir.FolderModTime()
	if err != nil {
		return fileListing{}, err
	}
	var isDir map[string]bool = map[string]bool{}
	var filesIn map[string]int = map[string]int{}
	var newestIn map[string]time.Time = map[string]time.Time{}
	for _, entry := range entries {
		isDir[entry.Path] = entry.IsDir
		if entry.ModTime.After(listing.newest) {
			listing.newest = entry.ModTime
		}
		if entry.IsDir {
			continue
		}
		listing.files++
		listing.bytes += entry.Size
		for parent := path.Dir(entry.Path); parent != "."; parent = path.Dir(parent) {
			filesIn[parent]++
			if entry.ModTime.After(newestIn[parent]) {
				newestIn[parent] = entry.ModTime
			}
		}
	}
	sort.SliceStable(entries, func(i int, j int) bool {
		return fileLess(entries[i].Path, entries[j].Path, isDir)
	})
	listing.rows = make([]components.FileRow, 0, len(entries))
	for _, entry := range entries {
		var modified time.Time = entry.ModTime
		if newest, ok := newestIn[entry.Path]; entry.IsDir && ok {
			modified = newest
		}
		listing.rows = append(listing.rows, components.FileRow{
			Path:     entry.Path,
			Name:     path.Base(entry.Path),
			Depth:    strings.Count(entry.Path, "/"),
			IsDir:    entry.IsDir,
			Link:     entry.Link,
			Special:  entry.Special,
			Modified: components.FormatTime(modified),
			Files:    filesIn[entry.Path],
		})
	}
	return listing, nil
}

// fileLess orders the file map like a file manager: in every folder,
// folders first, then files, each by name (case-insensitive), with each
// folder's contents right below it.
func fileLess(a string, b string, isDir map[string]bool) bool {
	var aParts []string = strings.Split(a, "/")
	var bParts []string = strings.Split(b, "/")
	for index := 0; index < len(aParts) && index < len(bParts); index++ {
		if aParts[index] == bParts[index] {
			continue
		}
		var aFolder bool = index < len(aParts)-1 || isDir[a]
		var bFolder bool = index < len(bParts)-1 || isDir[b]
		if aFolder != bFolder {
			return aFolder
		}
		var aLower string = strings.ToLower(aParts[index])
		var bLower string = strings.ToLower(bParts[index])
		if aLower != bLower {
			return aLower < bLower
		}
		return aParts[index] < bParts[index]
	}
	return len(aParts) < len(bParts)
}

// changedBanner is the "files changed since the last build" warning.
func changedBanner(site authz.Site, listing fileListing) string {
	if listing.files == 0 {
		return ""
	}
	if !site.LastDeployedAt.Valid {
		return "These files haven't been built yet. Press Rebuild to start the site with them."
	}
	if listing.newest.After(site.LastDeployedAt.Time) {
		return "Files changed since the last build (" + components.FormatTime(site.LastDeployedAt.Time) + "). Press Rebuild to use them."
	}
	return ""
}

// filesView builds the Files panel. A missing or unmounted site folder is
// shown as a problem in the panel, not as an error page.
func (s *Server) filesView(ctx context.Context, site authz.Site, page int) components.FilesView {
	var view components.FilesView = components.FilesView{SiteID: site.ID, Page: 1, Pages: 1, Limits: s.uploadLimits.view()}
	var dir *sitefs.SiteDir
	var err error
	dir, err = s.sites.OpenSite(site.FolderName)
	if err != nil {
		view.Message = siteFolderProblem(err)
		view.Problem = true
		return view
	}
	defer func() { _ = dir.Close() }()
	var listing fileListing
	listing, err = listFiles(ctx, dir)
	if err != nil {
		s.logger.Error("list site folder", "site", site.ID, "error", err)
		view.Message = "the site folder can't be read"
		view.Problem = true
		return view
	}
	view.Files = listing.files
	view.Size = formatBytes(uint64(listing.bytes)) // #nosec G115 -- sizes are positive
	view.Truncated = listing.truncated
	view.Changed = changedBanner(site, listing)
	view.Pages = max(1, (len(listing.rows)+filesPerPage-1)/filesPerPage)
	view.Page = min(max(page, 1), view.Pages)
	var start int = (view.Page - 1) * filesPerPage
	view.Rows = listing.rows[start:min(start+filesPerPage, len(listing.rows))]
	return view
}

// siteFolderProblem explains why a site folder can't be opened.
func siteFolderProblem(err error) string {
	switch {
	case errors.Is(err, sitefs.ErrNotMounted):
		return "the sites folder is not mounted; ask an admin to check the NAS share"
	case errors.Is(err, sitefs.ErrNoFolder), errors.Is(err, sitefs.ErrNotAFolder):
		return "the site's folder is missing on the NAS; ask an admin"
	default:
		return "the site folder can't be opened"
	}
}

// renderFiles answers with the Files panel and a message.
func (s *Server) renderFiles(w http.ResponseWriter, r *http.Request, site authz.Site, status int, message string, problem bool, rejected []string) {
	var view components.FilesView = s.filesView(r.Context(), site, 1)
	if message != "" {
		view.Message = message
		view.Problem = problem
	}
	view.Rejected = rejected
	s.render(w, r, status, components.FilesPanel(view))
}

// handleFiles is the Files panel (GET /sites/{siteID}/files?page=n).
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.filesSite(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, components.FilesPanel(s.filesView(r.Context(), site, pageOf(r))))
}

// buildRunning is true while a deploy or rebuild of the site runs: its
// files must not change under the build.
func (s *Server) buildRunning(ctx context.Context, siteID uint64) (bool, error) {
	var job store.OpenJobForSiteRow
	var err error
	job, err = s.options.Queries.OpenJobForSite(ctx, siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read jobs: %w", err)
	}
	var building bool = job.Action == store.JobsActionDeploy || job.Action == store.JobsActionRebuild
	return building && job.Status == store.JobsStatusRunning, nil
}

// claimFiles takes the site for one upload or delete: rate limit, one at a
// time, not during a build. It answers the request itself when it fails.
func (s *Server) claimFiles(w http.ResponseWriter, r *http.Request, identity accounts.Identity, site authz.Site) bool {
	if !s.allow(w, r, s.siteLimits.files, userKey(identity)) {
		return false
	}
	if !s.siteLimits.busy.acquire(site.ID) {
		s.renderFiles(w, r, site, http.StatusConflict, "another upload or delete for this site is still running; try again when it has finished", true, nil)
		return false
	}
	var building bool
	var err error
	building, err = s.buildRunning(r.Context(), site.ID)
	if err != nil {
		s.siteLimits.busy.release(site.ID)
		s.renderError(w, r, http.StatusInternalServerError, err)
		return false
	}
	if building {
		s.siteLimits.busy.release(site.ID)
		s.renderFiles(w, r, site, http.StatusConflict, "the site is being built from its files right now; try again when the build has finished", true, nil)
		return false
	}
	return true
}

// writeFilesAudit records an upload or delete. It runs even if the client
// went away after the files were changed.
func (s *Server) writeFilesAudit(ctx context.Context, identity accounts.Identity, site authz.Site, action string, detail map[string]string) {
	var auditCtx context.Context
	var cancel context.CancelFunc
	auditCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()
	var err error = s.inTx(auditCtx, func(queries *store.Queries) error {
		return audit.Write(auditCtx, queries, s.options.Now().UTC(), audit.Entry{
			UserID: &identity.UserID, Action: action, SiteID: &site.ID, IP: ClientIP(ctx).String(), Detail: detail,
		})
	})
	if err != nil {
		s.logger.Error("write audit entry", "action", action, "site", site.ID, "error", err)
	}
}

// ── uploads ────────────────────────────────────────────────────────────────

// uploadRefused is why an upload was refused before it was committed
// (nothing in the site changed). It is shown in the panel.
type uploadRefused struct {
	status   int
	message  string
	rejected []string
}

// Error is the message.
func (e *uploadRefused) Error() string {
	return e.message
}

// handleUpload stores an upload (POST /sites/{siteID}/files, multipart).
// The files are streamed into a staging folder; only when every file has
// arrived and passed the checks are they put into the site folder (Merge or
// Replace all). Anything refused or interrupted leaves the site unchanged.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	// This route has no global body limit or deadline (middleware.go):
	// set this upload's own.
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(r.Context(), uploadTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	var controller *http.ResponseController = http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(uploadTimeout))
	_ = controller.SetWriteDeadline(time.Now().Add(uploadTimeout))
	var limits UploadLimits = s.uploadLimits
	if r.ContentLength > limits.maxBody() {
		w.Header().Set("Connection", "close")
		s.renderError(w, r, http.StatusRequestEntityTooLarge, nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, limits.maxBody())

	var identity accounts.Identity
	identity, _ = IdentityFrom(ctx)
	var site authz.Site
	var ok bool
	site, ok = s.filesSite(w, r)
	if !ok || !s.claimFiles(w, r, identity, site) {
		return
	}
	defer s.siteLimits.busy.release(site.ID)

	var dir *sitefs.SiteDir
	var err error
	dir, err = s.sites.OpenSite(site.FolderName)
	if err != nil {
		s.renderFiles(w, r, site, http.StatusConflict, siteFolderProblem(err), true, nil)
		return
	}
	defer func() { _ = dir.Close() }()
	err = dir.CleanLeftovers(s.options.Now(), staleStagingAge)
	if err != nil {
		s.logger.Warn("remove old staging folders", "site", site.ID, "error", err)
	}
	var free int64
	free, err = dir.FreeBytes()
	if err == nil && free >= 0 && free < max(r.ContentLength, 0)+limits.MinFreeBytes {
		w.Header().Set("Connection", "close")
		s.renderFiles(w, r, site, http.StatusInsufficientStorage,
			"not enough free space on the NAS for this upload ("+formatBytes(uint64(free))+" free); ask an admin", true, nil) // #nosec G115 -- free >= 0
		return
	}

	var upload *sitefs.Upload
	upload, err = dir.StartUpload()
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	defer func() { _ = upload.Abort() }()
	var fields map[string]string
	fields, err = s.receiveUpload(r, upload, limits)
	var refused *uploadRefused
	if errors.As(err, &refused) {
		if refused.status == http.StatusRequestEntityTooLarge {
			w.Header().Set("Connection", "close")
		}
		s.renderFiles(w, r, site, refused.status, refused.message, true, refused.rejected)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var mode sitefs.UploadMode = sitefs.UploadMerge
	switch fields["mode"] {
	case "", string(sitefs.UploadMerge):
	case string(sitefs.UploadReplace):
		mode = sitefs.UploadReplace
	default:
		s.renderFiles(w, r, site, http.StatusUnprocessableEntity, "choose Merge or Replace all", true, nil)
		return
	}
	var result sitefs.UploadResult
	result, err = upload.Commit(mode, fields["stripTopFolder"] == "true")
	if errors.Is(err, sitefs.ErrConflict) {
		s.renderFiles(w, r, site, http.StatusUnprocessableEntity, "nothing was uploaded: "+err.Error(), true, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.writeFilesAudit(ctx, identity, site, audit.ActionSiteFilesUpload, map[string]string{
		"files": strconv.Itoa(result.Files), "bytes": strconv.FormatInt(result.Bytes, 10),
		"mode": string(mode), "strippedFolder": result.Stripped,
	})
	var message string = "uploaded " + countText(result.Files, "file", "files") + " (" + formatBytes(uint64(result.Bytes)) + ")" // #nosec G115 -- sizes are positive
	if mode == sitefs.UploadReplace {
		message += "; the folder now holds only these files"
	}
	if fields["rebuildAfter"] == "true" {
		message += s.queueRebuildAfterUpload(w, r, identity, site)
	}
	s.renderFiles(w, r, site, http.StatusOK, message, false, nil)
}

// receiveUpload reads the multipart body into the staging folder and
// returns the small form fields. A refusal is an *uploadRefused (nothing
// has changed in the site then).
func (s *Server) receiveUpload(r *http.Request, upload *sitefs.Upload, limits UploadLimits) (map[string]string, error) {
	var tooLarge = func(message string) error {
		return &uploadRefused{status: http.StatusRequestEntityTooLarge, message: "nothing was uploaded: " + message}
	}
	var interrupted error = &uploadRefused{status: http.StatusBadRequest, message: "the upload was interrupted; nothing was changed"}
	var reader *multipart.Reader
	var err error
	reader, err = r.MultipartReader()
	if err != nil {
		return nil, &uploadRefused{status: http.StatusUnprocessableEntity, message: "send the files with the upload form"}
	}
	var fields map[string]string = map[string]string{}
	var rejected []string
	var refused int
	var count int
	var total int64
	for {
		var part *multipart.Part
		part, err = reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return nil, tooLarge("the upload is larger than " + formatBytes(uint64(limits.MaxTotalBytes))) // #nosec G115 -- positive
		}
		if err != nil {
			return nil, interrupted
		}
		switch part.FormName() {
		case "mode", "stripTopFolder", "rebuildAfter":
			var value []byte
			value, err = io.ReadAll(io.LimitReader(part, maxFieldBytes))
			if err != nil {
				return nil, interrupted
			}
			fields[part.FormName()] = strings.TrimSpace(string(value))
		case "files":
			var name string = uploadedPath(part)
			if name == "" {
				// An empty file input sends a part without a file name.
				break
			}
			count++
			if count > limits.MaxFiles {
				return nil, tooLarge("more than " + strconv.Itoa(limits.MaxFiles) + " files")
			}
			var written int64
			written, err = upload.Add(name, part, limits.MaxFileBytes)
			var pathErr *sitefs.PathError
			switch {
			case err == nil:
				total += written
				if total > limits.MaxTotalBytes {
					return nil, tooLarge("the upload is larger than " + formatBytes(uint64(limits.MaxTotalBytes))) // #nosec G115 -- positive
				}
			case errors.As(err, &maxBytes):
				return nil, tooLarge("the upload is larger than " + formatBytes(uint64(limits.MaxTotalBytes))) // #nosec G115 -- positive
			case errors.Is(err, sitefs.ErrTooLarge):
				return nil, tooLarge(shownPath(name) + " is larger than " + formatBytes(uint64(limits.MaxFileBytes))) // #nosec G115 -- positive
			case errors.As(err, &pathErr):
				refused++
				if len(rejected) < maxRejectedShown {
					rejected = append(rejected, shownPath(name)+": "+pathErr.Reason)
				}
			case errors.Is(err, sitefs.ErrConflict):
				refused++
				if len(rejected) < maxRejectedShown {
					rejected = append(rejected, shownPath(name)+": a file and a folder have the same name")
				}
			default:
				if r.Context().Err() != nil {
					return nil, interrupted
				}
				return nil, err
			}
		}
		// Skip what is left of the part (refused files, unknown fields).
		_, err = io.Copy(io.Discard, part)
		if errors.As(err, &maxBytes) {
			return nil, tooLarge("the upload is larger than " + formatBytes(uint64(limits.MaxTotalBytes))) // #nosec G115 -- positive
		}
		_ = part.Close()
	}
	if refused > 0 {
		return nil, &uploadRefused{
			status:   http.StatusUnprocessableEntity,
			message:  "nothing was uploaded: " + countText(refused, "file name was", "file names were") + " refused (allowed: letters, digits, space and . _ - ( ) +)",
			rejected: rejected,
		}
	}
	if upload.Files() == 0 {
		return nil, &uploadRefused{status: http.StatusUnprocessableEntity, message: "choose a folder or files first"}
	}
	return fields, nil
}

// uploadedPath is a file's path as the browser sent it. app.js puts the
// path inside the chosen folder into the file name; it is read from the
// header as sent, because Part.FileName keeps only the last segment. The
// path is checked by sitefs.ValidatePath afterwards; nothing here trusts
// it.
func uploadedPath(part *multipart.Part) string {
	var params map[string]string
	var err error
	_, params, err = mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	if err != nil {
		return ""
	}
	return params["filename"]
}

// shownPath shortens a refused path for the list (it is escaped when
// shown).
func shownPath(name string) string {
	if !utf8.ValidString(name) {
		return "(a name that is not valid UTF-8)"
	}
	if len(name) <= maxShownPath {
		return name
	}
	var cut int = maxShownPath
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + "…"
}

// countText is "1 file" / "3 files".
func countText(count int, one string, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return strconv.Itoa(count) + " " + many
}

// queueRebuildAfterUpload queues the rebuild asked for with the upload and
// returns the text added to the upload's message.
func (s *Server) queueRebuildAfterUpload(w http.ResponseWriter, r *http.Request, identity accounts.Identity, site authz.Site) string {
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.WithoutCancel(r.Context()), auditTimeout)
	defer cancel()
	var _, _, err = s.runSiteAction(w, r.WithContext(ctx), identity, site, store.JobsActionRebuild)
	switch {
	case err == nil:
		return "; rebuild queued"
	case errors.Is(err, errJobOpen):
		return "; the rebuild was not queued because another job of this site is still waiting"
	default:
		s.logger.Error("queue rebuild after upload", "site", site.ID, "error", err)
		return "; the rebuild could not be queued, press Rebuild"
	}
}

// ── deletes ────────────────────────────────────────────────────────────────

// handleFileDelete deletes a file or a folder with everything in it
// (POST /sites/{siteID}/files/delete, field path).
func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity
	identity, _ = IdentityFrom(r.Context())
	var site authz.Site
	var ok bool
	site, ok = s.filesSite(w, r)
	if !ok || !s.claimFiles(w, r, identity, site) {
		return
	}
	defer s.siteLimits.busy.release(site.ID)
	var name string = r.PostFormValue("path")
	var dir *sitefs.SiteDir
	var err error
	dir, err = s.sites.OpenSite(site.FolderName)
	if err != nil {
		s.renderFiles(w, r, site, http.StatusConflict, siteFolderProblem(err), true, nil)
		return
	}
	defer func() { _ = dir.Close() }()
	var info interface{ IsDir() bool }
	info, err = dir.Lstat(name)
	var isFolder bool = err == nil && info.IsDir()
	var removed int
	removed, err = dir.Remove(name)
	switch {
	case errors.Is(err, sitefs.ErrInvalidPath):
		s.renderFiles(w, r, site, http.StatusUnprocessableEntity, "this path can't be deleted here", true, nil)
		return
	case errors.Is(err, sitefs.ErrNotFound):
		s.renderFiles(w, r, site, http.StatusOK, shownPath(name)+" was already gone", false, nil)
		return
	case err != nil:
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.writeFilesAudit(r.Context(), identity, site, audit.ActionSiteFilesDelete, map[string]string{
		"path": name, "files": strconv.Itoa(removed),
	})
	var message string = "deleted " + shownPath(name)
	if isFolder {
		message = "deleted " + shownPath(name) + "/ (" + countText(removed, "file", "files") + ")"
	}
	s.renderFiles(w, r, site, http.StatusOK, message, false, nil)
}
