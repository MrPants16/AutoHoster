//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/poller"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	dashboard "github.com/mrpants16/autohoster/backend/internal/server"
	"github.com/mrpants16/autohoster/backend/internal/sitesecrets"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/test/gitssh"
)

// testBox is the encryption of newAuthEnvWith's dashboard.
func testBox(t *testing.T) *secrets.Box {
	t.Helper()
	var box *secrets.Box
	var err error
	box, err = secrets.NewBox(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

// sshGit starts an SSH git server over root and returns it with the
// known_hosts file that knows it.
func sshGit(t *testing.T, root string) (*gitssh.Server, string) {
	t.Helper()
	var server *gitssh.Server = gitssh.Start(t, root)
	var knownHosts string = filepath.Join(t.TempDir(), "known_hosts")
	var err error = os.WriteFile(knownHosts, []byte(server.KnownHosts), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return server, knownHosts
}

var (
	publicKeyPattern *regexp.Regexp = regexp.MustCompile(`ssh-ed25519 [A-Za-z0-9+/=]+ autohoster`)
	draftPattern     *regexp.Regexp = regexp.MustCompile(`name="draftKeyId" value="([0-9a-f]{32})"`)
	secretPattern    *regexp.Regexp = regexp.MustCompile(`<pre class="code-view">([0-9a-f]{64})</pre>`)
)

func sitePathOf(siteID uint64) string {
	return "/sites/" + strconv.FormatUint(siteID, 10)
}

// TestPrivateRepositoryOnTheForm: a deploy key is made on the form, used for
// the checks and the type suggestion, and moves to the site.
func TestPrivateRepositoryOnTheForm(t *testing.T) {
	var repoRoot string = t.TempDir()
	var git *gitssh.Server
	var knownHosts string
	git, knownHosts = sshGit(t, repoRoot)
	var env *sitesEnv = newSitesEnvWith(t, func(options *dashboard.Options) { options.Git.KnownHostsFile = knownHosts })
	env.repoRoot = repoRoot
	_, _ = env.bareRepo("secret-app", map[string]string{"requirements.txt": "fastapi\n", "main.py": "app = None\n"})
	var repoURL string = git.URL + "/secret-app.git"

	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	var otherTab *browser = env.newBrowser()
	env.signUp(otherTab, "bob")
	env.database.rootExec(t, "UPDATE users SET max_sites = 5")
	tab.get("/sites/new")
	otherTab.get("/sites/new")

	var form url.Values = siteForm("Secret", "secret", repoURL)
	expect(t, "no key", tab.post("/sites/new/check/repoUrl", form), http.StatusOK, "", "needs a deploy key")
	var made response = tab.post("/sites/new/deploy-key", nil)
	var draft []string = draftPattern.FindStringSubmatch(made.body)
	var publicKey string = publicKeyPattern.FindString(made.body)
	if made.status != http.StatusOK || draft == nil || publicKey == "" || strings.Contains(made.body, "PRIVATE") {
		t.Fatalf("deploy key: %d\n%s", made.status, made.body)
	}
	form.Set("draftKeyId", draft[1])
	expect(t, "key not added yet", tab.post("/sites/new/check/repoUrl", form), http.StatusOK, "", "refused the deploy key")
	git.Allow(t, publicKey)
	expect(t, "key added", tab.post("/sites/new/check/repoUrl", form), http.StatusOK, "", "reachable · branch main")
	form.Del("csrfToken")
	expect(t, "another account's key", otherTab.post("/sites/new/check/repoUrl", form), http.StatusOK, "", "deploy key has expired")

	form.Del("csrfToken")
	var suggested response = tab.post("/sites/new/suggest-type", form)
	expect(t, "suggestion", suggested, http.StatusOK, "", "requirements.txt lists FastAPI")
	if !strings.Contains(suggested.body, `<option value="python_uvicorn" selected>`) || !strings.Contains(suggested.body, `value="main:app"`) {
		t.Errorf("suggestion doesn't fill the form:\n%s", suggested.body)
	}
	expect(t, "suggestion without a repository", tab.post("/sites/new/suggest-type", siteForm("x", "x", "")), http.StatusOK, "", "Enter the repository URL first")

	var siteID uint64 = hostSite(t, tab, form)
	var sealed []byte
	var public string
	var interval int
	var err error = env.runtime.QueryRow("SELECT deploy_key, deploy_key_public, poll_interval_sec FROM sites WHERE id = ?", siteID).Scan(&sealed, &public, &interval)
	if err != nil || public != publicKey || interval != 300 {
		t.Fatalf("stored key %q, interval %d (%v)", public, interval, err)
	}
	var private []byte
	private, err = sitesecrets.OpenDeployKey(testBox(t), siteID, sealed)
	if err != nil || !bytes.Contains(private, []byte("OPENSSH PRIVATE KEY")) || bytes.Contains(sealed, []byte("OPENSSH")) {
		t.Errorf("stored private key: %v", err)
	}
	if n := env.count("SELECT COUNT(*) FROM deploy_key_drafts"); n != 0 {
		t.Errorf("%d drafts left", n)
	}
	env.finishJobs()
	expect(t, "check for update over SSH", tab.post(sitePathOf(siteID)+"/check", nil), http.StatusAccepted, "", "deploy queued")
	env.finishJobs()

	// Replacing the key: the page shows the new one, the old one is refused.
	reauth(t, tab, sitePathOf(siteID)+"/automation")
	var rotated response = tab.post(sitePathOf(siteID)+"/deploy-key/rotate", nil)
	expect(t, "replace the key", rotated, http.StatusOK, "", "A new key was made")
	if publicKeyPattern.FindString(rotated.body) == publicKey {
		t.Error("the key didn't change")
	}
	expect(t, "check with the new key", tab.post(sitePathOf(siteID)+"/check", nil), http.StatusOK, "", "refused the deploy key")

	// An expired draft can't be used.
	made = tab.post("/sites/new/deploy-key", nil)
	form = siteForm("Late", "late", repoURL)
	form.Set("draftKeyId", draftPattern.FindStringSubmatch(made.body)[1])
	git.Allow(t, publicKeyPattern.FindString(made.body))
	var confirmed url.Values = checkSite(t, tab, form)
	env.database.rootExec(t, "UPDATE deploy_key_drafts SET expires_at = '2020-01-01'")
	expect(t, "expired key", tab.post("/sites", confirmed), http.StatusConflict, "", "deploy key has expired")
	if n := env.count("SELECT COUNT(*) FROM sites WHERE folder_name = 'late'"); n != 0 {
		t.Error("a site was created without its key")
	}
}

// TestEnvironmentVariables: names only on the page, encrypted in MySQL,
// behind re-authentication.
func TestEnvironmentVariables(t *testing.T) {
	var env *sitesEnv = newSitesEnv(t)
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	env.database.rootExec(t, "UPDATE users SET max_sites = 2")
	tab.get("/sites/new")
	var siteID uint64 = hostSite(t, tab, siteForm("Files", "files", ""))
	var path string = sitePathOf(siteID) + "/env"
	tab.get("/account")
	reauth(t, tab, path)
	expect(t, "empty", tab.get(path), http.StatusOK, "", "No variables yet")
	expect(t, "set", tab.post(path, url.Values{"name": {"API_KEY"}, "value": {"hunter2-value"}}), http.StatusSeeOther, path+"?done=set", "")
	expect(t, "set another", tab.post(path, url.Values{"name": {"TEXT"}, "value": {"a\r\nb"}}), http.StatusSeeOther, path+"?done=set", "")
	var page response = tab.get(path + "?done=set")
	expect(t, "page", page, http.StatusOK, "", "API_KEY")
	if strings.Contains(page.body, "hunter2") {
		t.Error("the value is on the page")
	}
	expect(t, "reserved name", tab.post(path, url.Values{"name": {"PORT"}, "value": {"1"}}), http.StatusUnprocessableEntity, "", "set by AutoHoster")
	var tooLong response = tab.post(path, url.Values{"name": {"LONG"}, "value": {strings.Repeat("s", 5000)}})
	expect(t, "long value", tooLong, http.StatusUnprocessableEntity, "", "4096 bytes")
	if strings.Contains(tooLong.body, "sssss") {
		t.Error("a refused value is sent back")
	}
	var sealed []byte
	var err error = env.runtime.QueryRow("SELECT env_vars FROM sites WHERE id = ?", siteID).Scan(&sealed)
	if err != nil || bytes.Contains(sealed, []byte("hunter2")) || bytes.Contains(sealed, []byte("API_KEY")) {
		t.Errorf("stored variables: %v", err)
	}
	var stored sitesecrets.Env
	stored, err = sitesecrets.OpenEnv(testBox(t), siteID, sealed)
	if err != nil || stored["API_KEY"] != "hunter2-value" || stored["TEXT"] != "a\nb" || len(stored) != 2 {
		t.Errorf("variables: %v %v", stored.Names(), err)
	}
	expect(t, "delete", tab.post(path+"/delete", url.Values{"name": {"API_KEY"}}), http.StatusSeeOther, path+"?done=delete", "")
	expect(t, "delete again", tab.post(path+"/delete", url.Values{"name": {"API_KEY"}}), http.StatusUnprocessableEntity, "", "no variable with this name")
	if n := env.count("SELECT COUNT(*) FROM audit_log WHERE action LIKE 'site_env%' AND detail LIKE '%API_KEY%' AND detail NOT LIKE '%hunter2%'"); n != 2 {
		t.Errorf("%d audit entries", n)
	}
	env.clock.Advance(6 * time.Minute)
	if got := tab.get(path); !asksToReauthenticate(got) {
		t.Errorf("old re-authentication: status %d", got.status)
	}
}

// deliver sends a webhook to the webhook listener.
func (e *sitesEnv) deliver(path string, event string, contentType string, secret string, body string) response {
	e.t.Helper()
	var request *http.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.RemoteAddr = "192.0.2.10:4000"
	request.Header.Set("X-GitHub-Event", event)
	request.Header.Set("Content-Type", contentType)
	var mac = hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	var recorder *httptest.ResponseRecorder = httptest.NewRecorder()
	e.routes.Webhook().ServeHTTP(recorder, request)
	return response{status: recorder.Code, header: recorder.Header(), body: recorder.Body.String()}
}

func pushBody(branch string, commit string) string {
	return fmt.Sprintf(`{"ref":"refs/heads/%s","after":"%s","repository":{"name":"blog"}}`, branch, commit)
}

func TestWebhook(t *testing.T) {
	var env *sitesEnv = newSitesEnvWith(t, func(options *dashboard.Options) {
		options.Webhooks = dashboard.WebhookOptions{ListenAddr: "127.0.0.1:8081", BaseURL: "https://hooks.example.com"}
	})
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	env.database.rootExec(t, "UPDATE users SET max_sites = 2")
	tab.get("/sites/new")
	var repoURL string
	repoURL, _ = env.bareRepo("blog", map[string]string{"index.html": "x"})
	var form url.Values = siteForm("Blog", "blog", repoURL)
	form.Set("autoDeploy", "true")
	var siteID uint64 = hostSite(t, tab, form)
	env.finishJobs()
	var hook string = "/hooks/" + strconv.FormatUint(siteID, 10)
	var commit string = strings.Repeat("ab", 20)

	expect(t, "before a secret", tab.get(sitePathOf(siteID)+"/automation"), http.StatusOK, "", "https://hooks.example.com"+hook)
	expect(t, "no secret yet", env.deliver(hook, "push", "application/json", "", pushBody("main", commit)), http.StatusUnauthorized, "", "")
	reauth(t, tab, sitePathOf(siteID)+"/automation")
	var rotated response = tab.post(sitePathOf(siteID)+"/webhook/rotate", nil)
	var match []string = secretPattern.FindStringSubmatch(rotated.body)
	if rotated.status != http.StatusOK || match == nil {
		t.Fatalf("new secret: %d\n%s", rotated.status, rotated.body)
	}
	var secret string = match[1]
	if strings.Contains(tab.get(sitePathOf(siteID)+"/automation").body, secret) {
		t.Error("the secret is shown twice")
	}

	// Who may not: same answer for a wrong signature and an unknown site.
	var wrong response = env.deliver(hook, "push", "application/json", "wrong", pushBody("main", commit))
	var unknown response = env.deliver("/hooks/999999", "push", "application/json", secret, pushBody("main", commit))
	if wrong.status != http.StatusUnauthorized || unknown.status != wrong.status || unknown.body != wrong.body {
		t.Errorf("wrong signature %d %q, unknown site %d %q", wrong.status, wrong.body, unknown.status, unknown.body)
	}
	expect(t, "other path", env.deliver("/", "push", "application/json", secret, ""), http.StatusNotFound, "", "")
	expect(t, "deeper path", env.deliver(hook+"/x", "push", "application/json", secret, ""), http.StatusNotFound, "", "")
	expect(t, "too large", env.deliver(hook, "push", "application/json", secret, strings.Repeat("x", 1<<20+1)), http.StatusRequestEntityTooLarge, "", "")

	// Signed but ignored.
	expect(t, "ping", env.deliver(hook, "ping", "application/json", secret, "{}"), http.StatusOK, "", "pong")
	expect(t, "form body", env.deliver(hook, "push", "application/x-www-form-urlencoded", secret, "payload=x"), http.StatusUnsupportedMediaType, "", "")
	expect(t, "not JSON", env.deliver(hook, "push", "application/json", secret, "x"), http.StatusBadRequest, "", "")
	expect(t, "other event", env.deliver(hook, "issues", "application/json", secret, "{}"), http.StatusNoContent, "", "")
	expect(t, "other branch", env.deliver(hook, "push", "application/json", secret, pushBody("dev", commit)), http.StatusNoContent, "", "")
	expect(t, "deleted branch", env.deliver(hook, "push", "application/json", secret, pushBody("main", strings.Repeat("0", 40))), http.StatusNoContent, "", "")
	expect(t, "tag", env.deliver(hook, "push", "application/json", secret, `{"ref":"refs/tags/main","after":"`+commit+`"}`), http.StatusNoContent, "", "")
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE status = 'pending'"); n != 0 {
		t.Fatalf("%d jobs from ignored deliveries", n)
	}

	// A push deploys; a second one before it starts adds nothing; one while
	// the first runs waits behind it.
	expect(t, "push", env.deliver(hook, "push", "application/json", secret, pushBody("main", commit)), http.StatusAccepted, "", "queued")
	expect(t, "push again", env.deliver(hook, "push", "application/json", secret, pushBody("main", strings.Repeat("cd", 20))), http.StatusAccepted, "", "queued")
	if n := env.count("SELECT COUNT(*) FROM jobs j JOIN deployments d ON d.id = j.deployment_id WHERE j.status = 'pending' AND d.trigger_type = 'webhook' AND d.commit_sha = ?", commit); n != 1 {
		t.Errorf("%d webhook deploys", n)
	}
	env.database.rootExec(t, "UPDATE jobs SET status = 'running', running_site_id = site_id WHERE status = 'pending'")
	expect(t, "push while deploying", env.deliver(hook, "push", "application/json", secret, pushBody("main", strings.Repeat("ef", 20))), http.StatusAccepted, "", "queued")
	if n := env.count("SELECT COUNT(*) FROM jobs WHERE status = 'pending'"); n != 1 {
		t.Errorf("%d deploys waiting", n)
	}
	env.finishJobs()
	env.database.rootExec(t, "UPDATE sites SET deployed_sha = ?, status = 'up' WHERE id = ?", commit, siteID)
	expect(t, "deployed commit", env.deliver(hook, "push", "application/json", secret, pushBody("main", commit)), http.StatusNoContent, "", "")
	env.database.rootExec(t, "UPDATE sites SET deployed_sha = NULL, status = 'stopped' WHERE id = ?", siteID)
	expect(t, "stopped site", env.deliver(hook, "push", "application/json", secret, pushBody("main", commit)), http.StatusNoContent, "", "")
	env.database.rootExec(t, "UPDATE sites SET status = 'up', auto_deploy = FALSE WHERE id = ?", siteID)
	expect(t, "automatic deploys off", env.deliver(hook, "push", "application/json", secret, pushBody("main", commit)), http.StatusNoContent, "", "")
	expect(t, "page after deliveries", tab.get(sitePathOf(siteID)+"/automation"), http.StatusOK, "", "Last delivery")

	// A new secret replaces the old one.
	_ = tab.post(sitePathOf(siteID)+"/webhook/rotate", nil)
	expect(t, "old secret", env.deliver(hook, "ping", "application/json", secret, "{}"), http.StatusUnauthorized, "", "")
	var limited bool = false
	for range 60 {
		limited = limited || env.deliver(hook, "ping", "application/json", "x", "{}").status == http.StatusTooManyRequests
	}
	if !limited {
		t.Error("no rate limit")
	}
}

func TestPoller(t *testing.T) {
	var env *sitesEnv = newSitesEnv(t)
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	env.database.rootExec(t, "UPDATE users SET max_sites = 2")
	tab.get("/sites/new")
	var repoURL string
	var head string
	repoURL, head = env.bareRepo("blog", map[string]string{"index.html": "x"})
	var form url.Values = siteForm("Blog", "blog", repoURL)
	form.Set("autoDeploy", "true")
	var siteID uint64 = hostSite(t, tab, form)
	var commits *poller.Poller
	var err error
	commits, err = poller.New(poller.Options{DB: env.runtime, Git: env.git, Box: testBox(t), Logger: slog.New(slog.DiscardHandler), Now: env.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	var pending = func() int {
		return env.count("SELECT COUNT(*) FROM jobs j JOIN deployments d ON d.id = j.deployment_id WHERE j.status = 'pending' AND d.trigger_type = 'poll'")
	}
	var tick = func(what string, want int) {
		t.Helper()
		env.clock.Advance(301 * time.Second)
		tab.get("/") // keeps the session alive
		if tickErr := commits.Tick(context.Background()); tickErr != nil {
			t.Fatalf("%s: %v", what, tickErr)
		}
		if n := pending(); n != want {
			t.Errorf("%s: %d poll deploys waiting, want %d", what, n, want)
		}
	}
	tick("while the first deploy waits", 0)
	env.finishJobs()
	tick("a commit that was never deployed", 1)
	tick("already waiting", 1)
	env.finishJobs()
	env.database.rootExec(t, "UPDATE sites SET deployed_sha = ? WHERE id = ?", head, siteID)
	tick("up to date", 0)
	env.database.rootExec(t, "UPDATE sites SET deployed_sha = NULL, seen_sha = ? WHERE id = ?", head, siteID)
	tick("a commit whose deploy failed", 0)
	env.database.rootExec(t, "UPDATE sites SET seen_sha = NULL, status = 'stopped' WHERE id = ?", siteID)
	tick("a stopped site", 0)
	env.database.rootExec(t, "UPDATE sites SET status = 'up', branch = 'gone' WHERE id = ?", siteID)
	tick("a missing branch", 0)
	expect(t, "the error on the page", tab.get(sitePathOf(siteID)+"/automation"), http.StatusOK, "", "The branch doesn&#39;t exist in the repository")
	env.database.rootExec(t, "UPDATE sites SET branch = 'main', poll_interval_sec = NULL WHERE id = ?", siteID)
	tick("webhook only", 0)
	env.database.rootExec(t, "UPDATE sites SET poll_interval_sec = 3600 WHERE id = ?", siteID)
	tick("not due yet", 0)
	for range 12 {
		env.clock.Advance(5 * time.Minute)
		tab.get("/")
	}
	tick("due again", 1)
	if n := env.count("SELECT COUNT(*) FROM sites WHERE id = ? AND poll_error IS NULL", siteID); n != 1 {
		t.Error("the old error stayed")
	}
}

// TestAdminLimits: saved on the Settings page, shown in the admin table.
func TestAdminLimits(t *testing.T) {
	var env *sitesEnv = newSitesEnv(t)
	var tab *browser = env.newBrowser()
	env.signUp(tab, "alice")
	env.makeAdmin("alice")
	expect(t, "before", tab.get("/admin/settings"), http.StatusOK, "", "the values of the .env file apply")
	reauth(t, tab, "/admin/settings")
	var form url.Values = url.Values{"defaultCpus": {"0.5"}, "defaultMemoryMiB": {"128"}, "defaultPids": {"64"}, "dataWarnMiB": {"1"}}
	expect(t, "save", tab.post("/admin/settings/limits", form), http.StatusSeeOther, "/admin/settings?done=limits", "")
	expect(t, "after", tab.get("/admin/settings?done=limits"), http.StatusOK, "", `value="0.5"`)
	form.Set("defaultMemoryMiB", "1")
	expect(t, "too little memory", tab.post("/admin/settings/limits", form), http.StatusUnprocessableEntity, "", "from 64 to 65536")
	if n := env.count("SELECT COUNT(*) FROM limit_settings WHERE cpu_milli = 500 AND memory_mib = 128 AND pids = 64"); n != 1 {
		t.Error("limits not saved")
	}
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	var siteID uint64 = env.addSite(env.userID("sam"), "blog", 8101)
	env.database.rootExec(t, "UPDATE sites SET data_size_bytes = 2097152 WHERE id = ?", siteID)
	expect(t, "data size warning", tab.get("/admin/accounts/"+strconv.FormatUint(env.userID("sam"), 10)), http.StatusOK, "", "data folder over 1")
}

// TestDeploysWithSecretsAndLimits runs the executor's side on real Docker: a
// private repository, environment variables and the admin's limits.
func TestDeploysWithSecretsAndLimits(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var ctx context.Context = context.Background()
	env.pipeline.Box = testBox(t)
	var git *gitssh.Server
	git, env.pipeline.Git.KnownHostsFile = sshGit(t, env.repoRoot)
	_, _ = env.newRepo("private", map[string]string{
		"requirements.txt": "",
		"app.py": `import os
def app(environ, start_response):
    start_response("200 OK", [("Content-Type", "text/plain")])
    return [("token=" + os.environ.get("TOKEN", "none")).encode()]
`,
	})
	var siteID uint64
	var port int
	siteID, port = env.addSite(testSite{folder: "private", siteType: sitetypes.PythonGunicorn, repoURL: git.URL + "/private.git"})

	var err error = env.run(siteID, store.JobsActionDeploy)
	if err == nil || !strings.Contains(err.Error(), "needs a deploy key") {
		t.Fatalf("without a key: %v", err)
	}
	var key sitesecrets.DeployKey
	key, _ = sitesecrets.NewDeployKey()
	var sealed []byte
	sealed, _ = sitesecrets.SealDeployKey(testBox(t), siteID, key.Private)
	_, err = env.runtime.Exec("UPDATE sites SET deploy_key = ?, deploy_key_public = ? WHERE id = ?", sealed, key.Public, siteID)
	if err != nil {
		t.Fatal(err)
	}
	git.Allow(t, key.Public)
	err = env.run(siteID, store.JobsActionDeploy)
	if err != nil {
		t.Fatal(err)
	}
	var body string
	_, body = get(t, port, "/")
	if body != "token=none" {
		t.Errorf("first deploy: %q", body)
	}
	var seen string
	_ = env.runtime.QueryRow("SELECT seen_sha FROM sites WHERE id = ?", siteID).Scan(&seen)
	if seen != env.siteRow(siteID).DeployedSha.String {
		t.Errorf("seen commit %q", seen)
	}

	// Variables and limits arrive with a restart: the container is recreated.
	sealed, _ = sitesecrets.SealEnv(testBox(t), siteID, sitesecrets.Env{"TOKEN": "s3cret=1"})
	_, err = env.runtime.Exec("UPDATE sites SET env_vars = ? WHERE id = ?", sealed, siteID)
	if err == nil {
		err = store.New(env.runtime).SaveLimitSettings(ctx, store.SaveLimitSettingsParams{CpuMilli: 500, MemoryMib: 128, Pids: 64, UpdatedAt: time.Now().UTC()})
	}
	if err != nil {
		t.Fatal(err)
	}
	err = env.run(siteID, store.JobsActionRestart)
	if err != nil {
		t.Fatal(err)
	}
	_, body = get(t, port, "/")
	if body != "token=s3cret=1" {
		t.Errorf("after the restart: %q", body)
	}
	var state, stateErr = env.pipeline.Docker.State(ctx, siteID)
	if stateErr != nil || state.NanoCPUs != 500_000_000 {
		t.Errorf("CPU limit %d (%v)", state.NanoCPUs, stateErr)
	}
	for name, value := range state.Labels {
		if strings.Contains(value, "s3cret") {
			t.Errorf("label %s has the value", name)
		}
	}
	for _, deployment := range env.deployments(siteID) {
		if strings.Contains(env.logText(deployment.ID), "s3cret") || strings.Contains(env.logText(deployment.ID), "PRIVATE KEY") {
			t.Error("a secret is in the build log")
		}
	}

	// The former owner's secrets don't survive a transfer.
	_, err = env.runtime.Exec("UPDATE sites SET archived_at = NOW(6), owner_id = NULL, status = 'archived' WHERE id = ?", siteID)
	if err != nil {
		t.Fatal(err)
	}
	var transferPort uint16 = 8199
	var newOwner uint64 = toID(t, env.ownerID)
	_, err = store.New(env.runtime).TransferArchivedSite(ctx, store.TransferArchivedSiteParams{OwnerID: &newOwner, HostPort: &transferPort, Now: time.Now().UTC(), ID: siteID})
	if err != nil {
		t.Fatal(err)
	}
	var left int
	err = env.runtime.QueryRow("SELECT COUNT(*) FROM sites WHERE id = ? AND env_vars IS NULL AND deploy_key IS NULL AND webhook_secret IS NULL AND poll_interval_sec IS NULL", siteID).Scan(&left)
	if err != nil || left != 1 {
		t.Errorf("secrets after the transfer: %v", err)
	}
}

// TestPHPSite builds a PHP site with the real image.
func TestPHPSite(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	env.pipeline.Box = testBox(t)
	var siteID uint64
	var port int
	siteID, port = env.addSite(testSite{folder: "php", siteType: sitetypes.PHP, files: map[string]string{
		"public/index.php": `<?php
session_start();
file_put_contents("/data/x", "1");
echo "php ok ", getmyuid() === false ? "" : posix_getuid(), " ", __DIR__, " ", extension_loaded("pdo_mysql") ? "mysql" : "no mysql", " ", @file_put_contents("/app/y", "1") === false ? "read-only" : "writable";`,
		"public/.htaccess": "RewriteEngine On\nRewriteCond %{REQUEST_FILENAME} !-f\nRewriteRule ^pretty$ index.php [L]\n",
		"public/.env":      "SECRET=1",
		"secret.php":       "<?php echo 'outside';",
	}})
	var err error = env.run(siteID, store.JobsActionRebuild)
	if err != nil {
		t.Fatalf("%v\n%s", err, env.logText(env.deployments(siteID)[0].ID))
	}
	for _, path := range []string{"/", "/pretty"} {
		var status int
		var body string
		status, body = get(t, port, path)
		if status != http.StatusOK || body != "php ok 10001 /app/public mysql read-only" {
			t.Errorf("%s: %d %q", path, status, body)
		}
	}
	var status int
	status, _ = get(t, port, "/.env")
	if status != http.StatusForbidden && status != http.StatusNotFound {
		t.Errorf("/.env: %d", status)
	}
	status, _ = get(t, port, "/secret.php")
	if status != http.StatusNotFound {
		t.Errorf("outside the web root: %d", status)
	}
	checkIsolation(t, siteID)
}
