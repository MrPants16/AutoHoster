//go:build integration

package integration

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cgi" // #nosec G504 -- test-only git server; the CVE is for Go < 1.6.3
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
	"github.com/mrpants16/autohoster/backend/internal/executor"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/portproxy"
	siteruntime "github.com/mrpants16/autohoster/backend/internal/runtime"
	"github.com/mrpants16/autohoster/backend/internal/sitedata"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// testPythonImage has gunicorn and uvicorn installed, so Python builds in
// the test need no network (the pinned image plus two packages).
const testPythonImage string = "autohoster-test/python:3.14"

var pythonImageOnce sync.Once
var pythonImageErr error

// preparePythonImage builds testPythonImage once. The sandbox intercepts
// HTTPS, so its CA (if present) is used for that one pip install.
func preparePythonImage(t *testing.T) {
	t.Helper()
	pythonImageOnce.Do(func() {
		var dir string = t.TempDir()
		var pinned string
		for _, ref := range sitetypes.BaseImages() {
			if strings.HasPrefix(ref, "python:3.14-") {
				pinned = ref
			}
		}
		var dockerfile string = "FROM " + pinned + "\n"
		var caFile string = "/root/.ccr/ca-bundle.crt"
		if _, err := os.Stat(caFile); err == nil {
			var ca []byte
			ca, _ = os.ReadFile(caFile)                               // #nosec G304 -- fixed test path
			_ = os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600) // #nosec G703 -- test temp folder
			dockerfile += "COPY ca.crt /tmp/ca.crt\nENV PIP_CERT=/tmp/ca.crt\n"
		}
		dockerfile += "RUN pip install --no-cache-dir gunicorn uvicorn\nENV PIP_CERT=\n"
		pythonImageErr = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600)
		if pythonImageErr != nil {
			return
		}
		var output []byte
		output, pythonImageErr = exec.Command("docker", "build", "-q", "-t", testPythonImage, dir).CombinedOutput() // #nosec G204 -- fixed test command
		if pythonImageErr != nil {
			pythonImageErr = fmt.Errorf("%w: %s", pythonImageErr, output)
		}
	})
	if pythonImageErr != nil {
		t.Fatalf("test python image: %v", pythonImageErr)
	}
	sitetypes.SetImageMirror(func(ref string) string {
		if strings.HasPrefix(ref, "python:3.14-") {
			return testPythonImage
		}
		return ref
	})
	t.Cleanup(func() { sitetypes.SetImageMirror(nil) })
}

// deployEnv is a database, a sites root on disk, a git server and a
// pipeline on the real Docker daemon.
type deployEnv struct {
	t        *testing.T
	runtime  *sql.DB
	ownerID  int64
	sites    *sitefs.Root
	repoRoot string
	gitURL   string
	pipeline *executor.Pipeline
	docker   *dockerapi.Client
	created  []uint64
	// stopProxy stops the running port proxy.
	stopProxy func()
}

func newDeployEnv(t *testing.T) *deployEnv {
	t.Helper()
	var client *dockerapi.Client
	var err error
	client, err = dockerapi.New("unix:///var/run/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Ping(context.Background()); err != nil {
		t.Skipf("no Docker daemon: %v", err)
	}
	preparePythonImage(t)
	var database testDatabase = newTestDatabase(t)
	database.migrate(t)
	var runtimeDB *sql.DB = database.open(t, db.AccountRuntime)
	var result sql.Result
	result, err = runtimeDB.Exec(`INSERT INTO users (username, status, created_at) VALUES ('deployer', 'active', ?)`, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	var ownerID int64
	ownerID, _ = result.LastInsertId()

	var sitesPath string = t.TempDir()
	if err = os.WriteFile(filepath.Join(sitesPath, sitefs.Marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var sites *sitefs.Root
	sites, err = sitefs.New(sitesPath)
	if err != nil {
		t.Fatal(err)
	}
	var dataPath string = t.TempDir()
	if err = os.Chmod(dataPath, sitedata.RootMode); err != nil { // #nosec G302 -- a folder needs x; 0700 is owner-only
		t.Fatal(err)
	}
	var data *sitedata.Store
	data, _ = sitedata.New(dataPath)

	var gitURL string
	var repoRoot string
	var caFile string
	gitURL, repoRoot, caFile = startGitServer(t)
	var env *deployEnv = &deployEnv{t: t, runtime: runtimeDB, ownerID: ownerID, sites: sites, repoRoot: repoRoot, gitURL: gitURL, docker: client}
	env.pipeline = &executor.Pipeline{
		DB: runtimeDB,
		Docker: siteruntime.NewDocker(client, siteruntime.Limits{
			MemoryBytes: 256 << 20, NanoCPUs: 1e9, Pids: 128, BuildMemoryBytes: 1 << 30,
		}),
		Routes: portproxy.Routes{DB: runtimeDB},
		Sites:  sites, Data: data,
		Git:           gitops.Runner{CAFile: caFile, Timeout: time.Minute},
		Logger:        slog.New(slog.NewTextHandler(testLogWriter{t: t}, &slog.HandlerOptions{Level: slog.LevelWarn})),
		Now:           time.Now,
		BuildTimeout:  5 * time.Minute,
		HealthTimeout: 20 * time.Second,
		MaxAttempts:   1,
	}
	t.Cleanup(env.cleanup)
	env.startProxy()
	return env
}

// startProxy runs the port proxy until the test ends or stopProxy.
func (e *deployEnv) startProxy() {
	e.t.Helper()
	var proxy *portproxy.Proxy
	var err error
	proxy, err = portproxy.New(portproxy.Options{DB: e.runtime, BindAddr: netip.IPv4Unspecified(), Logger: e.pipeline.Logger})
	if err != nil {
		e.t.Fatal(err)
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var done chan struct{} = make(chan struct{})
	go func() {
		defer close(done)
		if runErr := proxy.Run(ctx); runErr != nil {
			e.t.Errorf("port proxy: %v", runErr)
		}
	}()
	e.stopProxy = func() {
		cancel()
		<-done
	}
	e.t.Cleanup(e.stopProxy)
	// The pipeline needs its first report.
	var deadline time.Time = time.Now().Add(10 * time.Second)
	for e.pipeline.Routes.Ready(ctx) != nil {
		if time.Now().After(deadline) {
			e.t.Fatal("the port proxy didn't start")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startGitServer serves bare repositories over https (git http-backend).
func startGitServer(t *testing.T) (string, string, string) {
	t.Helper()
	var gitPath string
	var err error
	gitPath, err = exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	var root string = t.TempDir()
	var server *httptest.Server = httptest.NewTLSServer(&cgi.Handler{
		Path: gitPath, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	})
	t.Cleanup(server.Close)
	var certificate *tls.Certificate = &server.TLS.Certificates[0]
	var caFile string = filepath.Join(t.TempDir(), "ca.pem")
	err = os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return server.URL, root, caFile
}

// cleanup removes the containers, networks and images of the test's sites.
func (e *deployEnv) cleanup() {
	var ctx context.Context = context.Background()
	for _, id := range e.created {
		_ = e.pipeline.Docker.Remove(ctx, id)
		var images []dockerapi.ImageInfo
		images, _ = e.docker.ListImages(ctx, map[string]string{siteruntime.LabelSite: fmt.Sprint(id)})
		for _, image := range images {
			_ = e.docker.RemoveImage(ctx, image.ID)
		}
	}
	e.docker.Close()
}

// freePort returns a port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	var listener net.Listener
	var err error
	listener, err = net.Listen("tcp", "127.0.0.1:0") // #nosec G102 -- loopback only, closed at once
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

// writeFiles writes files (name → content) under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		var full string = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// newRepo creates a bare repository with the files as its first commit and
// returns its URL and a work tree to commit more.
func (e *deployEnv) newRepo(name string, files map[string]string) (string, string) {
	e.t.Helper()
	var work string = e.t.TempDir()
	writeFiles(e.t, work, files)
	runGit(e.t, work, "init", "-q", "-b", "main")
	runGit(e.t, work, "add", ".")
	runGit(e.t, work, "commit", "-q", "-m", "first")
	runGit(e.t, e.repoRoot, "clone", "-q", "--bare", work, name+".git")
	return e.gitURL + "/" + name + ".git", work
}

// push commits all changes in work and pushes them to the bare repository.
func (e *deployEnv) push(work string, name string, message string) {
	e.t.Helper()
	runGit(e.t, work, "add", ".")
	runGit(e.t, work, "commit", "-q", "-m", message)
	runGit(e.t, work, "push", "-q", filepath.Join(e.repoRoot, name+".git"), "main")
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	var cmd *exec.Cmd = exec.Command("git", args...) // #nosec G204 -- test setup with fixed git arguments
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null")
	var out []byte
	var err error
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// testSite describes a site to create.
type testSite struct {
	folder   string
	siteType sitetypes.Type
	config   sitetypes.Config
	repoURL  string // "" = plain folder
	files    map[string]string
}

// addSite creates the site row and folder and returns id and port.
func (e *deployEnv) addSite(site testSite) (uint64, int) {
	e.t.Helper()
	var port int = freePort(e.t)
	if err := e.sites.CreateSite(site.folder); err != nil {
		e.t.Fatal(err)
	}
	if site.repoURL == "" {
		var path string
		path, _ = e.sites.SitePath(site.folder)
		writeFiles(e.t, path, site.files)
	}
	var repo sql.NullString = sql.NullString{String: site.repoURL, Valid: site.repoURL != ""}
	var branch sql.NullString = sql.NullString{String: "main", Valid: site.repoURL != ""}
	var now time.Time = time.Now().UTC()
	var result sql.Result
	var err error
	result, err = e.runtime.Exec(`INSERT INTO sites (owner_id, name, folder_name, repo_url, branch, site_type, type_config, host_port, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, e.ownerID, site.folder, site.folder, repo, branch, string(site.siteType),
		sitetypes.Encode(site.config), port, now, now)
	if err != nil {
		e.t.Fatal(err)
	}
	var id int64
	id, _ = result.LastInsertId()
	var siteID uint64 = uint64(id) // #nosec G115 -- AUTO_INCREMENT ids are positive
	// Leftovers of an earlier run with the same id.
	_ = e.pipeline.Docker.Remove(context.Background(), siteID)
	e.created = append(e.created, siteID)
	return siteID, port
}

// run queues a job and runs it with the pipeline's handler directly.
func (e *deployEnv) run(siteID uint64, action store.JobsAction) error {
	e.t.Helper()
	var handler executor.Handler = e.pipeline.Handlers()[action]
	return handler(context.Background(), executor.Job{SiteID: siteID, Action: action, Attempt: 1})
}

// get fetches a page of a site.
func get(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	var client *http.Client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	var response *http.Response
	var err error
	response, err = client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	var body []byte
	body, _ = io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// waitClosed waits until nothing answers on a port (the proxy closes it
// within a moment).
func waitClosed(t *testing.T, port int) {
	t.Helper()
	var deadline time.Time = time.Now().Add(5 * time.Second)
	for {
		var status, _ = get(t, port, "/")
		if status == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("port %d still answers: %d", port, status)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *deployEnv) siteRow(id uint64) store.GetSiteForExecutorRow {
	e.t.Helper()
	var row store.GetSiteForExecutorRow
	var err error
	row, err = store.New(e.runtime).GetSiteForExecutor(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

func (e *deployEnv) deployments(id uint64) []store.ListDeploymentsForSiteRow {
	e.t.Helper()
	var rows []store.ListDeploymentsForSiteRow
	var err error
	rows, err = store.New(e.runtime).ListDeploymentsForSite(context.Background(), store.ListDeploymentsForSiteParams{SiteID: id, Limit: 20})
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func (e *deployEnv) logText(deploymentID uint64) string {
	e.t.Helper()
	var lines []store.ListDeployLogsRow
	var err error
	lines, err = store.New(e.runtime).ListDeployLogs(context.Background(), store.ListDeployLogsParams{DeploymentID: deploymentID, AfterID: 0, Limit: 100000})
	if err != nil {
		e.t.Fatal(err)
	}
	var text strings.Builder
	for _, line := range lines {
		text.WriteString(line.Line + "\n")
	}
	return text.String()
}

// Sample apps.
var (
	staticFiles = map[string]string{
		"index.html":  "<h1>static ok</h1>",
		".env":        "SECRET=never-served",
		"sub/a.html":  "sub page",
		"secret/link": "x",
	}
	staticBuildFiles = map[string]string{
		"package.json":      `{"name":"s","version":"1.0.0","scripts":{"build":"node build.js"}}`,
		"package-lock.json": `{"name":"s","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"s","version":"1.0.0"}}}`,
		"build.js":          `const fs=require("fs");fs.mkdirSync("dist",{recursive:true});fs.writeFileSync("dist/index.html","<p>built ok</p>");`,
	}
	gunicornFiles = map[string]string{
		"requirements.txt": "",
		"app.py": `def app(environ, start_response):
    import os
    with open("/data/visits", "a") as f:
        f.write("x")
    start_response("200 OK", [("Content-Type", "text/plain")])
    return [("gunicorn ok uid=%d" % os.getuid()).encode()]
`,
	}
	uvicornFiles = map[string]string{
		"requirements.txt": "",
		"main.py": `async def app(scope, receive, send):
    assert scope["type"] == "http"
    await send({"type": "http.response.start", "status": 200, "headers": [(b"content-type", b"text/plain")]})
    await send({"type": "http.response.body", "body": b"uvicorn ok"})
`,
	}
	nodeFiles = map[string]string{
		"package.json":      `{"name":"n","version":"1.0.0","scripts":{"start":"node server.js"}}`,
		"package-lock.json": `{"name":"n","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"n","version":"1.0.0"}}}`,
		"server.js":         `require("http").createServer((q,s)=>s.end("node ok "+process.env.NODE_ENV)).listen(process.env.PORT);`,
	}
)

// customFiles uses the pinned Python image (already pulled) with its own
// Dockerfile.
func customFiles() map[string]string {
	var pinned string
	for _, ref := range sitetypes.BaseImages() {
		if strings.HasPrefix(ref, "python:3.14-") {
			pinned = ref
		}
	}
	return map[string]string{
		"docker/Dockerfile": "FROM " + pinned + "\nWORKDIR /srv\nCOPY index.html .\nEXPOSE 9000\nCMD [\"python\", \"-m\", \"http.server\", \"9000\"]\n",
		"index.html":        "custom ok",
	}
}

// TestEverySiteTypeDeploys: each Phase 1 type builds from a plain folder
// or a git repository and answers on its port.
func TestEverySiteTypeDeploys(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var staticRepo string
	staticRepo, _ = env.newRepo("static", staticFiles)
	var nodeRepo string
	nodeRepo, _ = env.newRepo("node", nodeFiles)
	type deployCase struct {
		site testSite
		want string
	}
	var cases []deployCase = []deployCase{
		{testSite{folder: "static-git", siteType: sitetypes.Static, repoURL: staticRepo}, "static ok"},
		{testSite{folder: "static-build", siteType: sitetypes.Static, config: sitetypes.Config{BuildCommand: "npm run build"}, files: staticBuildFiles}, "built ok"},
		{testSite{folder: "flask-ish", siteType: sitetypes.PythonGunicorn, config: sitetypes.Config{PythonVersion: "3.14"}, files: gunicornFiles}, "gunicorn ok uid=10001"},
		{testSite{folder: "fastapi-ish", siteType: sitetypes.PythonUvicorn, config: sitetypes.Config{PythonVersion: "3.14"}, files: uvicornFiles}, "uvicorn ok"},
		{testSite{folder: "node-git", siteType: sitetypes.NodeJS, repoURL: nodeRepo}, "node ok production"},
		{testSite{folder: "custom", siteType: sitetypes.CustomDockerfile, config: sitetypes.Config{DockerfilePath: "docker/Dockerfile", ContainerPort: 9000}, files: customFiles()}, "custom ok"},
	}
	for _, testCase := range cases {
		var id uint64
		var port int
		id, port = env.addSite(testCase.site)
		var err error = env.run(id, store.JobsActionDeploy)
		var deployments []store.ListDeploymentsForSiteRow = env.deployments(id)
		if err != nil {
			t.Errorf("%s: deploy failed: %v\n%s", testCase.site.folder, err, env.logText(deployments[0].ID))
			continue
		}
		var status int
		var body string
		status, body = get(t, port, "/")
		if status != http.StatusOK || !strings.Contains(body, testCase.want) {
			t.Errorf("%s: GET / = %d %q, want %q", testCase.site.folder, status, body, testCase.want)
		}
		var row store.GetSiteForExecutorRow = env.siteRow(id)
		if row.Status != store.SitesStatusUp || !row.ContainerID.Valid {
			t.Errorf("%s: site status %s, container %v", testCase.site.folder, row.Status, row.ContainerID)
		}
		if deployments[0].Status != store.DeploymentsStatusHealthy || !deployments[0].ArtifactRef.Valid {
			t.Errorf("%s: deployment %+v", testCase.site.folder, deployments[0])
		}
		if testCase.site.repoURL != "" && (!row.DeployedSha.Valid || !deployments[0].CommitSha.Valid || deployments[0].CommitMsg.String != "first") {
			t.Errorf("%s: commit not recorded: %+v", testCase.site.folder, deployments[0])
		}
		// Isolation settings of the running container.
		var state dockerapi.ContainerState
		state, err = env.docker.InspectContainer(context.Background(), siteruntime.ContainerName(id))
		if err != nil || !state.Running {
			t.Errorf("%s: container %v %v", testCase.site.folder, state, err)
		}
	}
	// Static: dotfiles are never served.
	var staticPort int = portOf(t, env, "static-git")
	if status, body := get(t, staticPort, "/.env"); status != http.StatusNotFound || strings.Contains(body, "never-served") {
		t.Errorf("static .env: %d %q", status, body)
	}
	// Gunicorn writes to /data, which is kept on the host.
	var gunicornID uint64 = idOf(t, env, "flask-ish")
	var dataPath string
	dataPath, _ = env.pipeline.Data.Path(gunicornID)
	if content, err := os.ReadFile(filepath.Join(dataPath, "visits")); err != nil || len(content) == 0 { // #nosec G304 -- test path
		t.Errorf("/data not written: %q %v", content, err)
	}
	checkIsolation(t, gunicornID)
}

// checkIsolation reads the container's settings with the docker CLI.
func checkIsolation(t *testing.T, siteID uint64) {
	t.Helper()
	var name string = siteruntime.ContainerName(siteID)
	var out []byte
	var err error
	out, err = exec.Command("docker", "inspect", "--format", // #nosec G204 -- fixed test command
		"{{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.Privileged}} {{.HostConfig.Memory}} {{.HostConfig.PidsLimit}} {{.HostConfig.NetworkMode}} {{.Config.User}}", name).CombinedOutput()
	if err != nil {
		t.Fatalf("docker inspect: %v %s", err, out)
	}
	var got string = strings.TrimSpace(string(out))
	var want string = "[ALL] [no-new-privileges:true] true false 268435456 128 " + siteruntime.NetworkName(siteID) + " 10001:10001"
	if got != want {
		t.Errorf("isolation of %s:\n got  %s\n want %s", name, got, want)
	}
}

func idOf(t *testing.T, env *deployEnv, folder string) uint64 {
	t.Helper()
	var id uint64
	var err error = env.runtime.QueryRow(`SELECT id FROM sites WHERE folder_name = ?`, folder).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func portOf(t *testing.T, env *deployEnv, folder string) int {
	t.Helper()
	var port int
	var err error = env.runtime.QueryRow(`SELECT host_port FROM sites WHERE folder_name = ?`, folder).Scan(&port)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// TestUpdatesAndControls: check-for-update, a failed build keeps the old
// version, a failing health check puts the old container back, stop,
// start, restart and a port change.
func TestUpdatesAndControls(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var repo string
	var work string
	repo, work = env.newRepo("blog", map[string]string{"index.html": "v1"})
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "blog", siteType: sitetypes.Static, repoURL: repo})
	if err := env.run(id, store.JobsActionDeploy); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	// Nothing new: check does nothing.
	if err := env.run(id, store.JobsActionCheck); err != nil || len(env.deployments(id)) != 1 {
		t.Fatalf("check without changes: %v, %d deployments", err, len(env.deployments(id)))
	}
	// A new commit: check deploys it.
	writeFiles(t, work, map[string]string{"index.html": "v2"})
	env.push(work, "blog", "second")
	if err := env.run(id, store.JobsActionCheck); err != nil {
		t.Fatalf("check with a new commit: %v", err)
	}
	if _, body := get(t, port, "/"); body != "v2" {
		t.Errorf("after update: %q", body)
	}
	if deployments := env.deployments(id); len(deployments) != 2 || deployments[0].CommitMsg.String != "second" {
		t.Errorf("deployments after update: %+v", deployments)
	}

	// The type is changed to something that can't build: the old version keeps running.
	_, _ = env.runtime.Exec(`UPDATE sites SET site_type = 'nodejs', type_config = '{}' WHERE id = ?`, id)
	var err error = env.run(id, store.JobsActionRebuild)
	if err == nil || !executor.IsPermanent(err) || !strings.Contains(err.Error(), "package.json is missing") {
		t.Errorf("rebuild without package.json: %v", err)
	}
	if _, body := get(t, port, "/"); body != "v2" {
		t.Errorf("old version not running after a failed build: %q", body)
	}
	if row := env.siteRow(id); row.Status != store.SitesStatusUp {
		t.Errorf("status after failed build: %s", row.Status)
	}
	if deployments := env.deployments(id); deployments[0].Status != store.DeploymentsStatusFailed || !strings.Contains(deployments[0].Error.String, "package.json") {
		t.Errorf("failed deployment: %+v", deployments[0])
	}

	// A build that works but never answers: the old container comes back.
	_, _ = env.runtime.Exec(`UPDATE sites SET site_type = 'static', type_config = '{}', health_check_path = '/missing' WHERE id = ?`, id)
	env.pipeline.HealthTimeout = 3 * time.Second
	err = env.run(id, store.JobsActionRebuild)
	if err == nil || !strings.Contains(err.Error(), "the previous version keeps running") {
		t.Errorf("unhealthy deploy: %v", err)
	}
	if status, body := get(t, port, "/"); status != http.StatusOK || body != "v2" {
		t.Errorf("old container not back: %d %q", status, body)
	}
	_, _ = env.runtime.Exec(`UPDATE sites SET health_check_path = '/' WHERE id = ?`, id)
	env.pipeline.HealthTimeout = 20 * time.Second

	// Stop, start, restart.
	if err = env.run(id, store.JobsActionStop); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, port)
	if row := env.siteRow(id); row.Status != store.SitesStatusStopped {
		t.Errorf("status after stop: %s", row.Status)
	}
	if err = env.run(id, store.JobsActionStart); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, port, "/"); body != "v2" {
		t.Errorf("after start: %q", body)
	}
	if err = env.run(id, store.JobsActionRestart); err != nil {
		t.Fatal(err)
	}
	if row := env.siteRow(id); row.Status != store.SitesStatusUp {
		t.Errorf("status after restart: %s", row.Status)
	}

	// The admin moved the site to another port: the same container goes on there.
	var before string = env.siteRow(id).ContainerID.String
	var newPort int = freePort(t)
	_, _ = env.runtime.Exec(`UPDATE sites SET host_port = ? WHERE id = ?`, newPort, id)
	if err = env.run(id, store.JobsActionStart); err != nil {
		t.Fatalf("start after port change: %v", err)
	}
	if after := env.siteRow(id).ContainerID.String; after != before {
		t.Errorf("the port change replaced the container")
	}
	if _, body := get(t, newPort, "/"); body != "v2" {
		t.Errorf("not on the new port: %q", body)
	}
	waitClosed(t, port)
	// Without the NAS mounted, a deploy refuses to run (and may be retried).
	var sitesPath string = env.sites.Path()
	if err = os.Remove(filepath.Join(sitesPath, sitefs.Marker)); err != nil {
		t.Fatal(err)
	}
	err = env.run(id, store.JobsActionDeploy)
	if err == nil || executor.IsPermanent(err) || !strings.Contains(err.Error(), "mounted") {
		t.Errorf("deploy without the mount: %v", err)
	}
}

// TestSiteWithoutDeployCannotStart: start before any deploy fails clearly.
func TestSiteWithoutDeployCannotStart(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var id uint64
	id, _ = env.addSite(testSite{folder: "fresh", siteType: sitetypes.Static, files: map[string]string{"index.html": "x"}})
	var err error = env.run(id, store.JobsActionStart)
	if err == nil || !executor.IsPermanent(err) || !strings.Contains(err.Error(), "not been deployed") {
		t.Errorf("start before deploy: %v", err)
	}
}

// TestRemoveArchivedSite: deleting a site archives it; the 'remove' job
// then takes away its container, network and images, never its files. A
// site that isn't archived is never removed.
func TestRemoveArchivedSite(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "gone", siteType: sitetypes.Static, files: map[string]string{"index.html": "<p>bye</p>"}})
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, port, "/"); status != http.StatusOK {
		t.Fatalf("site not up: %d", status)
	}
	var err error = env.run(id, store.JobsActionRemove)
	if err == nil || !executor.IsPermanent(err) {
		t.Fatalf("remove of a site that isn't archived: %v", err)
	}
	if status, _ := get(t, port, "/"); status != http.StatusOK {
		t.Fatal("a live site was touched by remove")
	}
	_, err = env.runtime.Exec("UPDATE sites SET archived_at = NOW(6), archived_owner = 'x', owner_id = NULL, host_port = NULL, status = 'archived' WHERE id = ?", id)
	if err != nil {
		t.Fatal(err)
	}
	if err = env.run(id, store.JobsActionRemove); err != nil {
		t.Fatalf("remove: %v", err)
	}
	var ctx context.Context = context.Background()
	if _, err = env.docker.InspectContainer(ctx, siteruntime.ContainerName(id)); !errors.Is(err, dockerapi.ErrNotFound) {
		t.Errorf("container still there: %v", err)
	}
	var images []dockerapi.ImageInfo
	images, err = env.docker.ListImages(ctx, map[string]string{siteruntime.LabelSite: fmt.Sprint(id)})
	if err != nil || len(images) != 0 {
		t.Errorf("%d images left (%v)", len(images), err)
	}
	var path string
	path, _ = env.sites.SitePath("gone")
	if _, err = os.Stat(filepath.Join(path, "index.html")); err != nil {
		t.Errorf("site files gone: %v", err)
	}
	if err = env.run(id, store.JobsActionRemove); err != nil {
		t.Errorf("second remove: %v", err)
	}
}

// TestSiteNetworksAndMissingImage: a site runs on its own ahs-<id> network
// (bridge interface of the same name, matched by the firewall) and builds
// on ahs-build; a site whose image is gone (after a restore from backup)
// says so instead of a bare Docker error.
func TestSiteNetworksAndMissingImage(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "netted", siteType: sitetypes.Static, files: map[string]string{"index.html": "<p>hi</p>"}})
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(t, port, "/"); status != http.StatusOK {
		t.Fatalf("site not up: %d", status)
	}
	var ctx context.Context = context.Background()
	if err := env.docker.EnsureNetwork(ctx, siteruntime.NetworkName(id), siteruntime.NetworkName(id), nil); err != nil {
		t.Errorf("site network: %v", err)
	}
	if err := env.docker.EnsureNetwork(ctx, siteruntime.BuildNetwork, siteruntime.BuildBridge, nil); err != nil {
		t.Errorf("build network: %v", err)
	}
	if _, err := os.Stat("/sys/class/net/" + siteruntime.NetworkName(id)); err != nil {
		t.Errorf("no bridge interface %s on the host: %v", siteruntime.NetworkName(id), err)
	}

	var other uint64
	other, _ = env.addSite(testSite{folder: "restored", siteType: sitetypes.Static, files: map[string]string{"index.html": "x"}})
	var _, err = env.runtime.Exec(`INSERT INTO deployments (site_id, trigger_type, status, artifact_ref, created_at)
		VALUES (?, 'manual', 'healthy', ?, NOW(6))`, other, siteruntime.ImageRepo(other)+":0123456789ab")
	if err != nil {
		t.Fatal(err)
	}
	err = env.run(other, store.JobsActionStart)
	if err == nil || !executor.IsPermanent(err) || !strings.Contains(err.Error(), "image isn't on this server") {
		t.Errorf("start without the image: %v", err)
	}
}
