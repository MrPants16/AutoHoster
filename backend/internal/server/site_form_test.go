package server

import (
	"bytes"
	"context"
	"database/sql"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// goodForm is a valid "Host a site" form.
func goodForm() components.SiteFormValues {
	return components.SiteFormValues{
		RepoURL: "https://git.example.com/me/blog.git", Name: "My blog", FolderName: "blog", SiteType: "python_gunicorn",
		AutoDeploy: true, PollInterval: "300", Type: map[string]string{"app": "blog.wsgi:application", "workers": "3"},
	}
}

func TestCheckSiteFormAcceptsAndFillsDefaults(t *testing.T) {
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(context.Background(), goodForm(), false)
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	if spec.HealthPath != "/" || spec.MountPath != "/data" || spec.Port != 0 || spec.Branch != "" {
		t.Errorf("defaults: %+v", spec)
	}
	if spec.Config.App != "blog.wsgi:application" || spec.Config.Workers != 3 || spec.Config.PythonVersion != sitetypes.DefaultPythonVersion {
		t.Errorf("type settings: %+v", spec.Config)
	}
	if !spec.AutoDeploy || spec.PollSeconds == nil || *spec.PollSeconds != 300 {
		t.Error("auto deploy lost")
	}
}

func TestCheckSiteFormRefuses(t *testing.T) {
	var cases map[string]func(values *components.SiteFormValues) = map[string]func(values *components.SiteFormValues){
		"repoUrl":         func(v *components.SiteFormValues) { v.RepoURL = "https://user:token@git.example.com/me/blog.git" },
		"branch":          func(v *components.SiteFormValues) { v.Branch = "bad..branch" },
		"name":            func(v *components.SiteFormValues) { v.Name = "two  spaces" },
		"folderName":      func(v *components.SiteFormValues) { v.FolderName = "../etc" },
		"port":            func(v *components.SiteFormValues) { v.Port = "80" },
		"siteType":        func(v *components.SiteFormValues) { v.SiteType = "compose" },
		"app":             func(v *components.SiteFormValues) { v.Type["app"] = "import os" },
		"pollInterval":    func(v *components.SiteFormValues) { v.PollInterval = "5" },
		"workers":         func(v *components.SiteFormValues) { v.Type["workers"] = "lots" },
		"healthCheckPath": func(v *components.SiteFormValues) { v.HealthPath = "health" },
		"dataMountPath":   func(v *components.SiteFormValues) { v.MountPath = "/etc/app" },
	}
	for field, change := range cases {
		var values components.SiteFormValues = goodForm()
		change(&values)
		var errs map[string]string
		_, errs = checkSiteForm(context.Background(), values, false)
		if errs[field] == "" {
			t.Errorf("%s: not refused (errors %v)", field, errs)
		}
	}
}

func TestSSHRepositoriesAndPollIntervals(t *testing.T) {
	var values components.SiteFormValues = goodForm()
	values.RepoURL = "git@github.com:me/blog.git"
	values.DraftKeyID = strings.Repeat("a1", 16)
	values.PollInterval = "0"
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(context.Background(), values, false)
	if len(errs) != 0 || spec.DraftKeyID != values.DraftKeyID || spec.PollSeconds != nil || !needsKey(spec.RepoURL) {
		t.Errorf("SSH URL with a key: %+v %v", spec, errs)
	}
	values.DraftKeyID = "../../x"
	_, errs = checkSiteForm(context.Background(), values, false)
	if !strings.Contains(errs["repoUrl"], "deploy key") {
		t.Errorf("odd key id: %q", errs["repoUrl"])
	}
}

func TestParseLimits(t *testing.T) {
	var params store.SaveLimitSettingsParams
	var errs map[string]string
	params, errs = parseLimits(components.LimitsView{CPUs: "1,5", MemoryMiB: "1024", Pids: "300", DataWarnMiB: "0"})
	if len(errs) != 0 || params.CpuMilli != 1500 || params.MemoryMib != 1024 || params.Pids != 300 {
		t.Errorf("good limits: %+v %v", params, errs)
	}
	_, errs = parseLimits(components.LimitsView{CPUs: "NaN", MemoryMiB: "63", Pids: "x", DataWarnMiB: "-1"})
	for _, field := range []string{"defaultCpus", "defaultMemoryMiB", "defaultPids", "dataWarnMiB"} {
		if errs[field] == "" {
			t.Errorf("%s: not refused", field)
		}
	}
}

func TestNoRepositoryMeansNoBranchAndNoAutoDeploy(t *testing.T) {
	var values components.SiteFormValues = goodForm()
	values.RepoURL = ""
	values.Branch = "main"
	var spec siteSpec
	var errs map[string]string
	spec, errs = checkSiteForm(context.Background(), values, false)
	if len(errs) != 0 || spec.Branch != "" || spec.AutoDeploy {
		t.Errorf("spec %+v, errors %v", spec, errs)
	}
}

func TestMountPaths(t *testing.T) {
	for _, good := range []string{"/data", "/srv/data", "/var-data", "/home/app/data"} {
		if problem := checkMountPath(good); problem != "" {
			t.Errorf("%s refused: %s", good, problem)
		}
	}
	for _, bad := range []string{"/", "data", "/data/../etc", "/etc", "/usr/local/x", "/tmp", "/app", "/proc/1", "/data/", "/da ta", "/data;x"} {
		if checkMountPath(bad) == "" {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestSiteNames(t *testing.T) {
	for _, good := range []string{"blog", "My Blog", "Café-2", "a_b"} {
		if problem := checkSiteName(good); problem != "" {
			t.Errorf("%q refused: %s", good, problem)
		}
	}
	for _, bad := range []string{"", " blog", "blog ", "a  b", "<b>", strings.Repeat("x", 65), "a/b"} {
		if checkSiteName(bad) == "" {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConfirmToken(t *testing.T) {
	var now time.Time = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var server *Server = &Server{options: Options{Now: func() time.Time { return now }}, confirmKey: deriveConfirmKey(bytes.Repeat([]byte{1}, 32))}
	var spec siteSpec
	spec, _ = checkSiteForm(context.Background(), goodForm(), false)
	var site confirmedSite = confirmation(7, spec, 8100, "main")
	var token string = server.newConfirmToken(site)
	if err := server.checkConfirmToken(token, site); err != nil {
		t.Fatalf("own token refused: %v", err)
	}
	var changes []confirmedSite = []confirmedSite{
		confirmation(8, spec, 8100, "main"),
		confirmation(7, spec, 8101, "main"),
		confirmation(7, spec, 8100, "dev"),
	}
	var renamed siteSpec = spec
	renamed.Name = "Other"
	changes = append(changes, confirmation(7, renamed, 8100, "main"))
	var otherConfig siteSpec = spec
	otherConfig.Config.Workers = 4
	changes = append(changes, confirmation(7, otherConfig, 8100, "main"))
	for index, changed := range changes {
		if server.checkConfirmToken(token, changed) == nil {
			t.Errorf("change %d accepted", index)
		}
	}
	for _, bad := range []string{"", "x", "123.abc", token + "x", strings.Replace(token, ".", "", 1)} {
		if server.checkConfirmToken(bad, site) == nil {
			t.Errorf("token %q accepted", bad)
		}
	}
	now = now.Add(confirmLifetime + time.Second)
	if server.checkConfirmToken(token, site) == nil {
		t.Error("expired token accepted")
	}
}

func TestCreatorProblem(t *testing.T) {
	var cases []struct {
		identity accounts.Identity
		used     int64
		ok       bool
	} = []struct {
		identity accounts.Identity
		used     int64
		ok       bool
	}{
		{accounts.Identity{MaxSites: 0}, 0, false},
		{accounts.Identity{MaxSites: 2}, 1, true},
		{accounts.Identity{MaxSites: 2}, 2, false},
		{accounts.Identity{MaxSites: 5, SiteCreationBlocked: true}, 0, false},
		{accounts.Identity{IsAdmin: true}, 40, true},
	}
	for index, test := range cases {
		if got := creatorProblem(test.identity, test.used) == ""; got != test.ok {
			t.Errorf("case %d: allowed %v, want %v", index, got, test.ok)
		}
	}
}

func TestSortSites(t *testing.T) {
	var now time.Time = time.Now()
	var port = func(value uint16) *uint16 { return &value }
	var rows []store.ListOwnSitesRow = []store.ListOwnSitesRow{
		{Name: "beta", Status: store.SitesStatusUp, HostPort: port(8102), StartedAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true}},
		{Name: "Alpha", Status: store.SitesStatusDown, HostPort: port(8101)},
		{Name: "gamma", Status: store.SitesStatusUp, HostPort: port(8100), StartedAt: sql.NullTime{Time: now.Add(-48 * time.Hour), Valid: true}},
	}
	var names = func() string {
		var out []string
		for _, row := range rows {
			out = append(out, row.Name)
		}
		return strings.Join(out, ",")
	}
	sortSites(rows, "name", false)
	if names() != "Alpha,beta,gamma" {
		t.Errorf("by name: %s", names())
	}
	sortSites(rows, "port", true)
	if names() != "beta,Alpha,gamma" {
		t.Errorf("by port, descending: %s", names())
	}
	sortSites(rows, "status", false)
	if names() != "Alpha,beta,gamma" {
		t.Errorf("by status (down first): %s", names())
	}
	sortSites(rows, "uptime", false)
	if names() != "Alpha,beta,gamma" {
		t.Errorf("by uptime (not up, then shortest): %s", names())
	}
}

func TestCompareSite(t *testing.T) {
	var port uint16 = 8100
	var config sitetypes.Config
	config, _ = sitetypes.Normalize(sitetypes.Static, sitetypes.Defaults(sitetypes.Static))
	var site authz.Site = authz.Site{
		Name: "blog", RepoUrl: sql.NullString{String: "https://x.example/r.git", Valid: true}, Branch: sql.NullString{String: "main", Valid: true},
		SiteType: store.SitesSiteTypeStatic, TypeConfig: sitetypes.Encode(config), HostPort: &port,
		HealthCheckPath: "/", DataMountPath: "/data", AutoDeploy: true,
	}
	var spec siteSpec = siteSpec{
		RepoURL: "https://x.example/r.git", Branch: "main", Name: "blog", Port: 8100, Type: sitetypes.Static,
		Config: config, HealthPath: "/", MountPath: "/data", AutoDeploy: true,
	}
	if change := compareSite(site, spec, config); len(change.fields) != 0 {
		t.Errorf("no change reported as %v", change.fields)
	}
	var moved siteSpec = spec
	moved.Port = 8105
	if change := compareSite(site, moved, config); !change.port || change.build || change.source {
		t.Errorf("port change: %+v", change)
	}
	var rebranched siteSpec = spec
	rebranched.Branch = "dev"
	if change := compareSite(site, rebranched, config); !change.source {
		t.Errorf("branch change: %+v", change)
	}
	var built sitetypes.Config = config
	built.WebRoot = "public"
	if change := compareSite(site, spec, built); !change.build || change.port {
		t.Errorf("settings change: %+v", change)
	}
}

func TestStreamCounter(t *testing.T) {
	var counter *streamCounter = newStreamCounter(2)
	var first bool = counter.acquire("a")
	var second bool = counter.acquire("a")
	var third bool = counter.acquire("a")
	if !first || !second || third {
		t.Fatalf("limit of 2 not kept: %v %v %v", first, second, third)
	}
	if !counter.acquire("b") {
		t.Error("another account was blocked")
	}
	counter.release("a")
	if !counter.acquire("a") {
		t.Error("released slot not reusable")
	}
}

func TestWriteEventEscapesAndFrames(t *testing.T) {
	var server *Server = &Server{}
	var recorder *httptest.ResponseRecorder = httptest.NewRecorder()
	var ok bool = server.writeEvent(context.Background(), recorder, nil, "line",
		components.LogLineView(components.LogLine{Stream: "stderr", Text: "<script>alert(1)</script>"}))
	if !ok {
		t.Fatal("write failed")
	}
	var body string = recorder.Body.String()
	if !strings.HasPrefix(body, "event: line\ndata: ") || !strings.HasSuffix(body, "\n\n") {
		t.Errorf("framing: %q", body)
	}
	if strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("not escaped: %q", body)
	}
}

func TestDetailText(t *testing.T) {
	if got := detailText([]byte(`{"port":"8100","name":"blog"}`)); got != "name=blog, port=8100" {
		t.Errorf("detail: %q", got)
	}
	if got := detailText(nil); got != "" {
		t.Errorf("empty detail: %q", got)
	}
}
