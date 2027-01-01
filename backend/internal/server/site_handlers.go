package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	"github.com/mrpants16/autohoster/backend/internal/ratelimit"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// repoCheckTimeout bounds git ls-remote on the site form (ROUTES.md §2).
const repoCheckTimeout time.Duration = 15 * time.Second

// maxFilterChars is the longest name filter on the site list.
const maxFilterChars int = 64

// siteLimits are the rate limits of the site forms and buttons, per account.
type siteLimits struct {
	checks  *ratelimit.Limiter // live and full form checks
	repo    *ratelimit.Limiter // git ls-remote (stricter: it reaches out)
	actions *ratelimit.Limiter // buttons and form saves
	files   *ratelimit.Limiter // uploads and deletes in the Files panel
	streams *streamCounter     // open live build logs
	busy    *siteBusy          // one upload or delete per site at a time
}

func newSiteLimits() siteLimits {
	return siteLimits{
		checks:  ratelimit.New(perMinute(120, 40)),
		repo:    ratelimit.New(perMinute(20, 10)),
		actions: ratelimit.New(perMinute(60, 20)),
		files:   ratelimit.New(perMinute(60, 30)),
		streams: newStreamCounter(maxStreamsPerUser),
		busy:    newSiteBusy(),
	}
}

// inTx runs work in one database transaction.
func (s *Server) inTx(ctx context.Context, work func(queries *store.Queries) error) error {
	if s.options.SQL == nil || s.options.Queries == nil {
		return errors.New("no database")
	}
	var tx *sql.Tx
	var err error
	tx, err = s.options.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	err = work(s.options.Queries.WithTx(tx))
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ── site list ──────────────────────────────────────────────────────────────

// siteSorts are the site list's sort keys (ROUTES.md §2).
var siteSorts []string = []string{"name", "status", "port", "type", "lastUpdate", "cpu", "memory", "uptime"}

// statusOrder sorts the status column: the ones that need a look first.
var statusOrder map[string]int = map[string]int{"down": 0, "deploying": 1, "up": 2, "stopped": 3, "unknown": 4}

// handleHome is the site list (GET /).
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	var view components.SiteListView
	var err error
	view, err = s.siteListView(r)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	if r.URL.Query().Get("deleted") != "" {
		view.Notice = "The site was deleted and moved to the archive. Its files and data are kept."
	}
	s.render(w, r, http.StatusOK, components.SiteList(s.page(r, "Sites"), view))
}

// handleSiteRows is the polled table body (GET /sites/rows).
func (s *Server) handleSiteRows(w http.ResponseWriter, r *http.Request) {
	var view components.SiteListView
	var err error
	view, err = s.siteListView(r)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.SiteRows(view))
}

// siteListView reads the account's sites with the list's sort and filter.
func (s *Server) siteListView(r *http.Request) (components.SiteListView, error) {
	var query = r.URL.Query()
	var view components.SiteListView = components.SiteListView{Sort: "name", Dir: "asc"}
	if slices.Contains(siteSorts, query.Get("sort")) {
		view.Sort = query.Get("sort")
	}
	if query.Get("dir") == "desc" {
		view.Dir = "desc"
	}
	view.Query = strings.TrimSpace(query.Get("q"))
	if utf8.RuneCountInString(view.Query) > maxFilterChars {
		view.Query = string([]rune(view.Query)[:maxFilterChars])
	}
	var status string = query.Get("status")
	if _, ok := statusOrder[status]; ok {
		view.Status = status
	}
	view.Filtered = view.Query != "" || view.Status != ""
	if s.options.Queries == nil {
		return view, nil
	}
	var identity accounts.Identity = identityOf(r)
	var rows []store.ListOwnSitesRow
	var err error
	rows, err = s.options.Queries.ListOwnSites(r.Context(), &identity.UserID)
	if err != nil {
		return view, fmt.Errorf("list sites: %w", err)
	}
	var now time.Time = s.options.Now()
	var lowerQuery string = strings.ToLower(view.Query)
	var kept []store.ListOwnSitesRow
	for _, row := range rows {
		countStatus(&view.Summary, string(row.Status))
		if lowerQuery != "" && !strings.Contains(strings.ToLower(row.Name), lowerQuery) {
			continue
		}
		if view.Status != "" && string(row.Status) != view.Status {
			continue
		}
		kept = append(kept, row)
	}
	sortSites(kept, view.Sort, view.Dir == "desc")
	for _, row := range kept {
		view.Rows = append(view.Rows, siteListRow(row, now))
	}
	return view, nil
}

// countStatus adds one site to the summary.
func countStatus(summary *components.SiteSummary, status string) {
	summary.Total++
	switch status {
	case "up":
		summary.Up++
	case "down":
		summary.Down++
	case "deploying":
		summary.Deploying++
	case "stopped":
		summary.Stopped++
	}
}

// sortSites sorts the list by one column; ties go by name.
func sortSites(rows []store.ListOwnSitesRow, key string, desc bool) {
	slices.SortStableFunc(rows, func(a store.ListOwnSitesRow, b store.ListOwnSitesRow) int {
		var order int
		switch key {
		case "status":
			order = cmp.Compare(statusOrder[string(a.Status)], statusOrder[string(b.Status)])
		case "port":
			order = cmp.Compare(portOf(a.HostPort), portOf(b.HostPort))
		case "type":
			order = cmp.Compare(a.SiteType, b.SiteType)
		case "lastUpdate":
			order = a.LastDeployedAt.Time.Compare(b.LastDeployedAt.Time)
		case "uptime":
			order = cmp.Compare(uptimeKey(a), uptimeKey(b))
		case "cpu":
			order = cmp.Compare(usageKey(a.CpuPercent.Float64, a.CpuPercent.Valid), usageKey(b.CpuPercent.Float64, b.CpuPercent.Valid))
		case "memory":
			order = cmp.Compare(memoryKey(a.MemBytes), memoryKey(b.MemBytes))
		}
		if order == 0 {
			order = cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		}
		if desc {
			return -order
		}
		return order
	})
}

// usageKey sorts a nullable number: sites without one first.
func usageKey(value float64, valid bool) float64 {
	if !valid {
		return -1
	}
	return value
}

// memoryKey sorts a nullable memory size.
func memoryKey(value *uint64) float64 {
	if value == nil {
		return -1
	}
	return float64(*value)
}

// portOf is a nullable port, 0 when none.
func portOf(port *uint16) uint16 {
	if port == nil {
		return 0
	}
	return *port
}

// uptimeKey sorts by uptime: sites that aren't up first, then the most
// recently started, the longest running last.
func uptimeKey(row store.ListOwnSitesRow) int64 {
	var since time.Time = upSince(row)
	if since.IsZero() {
		return math.MinInt64
	}
	return -since.UnixNano()
}

// upSince is when a running site started; the zero time when it isn't up.
func upSince(row store.ListOwnSitesRow) time.Time {
	if row.Status != store.SitesStatusUp || !row.StartedAt.Valid {
		return time.Time{}
	}
	return row.StartedAt.Time
}

// siteListRow formats one site for the list.
func siteListRow(row store.ListOwnSitesRow, now time.Time) components.SiteListRow {
	var out components.SiteListRow = components.SiteListRow{
		ID: row.ID, Name: row.Name, Status: string(row.Status), StoppedByAdmin: row.StoppedByAdmin,
		Port: "—", LastUpdate: "never", Commit: "—", Uptime: "—", Type: typeLabel(string(row.SiteType)),
	}
	if row.HostPort != nil {
		out.Port = strconv.FormatUint(uint64(*row.HostPort), 10)
	}
	if row.LastDeployedAt.Valid {
		out.LastUpdate = components.RelativeTime(row.LastDeployedAt.Time, now)
	}
	if row.DeployedSha.Valid && len(row.DeployedSha.String) >= 7 {
		out.Commit = row.DeployedSha.String[:7]
	}
	var since time.Time = upSince(row)
	if !since.IsZero() {
		out.Uptime = formatUptime(now.Sub(since))
	}
	var numbers components.UsageNumbers = listUsage(row).numbers(now)
	out.CPU = numbers.CPU
	out.Memory = numbers.Memory
	out.Net = netText(numbers)
	return out
}

// typeLabel names a site type.
func typeLabel(value string) string {
	var definition sitetypes.Definition
	var ok bool
	definition, ok = sitetypes.Lookup(sitetypes.Type(value))
	if !ok {
		return value
	}
	return definition.Label
}

// typeOptions are the site type dropdown's entries.
func typeOptions() []components.TypeOption {
	var options []components.TypeOption
	for _, definition := range sitetypes.Definitions() {
		options = append(options, components.TypeOption{
			Value: string(definition.Type), Label: definition.Label, For: definition.For, Available: definition.Available,
		})
	}
	return options
}

// typeFieldsView builds the type settings part of the form.
func typeFieldsView(siteType string, values map[string]string, errs map[string]string) components.TypeFieldsView {
	return components.TypeFieldsView{
		Type:           siteType,
		Values:         values,
		Placeholders:   valuesOfConfig(sitetypes.Defaults(sitetypes.Type(siteType))),
		PythonVersions: sitetypes.PythonVersions(),
		NodeVersions:   sitetypes.NodeVersions(),
		PHPVersions:    sitetypes.PHPVersions(),
		Errors:         errs,
	}
}

// ── host a new site ────────────────────────────────────────────────────────

// creatorState says how many sites the account has, its limit (-1: none,
// for admins) and why it can't host one now ("" = it can).
func (s *Server) creatorState(ctx context.Context, identity accounts.Identity) (int, int, string, error) {
	var used int64
	var err error
	used, err = s.options.Queries.CountOwnSites(ctx, &identity.UserID)
	if err != nil {
		return 0, 0, "", fmt.Errorf("count sites: %w", err)
	}
	var limit int = int(identity.MaxSites)
	if identity.IsAdmin {
		limit = -1
	}
	var reason string = creatorProblem(identity, used)
	if reason == "" {
		_, err = s.options.Ports.Preview(ctx, 0)
		if err != nil {
			reason = components.Sentence(err.Error())
		}
	}
	return int(used), limit, reason, nil
}

// creatorProblem is why the account may not host another site, or "".
// Admins have no site limit: their own account can't be changed from the
// dashboard (PLANNING.md §4.5).
func creatorProblem(identity accounts.Identity, used int64) string {
	if identity.IsAdmin {
		return ""
	}
	if identity.SiteCreationBlocked {
		return "An admin has blocked new sites for your account. You can still manage your existing sites."
	}
	if identity.MaxSites == 0 {
		return "Your site limit is 0. An admin has to raise it before you can host sites."
	}
	if used >= int64(identity.MaxSites) {
		return "You have reached your site limit of " + strconv.FormatUint(uint64(identity.MaxSites), 10) + ". Delete a site or ask an admin to raise the limit."
	}
	return ""
}

// handleNewSite shows the "Host a new site" form (GET /sites/new).
func (s *Server) handleNewSite(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	var view components.SiteNewView = components.SiteNewView{
		Values: components.SiteFormValues{SiteType: string(sitetypes.Static), AutoDeploy: true, PollInterval: defaultPollSeconds, Type: map[string]string{}},
		Types:  typeOptions(),
	}
	view.Fields = typeFieldsView(view.Values.SiteType, view.Values.Type, nil)
	if s.options.Queries == nil || s.options.Ports == nil {
		view.Disabled = "The dashboard has no database."
	} else {
		var err error
		view.SitesUsed, view.SiteLimit, view.Disabled, err = s.creatorState(r.Context(), identity)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
	}
	s.render(w, r, http.StatusOK, components.SiteNew(s.page(r, "Host a new site"), view))
}

// handleTypeFields sends the settings of one site type (GET
// /sites/new/type-fields?type=…; the select sends its value as siteType).
func (s *Server) handleTypeFields(w http.ResponseWriter, r *http.Request) {
	var value string = r.URL.Query().Get("siteType")
	if value == "" {
		value = r.URL.Query().Get("type")
	}
	var definition sitetypes.Definition
	var ok bool
	definition, ok = sitetypes.Lookup(sitetypes.Type(value))
	if !ok || !definition.Available {
		s.render(w, r, http.StatusUnprocessableEntity, components.CheckStatus(components.CheckView{Text: sitetypes.ErrUnknownType.Error()}))
		return
	}
	s.render(w, r, http.StatusOK, components.TypeFields(typeFieldsView(value, map[string]string{}, nil)))
}

// handleFieldCheck checks one field while typing (POST
// /sites/new/check/{field}). The body is the whole form.
func (s *Server) handleFieldCheck(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.checks, userKey(identity)) {
		return
	}
	if s.options.Queries == nil || s.options.Ports == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, nil)
		return
	}
	var field string = chi.URLParam(r, "field")
	var values components.SiteFormValues = readSiteForm(r)
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(r.Context(), values, false)
	var view components.CheckView = components.CheckView{Field: field}
	var err error
	switch field {
	case "repoUrl":
		view, err = s.checkRepoField(w, r, identity, spec, errs)
		if errors.Is(err, errRateLimited) {
			return
		}
	case "name":
		view.Text, view.OK, err = s.checkNameField(r.Context(), identity, spec, errs)
	case "folderName":
		view.Text, view.OK, err = s.checkFolderField(r.Context(), spec, errs)
	case "port":
		view.Text, view.OK, err = s.checkPortField(r.Context(), spec, errs)
	case "typeSettings":
		view.Text = typeSettingsProblem(errs)
		view.OK = view.Text == ""
		if view.OK {
			view.Text = "settings look good"
		}
	default:
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.CheckStatus(view))
}

// errRateLimited means allow already answered 429.
var errRateLimited error = errors.New("rate limited")

// checkRepoField checks that the repository is reachable and the branch
// exists.
func (s *Server) checkRepoField(w http.ResponseWriter, r *http.Request, identity accounts.Identity, spec siteSpec, errs map[string]string) (components.CheckView, error) {
	var view components.CheckView = components.CheckView{Field: "repoUrl"}
	if spec.RepoURL == "" {
		return components.CheckView{Field: "repoUrl", OK: true, Text: "no repository: you put the files in the site's folder, and it never updates on its own"}, nil
	}
	var problem string = firstOf(errs, "repoUrl", "branch")
	if problem != "" {
		view.Text = problem
		return view, nil
	}
	return s.reachRepo(w, r, identity, spec)
}

// reachRepo runs git ls-remote for the form: the default branch when none
// is given, else that the branch exists.
func (s *Server) reachRepo(w http.ResponseWriter, r *http.Request, identity accounts.Identity, spec siteSpec) (components.CheckView, error) {
	var view components.CheckView = components.CheckView{Field: "repoUrl"}
	if !s.allow(w, r, s.siteLimits.repo, userKey(identity)) {
		return view, errRateLimited
	}
	var branch string
	var err error
	branch, err = s.resolveBranch(r.Context(), identity, spec)
	if err != nil {
		view.Text = repoProblem(err)
		return view, nil
	}
	view.OK = true
	view.Text = "reachable · branch " + branch
	return view, nil
}

// resolveBranch returns the branch to deploy: the one given, checked to
// exist, or the repository's default branch.
func (s *Server) resolveBranch(ctx context.Context, identity accounts.Identity, spec siteSpec) (string, error) {
	var runner gitops.Runner
	var err error
	runner, err = s.formGit(ctx, identity, spec)
	if err != nil {
		return "", err
	}
	if spec.Branch == "" {
		return runner.DefaultBranch(ctx, spec.RepoURL)
	}
	_, err = runner.RemoteHead(ctx, spec.RepoURL, spec.Branch)
	if err != nil {
		return "", err
	}
	return spec.Branch, nil
}

// repoProblem says why a repository can't be used.
func repoProblem(err error) string {
	switch {
	case errors.Is(err, gitops.ErrNeedsKey):
		return "an SSH repository needs a deploy key: press Create deploy key, add the key to the repository, then check again"
	case errors.Is(err, errDraftKeyGone):
		return err.Error()
	}
	return gitops.Explain(err)
}

// checkNameField checks that the name is valid and not used by another of
// the account's sites.
func (s *Server) checkNameField(ctx context.Context, identity accounts.Identity, spec siteSpec, errs map[string]string) (string, bool, error) {
	if errs["name"] != "" {
		return errs["name"], false, nil
	}
	var taken bool
	var err error
	taken, err = s.options.Queries.SiteNameTaken(ctx, store.SiteNameTakenParams{OwnerID: &identity.UserID, Name: spec.Name})
	if err != nil {
		return "", false, fmt.Errorf("check name: %w", err)
	}
	if taken {
		return "you already have a site with this name", false, nil
	}
	return "available", true, nil
}

// checkFolderField checks that the folder name is free, in the database
// (archived sites keep theirs) and on the NAS.
func (s *Server) checkFolderField(ctx context.Context, spec siteSpec, errs map[string]string) (string, bool, error) {
	if errs["folderName"] != "" {
		return errs["folderName"], false, nil
	}
	var taken bool
	var err error
	taken, err = s.options.Queries.FolderNameTaken(ctx, spec.FolderName)
	if err != nil {
		return "", false, fmt.Errorf("check folder: %w", err)
	}
	if taken {
		return "this folder name is used by another site (or an archived one)", false, nil
	}
	var exists bool
	exists, err = s.sites.FolderExists(spec.FolderName)
	if errors.Is(err, sitefs.ErrNotMounted) {
		return err.Error(), false, nil
	}
	if err != nil {
		return "", false, err
	}
	if exists {
		return sitefs.ErrFolderExists.Error(), false, nil
	}
	return "free · " + s.folderPath(spec.FolderName), true, nil
}

// checkPortField previews the port the site would get.
func (s *Server) checkPortField(ctx context.Context, spec siteSpec, errs map[string]string) (string, bool, error) {
	if errs["port"] != "" {
		return errs["port"], false, nil
	}
	var port uint16
	var err error
	port, err = s.options.Ports.Preview(ctx, spec.Port)
	if err != nil {
		var text string = portProblem(err)
		if text == "" {
			return "", false, err
		}
		return text, false, nil
	}
	if spec.Port == 0 {
		return "empty → next free port " + strconv.FormatUint(uint64(port), 10), true, nil
	}
	return strconv.FormatUint(uint64(port), 10) + " is free", true, nil
}

// portProblem is the text of a port refusal, or "" for a server error.
func portProblem(err error) string {
	var requestErr *ports.RequestError
	var fullErr *ports.FullError
	if errors.Is(err, ports.ErrNoRange) || errors.Is(err, ports.ErrPortTaken) || errors.As(err, &requestErr) || errors.As(err, &fullErr) {
		return err.Error()
	}
	return ""
}

// firstOf returns the first error among fields, or "".
func firstOf(errs map[string]string, fields ...string) string {
	for _, field := range fields {
		if errs[field] != "" {
			return components.FieldLabel(field) + ": " + errs[field]
		}
	}
	return ""
}

// errorList turns field errors into lines, in form order.
func errorList(errs map[string]string) []string {
	var order []string = append([]string{"repoUrl", "branch", "name", "folderName", "port", "siteType"}, typeFields...)
	order = append(order, "healthCheckPath", "dataMountPath", "pollInterval", "confirmToken", "site")
	var lines []string
	for _, field := range order {
		if errs[field] != "" {
			lines = append(lines, components.FieldLabel(field)+": "+errs[field])
		}
	}
	return lines
}

// checkedSite is the outcome of the full check.
type checkedSite struct {
	spec   siteSpec
	port   uint16
	branch string
}

// fullCheck runs every check of the form. errs is nil when all pass.
func (s *Server) fullCheck(w http.ResponseWriter, r *http.Request, identity accounts.Identity, values components.SiteFormValues) (checkedSite, map[string]string, error) {
	var ctx context.Context = r.Context()
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(ctx, values, false)
	var result checkedSite = checkedSite{spec: spec}
	if len(errs) > 0 {
		return result, errs, nil
	}
	var text string
	var ok bool
	var err error
	text, ok, err = s.checkNameField(ctx, identity, spec, errs)
	if err != nil {
		return result, nil, err
	}
	if !ok {
		errs["name"] = text
	}
	text, ok, err = s.checkFolderField(ctx, spec, errs)
	if err != nil {
		return result, nil, err
	}
	if !ok {
		errs["folderName"] = text
	}
	result.port, err = s.options.Ports.Preview(ctx, spec.Port)
	if err != nil {
		text = portProblem(err)
		if text == "" {
			return result, nil, err
		}
		errs["port"] = text
	}
	if spec.RepoURL != "" {
		if !s.allow(w, r, s.siteLimits.repo, userKey(identity)) {
			return result, nil, errRateLimited
		}
		result.branch, err = s.resolveBranch(ctx, identity, spec)
		if err != nil {
			errs["repoUrl"] = repoProblem(err)
		}
	}
	if len(errs) > 0 {
		return result, errs, nil
	}
	return result, nil, nil
}

// handleFullCheck runs every check (POST /sites/new/check) and shows what
// will be created, with a confirm token bound to exactly these values.
func (s *Server) handleFullCheck(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.checks, userKey(identity)) {
		return
	}
	if s.options.Queries == nil || s.options.Ports == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, nil)
		return
	}
	var err error
	var reason string
	_, _, reason, err = s.creatorState(r.Context(), identity)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	if reason != "" {
		s.render(w, r, http.StatusForbidden, components.CheckErrors(components.CheckErrorsView{Errors: []string{reason}}))
		return
	}
	var checked checkedSite
	var errs map[string]string
	checked, errs, err = s.fullCheck(w, r, identity, readSiteForm(r))
	if errors.Is(err, errRateLimited) {
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	if errs != nil {
		s.render(w, r, http.StatusUnprocessableEntity, components.CheckErrors(components.CheckErrorsView{Errors: errorList(errs)}))
		return
	}
	var token string = s.newConfirmToken(confirmation(identity.UserID, checked.spec, checked.port, checked.branch))
	s.render(w, r, http.StatusOK, components.Confirm(s.confirmView(checked, token)))
}

// confirmView lists what will be created.
func (s *Server) confirmView(checked checkedSite, token string) components.ConfirmView {
	var spec siteSpec = checked.spec
	var view components.ConfirmView = components.ConfirmView{
		Token: token, Port: strconv.FormatUint(uint64(checked.port), 10), Branch: checked.branch,
	}
	var add = func(label string, value string) {
		view.Rows = append(view.Rows, components.ConfirmRow{Label: label, Value: value})
	}
	if spec.RepoURL != "" {
		add("Repository", spec.RepoURL)
		add("Branch", checked.branch)
		add("Automatic deploys", automationText(spec.AutoDeploy, spec.PollSeconds))
		view.Notes = append(view.Notes, "The first deploy starts right away: clone, build, start, health check. Its log shows on the site's page.")
	} else {
		add("Repository", "none — files managed by hand, no auto-update")
		view.Notes = append(view.Notes, "Afterwards put the site's files into its folder, then press Rebuild on the site's page.")
	}
	add("Name", spec.Name)
	var folder string
	var err error
	folder, err = s.sites.SitePath(spec.FolderName)
	if err != nil {
		folder = spec.FolderName
	}
	add("Folder", folder)
	add("Port", view.Port)
	add("Site type", typeLabel(string(spec.Type)))
	var settings map[string]string = valuesOfConfig(spec.Config)
	for _, field := range typeFields {
		if settings[field] != "" {
			add(components.FieldLabel(field), settings[field])
		}
	}
	add("Health check path", spec.HealthPath)
	add("Data path", spec.MountPath)
	return view
}

// handleCreateSite creates the site (POST /sites): every check runs again
// in one transaction, then the first deploy is queued.
func (s *Server) handleCreateSite(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
		return
	}
	if s.options.Queries == nil || s.options.Ports == nil || s.options.SQL == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, nil)
		return
	}
	var values components.SiteFormValues = readSiteForm(r)
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(r.Context(), values, false)
	if len(errs) > 0 {
		s.render(w, r, http.StatusUnprocessableEntity, components.CheckErrors(components.CheckErrorsView{Errors: errorList(errs)}))
		return
	}
	var port uint16
	var message string
	port, message = checkPortText(r.PostFormValue("confirmedPort"))
	var branch string = strings.TrimSpace(r.PostFormValue("confirmedBranch"))
	if message != "" || port == 0 || (spec.RepoURL != "") != (branch != "") {
		s.render(w, r, http.StatusUnprocessableEntity, components.CheckErrors(components.CheckErrorsView{Errors: []string{errConfirmMismatch.Error()}}))
		return
	}
	var err error = s.checkConfirmToken(r.PostFormValue("confirmToken"), confirmation(identity.UserID, spec, port, branch))
	if err != nil {
		s.render(w, r, http.StatusUnprocessableEntity, components.CheckErrors(components.CheckErrorsView{Errors: []string{err.Error()}}))
		return
	}
	spec.Port = port
	spec.Branch = branch
	var siteID uint64
	siteID, err = s.createSite(r.Context(), identity, ClientIP(r.Context()).String(), spec)
	if err != nil {
		var status int
		var text string
		status, text = createProblem(err)
		if status == http.StatusInternalServerError {
			s.renderError(w, r, status, err)
			return
		}
		s.render(w, r, status, components.CheckErrors(components.CheckErrorsView{Errors: []string{text}}))
		return
	}
	redirect(w, r, sitePathOf(siteID))
}

// createProblem maps a create error to its status and text.
func createProblem(err error) (int, string) {
	switch {
	case errors.Is(err, errSiteLimit), errors.Is(err, errSiteBlocked):
		return http.StatusForbidden, err.Error() + "; reload the page"
	case errors.Is(err, ports.ErrPortTaken), errors.Is(err, errNameTaken), errors.Is(err, errFolderTaken),
		errors.Is(err, sitefs.ErrFolderExists):
		return http.StatusConflict, err.Error() + "; check again"
	case errors.Is(err, sitefs.ErrNotMounted), errors.Is(err, ports.ErrNoRange), errors.Is(err, errDraftKeyGone):
		return http.StatusConflict, err.Error()
	}
	var text string = portProblem(err)
	if text != "" {
		return http.StatusConflict, text + "; check again"
	}
	return http.StatusInternalServerError, ""
}

// Errors of the create transaction.
var (
	errNameTaken   error = errors.New("you already have a site with this name")
	errFolderTaken error = errors.New("this folder name is used by another site")
)

// sitePathOf is a site's page.
func sitePathOf(siteID uint64) string {
	return "/sites/" + strconv.FormatUint(siteID, 10)
}

// createSite inserts the site, makes its folder and queues the first
// deploy, all inside one transaction: the account row is locked (limit),
// so is the port range (port).
func (s *Server) createSite(ctx context.Context, identity accounts.Identity, clientIP string, spec siteSpec) (uint64, error) {
	var now time.Time = s.options.Now().UTC()
	var siteID uint64
	var folderMade bool = false
	var err error = s.inTx(ctx, func(queries *store.Queries) error {
		var creator store.LockSiteCreatorRow
		var txErr error
		creator, txErr = queries.LockSiteCreator(ctx, identity.UserID)
		if txErr != nil {
			return fmt.Errorf("lock account: %w", txErr)
		}
		if creator.Status != store.UsersStatusActive {
			return errSiteBlocked
		}
		if !identity.IsAdmin {
			if creator.SiteCreationBlocked {
				return errSiteBlocked
			}
			var used int64
			used, txErr = queries.CountOwnSites(ctx, &identity.UserID)
			if txErr != nil {
				return txErr
			}
			if used >= int64(creator.MaxSites) {
				return errSiteLimit
			}
		}
		var taken bool
		taken, txErr = queries.SiteNameTaken(ctx, store.SiteNameTakenParams{OwnerID: &identity.UserID, Name: spec.Name})
		if txErr != nil {
			return txErr
		}
		if taken {
			return errNameTaken
		}
		taken, txErr = queries.FolderNameTaken(ctx, spec.FolderName)
		if txErr != nil {
			return txErr
		}
		if taken {
			return errFolderTaken
		}
		var port uint16
		port, txErr = s.options.Ports.Assign(ctx, queries, spec.Port)
		if txErr != nil {
			return txErr
		}
		var run sitetypes.RunSpec
		run, txErr = sitetypes.Run(spec.Type, spec.Config)
		if txErr != nil {
			return txErr
		}
		var containerPort uint16 = run.ContainerPort
		var id int64
		id, txErr = queries.CreateSite(ctx, store.CreateSiteParams{
			OwnerID: &identity.UserID, Name: spec.Name, FolderName: spec.FolderName,
			RepoUrl: nullString(spec.RepoURL), Branch: nullString(spec.Branch),
			SiteType: store.SitesSiteType(spec.Type), TypeConfig: sitetypes.Encode(spec.Config),
			HostPort: &port, ContainerPort: &containerPort, HealthCheckPath: spec.HealthPath,
			DataMountPath: spec.MountPath, AutoDeploy: spec.AutoDeploy, PollIntervalSec: spec.PollSeconds,
			CreatedAt: now, UpdatedAt: now,
		})
		if txErr != nil {
			return fmt.Errorf("insert site: %w", txErr)
		}
		siteID = uint64(id) // #nosec G115 -- AUTO_INCREMENT ids are positive
		txErr = s.adoptDraftKey(ctx, queries, identity, siteID, spec, now)
		if txErr != nil {
			return txErr
		}
		if spec.RepoURL != "" {
			txErr = queueDeployment(ctx, queries, siteID, identity.UserID, store.JobsActionDeploy, store.DeploymentsTriggerTypeManual, now)
			if txErr != nil {
				return txErr
			}
		}
		txErr = audit.Write(ctx, queries, now, audit.Entry{
			UserID: &identity.UserID, Action: audit.ActionSiteCreate, SiteID: &siteID, IP: clientIP,
			Detail: map[string]string{"name": spec.Name, "folder": spec.FolderName, "port": strconv.FormatUint(uint64(port), 10), "type": string(spec.Type)},
		})
		if txErr != nil {
			return txErr
		}
		// The folder last: if it can't be made, nothing is stored.
		txErr = s.sites.CreateSite(spec.FolderName)
		if txErr != nil {
			return txErr
		}
		folderMade = true
		return nil
	})
	if err != nil {
		if folderMade {
			_ = s.sites.RemoveEmptySite(spec.FolderName)
		}
		return 0, err
	}
	return siteID, nil
}

// queueDeployment creates a deployment and its job.
func queueDeployment(ctx context.Context, queries *store.Queries, siteID uint64, userID uint64, action store.JobsAction, trigger store.DeploymentsTriggerType, now time.Time) error {
	var deploymentID int64
	var err error
	deploymentID, err = queries.CreateDeployment(ctx, store.CreateDeploymentParams{
		SiteID: siteID, TriggerType: trigger, TriggeredBy: &userID, CreatedAt: now,
	})
	if err != nil {
		return fmt.Errorf("create deployment: %w", err)
	}
	var id uint64 = uint64(deploymentID) // #nosec G115 -- AUTO_INCREMENT ids are positive
	_, err = queries.QueueDeploymentJob(ctx, store.QueueDeploymentJobParams{SiteID: siteID, Action: action, DeploymentID: &id, CreatedAt: now})
	if err != nil {
		return fmt.Errorf("queue job: %w", err)
	}
	return nil
}

// nullString stores "" as NULL.
func nullString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}
