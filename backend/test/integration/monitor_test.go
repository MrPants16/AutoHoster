//go:build integration

package integration

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/monitor"
	siteruntime "github.com/mrpants16/autohoster/backend/internal/runtime"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
)

// setUsage writes a site's newest usage numbers as the monitor would.
func (e *authEnv) setUsage(siteID uint64, cpu float64, memBytes uint64, restarts int) {
	e.t.Helper()
	e.database.rootExec(e.t, `UPDATE sites SET cpu_percent = ?, cpu_limit_percent = 100, mem_bytes = ?, mem_limit = 536870912,
		net_rx_gbps = 0.21, net_tx_gbps = 0.19, health_ms = 12, metrics_at = ?, restart_count = ? WHERE id = ?`,
		cpu, memBytes, e.clock.Now(), restarts, siteID)
}

// readStream reads a server-sent event stream until want appears or wait
// passes, and returns the status and what came.
func (b *browser) readStream(path string, header http.Header, wait time.Duration, want string) (int, string) {
	b.t.Helper()
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.Background(), wait)
	defer cancel()
	var request *http.Request
	var err error
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, b.env.server.URL+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	for key, values := range header {
		request.Header[key] = values
	}
	var result *http.Response
	result, err = b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = result.Body.Close() }()
	var text strings.Builder
	var buffer []byte = make([]byte, 4096)
	for {
		var n int
		n, err = result.Body.Read(buffer)
		text.Write(buffer[:n])
		if (want != "" && strings.Contains(text.String(), want)) || err != nil {
			break
		}
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		b.t.Fatalf("read stream: %v", err)
	}
	return result.StatusCode, text.String()
}

// TestUsageForOwnersAndAdmins: the owner sees usage tiles and list
// columns; an admin sees only name, port, status and numbers (with ⚠) and
// can start, stop and restart, which the owner sees in the activity.
func TestUsageForOwnersAndAdmins(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var adminTab *browser = env.newBrowser()
	env.signUp(adminTab, "alice")
	env.makeAdmin("alice")
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	var bobTab *browser = env.newBrowser()
	env.signUp(bobTab, "bob")
	var samID uint64 = env.userID("sam")
	var site uint64 = env.addSite(samID, "recipes", 8106)
	var aliceSite uint64 = env.addSite(env.userID("alice"), "admin-own", 8107)
	env.database.rootExec(t, `UPDATE sites SET health_check_path = '/hidden-health-path', data_mount_path = '/hidden-mount',
		type_config = '{"webRoot":"hidden-web-root"}' WHERE id = ?`, site)
	env.setUsage(site, 97, 498<<20, 14)
	for minutes := 1; minutes <= 30; minutes++ {
		env.database.rootExec(t, `INSERT INTO site_metrics (site_id, sampled_at, cpu_percent, mem_bytes, mem_limit, net_rx_gbps, net_tx_gbps, health_ms)
			VALUES (?, ?, ?, ?, 536870912, 0.2, 0.1, 10)`, site, env.clock.Now().Add(-time.Duration(minutes)*time.Minute), float64(minutes), uint64(minutes)<<20)
	}
	var sitePath string = "/sites/" + strconv.FormatUint(site, 10)

	// The owner: tiles with sparklines, the live log, list columns.
	var page response = samTab.get(sitePath)
	expect(t, "site page", page, http.StatusOK, "", `id="siteUsage"`)
	for _, want := range []string{"97 %", "of 100 %", "498 MiB", "of 512 MiB", "0.210", "0.190", "12 ms", "40 MiB", "<polyline", "Live log", `sse-connect="` + sitePath + `/logs/stream?tail=100"`} {
		if !strings.Contains(page.body, want) {
			t.Errorf("site page lacks %q", want)
		}
	}
	var tiles response = samTab.get(sitePath + "/metrics?range=7d")
	expect(t, "usage 7d", tiles, http.StatusOK, "", "Memory, last 7 days")
	if !strings.Contains(tiles.body, `aria-pressed="true" hx-get="`+sitePath+`/metrics?range=7d"`) {
		t.Errorf("7 d isn't marked as chosen:\n%s", tiles.body)
	}
	expect(t, "usage unknown range", samTab.get(sitePath+"/metrics?range=1y"), http.StatusOK, "", "CPU, last hour")
	var list response = samTab.get("/?sort=cpu&dir=desc")
	expect(t, "site list", list, http.StatusOK, "", "0.210/0.190")
	if !strings.Contains(list.body, "97 %") || !strings.Contains(list.body, "498 MiB") {
		t.Errorf("site list lacks usage:\n%s", list.body)
	}
	expect(t, "sort by memory", samTab.get("/?sort=memory"), http.StatusOK, "", "recipes")
	// Old numbers (the executor stopped) aren't shown.
	env.clock.Advance(3 * time.Minute)
	expect(t, "stale usage", samTab.get(sitePath+"/metrics"), http.StatusOK, "", "No live numbers right now")
	if strings.Contains(samTab.get("/").body, "97 %") {
		t.Error("the list shows stale numbers")
	}
	env.setUsage(site, 97, 498<<20, 14)

	// The admin: numbers and ⚠ only, nothing else about the site.
	var profilePath string = "/admin/accounts/" + strconv.FormatUint(samID, 10)
	var profile response = adminTab.get(profilePath)
	expect(t, "profile", profile, http.StatusOK, "", `id="usageRows"`)
	var rows response = adminTab.get(profilePath + "/sites/rows")
	expect(t, "usage rows", rows, http.StatusOK, "", `hx-trigger="every 5s"`)
	for name, body := range map[string]string{"profile": profile.body, "rows": rows.body} {
		for _, want := range []string{"recipes", "8106", "97 %", "498 MiB", "0.210/0.190", "40 MiB", "14", "warn-mark",
			"CPU near its limit", "memory near its limit", "restarted 14 times", profilePath + "/sites/" + strconv.FormatUint(site, 10) + "/stop"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
		for _, secret := range []string{"recipes-folder", "example.invalid", "secret/repo", "hidden-health-path", "hidden-mount", "hidden-web-root", "Static site", "12 ms", "logs/stream"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s shows %q, which admins must not see", name, secret)
			}
		}
	}

	// Admin Stop: queued, stopped_by_admin set, both audit entries.
	var controlPath string = profilePath + "/sites/" + strconv.FormatUint(site, 10)
	var stopped response = adminTab.post(controlPath+"/stop", nil)
	expect(t, "admin stop", stopped, http.StatusAccepted, "", "Stop queued.")
	if !strings.Contains(stopped.body, `id="usageRow`+strconv.FormatUint(site, 10)+`"`) || strings.Contains(stopped.body, "recipes-folder") {
		t.Errorf("stop answer:\n%s", stopped.body)
	}
	var count = func(query string, args ...any) int {
		var value int
		if err := env.runtime.QueryRow(query, args...).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if count("SELECT COUNT(*) FROM jobs WHERE site_id = ? AND action = 'stop' AND status = 'pending'", site) != 1 {
		t.Error("no stop job")
	}
	if count("SELECT COUNT(*) FROM sites WHERE id = ? AND stopped_by_admin", site) != 1 {
		t.Error("stopped_by_admin not set")
	}
	if count(`SELECT COUNT(*) FROM audit_log WHERE user_id = ? AND action = 'admin_site_stop' AND site_id = ?
		AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.username')) = 'sam' AND ip <> 'admin'`, env.userID("alice"), site) != 1 {
		t.Error("no admin audit entry")
	}
	if count("SELECT COUNT(*) FROM audit_log WHERE user_id = ? AND action = 'site_stop' AND site_id = ? AND ip = 'admin'", samID, site) != 1 {
		t.Error("no owner audit entry")
	}
	// One job at a time.
	expect(t, "admin start while stop waits", adminTab.post(controlPath+"/start", nil), http.StatusConflict, "", "already waiting")
	env.database.rootExec(t, "UPDATE jobs SET status = 'done', finished_at = NOW(6) WHERE status IN ('pending','running')")

	// The owner sees it, without the admin's name or address.
	var activity response = samTab.get(sitePath + "/activity")
	expect(t, "owner activity", activity, http.StatusOK, "", "site_stop")
	if !strings.Contains(activity.body, ">admin<") || strings.Contains(activity.body, "alice") || strings.Contains(activity.body, "127.0.0.1") {
		t.Errorf("owner activity:\n%s", activity.body)
	}
	expect(t, "owner status", samTab.get(sitePath+"/status"), http.StatusOK, "", "stopped by an admin")
	// The owner's Start clears it.
	expect(t, "owner start", samTab.post(sitePath+"/start", nil), http.StatusAccepted, "", "")
	if count("SELECT COUNT(*) FROM sites WHERE id = ? AND stopped_by_admin", site) != 0 {
		t.Error("the owner's start didn't clear stopped_by_admin")
	}
	env.database.rootExec(t, "UPDATE jobs SET status = 'done', finished_at = NOW(6) WHERE status IN ('pending','running')")
	expect(t, "admin restart", adminTab.post(controlPath+"/restart", nil), http.StatusAccepted, "", "Restart queued.")
	env.database.rootExec(t, "UPDATE jobs SET status = 'done', finished_at = NOW(6) WHERE status IN ('pending','running')")

	// Only a site of that account, never an admin's, never other jobs.
	var bobProfile string = "/admin/accounts/" + strconv.FormatUint(env.userID("bob"), 10)
	var aliceProfile string = "/admin/accounts/" + strconv.FormatUint(env.userID("alice"), 10)
	for _, path := range []string{
		bobProfile + "/sites/" + strconv.FormatUint(site, 10) + "/stop",
		aliceProfile + "/sites/" + strconv.FormatUint(aliceSite, 10) + "/stop",
		profilePath + "/sites/0" + strconv.FormatUint(site, 10) + "/stop",
		profilePath + "/sites/999999/stop",
		controlPath + "/rebuild",
		controlPath + "/delete",
	} {
		var got response = adminTab.post(path, nil)
		if got.status != http.StatusNotFound && got.status != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d, want 404", path, got.status)
		}
	}
	if strings.Contains(adminTab.get(aliceProfile+"/sites/rows").body, "/stop") {
		t.Error("an admin account's sites have control buttons")
	}
	expect(t, "without CSRF token", adminTab.post(controlPath+"/stop", url.Values{"csrfToken": {"bad"}}), http.StatusForbidden, "", "")
	if count("SELECT COUNT(*) FROM jobs WHERE status = 'pending'") != 0 {
		t.Error("a refused request queued a job")
	}
	// Other users: 404 (every admin route is walked in admin_test.go).
	bobTab.get("/")
	expect(t, "user control", bobTab.post(controlPath+"/stop", nil), http.StatusNotFound, "", "")
	expect(t, "user rows", bobTab.get(profilePath+"/sites/rows"), http.StatusNotFound, "", "")
}

// TestContainerLogStream: the live log relays what the executor stored,
// asks it to follow the container, and resumes after a reconnect.
func TestContainerLogStream(t *testing.T) {
	var env *authEnv = newAuthEnv(t)
	var samTab *browser = env.newBrowser()
	env.signUp(samTab, "sam")
	var site uint64 = env.addSite(env.userID("sam"), "blog", 8101)
	var addLine = func(stream string, text string) uint64 {
		var result sql.Result = env.database.rootExec(t, `INSERT INTO container_logs (site_id, stream, line, logged_at, created_at)
			VALUES (?, ?, ?, '2026-12-30 10:00:01', NOW(6))`, site, stream, text)
		var id int64
		id, _ = result.LastInsertId()
		return uint64(id) // #nosec G115 -- AUTO_INCREMENT ids are positive
	}
	addLine("stdout", "one")
	var two uint64 = addLine("stderr", "two <b>bold</b>")
	addLine("stdout", "three")
	var streamPath string = "/sites/" + strconv.FormatUint(site, 10) + "/logs/stream"

	var status int
	var body string
	status, body = samTab.readStream(streamPath+"?tail=2", nil, 5*time.Second, "three")
	if status != http.StatusOK || !strings.Contains(body, "10:00:01  two &lt;b&gt;bold&lt;/b&gt;") || !strings.Contains(body, "three") || strings.Contains(body, "one") {
		t.Errorf("tail=2: %d\n%s", status, body)
	}
	if !strings.Contains(body, "id: "+strconv.FormatUint(two, 10)+"\n") || !strings.Contains(body, "log-stderr") {
		t.Errorf("events lack ids or streams:\n%s", body)
	}
	var watched int
	var err error = env.runtime.QueryRow("SELECT COUNT(*) FROM log_watches WHERE site_id = ? AND watched_until > ?", site, env.clock.Now()).Scan(&watched)
	if err != nil || watched != 1 {
		t.Errorf("the executor wasn't asked to follow the container (%d, %v)", watched, err)
	}

	// A reconnect goes on after the last line it got.
	status, body = samTab.readStream(streamPath, http.Header{"Last-Event-Id": {strconv.FormatUint(two, 10)}}, 3*time.Second, "three")
	if status != http.StatusOK || !strings.Contains(body, "three") || strings.Contains(body, "two") {
		t.Errorf("resume: %d\n%s", status, body)
	}
	// tail=0: only new lines.
	go func() {
		time.Sleep(1500 * time.Millisecond)
		addLine("stdout", "four")
	}()
	status, body = samTab.readStream(streamPath+"?tail=0", nil, 6*time.Second, "four")
	if status != http.StatusOK || !strings.Contains(body, "four") || strings.Contains(body, "three") {
		t.Errorf("tail=0: %d\n%s", status, body)
	}
	for _, bad := range []string{"abc", "501", "-1", "0100"} {
		expect(t, "tail="+bad, samTab.get(streamPath+"?tail="+bad), http.StatusBadRequest, "", "")
	}
}

// TestMonitorAndLiveLog runs the executor's monitor and log follower
// against a real container.
func TestMonitorAndLiveLog(t *testing.T) {
	var env *deployEnv = newDeployEnv(t)
	var id uint64
	var port int
	id, port = env.addSite(testSite{
		folder: "watched", siteType: sitetypes.CustomDockerfile,
		config: sitetypes.Config{DockerfilePath: "docker/Dockerfile", ContainerPort: 9000}, files: customFiles(),
	})
	if err := env.run(id, store.JobsActionRebuild); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	var dataPath string
	var err error
	dataPath, err = env.pipeline.Data.Path(id)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dataPath, "app.db"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	var logger *slog.Logger = slog.New(slog.NewTextHandler(testLogWriter{t: t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	var newMonitor = func() *monitor.Monitor {
		var created *monitor.Monitor
		var createErr error
		created, createErr = monitor.New(monitor.Options{
			DB: env.runtime, Docker: env.pipeline.Docker, Data: env.pipeline.Data, Logger: logger,
			HealthHost: "127.0.0.1", Interval: time.Second,
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return created
	}
	var sites *monitor.Monitor = newMonitor()
	var mustExec = func(query string, args ...any) {
		t.Helper()
		if _, execErr := env.runtime.Exec(query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	var ctx context.Context = context.Background()
	type siteNumbers struct {
		status   string
		cpu      sql.NullFloat64
		mem      sql.NullInt64
		rx       sql.NullFloat64
		health   sql.NullInt64
		metrics  sql.NullTime
		started  sql.NullTime
		data     sql.NullInt64
		restarts int
	}
	var read = func() siteNumbers {
		var numbers siteNumbers
		var readErr error = env.runtime.QueryRow(`SELECT status, cpu_percent, mem_bytes, net_rx_gbps, health_ms, metrics_at, started_at,
			data_size_bytes, restart_count FROM sites WHERE id = ?`, id).Scan(&numbers.status, &numbers.cpu, &numbers.mem, &numbers.rx,
			&numbers.health, &numbers.metrics, &numbers.started, &numbers.data, &numbers.restarts)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return numbers
	}
	var samples = func() int {
		var count int
		if countErr := env.runtime.QueryRow("SELECT COUNT(*) FROM site_metrics WHERE site_id = ?", id).Scan(&count); countErr != nil {
			t.Fatal(countErr)
		}
		return count
	}

	// First check: up, memory and health known, CPU needs a second reading.
	if err = sites.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var numbers siteNumbers = read()
	if numbers.status != "up" || !numbers.mem.Valid || numbers.mem.Int64 <= 0 || !numbers.health.Valid || !numbers.metrics.Valid ||
		!numbers.started.Valid || numbers.cpu.Valid || !numbers.data.Valid || numbers.data.Int64 != 1000 {
		t.Errorf("after the first check: %+v", numbers)
	}
	for range 5 {
		get(t, port, "/")
	}
	time.Sleep(1100 * time.Millisecond)
	if err = sites.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	numbers = read()
	if !numbers.cpu.Valid || !numbers.rx.Valid || numbers.rx.Float64 <= 0 || samples() != 1 {
		t.Errorf("after the second check: %+v, %d samples", numbers, samples())
	}

	// The container stops outside AutoHoster: down, no numbers.
	if err = env.docker.StopContainer(ctx, siteruntime.ContainerName(id), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err = sites.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	numbers = read()
	if numbers.status != "down" || numbers.mem.Valid || numbers.metrics.Valid || numbers.started.Valid {
		t.Errorf("after the container stopped: %+v", numbers)
	}
	// Start brings it back; Stop stays stopped.
	if err = env.run(id, store.JobsActionStart); err != nil {
		t.Fatal(err)
	}
	if err = sites.Tick(ctx); err != nil || read().status != "up" {
		t.Errorf("after start: %s (%v)", read().status, err)
	}
	if err = env.run(id, store.JobsActionStop); err != nil {
		t.Fatal(err)
	}
	if err = sites.Tick(ctx); err != nil || read().status != "stopped" {
		t.Errorf("after stop: %s (%v)", read().status, err)
	}
	// A running job owns the status: the monitor leaves the site alone.
	mustExec(`INSERT INTO jobs (site_id, action, status, running_site_id, created_at, locked_at) VALUES (?, 'start', 'running', ?, NOW(6), NOW(6))`, id, id)
	mustExec(`UPDATE sites SET status = 'deploying' WHERE id = ?`, id)
	if err = sites.Tick(ctx); err != nil || read().status != "deploying" {
		t.Errorf("during a job: %s (%v)", read().status, err)
	}
	// A stale "deploying" (the executor crashed mid-job) is fixed.
	mustExec(`UPDATE jobs SET status = 'failed', running_site_id = NULL, finished_at = NOW(6) WHERE site_id = ?`, id)
	if err = sites.Tick(ctx); err != nil || read().status != "down" {
		t.Errorf("stale deploying: %s (%v)", read().status, err)
	}

	// Retention: samples older than 7 days go on the first check.
	mustExec(`INSERT INTO site_metrics (site_id, sampled_at, cpu_percent, mem_bytes, net_rx_gbps, net_tx_gbps) VALUES (?, ?, 1, 1, 0, 0)`, id, time.Now().UTC().Add(-8*24*time.Hour))
	if samples() != 2 {
		t.Fatalf("%d samples before the cleanup", samples())
	}
	if err = newMonitor().Tick(ctx); err != nil || samples() != 1 {
		t.Errorf("after the cleanup: %d samples (%v)", samples(), err)
	}

	// Live log: followed only while watched.
	if err = env.run(id, store.JobsActionStart); err != nil {
		t.Fatal(err)
	}
	var follower *monitor.LogFollower
	follower, err = monitor.NewLogFollower(monitor.LogOptions{DB: env.runtime, Docker: env.pipeline.Docker, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	var runCtx context.Context
	var stop context.CancelFunc
	runCtx, stop = context.WithCancel(ctx)
	var done chan struct{} = make(chan struct{})
	go func() {
		_ = follower.Run(runCtx)
		close(done)
	}()
	defer func() {
		stop()
		<-done
	}()
	mustExec(`INSERT INTO log_watches (site_id, watched_until) VALUES (?, ?)`, id, time.Now().UTC().Add(time.Minute))
	var waitFor = func(what string, check func() bool) {
		var deadline time.Time = time.Now().Add(20 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	waitFor("the follower", func() bool { return follower.Following() == 1 })
	var lineCount = func(where string) int {
		var count int
		if countErr := env.runtime.QueryRow("SELECT COUNT(*) FROM container_logs WHERE site_id = ? AND "+where, id).Scan(&count); countErr != nil {
			t.Fatal(countErr)
		}
		return count
	}
	waitFor("the request in the log", func() bool {
		get(t, port, "/hello-live-log")
		return lineCount("stream = 'stderr' AND line LIKE '%GET /hello-live-log%'") > 0
	})
	mustExec(`UPDATE log_watches SET watched_until = ? WHERE site_id = ?`, time.Now().UTC().Add(-10*time.Minute), id)
	waitFor("the follower to stop", func() bool { return follower.Following() == 0 })
	if err = follower.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if lineCount("TRUE") != 0 {
		t.Errorf("%d lines kept after nobody watched", lineCount("TRUE"))
	}
}
