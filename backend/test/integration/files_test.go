//go:build integration

package integration

import (
	"bytes"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	dashboard "github.com/mrpants16/autohoster/backend/internal/server"
)

// uploadFile is one file of a test upload: its path is sent as the file
// name, as app.js does.
type uploadFile struct {
	path    string
	content string
}

// upload sends the Files panel's multipart form with the CSRF header, as
// htmx does.
func (b *browser) upload(path string, fields map[string]string, files []uploadFile) response {
	b.t.Helper()
	var body bytes.Buffer
	var writer *multipart.Writer = multipart.NewWriter(&body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			b.t.Fatal(err)
		}
	}
	for _, file := range files {
		var part, err = writer.CreateFormFile("files", file.path)
		if err != nil {
			b.t.Fatal(err)
		}
		_, _ = part.Write([]byte(file.content))
	}
	if err := writer.Close(); err != nil {
		b.t.Fatal(err)
	}
	return b.uploadBody(path, writer.FormDataContentType(), &body)
}

// uploadBody sends a raw upload body.
func (b *browser) uploadBody(path string, contentType string, body *bytes.Buffer) response {
	b.t.Helper()
	var request *http.Request
	var err error
	request, err = http.NewRequest(http.MethodPost, b.env.server.URL+path, body)
	if err != nil {
		b.t.Fatal(err)
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Origin", b.env.server.URL)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	if b.token != "" {
		request.Header.Set("X-CSRF-Token", b.token)
	}
	return b.do(request)
}

// siteFiles lists a site folder on disk (files as path=content, folders as
// path/), AutoHoster's own entries included.
func siteFiles(t *testing.T, folder string) string {
	t.Helper()
	var lines []string
	var err error = filepath.WalkDir(folder, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == folder {
			return nil
		}
		var relative string
		relative, _ = filepath.Rel(folder, name)
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			lines = append(lines, relative+"@")
		case entry.IsDir():
			lines = append(lines, relative+"/")
		default:
			var data []byte
			data, walkErr = os.ReadFile(name) // #nosec G304 G122 -- the test's own temp folder
			if walkErr != nil {
				return walkErr
			}
			lines = append(lines, relative+"="+string(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, " ")
}

func TestFilesPanel(t *testing.T) {
	var env *sitesEnv = newSitesEnvWith(t, func(options *dashboard.Options) {
		options.Uploads = dashboard.UploadLimits{MaxFileBytes: 1024, MaxTotalBytes: 4096, MaxFiles: 5}
	})
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	env.database.rootExec(t, "UPDATE users SET max_sites = 2 WHERE username = 'sam'")
	var repoURL string
	repoURL, _ = env.bareRepo("blog", map[string]string{"index.html": "x"})
	tab.get("/sites/new")
	var siteID uint64 = hostSite(t, tab, siteForm("Files", "files", ""))
	var gitID uint64 = hostSite(t, tab, siteForm("Blog", "blog", repoURL))
	var sitePath string = "/sites/" + strconv.FormatUint(siteID, 10)
	var filesPath string = sitePath + "/files"
	var deletePath string = filesPath + "/delete"
	var folder string = filepath.Join(env.sitesRoot, "files")
	var merge map[string]string = map[string]string{"mode": "merge", "stripTopFolder": "true"}

	expect(t, "site page", tab.get(sitePath), http.StatusOK, "", "The folder is empty")
	expect(t, "panel", tab.get(filesPath), http.StatusOK, "", "Upload a folder")

	// A folder upload: the folder's own name is left out.
	var uploaded response = tab.upload(filesPath, merge, []uploadFile{
		{"mysite/index.html", "<h1>hi</h1>"}, {"mysite/css/site.css", "body{}"}, {"mysite/img/logo.png", "png"},
	})
	expect(t, "folder upload", uploaded, http.StatusOK, "", "Uploaded 3 files")
	expect(t, "not built yet", uploaded, http.StatusOK, "", "haven&#39;t been built yet")
	if got := siteFiles(t, folder); got != "css/ css/site.css=body{} img/ img/logo.png=png index.html=<h1>hi</h1>" {
		t.Fatalf("after upload: %s", got)
	}
	var info os.FileInfo
	var err error
	info, err = os.Stat(filepath.Join(folder, "index.html"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("file mode %v (%v)", info.Mode(), err)
	}
	var panel response = tab.get(filesPath)
	for _, want := range []string{"css/", "site.css", `title="css/site.css"`, "Delete folder css/ and the 1 file in it?", "3 files"} {
		if !strings.Contains(panel.body, want) {
			t.Errorf("panel lacks %q", want)
		}
	}
	if strings.Index(panel.body, "img/") > strings.Index(panel.body, "index.html") {
		t.Error("folders are not listed first")
	}

	// Names are shown as text; links are shown, never followed.
	var outside string = t.TempDir()
	if err = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(folder, "<img src=x onerror=alert(1)>.html"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(folder, "link")); err != nil {
		t.Fatal(err)
	}
	panel = tab.get(filesPath)
	if strings.Contains(panel.body, "<img src=x") || !strings.Contains(panel.body, "&lt;img src=x onerror=alert(1)&gt;.html") {
		t.Error("a file name was not escaped")
	}
	expect(t, "link shown", panel, http.StatusOK, "", "→ (link)")

	// Refused paths: nothing at all is written, also not the valid file.
	var before string = siteFiles(t, folder)
	var refused response = tab.upload(filesPath, merge, []uploadFile{
		{"ok.txt", "ok"}, {"../escape.txt", "x"}, {"/etc/cron.d/x", "x"}, {".autohoster-root", "x"}, {"<b>.html", "x"},
	})
	expect(t, "refused paths", refused, http.StatusUnprocessableEntity, "", "4 file names were refused")
	expect(t, "refused list", refused, http.StatusUnprocessableEntity, "", "../escape.txt")
	expect(t, "backslash", tab.upload(filesPath, merge, []uploadFile{{"a\\b.txt", "x"}}), http.StatusUnprocessableEntity, "", "1 file name was refused")
	if got := siteFiles(t, folder); got != before {
		t.Errorf("site changed by a refused upload:\n got %s\nwant %s", got, before)
	}
	if _, err = os.Stat(filepath.Join(env.sitesRoot, "escape.txt")); err == nil {
		t.Error("a file escaped the site folder")
	}
	// Through the link: a file and a folder clash, nothing is written.
	var noStrip map[string]string = map[string]string{"mode": "merge"}
	expect(t, "through a link", tab.upload(filesPath, noStrip, []uploadFile{{"link/secret.txt", "pwned"}, {"x.txt", "x"}}), http.StatusUnprocessableEntity, "", "same name")
	if got := siteFiles(t, folder); got != before {
		t.Errorf("site changed by a refused upload:\n got %s\nwant %s", got, before)
	}
	var secret []byte
	secret, _ = os.ReadFile(filepath.Join(outside, "secret.txt")) // #nosec G304 -- the test's own temp folder
	if string(secret) != "keep" {
		t.Error("an upload went through a symlink")
	}

	// Limits: one file, the whole upload, the file count, the body.
	before = siteFiles(t, folder)
	var big string = strings.Repeat("x", 1500)
	expect(t, "file too large", tab.upload(filesPath, merge, []uploadFile{{"big.bin", big}}), http.StatusRequestEntityTooLarge, "", "big.bin is larger than 1.0 KiB")
	expect(t, "upload too large", tab.upload(filesPath, merge, []uploadFile{
		{"a", big[:1000]}, {"b", big[:1000]}, {"c", big[:1000]}, {"d", big[:1000]}, {"e", big[:1000]},
	}), http.StatusRequestEntityTooLarge, "", "larger than 4.0 KiB")
	expect(t, "too many files", tab.upload(filesPath, merge, []uploadFile{
		{"1", "1"}, {"2", "2"}, {"3", "3"}, {"4", "4"}, {"5", "5"}, {"6", "6"},
	}), http.StatusRequestEntityTooLarge, "", "more than 5 files")
	var huge bytes.Buffer
	huge.WriteString(strings.Repeat("x", 2<<20))
	expect(t, "body too large", tab.uploadBody(filesPath, "multipart/form-data; boundary=x", &huge), http.StatusRequestEntityTooLarge, "", "")
	expect(t, "nothing chosen", tab.upload(filesPath, merge, nil), http.StatusUnprocessableEntity, "", "Choose a folder or files first")
	if got := siteFiles(t, folder); got != before {
		t.Errorf("site changed by a refused upload:\n got %s\nwant %s", got, before)
	}

	// Merge overwrites and adds.
	expect(t, "merge", tab.upload(filesPath, merge, []uploadFile{{"index.html", "v2"}, {"about.html", "about"}}), http.StatusOK, "", "Uploaded 2 files")
	if got := siteFiles(t, folder); !strings.Contains(got, "index.html=v2") || !strings.Contains(got, "about.html=about") || !strings.Contains(got, "css/site.css") {
		t.Errorf("after merge: %s", got)
	}

	// A refused Replace all leaves the old files.
	before = siteFiles(t, folder)
	var replace map[string]string = map[string]string{"mode": "replace", "stripTopFolder": "true"}
	expect(t, "refused replace", tab.upload(filesPath, replace, []uploadFile{{"new.html", "new"}, {"../x", "x"}}), http.StatusUnprocessableEntity, "", "")
	expect(t, "too large replace", tab.upload(filesPath, replace, []uploadFile{{"new.html", "new"}, {"big", big}}), http.StatusRequestEntityTooLarge, "", "")
	if got := siteFiles(t, folder); got != before {
		t.Errorf("a refused Replace all changed the site:\n got %s\nwant %s", got, before)
	}
	// Replace all: only the upload is left (the link is removed, not its
	// target), no staging folder stays behind.
	expect(t, "replace", tab.upload(filesPath, replace, []uploadFile{{"site/new.html", "new"}, {"site/js/app.js", "js"}}), http.StatusOK, "", "the folder now holds only these files")
	if got := siteFiles(t, folder); got != "js/ js/app.js=js new.html=new" {
		t.Errorf("after replace: %s", got)
	}
	secret, _ = os.ReadFile(filepath.Join(outside, "secret.txt")) // #nosec G304 -- the test's own temp folder
	if string(secret) != "keep" {
		t.Error("Replace all removed a link's target")
	}

	// Rebuild after upload; files can't change while a build runs.
	var rebuild map[string]string = map[string]string{"mode": "merge", "rebuildAfter": "true"}
	expect(t, "upload and rebuild", tab.upload(filesPath, rebuild, []uploadFile{{"index.html", "v3"}}), http.StatusOK, "", "rebuild queued")
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ? AND action = 'rebuild' AND status = 'pending'", siteID); n != 1 {
		t.Errorf("%d rebuild jobs", n)
	}
	expect(t, "while a rebuild waits", tab.upload(filesPath, rebuild, []uploadFile{{"more.html", "m"}}), http.StatusOK, "", "another job of this site is still waiting")
	var idText string = strconv.FormatUint(siteID, 10)
	env.database.rootExec(t, "UPDATE jobs SET status = 'running', running_site_id = site_id, locked_at = NOW(6) WHERE site_id = "+idText)
	expect(t, "upload during a build", tab.upload(filesPath, merge, []uploadFile{{"x.html", "x"}}), http.StatusConflict, "", "being built")
	expect(t, "delete during a build", tab.post(deletePath, url.Values{"path": {"new.html"}}), http.StatusConflict, "", "being built")
	env.database.rootExec(t, "UPDATE jobs SET status = 'done', running_site_id = NULL, finished_at = NOW(6) WHERE site_id = "+idText)

	// The banner follows the last build.
	env.database.rootExec(t, "UPDATE sites SET last_deployed_at = NOW(6) + INTERVAL 1 MINUTE WHERE id = "+idText)
	if panel = tab.get(filesPath); strings.Contains(panel.body, "banner-warning") {
		t.Error("banner shown although nothing changed since the build")
	}
	env.database.rootExec(t, "UPDATE sites SET last_deployed_at = NOW(6) - INTERVAL 1 MINUTE WHERE id = "+idText)
	expect(t, "changed since build", tab.get(filesPath), http.StatusOK, "", "Files changed since the last build")

	// Deletes.
	expect(t, "delete file", tab.post(deletePath, url.Values{"path": {"new.html"}}), http.StatusOK, "", "Deleted new.html")
	expect(t, "delete folder", tab.post(deletePath, url.Values{"path": {"js"}}), http.StatusOK, "", "Deleted js/ (1 file)")
	expect(t, "delete missing", tab.post(deletePath, url.Values{"path": {"js"}}), http.StatusOK, "", "was already gone")
	for _, bad := range []string{"", "..", "../files", "/etc/passwd", ".autohoster-root", "a/../index.html"} {
		expect(t, "delete "+bad, tab.post(deletePath, url.Values{"path": {bad}}), http.StatusUnprocessableEntity, "", "can&#39;t be deleted here")
	}
	if got := siteFiles(t, folder); got != "index.html=v3 more.html=m" {
		t.Errorf("after deletes: %s", got)
	}
	if _, err = os.Stat(folder); err != nil {
		t.Error("the site folder itself was removed")
	}

	// Audit, CSRF, and sites with a repository.
	var activity response = tab.get(sitePath + "/activity")
	for _, want := range []string{"site_files_upload", "site_files_delete", "mode=replace"} {
		if !strings.Contains(activity.body, want) {
			t.Errorf("activity lacks %s", want)
		}
	}
	var token string = tab.token
	tab.token = ""
	expect(t, "upload without CSRF token", tab.upload(filesPath, merge, []uploadFile{{"x.html", "x"}}), http.StatusForbidden, "", "")
	tab.token = token
	var gitFiles string = "/sites/" + strconv.FormatUint(gitID, 10) + "/files"
	expect(t, "files of a git site", tab.get(gitFiles), http.StatusBadRequest, "", "")
	expect(t, "upload to a git site", tab.upload(gitFiles, merge, []uploadFile{{"x.html", "x"}}), http.StatusBadRequest, "", "")
	expect(t, "delete in a git site", tab.post(gitFiles+"/delete", url.Values{"path": {"x"}}), http.StatusBadRequest, "", "")
	if strings.Contains(tab.get("/sites/"+strconv.FormatUint(gitID, 10)).body, "uploadForm") {
		t.Error("a site with a repository shows the Files panel")
	}
	if got := siteFiles(t, folder); strings.Contains(got, ".autohoster-") {
		t.Errorf("staging folders left behind: %s", got)
	}
}
