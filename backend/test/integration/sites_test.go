//go:build integration

package integration

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/ports"
	dashboard "github.com/mrpants16/autohoster/backend/internal/server"
)

// sitesEnv is a dashboard with a port range and an https git server.
type sitesEnv struct {
	*authEnv
	gitURL   string
	repoRoot string
	git      gitops.Runner // reaches the git server
}

func newSitesEnv(t *testing.T) *sitesEnv {
	t.Helper()
	return newSitesEnvWith(t, nil)
}

// newSitesEnvWith is newSitesEnv with changed server options.
func newSitesEnvWith(t *testing.T, change func(*dashboard.Options)) *sitesEnv {
	t.Helper()
	var gitURL string
	var repoRoot string
	var caFile string
	gitURL, repoRoot, caFile = startGitServer(t)
	var env *authEnv = newAuthEnvWith(t, func(options *dashboard.Options) {
		options.Git = gitops.Runner{CAFile: caFile}
		if change != nil {
			change(options)
		}
	})
	var _, err = env.ports.SetRange(context.Background(), ports.Actor{IP: "cli"}, "8100", "8149")
	if err != nil {
		t.Fatal(err)
	}
	return &sitesEnv{authEnv: env, gitURL: gitURL, repoRoot: repoRoot, git: gitops.Runner{CAFile: caFile}}
}

// bareRepo makes a repository with one commit on main and returns its URL
// and the commit.
func (e *sitesEnv) bareRepo(name string, files map[string]string) (string, string) {
	e.t.Helper()
	var work string = e.t.TempDir()
	writeFiles(e.t, work, files)
	runGit(e.t, work, "init", "-q", "-b", "main")
	runGit(e.t, work, "add", ".")
	runGit(e.t, work, "commit", "-q", "-m", "first")
	runGit(e.t, e.repoRoot, "clone", "-q", "--bare", work, name+".git")
	var head []byte
	var err error
	head, err = exec.Command("git", "-C", work, "rev-parse", "HEAD").Output() // #nosec G204 -- fixed arguments, test repository
	if err != nil {
		e.t.Fatal(err)
	}
	return e.gitURL + "/" + name + ".git", strings.TrimSpace(string(head))
}

// siteForm is a static site's form.
func siteForm(name string, folder string, repoURL string) url.Values {
	return url.Values{
		"repoUrl": {repoURL}, "branch": {""}, "name": {name}, "folderName": {folder}, "port": {""},
		"siteType": {"static"}, "webRoot": {"."}, "healthCheckPath": {""}, "dataMountPath": {""},
	}
}

var hiddenPattern *regexp.Regexp = regexp.MustCompile(`name="(confirmToken|confirmedPort|confirmedBranch)" value="([^"]*)"`)

// checkSite runs the full check and adds the confirmation to the form.
func checkSite(t *testing.T, tab *browser, form url.Values) url.Values {
	t.Helper()
	var checked response = tab.post("/sites/new/check", form)
	expect(t, "full check", checked, http.StatusOK, "", "This site will be created")
	var confirmed url.Values = url.Values{}
	for key, values := range form {
		confirmed[key] = append([]string(nil), values...)
	}
	for _, match := range hiddenPattern.FindAllStringSubmatch(checked.body, -1) {
		confirmed.Set(match[1], match[2])
	}
	if confirmed.Get("confirmToken") == "" {
		t.Fatalf("no confirm token in\n%s", checked.body)
	}
	return confirmed
}

// hostSite checks and creates a site, returning its id.
func hostSite(t *testing.T, tab *browser, form url.Values) uint64 {
	t.Helper()
	var created response = tab.post("/sites", checkSite(t, tab, form))
	expect(t, "create site", created, http.StatusSeeOther, "", "")
	var id uint64
	var err error
	id, err = strconv.ParseUint(strings.TrimPrefix(created.location(), "/sites/"), 10, 64)
	if err != nil {
		t.Fatalf("location %q", created.location())
	}
	return id
}

// count runs a COUNT(*) query.
func (e *sitesEnv) count(query string, args ...any) int {
	e.t.Helper()
	var value int
	var err error = e.runtime.QueryRow(query, args...).Scan(&value)
	if err != nil {
		e.t.Fatal(err)
	}
	return value
}

// finishJobs marks every job done, as the executor would.
func (e *sitesEnv) finishJobs() {
	e.t.Helper()
	e.database.rootExec(e.t, "UPDATE jobs SET status = 'done', running_site_id = NULL, finished_at = NOW(6) WHERE status IN ('pending','running')")
}

func TestHostAndManageSites(t *testing.T) {
	var env *sitesEnv = newSitesEnv(t)
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	var repoURL string
	var head string
	repoURL, head = env.bareRepo("blog", map[string]string{"index.html": "<h1>blog</h1>"})

	// Site limit 0: the form says so and the check refuses.
	expect(t, "form with limit 0", tab.get("/sites/new"), http.StatusOK, "", "Your site limit is 0")
	expect(t, "check with limit 0", tab.post("/sites/new/check", siteForm("Blog", "blog", repoURL)), http.StatusForbidden, "", "site limit is 0")
	env.database.rootExec(t, "UPDATE users SET max_sites = 2 WHERE username = 'sam'")
	expect(t, "form", tab.get("/sites/new"), http.StatusOK, "", "0 of 2 sites used")

	// Live checks.
	var form url.Values = siteForm("Blog", "blog", repoURL)
	expect(t, "repo check", tab.post("/sites/new/check/repoUrl", form), http.StatusOK, "", "reachable · branch main")
	expect(t, "name check", tab.post("/sites/new/check/name", form), http.StatusOK, "", "available")
	expect(t, "folder check", tab.post("/sites/new/check/folderName", form), http.StatusOK, "", "free · ")
	expect(t, "port check", tab.post("/sites/new/check/port", form), http.StatusOK, "", "next free port 8100")
	var bad url.Values = siteForm("", "Bad Folder", "https://user:pw@example.com/x.git")
	bad.Set("port", "8150")
	expect(t, "bad name", tab.post("/sites/new/check/name", bad), http.StatusOK, "", "Enter a name")
	expect(t, "bad folder", tab.post("/sites/new/check/folderName", bad), http.StatusOK, "", "field-error")
	expect(t, "port outside the range", tab.post("/sites/new/check/port", bad), http.StatusOK, "", "ort 8150")
	expect(t, "bad repo", tab.post("/sites/new/check/repoUrl", bad), http.StatusOK, "", "without a password")
	bad.Set("siteType", "python_gunicorn")
	bad.Set("app", "os.system('x')")
	expect(t, "bad settings", tab.post("/sites/new/check/typeSettings", bad), http.StatusOK, "", "module:variable")
	expect(t, "bad full check", tab.post("/sites/new/check", bad), http.StatusUnprocessableEntity, "", "Fix these first")
	expect(t, "type fields", tab.get("/sites/new/type-fields?siteType=nodejs"), http.StatusOK, "", "startCommand")
	expect(t, "unavailable type", tab.get("/sites/new/type-fields?siteType=compose"), http.StatusUnprocessableEntity, "", "")

	// A form changed after the check is refused.
	var confirmed url.Values = checkSite(t, tab, form)
	confirmed.Set("name", "Other name")
	expect(t, "changed after check", tab.post("/sites", confirmed), http.StatusUnprocessableEntity, "", "changed since the check")

	// Create the git site: row, folder, first deploy queued.
	var blogID uint64 = hostSite(t, tab, form)
	var port int
	var branch string
	var err error = env.runtime.QueryRow("SELECT host_port, branch FROM sites WHERE id = ?", blogID).Scan(&port, &branch)
	if err != nil || port != 8100 || branch != "main" {
		t.Fatalf("site port %d, branch %q (%v)", port, branch, err)
	}
	if _, err = os.Stat(filepath.Join(env.sitesRoot, "blog")); err != nil {
		t.Errorf("site folder: %v", err)
	}
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ? AND action = 'deploy' AND deployment_id IS NOT NULL", blogID); n != 1 {
		t.Errorf("%d deploy jobs", n)
	}
	expect(t, "same name again", tab.post("/sites/new/check", siteForm("Blog", "blog2", "")), http.StatusUnprocessableEntity, "", "already have a site with this name")
	expect(t, "same folder again", tab.post("/sites/new/check", siteForm("Blog 2", "blog", "")), http.StatusUnprocessableEntity, "", "used by another site")

	// The list and the page.
	var blogPath string = "/sites/" + strconv.FormatUint(blogID, 10)
	expect(t, "site list", tab.get("/"), http.StatusOK, "", blogPath)
	expect(t, "rows", tab.get("/sites/rows?sort=port&dir=desc"), http.StatusOK, "", "1 sites")
	expect(t, "filtered rows", tab.get("/sites/rows?q=nothing"), http.StatusOK, "", "No site matches")
	var page response = tab.get(blogPath)
	expect(t, "site page", page, http.StatusOK, "", repoURL)
	expect(t, "site page buttons", page, http.StatusOK, "", "Check for update")
	expect(t, "status", tab.get(blogPath+"/status"), http.StatusOK, "", "Waiting for the deploy")

	// Buttons: one job at a time.
	expect(t, "start while deploying", tab.post(blogPath+"/start", nil), http.StatusConflict, "", "Wait until the deploy")
	env.finishJobs()
	expect(t, "check, new commit", tab.post(blogPath+"/check", nil), http.StatusAccepted, "", "deploy queued")
	env.finishJobs()
	env.database.rootExec(t, "UPDATE sites SET deployed_sha = '"+head+"' WHERE id = "+strconv.FormatUint(blogID, 10))
	expect(t, "check, up to date", tab.post(blogPath+"/check", nil), http.StatusOK, "", "Already up to date ("+head[:7]+")")
	expect(t, "rebuild on a git site", tab.post(blogPath+"/rebuild", nil), http.StatusBadRequest, "", "")
	expect(t, "stop", tab.post(blogPath+"/stop", nil), http.StatusAccepted, "", "Stop queued")
	expect(t, "restart while stopping", tab.post(blogPath+"/restart", nil), http.StatusConflict, "", "")
	env.finishJobs()

	// Deployments, build log (stored and live), Dockerfile, activity.
	var deploymentID uint64
	err = env.runtime.QueryRow("SELECT MIN(id) FROM deployments WHERE site_id = ?", blogID).Scan(&deploymentID)
	if err != nil {
		t.Fatal(err)
	}
	var deploymentPath string = blogPath + "/deployments/" + strconv.FormatUint(deploymentID, 10)
	env.database.rootExec(t, "INSERT INTO deploy_logs (deployment_id, stream, line, created_at) VALUES ("+strconv.FormatUint(deploymentID, 10)+", 'stdout', 'step <1/3>', NOW(6))")
	expect(t, "deployments", tab.get(blogPath+"/deployments?page=1"), http.StatusOK, "", "manual")
	expect(t, "stored log", tab.get(deploymentPath+"/logs"), http.StatusOK, "", "step &lt;1/3&gt;")
	env.database.rootExec(t, "UPDATE deployments SET status = 'building' WHERE id = "+strconv.FormatUint(deploymentID, 10))
	expect(t, "live log fragment", tab.get(deploymentPath+"/logs"), http.StatusOK, "", "sse-connect")
	go func() {
		time.Sleep(1500 * time.Millisecond)
		env.database.rootExec(t, "INSERT INTO deploy_logs (deployment_id, stream, line, created_at) VALUES ("+strconv.FormatUint(deploymentID, 10)+", 'stderr', 'last line', NOW(6))")
		env.database.rootExec(t, "UPDATE deployments SET status = 'healthy' WHERE id = "+strconv.FormatUint(deploymentID, 10))
	}()
	var stream response = tab.get(deploymentPath + "/logs/stream?after=0")
	expect(t, "live log", stream, http.StatusOK, "", "event: line")
	for _, want := range []string{"step &lt;1/3&gt;", "last line", "event: done", "deployment healthy"} {
		if !strings.Contains(stream.body, want) {
			t.Errorf("stream lacks %q:\n%s", want, stream.body)
		}
	}
	if stream.header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("stream type %q", stream.header.Get("Content-Type"))
	}
	expect(t, "other site's deployment", tab.get(blogPath+"/deployments/999999/logs"), http.StatusNotFound, "", "")
	expect(t, "dockerfile", tab.get(blogPath+"/dockerfile"), http.StatusOK, "", "nginx")
	var activity response = tab.get(blogPath + "/activity")
	for _, want := range []string{"site_create", "site_check", "site_stop"} {
		if !strings.Contains(activity.body, want) {
			t.Errorf("activity lacks %s", want)
		}
	}

	// A site without a repository: nothing is queued; the limit is then reached.
	var filesID uint64 = hostSite(t, tab, siteForm("Files", "files", ""))
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ?", filesID); n != 0 {
		t.Errorf("%d jobs for a site without files", n)
	}
	var filesPath string = "/sites/" + strconv.FormatUint(filesID, 10)
	expect(t, "files site page", tab.get(filesPath), http.StatusOK, "", "Rebuild")
	expect(t, "check on a site without repo", tab.post(filesPath+"/check", nil), http.StatusBadRequest, "", "")
	expect(t, "rebuild", tab.post(filesPath+"/rebuild", nil), http.StatusAccepted, "", "Rebuild queued")
	env.finishJobs()
	expect(t, "limit reached", tab.post("/sites/new/check", siteForm("Third", "third", "")), http.StatusForbidden, "", "reached your site limit of 2")

	// Edit: port, name, branch (needs the password again).
	var editForm url.Values = siteForm("Blog", "blog", repoURL)
	editForm.Set("branch", "main")
	editForm.Set("port", "8150")
	expect(t, "edit page", tab.get(blogPath+"/edit"), http.StatusOK, "", "Edit site")
	expect(t, "port outside the range", tab.post(blogPath, editForm), http.StatusConflict, "", "ort 8150")
	editForm.Set("port", "8120")
	editForm.Set("name", "Blog renamed")
	expect(t, "save", tab.post(blogPath, editForm), http.StatusSeeOther, blogPath+"?notice=saved", "")
	err = env.runtime.QueryRow("SELECT host_port FROM sites WHERE id = ?", blogID).Scan(&port)
	if err != nil || port != 8120 {
		t.Errorf("port after edit %d (%v)", port, err)
	}
	var filesEdit url.Values = siteForm("Blog renamed", "files", "")
	filesEdit.Set("port", "8101")
	expect(t, "name taken", tab.post(filesPath, filesEdit), http.StatusConflict, "", "already have a site with this name")
	filesEdit.Set("repoUrl", repoURL)
	expect(t, "add a repo", tab.post(filesPath, filesEdit), http.StatusUnprocessableEntity, "", "can&#39;t be added")
	env.clock.Advance(10 * time.Minute)
	editForm.Set("branch", "nope")
	expect(t, "branch change without reauth", tab.post(blogPath, editForm), http.StatusUnauthorized, "", "")
	reauth(t, tab, blogPath+"/edit")
	expect(t, "missing branch", tab.post(blogPath, editForm), http.StatusUnprocessableEntity, "", "doesn&#39;t exist")

	// Delete: archived, port freed, container removal queued, files kept.
	env.clock.Advance(10 * time.Minute)
	expect(t, "delete page", tab.get(filesPath+"/delete"), http.StatusOK, "", "are <strong>kept</strong>")
	expect(t, "delete without reauth", tab.post(filesPath+"/delete", url.Values{"confirmName": {"Files"}}), http.StatusUnauthorized, "", "")
	reauth(t, tab, filesPath+"/delete")
	expect(t, "wrong name", tab.post(filesPath+"/delete", url.Values{"confirmName": {"files"}}), http.StatusUnprocessableEntity, "", "doesn&#39;t match")
	expect(t, "delete", tab.post(filesPath+"/delete", url.Values{"confirmName": {"Files"}}), http.StatusSeeOther, "/?deleted=1", "")
	var owner sql.NullInt64
	var hostPort sql.NullInt64
	var status string
	err = env.runtime.QueryRow("SELECT owner_id, host_port, status FROM sites WHERE id = ?", filesID).Scan(&owner, &hostPort, &status)
	if err != nil || owner.Valid || hostPort.Valid || status != "archived" {
		t.Errorf("after delete: owner %v, port %v, status %s (%v)", owner, hostPort, status, err)
	}
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE site_id = ? AND action = 'remove' AND status = 'pending'", filesID); n != 1 {
		t.Errorf("%d remove jobs", n)
	}
	if _, err = os.Stat(filepath.Join(env.sitesRoot, "files")); err != nil {
		t.Errorf("files folder gone: %v", err)
	}
	expect(t, "deleted site", tab.get(filesPath), http.StatusNotFound, "", "")
	expect(t, "list after delete", tab.get("/?deleted=1"), http.StatusOK, "", "moved to the archive")
	expect(t, "folder stays taken", tab.post("/sites/new/check/folderName", siteForm("New", "files", "")), http.StatusOK, "", "archived one")
}
