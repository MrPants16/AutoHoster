//go:build integration

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
	"github.com/mrpants16/autohoster/backend/internal/executor"
	siteruntime "github.com/mrpants16/autohoster/backend/internal/runtime"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// visitors asks a site for its page over and over, like visitors during a
// deploy, and remembers every answer that wasn't a page.
type visitors struct {
	stop     context.CancelFunc
	group    sync.WaitGroup
	mutex    sync.Mutex
	requests int
	failures []string
	seen     []string // the different pages, in order
}

func startVisitors(port int) *visitors {
	var ctx context.Context
	var v *visitors = &visitors{}
	ctx, v.stop = context.WithCancel(context.Background())
	var client *http.Client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 4}}
	for range 4 {
		v.group.Go(func() {
			for ctx.Err() == nil {
				var response *http.Response
				var err error
				response, err = client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port)) // not ctx: every request finishes
				var page string
				var failure string
				if err != nil {
					failure = err.Error()
				} else {
					var body []byte
					body, err = io.ReadAll(response.Body)
					_ = response.Body.Close()
					page = string(body)
					if err != nil || response.StatusCode != http.StatusOK {
						failure = fmt.Sprintf("%d %q %v", response.StatusCode, page, err)
					}
				}
				v.mutex.Lock()
				v.requests++
				if failure != "" {
					v.failures = append(v.failures, failure)
				} else if len(v.seen) == 0 || v.seen[len(v.seen)-1] != page {
					v.seen = append(v.seen, page)
				}
				v.mutex.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	return v
}

// finish stops the visitors and fails the test if one saw an error.
func (v *visitors) finish(t *testing.T) []string {
	t.Helper()
	v.stop()
	v.group.Wait()
	if len(v.failures) > 0 {
		t.Errorf("%d of %d requests failed, first: %s", len(v.failures), v.requests, v.failures[0])
	}
	t.Logf("%d requests, pages %v", v.requests, v.seen)
	return v.seen
}

// artifacts returns deployment id → image of a site's deployments.
func (e *deployEnv) artifacts(id uint64) []sql.NullString {
	e.t.Helper()
	var images []sql.NullString
	for _, row := range e.deployments(id) {
		images = append(images, row.ArtifactRef)
	}
	return images
}

// rollBack creates the deployment the dashboard would and runs the job.
func (e *deployEnv) rollBack(siteID uint64, earlier store.ListDeploymentsForSiteRow) error {
	e.t.Helper()
	var inserted int64
	var err error
	inserted, err = store.New(e.runtime).CreateDeployment(context.Background(), store.CreateDeploymentParams{
		SiteID: siteID, CommitSha: earlier.CommitSha, CommitMsg: earlier.CommitMsg, TriggerType: store.DeploymentsTriggerTypeRollback,
		ArtifactRef: earlier.ArtifactRef, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	var deploymentID uint64 = uint64(inserted) // #nosec G115 -- AUTO_INCREMENT ids are positive
	return e.pipeline.Handlers()[store.JobsActionRollback](context.Background(), executor.Job{
		SiteID: siteID, DeploymentID: &deploymentID, Action: store.JobsActionRollback, Attempt: 1,
	})
}

// TestDeploysWithoutDowntime: visitors get a page for every request while
// the site is updated, fails to update, gets new limits and is rolled back.
func TestDeploysWithoutDowntime(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var repo string
	var work string
	repo, work = env.newRepo("shop", map[string]string{"index.html": "v1"})
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "shop", siteType: sitetypes.Static, repoURL: repo})
	if err := env.run(id, store.JobsActionDeploy); err != nil {
		t.Fatal(err)
	}
	var firstSHA string = env.siteRow(id).DeployedSha.String
	var crowd *visitors = startVisitors(port)
	writeFiles(t, work, map[string]string{"index.html": "v2"})
	env.push(work, "shop", "second")
	if err := env.run(id, store.JobsActionDeploy); err != nil {
		t.Errorf("update: %v", err)
	}
	// A version that never gets healthy is never shown.
	_, _ = env.runtime.Exec(`UPDATE sites SET health_check_path = '/missing' WHERE id = ?`, id)
	env.pipeline.HealthTimeout = 2 * time.Second
	writeFiles(t, work, map[string]string{"index.html": "broken"})
	env.push(work, "shop", "third")
	if err := env.run(id, store.JobsActionDeploy); err == nil || !strings.Contains(err.Error(), "keeps running") {
		t.Errorf("unhealthy update: %v", err)
	}
	_, _ = env.runtime.Exec(`UPDATE sites SET health_check_path = '/' WHERE id = ?`, id)
	env.pipeline.HealthTimeout = 20 * time.Second
	// New limits need a new container.
	var before string = env.siteRow(id).ContainerID.String
	if _, err := env.runtime.Exec(`INSERT INTO limit_settings (id, cpu_milli, memory_mib, pids, data_warn_mib, updated_at) VALUES (1, 500, 200, 100, 0, NOW(6))`); err != nil {
		t.Fatal(err)
	}
	if err := env.run(id, store.JobsActionRestart); err != nil {
		t.Errorf("restart with new limits: %v", err)
	}
	if env.siteRow(id).ContainerID.String == before {
		t.Error("the container was not replaced for the new limits")
	}
	// Back to the first version.
	var rows []store.ListDeploymentsForSiteRow = env.deployments(id)
	if err := env.rollBack(id, rows[len(rows)-1]); err != nil {
		t.Errorf("rollback: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	var pages []string = crowd.finish(t)
	// Around a switch, a slower request may still show the old version.
	if pages[0] != "v1" || pages[len(pages)-1] != "v1" || !strings.Contains(strings.Join(pages, " "), "v2") || strings.Contains(strings.Join(pages, " "), "broken") {
		t.Errorf("pages in order: %v", pages)
	}
	var row store.GetSiteForExecutorRow = env.siteRow(id)
	rows = env.deployments(id)
	if row.DeployedSha.String != firstSHA || rows[0].TriggerType != store.DeploymentsTriggerTypeRollback || rows[0].Status != store.DeploymentsStatusHealthy {
		t.Errorf("after the rollback: commit %s, deployment %+v", row.DeployedSha.String, rows[0])
	}
	// The poller leaves a rolled-back site alone: the newest commit was tried.
	var seen sql.NullString
	_ = env.runtime.QueryRow(`SELECT seen_sha FROM sites WHERE id = ?`, id).Scan(&seen)
	if !seen.Valid || seen.String == firstSHA {
		t.Errorf("seen commit after the rollback: %v", seen)
	}
}

// TestKeptImages: the images of the newest three healthy deployments stay,
// older and failed ones go, and their deployments say so.
func TestKeptImages(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var repo string
	var work string
	repo, work = env.newRepo("kept", map[string]string{"index.html": "1"})
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "kept", siteType: sitetypes.Static, repoURL: repo})
	for version := 1; version <= 4; version++ {
		if version > 1 {
			writeFiles(t, work, map[string]string{"index.html": fmt.Sprint(version)})
			env.push(work, "kept", fmt.Sprint("version ", version))
		}
		if err := env.run(id, store.JobsActionDeploy); err != nil {
			t.Fatal(err)
		}
	}
	var images []sql.NullString = env.artifacts(id) // newest first
	if len(images) != 4 || !images[0].Valid || !images[1].Valid || !images[2].Valid || images[3].Valid {
		t.Fatalf("images after 4 deploys: %v", images)
	}
	var onServer []dockerapi.ImageInfo
	var err error
	onServer, err = env.docker.ListImages(context.Background(), map[string]string{siteruntime.LabelSite: fmt.Sprint(id)})
	if err != nil || len(onServer) != 3 {
		t.Errorf("%d images on the server (%v)", len(onServer), err)
	}
	// Roll back to the oldest kept one; it counts as the newest now.
	if err = env.rollBack(id, env.deployments(id)[2]); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, port, "/"); body != "2" {
		t.Errorf("after the rollback: %q", body)
	}
	// Its image is gone by hand: a clear error, and the site stays up.
	var target store.ListDeploymentsForSiteRow = env.deployments(id)[2]
	if err = env.docker.RemoveImage(context.Background(), target.ArtifactRef.String); err != nil {
		t.Fatal(err)
	}
	err = env.rollBack(id, target)
	if err == nil || !executor.IsPermanent(err) || !strings.Contains(err.Error(), "no longer on this server") {
		t.Errorf("rollback without the image: %v", err)
	}
	if _, body := get(t, port, "/"); body != "2" || env.siteRow(id).Status != store.SitesStatusUp {
		t.Errorf("after the failed rollback: %q, %s", body, env.siteRow(id).Status)
	}
}

// TestInterruptedSwitch: the executor was killed during a deploy, before
// and after the switch. The next job cleans up.
func TestInterruptedSwitch(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var ctx context.Context = context.Background()
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "cut", siteType: sitetypes.Static, files: map[string]string{"index.html": "page"}})
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	var name string = siteruntime.ContainerName(id)
	var state dockerapi.ContainerState
	state, _ = env.docker.InspectContainer(ctx, name)
	// Before the switch: a new container that nothing points to.
	if _, err := env.docker.CreateContainer(ctx, name+"-next", dockerapi.ContainerConfig{Image: state.Image, Labels: map[string]string{siteruntime.LabelSlot: "1"}}); err != nil {
		t.Fatal(err)
	}
	if err := env.run(id, store.JobsActionStart); err != nil {
		t.Errorf("start after a cut-off deploy: %v", err)
	}
	if _, err := env.docker.InspectContainer(ctx, name+"-next"); !errors.Is(err, dockerapi.ErrNotFound) {
		t.Errorf("the unused new container is still there: %v", err)
	}
	// After the switch: the route already points to the new container.
	if err := env.docker.RenameContainer(ctx, name, name+"-next"); err != nil {
		t.Fatal(err)
	}
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Errorf("rebuild after a cut-off switch: %v", err)
	}
	if _, body := get(t, port, "/"); body != "page" {
		t.Errorf("after the repair: %q", body)
	}
	if _, err := env.docker.InspectContainer(ctx, name+"-next"); !errors.Is(err, dockerapi.ErrNotFound) {
		t.Errorf("a second container is left: %v", err)
	}
}

// TestSitesFromBeforeTheProxy: a container that has the site's port itself
// moves behind the proxy at its next start, or goes on if that fails.
func TestSitesFromBeforeTheProxy(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var ctx context.Context = context.Background()
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "older", siteType: sitetypes.Static, files: map[string]string{"index.html": "page"}})
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	var name string = siteruntime.ContainerName(id)
	var state dockerapi.ContainerState
	state, _ = env.docker.InspectContainer(ctx, name)
	if err := env.run(id, store.JobsActionStop); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, port)
	if err := env.docker.RemoveContainer(ctx, name); err != nil {
		t.Fatal(err)
	}
	var _, err = env.docker.CreateContainer(ctx, name, dockerapi.ContainerConfig{
		Image: state.Image, ExposedPorts: map[string]struct{}{"8080/tcp": {}},
		HostConfig: dockerapi.HostConfig{
			NetworkMode: siteruntime.NetworkName(id), ReadonlyRootfs: true, Tmpfs: map[string]string{"/tmp": "rw"},
			PortBindings: map[string][]dockerapi.PortBinding{"8080/tcp": {{HostIP: "0.0.0.0", HostPort: fmt.Sprint(port)}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = env.docker.StartContainer(ctx, name); err != nil {
		t.Fatal(err)
	}
	// A replacement that doesn't get healthy leaves it alone.
	_, _ = env.runtime.Exec(`UPDATE sites SET health_check_path = '/missing' WHERE id = ?`, id)
	env.pipeline.HealthTimeout = 2 * time.Second
	if err = env.run(id, store.JobsActionRestart); err == nil {
		t.Error("an unhealthy replacement was accepted")
	}
	if _, body := get(t, port, "/"); body != "page" {
		t.Errorf("after the failed move: %q", body)
	}
	_, _ = env.runtime.Exec(`UPDATE sites SET health_check_path = '/' WHERE id = ?`, id)
	env.pipeline.HealthTimeout = 20 * time.Second
	if err = env.run(id, store.JobsActionRestart); err != nil {
		t.Fatalf("move behind the proxy: %v", err)
	}
	state, _ = env.docker.InspectContainer(ctx, name)
	if _, ok := siteruntime.ContainerAddr(id, state); !ok || !state.Running {
		t.Errorf("still not behind the proxy: %+v", state)
	}
	if _, body := get(t, port, "/"); body != "page" {
		t.Errorf("after the move: %q", body)
	}
}

// TestProxyProblems: a taken port, and a proxy that isn't running.
func TestProxyProblems(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "stuck", siteType: sitetypes.Static, files: map[string]string{"index.html": "page"}})
	var blocker net.Listener
	var err error
	blocker, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)) // #nosec G102 -- loopback only
	if err != nil {
		t.Fatal(err)
	}
	err = env.run(id, store.JobsActionRebuild)
	if err == nil || executor.IsPermanent(err) || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("deploy on a taken port: %v", err)
	}
	if _, inspectErr := env.docker.InspectContainer(context.Background(), siteruntime.ContainerName(id)+"-next"); !errors.Is(inspectErr, dockerapi.ErrNotFound) {
		t.Errorf("the new container is left: %v", inspectErr)
	}
	_ = blocker.Close()
	if err = env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatalf("deploy on the free port: %v", err)
	}

	// Another site's route still has the port: wait for it, don't take it.
	var second uint64
	second, _ = env.addSite(testSite{folder: "waiting", siteType: sitetypes.Static, files: map[string]string{"index.html": "x"}})
	_, _ = env.runtime.Exec(`UPDATE sites SET host_port = ? WHERE id = ?`, freePort(t), id)
	_, _ = env.runtime.Exec(`UPDATE sites SET host_port = ? WHERE id = ?`, port, second)
	err = env.run(second, store.JobsActionRebuild)
	if err == nil || executor.IsPermanent(err) || !strings.Contains(err.Error(), "another site still uses this port") {
		t.Errorf("deploy on another site's port: %v", err)
	}
	if _, body := get(t, port, "/"); body != "page" {
		t.Errorf("the other site lost its port: %q", body)
	}
	_, _ = env.runtime.Exec(`UPDATE sites SET host_port = NULL WHERE id = ?`, second)
	_, _ = env.runtime.Exec(`UPDATE sites SET host_port = ? WHERE id = ?`, port, id)
}

// TestProxyRestart: a proxy that starts again opens every site's port, and
// without one a deploy says so and is tried again later.
func TestProxyRestart(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var id uint64
	var port int
	id, port = env.addSite(testSite{folder: "again", siteType: sitetypes.Static, files: map[string]string{"index.html": "page"}})
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatal(err)
	}
	env.stopProxy()
	waitClosed(t, port)
	_, _ = env.runtime.Exec(`UPDATE proxy_state SET seen_at = NOW(6) - INTERVAL 1 MINUTE`)
	var err error = env.run(id, store.JobsActionRebuild)
	if err == nil || executor.IsPermanent(err) || !strings.Contains(err.Error(), "port proxy isn't running") {
		t.Errorf("deploy without the proxy: %v", err)
	}
	env.startProxy()
	var body string
	for range 50 {
		_, body = get(t, port, "/")
		if body == "page" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if body != "page" {
		t.Errorf("after the proxy restarted: %q", body)
	}
}

// TestRollbackButton: the dashboard's side of a rollback.
func TestRollbackButton(t *testing.T) {
	var env *sitesEnv = newSitesEnv(t)
	var tab *browser = env.newBrowser()
	env.signUp(tab, "sam")
	env.database.rootExec(t, "UPDATE users SET max_sites = 1 WHERE username = 'sam'")
	tab.get("/sites/new")
	var siteID uint64 = hostSite(t, tab, siteForm("Shop", "shop", ""))
	env.finishJobs()
	var insert = func(status string, artifact any) uint64 {
		t.Helper()
		var result, err = env.runtime.Exec(`INSERT INTO deployments (site_id, commit_sha, trigger_type, status, artifact_ref, created_at)
			VALUES (?, ?, 'manual', ?, ?, NOW(6))`, siteID, strings.Repeat("a", 40), status, artifact)
		if err != nil {
			t.Fatal(err)
		}
		var id, _ = result.LastInsertId()
		return uint64(id) // #nosec G115 -- AUTO_INCREMENT ids are positive
	}
	var gone uint64 = insert("healthy", nil)
	var good uint64 = insert("healthy", "site-x:one")
	var failed uint64 = insert("failed", "site-x:two")
	var current uint64 = insert("healthy", "site-x:three")
	var path = func(id uint64) string {
		return fmt.Sprintf("%s/deployments/%d/rollback", sitePathOf(siteID), id)
	}
	var page string = tab.get(sitePathOf(siteID)).body
	if !strings.Contains(page, `hx-post="`+path(good)+`"`) {
		t.Error("no rollback button for a kept deployment")
	}
	for name, id := range map[string]uint64{"pruned": gone, "failed": failed, "current": current} {
		if strings.Contains(page, `hx-post="`+path(id)+`"`) {
			t.Errorf("rollback button for the %s deployment", name)
		}
	}
	expect(t, "pruned image", tab.post(path(gone), nil), http.StatusBadRequest, "", "no longer kept")
	expect(t, "failed deployment", tab.post(path(failed), nil), http.StatusBadRequest, "", "no longer kept")
	expect(t, "current version", tab.post(path(current), nil), http.StatusBadRequest, "", "already the current one")
	expect(t, "unknown deployment", tab.post(path(999999), nil), http.StatusNotFound, "", "")
	expect(t, "rollback", tab.post(path(good), nil), http.StatusAccepted, "", "Rollback to deployment #")
	expect(t, "second click", tab.post(path(good), url.Values{}), http.StatusConflict, "", "")
	var artifact, trigger, action, status string
	var err error = env.runtime.QueryRow(`SELECT d.artifact_ref, d.trigger_type, j.action, d.status FROM jobs j JOIN deployments d ON d.id = j.deployment_id
		WHERE j.site_id = ? AND j.status = 'pending'`, siteID).Scan(&artifact, &trigger, &action, &status)
	if err != nil || artifact != "site-x:one" || trigger != "rollback" || action != "rollback" || status != "queued" {
		t.Errorf("queued: %s %s %s %s (%v)", artifact, trigger, action, status, err)
	}
}
