package components

import (
	"net/url"
	"strconv"
	"time"
)

// SiteFormValues are the "Host a site" / "Edit site" form's values, as typed.
type SiteFormValues struct {
	RepoURL    string
	Branch     string
	Name       string
	FolderName string
	Port       string
	SiteType   string
	HealthPath string
	MountPath  string
	AutoDeploy bool
	// PollInterval is in seconds; "0" = webhook only.
	PollInterval string
	// DraftKeyID is the deploy key made on the form ("" = none).
	DraftKeyID string
	// Type holds the type settings by field name (pythonVersion, app, …).
	Type map[string]string
}

// TypeOption is one entry of the site type dropdown.
type TypeOption struct {
	Value     string
	Label     string
	For       string
	Available bool
}

// TypeFieldsView is the type settings part of the form.
type TypeFieldsView struct {
	Type   string
	Values map[string]string
	// Placeholders are the type's defaults, shown in empty fields.
	Placeholders   map[string]string
	PythonVersions []string
	NodeVersions   []string
	PHPVersions    []string
	Errors         map[string]string
}

// SiteNewView is the "Host a new site" page.
type SiteNewView struct {
	Values SiteFormValues
	Types  []TypeOption
	Fields TypeFieldsView
	// Disabled is why the account can't host a site now ("" = it can).
	Disabled string
	// SitesUsed and SiteLimit describe the account's limit (limit -1 = none).
	SitesUsed int
	SiteLimit int
}

// CheckView is the answer of a live field check.
type CheckView struct {
	Field string
	OK    bool
	Text  string
}

// ConfirmRow is one line of the confirmation after a full check.
type ConfirmRow struct {
	Label string
	Value string
}

// ConfirmView is the confirmation after a successful full check.
type ConfirmView struct {
	Token  string
	Port   string
	Branch string
	Rows   []ConfirmRow
	// Notes are things to know before hosting (e.g. no repo: upload files).
	Notes []string
}

// CheckErrorsView lists what the full check found.
type CheckErrorsView struct {
	Errors []string
}

// SiteListRow is one site in the site list.
type SiteListRow struct {
	ID             uint64
	Name           string
	Status         string
	StoppedByAdmin bool
	Port           string
	LastUpdate     string
	Commit         string
	Uptime         string
	Type           string
	CPU            string
	Memory         string
	Net            string // "rx/tx" in Gbps
}

// SiteSummary counts the account's sites by state.
type SiteSummary struct {
	Total     int
	Up        int
	Down      int
	Deploying int
	Stopped   int
}

// SiteListView is the site list (PLANNING.md §4.1).
type SiteListView struct {
	Rows    []SiteListRow
	Summary SiteSummary
	Sort    string
	Dir     string
	Query   string
	Status  string
	// Filtered is set when a filter hides some sites.
	Filtered bool
	Notice   string
}

// SiteStatusView is the status pill and the buttons of a site page.
type SiteStatusView struct {
	SiteID         uint64
	Status         string
	StoppedByAdmin bool
	HasRepo        bool
	Deployed       bool
	// OpenJob is the action of a job still waiting or running ("" = none).
	OpenJob string
	// Message is the answer to a button just pressed.
	Message string
	// Problem marks Message as a refusal.
	Problem bool
}

// SiteFact is one line of a site page's info block.
type SiteFact struct {
	Label string
	Value string
	Mono  bool
	Muted bool
}

// DeploymentRow is one deployment in the table.
type DeploymentRow struct {
	ID       uint64
	Commit   string
	Message  string
	Trigger  string
	Status   string
	Duration string
	When     string
	Error    string
	// Current marks the version the site runs; CanRollBack is set for
	// earlier ones whose image is still kept.
	Current     bool
	CanRollBack bool
}

// DeploymentsView is one page of a site's deployments.
type DeploymentsView struct {
	SiteID  uint64
	Rows    []DeploymentRow
	Page    int
	HasMore bool
}

// LogLine is one build log line.
type LogLine struct {
	Stream string
	Text   string
}

// DeployLogView is a deployment's build log.
type DeployLogView struct {
	SiteID       uint64
	DeploymentID uint64
	Status       string
	Lines        []LogLine
	// Live is set while the deployment runs: the page then streams new lines.
	Live    bool
	AfterID uint64
	// Truncated is set when only the newest lines are shown.
	Truncated bool
}

// ActivityRow is one entry of a site's activity.
type ActivityRow struct {
	When   string
	Action string
	Source string
	Detail string
}

// ActivityView is one page of a site's activity.
type ActivityView struct {
	SiteID  uint64
	Rows    []ActivityRow
	Page    int
	HasMore bool
}

// DockerfileView is the Dockerfile a site is built with.
type DockerfileView struct {
	Title   string
	Content string
	Problem string
}

// SitePageView is a site's own page (PLANNING.md §4.2).
type SitePageView struct {
	ID          uint64
	Name        string
	Facts       []SiteFact
	Status      SiteStatusView
	Deployments DeploymentsView
	Activity    ActivityView
	Notice      string
	// Files is the Files panel; nil for sites with a repository.
	Files *FilesView
	Usage UsageView
}

// SiteEditView is the "Edit site" page.
type SiteEditView struct {
	ID     uint64
	Name   string
	Folder string
	// HasRepo is fixed: a repository can't be added to or taken from a site
	// yet.
	HasRepo bool
	Values  SiteFormValues
	Types   []TypeOption
	Fields  TypeFieldsView
	Errors  map[string]string
	Problem string
}

// SiteDeleteView is the "Delete site" confirmation.
type SiteDeleteView struct {
	ID     uint64
	Name   string
	Folder string
	Error  string
}

// fieldLabels name the form fields in messages.
var fieldLabels map[string]string = map[string]string{
	"repoUrl": "Repository", "branch": "Branch", "name": "Name", "folderName": "Folder", "port": "Port",
	"siteType": "Site type", "healthCheckPath": "Health check path", "dataMountPath": "Data path",
	"pollInterval":  "Look for new commits",
	"pythonVersion": "Python version", "nodeVersion": "Node.js version", "requirementsFile": "Requirements file",
	"app": "App", "workers": "Workers", "webRoot": "Web root", "installCommand": "Install command",
	"buildCommand": "Build command", "outputDir": "Output folder", "startCommand": "Start command",
	"dockerfilePath": "Dockerfile", "containerPort": "Container port", "confirmToken": "Check",
	"phpVersion": "PHP version", "composerInstall": "Composer",
	"site": "Site",
}

// FieldLabel names a form field for messages.
func FieldLabel(field string) string {
	var label string
	var ok bool
	label, ok = fieldLabels[field]
	if !ok {
		return field
	}
	return label
}

// sitePath is a site's page.
func sitePath(id uint64) string {
	return "/sites/" + strconv.FormatUint(id, 10)
}

// sitePathTo is a path below a site's page.
func sitePathTo(id uint64, rest string) string {
	return sitePath(id) + "/" + rest
}

// siteListURL is the site list with a sort, filter and direction.
func siteListURL(base string, view SiteListView, sort string, dir string) string {
	var query url.Values = url.Values{}
	if sort != "" && sort != "name" {
		query.Set("sort", sort)
	}
	if dir == "desc" {
		query.Set("dir", dir)
	}
	if view.Query != "" {
		query.Set("q", view.Query)
	}
	if view.Status != "" {
		query.Set("status", view.Status)
	}
	if len(query) == 0 {
		return base
	}
	return base + "?" + query.Encode()
}

// sortLink is the link of a sortable column header: the same column again
// flips the direction.
func sortLink(view SiteListView, column string) string {
	var dir string = "asc"
	if view.Sort == column && view.Dir != "desc" {
		dir = "desc"
	}
	return siteListURL("/", view, column, dir)
}

// sortMark shows the current sort direction on a column.
func sortMark(view SiteListView, column string) string {
	if view.Sort != column {
		return ""
	}
	if view.Dir == "desc" {
		return " ↓"
	}
	return " ↑"
}

// ariaSort is the aria-sort value of a column header.
func ariaSort(view SiteListView, column string) string {
	if view.Sort != column {
		return "none"
	}
	if view.Dir == "desc" {
		return "descending"
	}
	return "ascending"
}

// siteColumn is a sortable column of the site list.
type siteColumn struct {
	Key   string // "" = not sortable
	Label string
}

// siteListColumns are the site list's columns (PLANNING.md §4.1). CPU,
// memory and network are the monitor's newest sample (ROADMAP Step 13).
var siteListColumns []siteColumn = []siteColumn{
	{Key: "name", Label: "Name"}, {Key: "status", Label: "Status"}, {Key: "port", Label: "Port"},
	{Key: "type", Label: "Type"}, {Key: "lastUpdate", Label: "Last update"}, {Label: "Commit"},
	{Key: "cpu", Label: "CPU"}, {Key: "memory", Label: "Memory"}, {Label: "Net rx/tx (Gbps)"}, {Key: "uptime", Label: "Uptime"},
}

// pageURL is a fragment's address for one page.
func pageURL(path string, page int) string {
	return path + "?page=" + strconv.Itoa(page)
}

// statusFilters are the choices of the status filter.
var statusFilters []string = []string{"up", "down", "deploying", "stopped", "unknown"}

// RelativeTime shows how long ago something happened ("2 h ago").
func RelativeTime(then time.Time, now time.Time) string {
	var age time.Duration = now.Sub(then)
	switch {
	case age < time.Minute:
		return "just now"
	case age < time.Hour:
		return strconv.Itoa(int(age/time.Minute)) + " min ago"
	case age < 48*time.Hour:
		return strconv.Itoa(int(age/time.Hour)) + " h ago"
	default:
		return strconv.Itoa(int(age/(24*time.Hour))) + " d ago"
	}
}

// jobLabels name the queued actions.
var jobLabels map[string]string = map[string]string{
	"check": "check for update", "deploy": "deploy", "rebuild": "rebuild", "start": "start",
	"stop": "stop", "restart": "restart", "remove": "removal", "rollback": "rollback",
}

// jobLabel names a queued action.
func jobLabel(action string) string {
	var label string
	var ok bool
	label, ok = jobLabels[action]
	if !ok {
		return action
	}
	return label
}

// selectedIf is the "selected" attribute's presence.
func selectedIf(value string, current string) bool {
	return value == current
}

// buttonsBusy is set while a job runs: the action buttons are disabled.
func buttonsBusy(view SiteStatusView) bool {
	return view.OpenJob != ""
}

// factClass styles one value of a site's info block.
func factClass(fact SiteFact) string {
	switch {
	case fact.Muted:
		return "muted"
	case fact.Mono:
		return "mono"
	}
	return ""
}

// deploymentStatusClasses map deployment states to status pill colors.
var deploymentStatusClasses map[string]string = map[string]string{
	"queued": "unknown", "building": "deploying", "starting": "deploying", "healthy": "up",
	"failed": "down", "rolled_back": "stopped",
}

// deploymentStatusClass is a deployment state's pill class.
func deploymentStatusClass(status string) string {
	var name string
	var ok bool
	name, ok = deploymentStatusClasses[status]
	if !ok {
		name = "unknown"
	}
	return "status-pill status-" + name
}

// deploymentLogPath is a deployment's stored build log.
func deploymentLogPath(siteID uint64, deploymentID uint64) string {
	return sitePathTo(siteID, "deployments/"+strconv.FormatUint(deploymentID, 10)+"/logs")
}

// rollbackPath rolls a site back to a deployment.
func rollbackPath(siteID uint64, deploymentID uint64) string {
	return sitePathTo(siteID, "deployments/"+strconv.FormatUint(deploymentID, 10)+"/rollback")
}

// rollbackQuestion is the confirmation of a rollback.
func rollbackQuestion(row DeploymentRow) string {
	return "Run deployment #" + strconv.FormatUint(row.ID, 10) + " again? The site's data folder stays as it is."
}

// deploymentStreamPath is a deployment's live build log, after the lines
// already shown.
func deploymentStreamPath(view DeployLogView) string {
	return deploymentLogPath(view.SiteID, view.DeploymentID) + "/stream?after=" + strconv.FormatUint(view.AfterID, 10)
}

// logLineClass styles a build log line by its stream.
func logLineClass(stream string) string {
	switch stream {
	case "stderr":
		return "log-stderr"
	case "system":
		return "log-system"
	}
	return ""
}
