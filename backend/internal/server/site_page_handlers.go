package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Sizes of the site page's lists and logs.
const (
	deploymentsPerPage int   = 20
	activityPerPage    int   = 20
	maxLogLinesShown   int   = 5000
	logPageLines       int32 = 1000
	maxDockerfileBytes int64 = 64 << 10
	maxStreamsPerUser  int   = 8
	// streamPoll is how often a live build log looks for new lines.
	streamPoll time.Duration = time.Second
	// streamMaxDuration ends a live log; the browser reconnects if the
	// deployment still runs.
	streamMaxDuration time.Duration = 30 * time.Minute
	// streamWriteTimeout bounds one write to a slow client.
	streamWriteTimeout time.Duration = 30 * time.Second
)

// deploymentIDParam is the URL parameter of deployment routes.
const deploymentIDParam string = "deploymentID"

// handleSitePage is a site's page (GET /sites/{siteID}).
func (s *Server) handleSitePage(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.SitePageView = components.SitePageView{ID: site.ID, Name: site.Name}
	var err error
	view.Status, err = s.siteStatusView(r.Context(), site)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Facts = s.siteFacts(site)
	view.Deployments, err = s.deploymentsView(r.Context(), site, 1)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Activity, err = s.activityView(r.Context(), site, 1)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	view.Usage, err = s.usageView(r.Context(), site, "1h")
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	if !site.RepoUrl.Valid {
		var files components.FilesView = s.filesView(r.Context(), site, 1)
		view.Files = &files
	}
	switch r.URL.Query().Get("notice") {
	case "created":
		view.Notice = "The site was created."
	case "saved":
		view.Notice = "Saved."
	}
	s.render(w, r, http.StatusOK, components.SitePage(s.page(r, site.Name), view))
}

// siteFacts is the info block of a site's page.
func (s *Server) siteFacts(site authz.Site) []components.SiteFact {
	var facts []components.SiteFact
	var add = func(label string, value string, mono bool) {
		facts = append(facts, components.SiteFact{Label: label, Value: value, Mono: mono})
	}
	if site.RepoUrl.Valid {
		add("Repository", site.RepoUrl.String, true)
		add("Branch", site.Branch.String, true)
		add("Automatic deploys", automationText(site.AutoDeploy, site.PollIntervalSec), false)
	} else {
		facts = append(facts, components.SiteFact{Label: "Repository", Value: "none — files managed by hand, no auto-update", Muted: true})
	}
	add("Port", portText(site.HostPort), true)
	add("Type", typeLabel(string(site.SiteType)), false)
	var folder string
	var err error
	folder, err = s.sites.SitePath(site.FolderName)
	if err != nil {
		folder = site.FolderName
	}
	add("Folder", folder, true)
	var update string = "never deployed"
	if site.LastDeployedAt.Valid {
		update = components.FormatTime(site.LastDeployedAt.Time)
		if site.DeployedSha.Valid && len(site.DeployedSha.String) >= 7 {
			update += " · " + site.DeployedSha.String[:7]
		}
	}
	add("Last update", update, false)
	var uptime string = "—"
	if site.Status == store.SitesStatusUp && site.StartedAt.Valid {
		uptime = formatUptime(s.options.Now().Sub(site.StartedAt.Time))
	}
	add("Uptime", uptime+" · restarts "+strconv.FormatUint(uint64(site.RestartCount), 10), false)
	var data string = site.DataMountPath
	if site.DataSizeBytes != nil {
		data += " · " + formatBytes(*site.DataSizeBytes)
	}
	add("Data", data, true)
	add("Health check", site.HealthCheckPath, true)
	return facts
}

// portText shows a nullable port.
func portText(port *uint16) string {
	if port == nil {
		return "—"
	}
	return strconv.FormatUint(uint64(*port), 10)
}

// siteStatusView reads a site's status and any job still waiting.
func (s *Server) siteStatusView(ctx context.Context, site authz.Site) (components.SiteStatusView, error) {
	var view components.SiteStatusView = components.SiteStatusView{
		SiteID: site.ID, Status: string(site.Status), StoppedByAdmin: site.StoppedByAdmin,
		HasRepo: site.RepoUrl.Valid, Deployed: site.LastDeployedAt.Valid,
	}
	var job store.OpenJobForSiteRow
	var err error
	job, err = s.options.Queries.OpenJobForSite(ctx, site.ID)
	if err == nil {
		view.OpenJob = string(job.Action)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return view, fmt.Errorf("read jobs: %w", err)
	}
	return view, nil
}

// handleSiteStatus is the polled status fragment (GET /sites/{siteID}/status).
func (s *Server) handleSiteStatus(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.SiteStatusView
	var err error
	view, err = s.siteStatusView(r.Context(), site)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.SiteStatus(view))
}

// siteActions are the buttons of a site's page, with their audit action.
var siteActions map[store.JobsAction]string = map[store.JobsAction]string{
	store.JobsActionCheck:   audit.ActionSiteCheck,
	store.JobsActionRebuild: audit.ActionSiteRebuild,
	store.JobsActionStart:   audit.ActionSiteStart,
	store.JobsActionStop:    audit.ActionSiteStop,
	store.JobsActionRestart: audit.ActionSiteRestart,
}

// errJobOpen means a job of the site is still waiting or running.
var errJobOpen error = errors.New("a job is still running")

// handleSiteAction runs a button of a site's page (POST
// /sites/{siteID}/{check|rebuild|start|stop|restart}): it only queues a job.
func (s *Server) handleSiteAction(action store.JobsAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var site authz.Site
		var ok bool
		site, ok = s.loadOwnSite(w, r)
		if !ok {
			return
		}
		var identity accounts.Identity = identityOf(r)
		if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
			return
		}
		var view components.SiteStatusView
		var err error
		view, err = s.siteStatusView(r.Context(), site)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		var hasRepo bool = site.RepoUrl.Valid
		if (action == store.JobsActionCheck && !hasRepo) || (action == store.JobsActionRebuild && hasRepo) {
			view.Message, view.Problem = "this button doesn't apply to this site", true
			s.render(w, r, http.StatusBadRequest, components.SiteStatus(view))
			return
		}
		if view.OpenJob != "" {
			view.Message, view.Problem = "wait until the "+jobName(view.OpenJob)+" has finished", true
			s.render(w, r, http.StatusConflict, components.SiteStatus(view))
			return
		}
		var status int
		var message string
		status, message, err = s.runSiteAction(w, r, identity, site, action)
		if errors.Is(err, errRateLimited) {
			return
		}
		if errors.Is(err, errJobOpen) {
			view.Message, view.Problem = "wait until the running job has finished", true
			s.render(w, r, http.StatusConflict, components.SiteStatus(view))
			return
		}
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		view, err = s.siteStatusView(r.Context(), site)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		view.Message = message
		s.render(w, r, status, components.SiteStatus(view))
	}
}

// jobName names a queued action in messages.
func jobName(action string) string {
	switch action {
	case "check":
		return "check for updates"
	case "remove":
		return "removal"
	}
	return action
}

// runSiteAction queues the job of a button. "Check for update" first asks
// the repository for its newest commit (git ls-remote): when it is the
// deployed one, nothing is queued.
func (s *Server) runSiteAction(w http.ResponseWriter, r *http.Request, identity accounts.Identity, site authz.Site, action store.JobsAction) (int, string, error) {
	var ctx context.Context = r.Context()
	var now time.Time = s.options.Now().UTC()
	var detail map[string]string = map[string]string{"name": site.Name}
	var message string
	switch action {
	case store.JobsActionCheck:
		if !s.allow(w, r, s.siteLimits.repo, userKey(identity)) {
			return 0, "", errRateLimited
		}
		var remote string
		var err error
		var runner gitops.Runner
		runner, err = s.siteGit(ctx, site)
		if err != nil {
			return 0, "", err
		}
		remote, err = runner.RemoteHead(ctx, site.RepoUrl.String, site.Branch.String)
		if err != nil {
			return http.StatusOK, components.Sentence(repoProblem(err)), nil
		}
		if site.DeployedSha.Valid && site.DeployedSha.String == remote {
			return http.StatusOK, "already up to date (" + remote[:7] + ")", nil
		}
		detail["commit"] = remote
		message = "new commit " + remote[:7] + ": deploy queued"
	case store.JobsActionRebuild:
		message = "rebuild queued"
	default:
		message = string(action) + " queued"
	}
	// A site that was never built (new, or transferred from the archive,
	// whose images were removed) has nothing to start: Start and Restart
	// build it, and it starts when the build is done.
	var build bool = false
	if action == store.JobsActionStart || action == store.JobsActionRestart {
		var built bool
		var err error
		built, err = s.hasBuild(ctx, site.ID)
		if err != nil {
			return 0, "", err
		}
		if !built {
			build = true
			detail["build"] = "first build"
			message = "not built yet: build queued, the site starts when it's done"
		}
	}
	var err error = s.inTx(ctx, func(queries *store.Queries) error {
		var txErr error = lockForJob(ctx, queries, site.ID, identity.UserID)
		if txErr != nil {
			return txErr
		}
		switch action {
		case store.JobsActionCheck:
			txErr = queueDeployment(ctx, queries, site.ID, identity.UserID, store.JobsActionDeploy, store.DeploymentsTriggerTypeManual, now)
		case store.JobsActionRebuild:
			txErr = queueDeployment(ctx, queries, site.ID, identity.UserID, store.JobsActionRebuild, store.DeploymentsTriggerTypeRebuild, now)
		default:
			if build {
				txErr = queries.SetStoppedByAdmin(ctx, store.SetStoppedByAdminParams{StoppedByAdmin: false, Now: now, ID: site.ID, OwnerID: &identity.UserID})
				if txErr != nil {
					return txErr
				}
				if site.RepoUrl.Valid {
					txErr = queueDeployment(ctx, queries, site.ID, identity.UserID, store.JobsActionDeploy, store.DeploymentsTriggerTypeManual, now)
				} else {
					txErr = queueDeployment(ctx, queries, site.ID, identity.UserID, store.JobsActionRebuild, store.DeploymentsTriggerTypeRebuild, now)
				}
				break
			}
			if action == store.JobsActionStart || action == store.JobsActionRestart {
				txErr = queries.SetStoppedByAdmin(ctx, store.SetStoppedByAdminParams{StoppedByAdmin: false, Now: now, ID: site.ID, OwnerID: &identity.UserID})
				if txErr != nil {
					return txErr
				}
			}
			_, txErr = queries.QueueJob(ctx, store.QueueJobParams{SiteID: site.ID, Action: action, CreatedAt: now})
		}
		if txErr != nil {
			return txErr
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: &identity.UserID, Action: siteActions[action], SiteID: &site.ID, IP: ClientIP(ctx).String(), Detail: detail,
		})
	})
	if err != nil {
		return 0, "", err
	}
	return http.StatusAccepted, message, nil
}

// hasBuild reports whether the site has a healthy deployment whose image a
// Start can run.
func (s *Server) hasBuild(ctx context.Context, siteID uint64) (bool, error) {
	var artifact sql.NullString
	var err error
	artifact, err = s.options.Queries.LatestHealthyArtifact(ctx, siteID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read deployments: %w", err)
	}
	return artifact.Valid, nil
}

// lockForJob locks the site row and refuses when a job is still open, so
// two clicks can't queue two jobs.
func lockForJob(ctx context.Context, queries *store.Queries, siteID uint64, ownerID uint64) error {
	var _, err = queries.LockOwnSite(ctx, store.LockOwnSiteParams{ID: siteID, OwnerID: &ownerID})
	if errors.Is(err, sql.ErrNoRows) {
		return authz.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock site: %w", err)
	}
	_, err = queries.OpenJobForSite(ctx, siteID)
	if err == nil {
		return errJobOpen
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read jobs: %w", err)
	}
	return nil
}

// ── deployments and build logs ─────────────────────────────────────────────

// pageOf reads the page query parameter (1 when missing or odd).
func pageOf(r *http.Request) int {
	var page int
	var err error
	page, err = strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 || page > 100_000 {
		return 1
	}
	return page
}

// deploymentsView reads one page of a site's deployments.
func (s *Server) deploymentsView(ctx context.Context, site authz.Site, page int) (components.DeploymentsView, error) {
	var view components.DeploymentsView = components.DeploymentsView{SiteID: site.ID, Page: page}
	var rows []store.ListDeploymentsForSiteRow
	var err error
	rows, err = s.options.Queries.ListDeploymentsForSite(ctx, store.ListDeploymentsForSiteParams{
		SiteID: site.ID, Limit: int32(deploymentsPerPage + 1), Offset: int32((page - 1) * deploymentsPerPage), // #nosec G115 -- small, bounded by pageOf
	})
	if err != nil {
		return view, fmt.Errorf("list deployments: %w", err)
	}
	if len(rows) > deploymentsPerPage {
		view.HasMore = true
		rows = rows[:deploymentsPerPage]
	}
	var current store.LatestHealthyDeploymentRow
	current, err = s.currentDeployment(ctx, site.ID)
	if err != nil {
		return view, err
	}
	var now time.Time = s.options.Now()
	for _, row := range rows {
		var out components.DeploymentRow = components.DeploymentRow{
			ID: row.ID, Commit: "—", Message: row.CommitMsg.String, Trigger: string(row.TriggerType),
			Status: string(row.Status), Duration: "—", When: components.RelativeTime(row.CreatedAt, now), Error: row.Error.String,
		}
		if row.CommitSha.Valid && len(row.CommitSha.String) >= 7 {
			out.Commit = row.CommitSha.String[:7]
		}
		if row.StartedAt.Valid && row.FinishedAt.Valid {
			out.Duration = formatSeconds(row.FinishedAt.Time.Sub(row.StartedAt.Time))
		}
		out.Current = row.ID == current.ID
		out.CanRollBack = row.Status == store.DeploymentsStatusHealthy && row.ArtifactRef.Valid && row.ArtifactRef != current.ArtifactRef
		view.Rows = append(view.Rows, out)
	}
	return view, nil
}

// formatSeconds shows a short duration ("48 s", "3 min 5 s").
func formatSeconds(duration time.Duration) string {
	var seconds int64 = int64(duration / time.Second)
	if seconds < 60 {
		return strconv.FormatInt(seconds, 10) + " s"
	}
	return strconv.FormatInt(seconds/60, 10) + " min " + strconv.FormatInt(seconds%60, 10) + " s"
}

// handleDeployments is one page of the deployments table (GET
// /sites/{siteID}/deployments?page=n).
func (s *Server) handleDeployments(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.DeploymentsView
	var err error
	view, err = s.deploymentsView(r.Context(), site, pageOf(r))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.Deployments(view))
}

// loadDeployment loads the deployment in the URL, only if it belongs to the
// (already authorized) site; anything else is the same 404.
func (s *Server) loadDeployment(w http.ResponseWriter, r *http.Request, site authz.Site) (store.GetSiteDeploymentRow, bool) {
	var id uint64
	var err error
	id, err = authz.ParseID(chi.URLParam(r, deploymentIDParam))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, nil)
		return store.GetSiteDeploymentRow{}, false
	}
	var deployment store.GetSiteDeploymentRow
	deployment, err = s.options.Queries.GetSiteDeployment(r.Context(), store.GetSiteDeploymentParams{ID: id, SiteID: site.ID})
	if errors.Is(err, sql.ErrNoRows) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return store.GetSiteDeploymentRow{}, false
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return store.GetSiteDeploymentRow{}, false
	}
	return deployment, true
}

// deploymentRunning reports whether a deployment may still log lines.
func deploymentRunning(status store.DeploymentsStatus) bool {
	return status == store.DeploymentsStatusQueued || status == store.DeploymentsStatusBuilding || status == store.DeploymentsStatusStarting
}

// handleDeployLog is a deployment's stored build log (GET
// /sites/{siteID}/deployments/{deploymentID}/logs). While the deployment
// runs, the fragment continues with the live stream.
func (s *Server) handleDeployLog(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var deployment store.GetSiteDeploymentRow
	deployment, ok = s.loadDeployment(w, r, site)
	if !ok {
		return
	}
	var view components.DeployLogView = components.DeployLogView{
		SiteID: site.ID, DeploymentID: deployment.ID, Status: string(deployment.Status), Live: deploymentRunning(deployment.Status),
	}
	var after uint64 = 0
	for {
		var rows []store.ListDeployLogsRow
		var err error
		rows, err = s.options.Queries.ListDeployLogs(r.Context(), store.ListDeployLogsParams{DeploymentID: deployment.ID, AfterID: after, Limit: logPageLines})
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		for _, row := range rows {
			view.Lines = append(view.Lines, components.LogLine{Stream: string(row.Stream), Text: row.Line})
			after = row.ID
		}
		if len(view.Lines) > maxLogLinesShown {
			view.Lines = view.Lines[len(view.Lines)-maxLogLinesShown:]
			view.Truncated = true
		}
		if len(rows) < int(logPageLines) {
			break
		}
	}
	view.AfterID = after
	s.render(w, r, http.StatusOK, components.DeployLog(view))
}

// handleDeployLogStream sends new build log lines as server-sent events
// while the deployment runs (GET …/logs/stream?after=id), then "done".
func (s *Server) handleDeployLogStream(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var deployment store.GetSiteDeploymentRow
	deployment, ok = s.loadDeployment(w, r, site)
	if !ok {
		return
	}
	var identity accounts.Identity = identityOf(r)
	if !s.siteLimits.streams.acquire(userKey(identity)) {
		s.renderError(w, r, http.StatusTooManyRequests, nil)
		return
	}
	defer s.siteLimits.streams.release(userKey(identity))
	var after uint64
	var err error
	after, err = strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
	if err != nil {
		after = 0
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(r.Context(), streamMaxDuration)
	defer cancel()
	var controller *http.ResponseController = http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	var ticker *time.Ticker = time.NewTicker(streamPoll)
	defer ticker.Stop()
	for {
		var rows []store.ListDeployLogsRow
		rows, err = s.options.Queries.ListDeployLogs(ctx, store.ListDeployLogsParams{DeploymentID: deployment.ID, AfterID: after, Limit: logPageLines})
		if err != nil {
			return
		}
		for _, row := range rows {
			if !s.writeEvent(ctx, w, controller, "line", components.LogLineView(components.LogLine{Stream: string(row.Stream), Text: row.Line})) {
				return
			}
			after = row.ID
		}
		if len(rows) == 0 {
			deployment, err = s.options.Queries.GetSiteDeployment(ctx, store.GetSiteDeploymentParams{ID: deployment.ID, SiteID: site.ID})
			if err != nil {
				return
			}
			if !deploymentRunning(deployment.Status) {
				// One more look: the last lines may have arrived with the status.
				rows, err = s.options.Queries.ListDeployLogs(ctx, store.ListDeployLogsParams{DeploymentID: deployment.ID, AfterID: after, Limit: logPageLines})
				if err != nil || len(rows) > 0 {
					continue
				}
				s.writeEvent(ctx, w, controller, "done", components.LogDone(string(deployment.Status)))
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// writeEvent sends one server-sent event with a rendered component as its
// data (HTML, one line per data: field). False when the client is gone.
func (s *Server) writeEvent(ctx context.Context, w http.ResponseWriter, controller *http.ResponseController, event string, component templ.Component) bool {
	return s.writeEventWithID(ctx, w, controller, event, "", component)
}

// writeEventWithID is writeEvent with an event id ("" for none), which the
// browser sends back as Last-Event-ID when it reconnects.
func (s *Server) writeEventWithID(ctx context.Context, w http.ResponseWriter, controller *http.ResponseController, event string, id string, component templ.Component) bool {
	var buffer bytes.Buffer
	var err error = component.Render(ctx, &buffer)
	if err != nil {
		return false
	}
	var message strings.Builder
	message.WriteString("event: " + event + "\n")
	if id != "" {
		message.WriteString("id: " + id + "\n")
	}
	for _, line := range strings.Split(buffer.String(), "\n") {
		message.WriteString("data: " + strings.TrimRight(line, "\r") + "\n")
	}
	message.WriteString("\n")
	if controller != nil {
		_ = controller.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
	}
	_, err = w.Write([]byte(message.String()))
	if err != nil {
		return false
	}
	return controller == nil || controller.Flush() == nil
}

// streamCounter limits the live logs open at once per account.
type streamCounter struct {
	mutex sync.Mutex
	open  map[string]int
	max   int
}

func newStreamCounter(maximum int) *streamCounter {
	return &streamCounter{open: map[string]int{}, max: maximum}
}

// acquire takes a slot for key, false when all are in use.
func (c *streamCounter) acquire(key string) bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.open[key] >= c.max {
		return false
	}
	c.open[key]++
	return true
}

// release gives a slot back.
func (c *streamCounter) release(key string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.open[key]--
	if c.open[key] <= 0 {
		delete(c.open, key)
	}
}

// ── activity and Dockerfile ────────────────────────────────────────────────

// activityView reads one page of a site's activity.
func (s *Server) activityView(ctx context.Context, site authz.Site, page int) (components.ActivityView, error) {
	var view components.ActivityView = components.ActivityView{SiteID: site.ID, Page: page}
	var rows []store.ListSiteActivityRow
	var err error
	rows, err = s.options.Queries.ListSiteActivity(ctx, store.ListSiteActivityParams{
		SiteID: &site.ID, OwnerID: site.OwnerID, Limit: int32(activityPerPage + 1), Offset: int32((page - 1) * activityPerPage), // #nosec G115 -- small, bounded by pageOf
	})
	if err != nil {
		return view, fmt.Errorf("list activity: %w", err)
	}
	if len(rows) > activityPerPage {
		view.HasMore = true
		rows = rows[:activityPerPage]
	}
	for _, row := range rows {
		view.Rows = append(view.Rows, components.ActivityRow{
			When: components.FormatTime(row.CreatedAt), Action: row.Action, Source: row.Ip, Detail: detailText(row.Detail),
		})
	}
	return view, nil
}

// detailText shows an audit entry's details as "key=value, …".
func detailText(raw []byte) string {
	var detail map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &detail) != nil {
		return ""
	}
	var keys []string
	for key := range detail {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var parts []string
	for _, key := range keys {
		parts = append(parts, key+"="+fmt.Sprint(detail[key]))
	}
	return strings.Join(parts, ", ")
}

// handleSiteActivity is one page of a site's activity (GET
// /sites/{siteID}/activity?page=n).
func (s *Server) handleSiteActivity(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.ActivityView
	var err error
	view, err = s.activityView(r.Context(), site, pageOf(r))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.Activity(view))
}

// handleDockerfile shows the Dockerfile the site is built with (GET
// /sites/{siteID}/dockerfile): the generated one, or the site's own for
// Custom Dockerfile (read with a size limit, never following symlinks).
func (s *Server) handleDockerfile(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.DockerfileView = components.DockerfileView{Title: "Generated Dockerfile"}
	var siteType sitetypes.Type = sitetypes.Type(site.SiteType)
	var config sitetypes.Config
	var err error
	config, err = sitetypes.Parse(siteType, site.TypeConfig)
	if err != nil {
		view.Problem = "the site's settings are not valid: " + err.Error()
		s.render(w, r, http.StatusOK, components.Dockerfile(view))
		return
	}
	if siteType == sitetypes.CustomDockerfile {
		view.Title = "Your Dockerfile (" + config.DockerfilePath + ")"
		view.Content, view.Problem = s.readDockerfile(site.FolderName, config.DockerfilePath)
		s.render(w, r, http.StatusOK, components.Dockerfile(view))
		return
	}
	var plan sitetypes.BuildPlan
	plan, err = sitetypes.Plan(siteType, config)
	if err != nil {
		view.Problem = err.Error()
	} else {
		view.Content = plan.Generated
	}
	s.render(w, r, http.StatusOK, components.Dockerfile(view))
}

// readDockerfile reads a custom Dockerfile from the site's folder.
func (s *Server) readDockerfile(folder string, name string) (string, string) {
	var dir *sitefs.SiteDir
	var err error
	dir, err = s.sites.OpenSite(folder)
	if err != nil {
		return "", err.Error()
	}
	defer func() { _ = dir.Close() }()
	var content []byte
	content, err = dir.ReadSmallFile(name, maxDockerfileBytes)
	switch {
	case errors.Is(err, sitefs.ErrNotFound):
		return "", name + " is not in the site's folder yet"
	case errors.Is(err, sitefs.ErrTooLarge):
		return "", name + " is larger than 64 KiB"
	case err != nil:
		return "", err.Error()
	}
	if !utf8.Valid(content) {
		return "", name + " is not a text file"
	}
	return string(content), ""
}
