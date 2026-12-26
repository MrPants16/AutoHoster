//go:build integration

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/executor"
)

// queueEnv is a migrated database with one user and some sites.
type queueEnv struct {
	t       *testing.T
	runtime *sql.DB
	sites   []uint64
}

func newQueueEnv(t *testing.T, siteCount int) *queueEnv {
	t.Helper()
	var database testDatabase = newTestDatabase(t)
	database.migrate(t)
	var runtime *sql.DB = database.open(t, db.AccountRuntime)
	var now time.Time = time.Now().UTC()
	var result sql.Result
	var err error
	result, err = runtime.Exec(`INSERT INTO users (username, status, created_at) VALUES ('queue-owner', 'active', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	var ownerID int64
	ownerID, _ = result.LastInsertId()
	var env *queueEnv = &queueEnv{t: t, runtime: runtime}
	for i := 0; i < siteCount; i++ {
		result, err = runtime.Exec(`INSERT INTO sites (owner_id, name, folder_name, site_type, type_config, host_port, created_at, updated_at)
			VALUES (?, ?, ?, 'static', '{}', ?, ?, ?)`, ownerID, fmt.Sprintf("site %d", i), fmt.Sprintf("site-%d", i), 9000+i, now, now)
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		id, _ = result.LastInsertId()
		env.sites = append(env.sites, uint64(id)) // #nosec G115 -- AUTO_INCREMENT ids are positive
	}
	return env
}

func (e *queueEnv) queue(siteID uint64, action store.JobsAction) uint64 {
	e.t.Helper()
	var id int64
	var err error
	id, err = store.New(e.runtime).QueueJob(context.Background(), store.QueueJobParams{SiteID: siteID, Action: action, CreatedAt: time.Now().UTC()})
	if err != nil {
		e.t.Fatal(err)
	}
	return uint64(id) // #nosec G115 -- AUTO_INCREMENT ids are positive
}

func (e *queueEnv) jobStatus(jobID uint64) (string, uint32, string) {
	e.t.Helper()
	var status string
	var attempts uint32
	var jobError sql.NullString
	var err error = e.runtime.QueryRow(`SELECT status, attempts, error FROM jobs WHERE id = ?`, jobID).Scan(&status, &attempts, &jobError)
	if err != nil {
		e.t.Fatal(err)
	}
	return status, attempts, jobError.String
}

func (e *queueEnv) waitForJobs(timeout time.Duration, done func() bool) {
	e.t.Helper()
	var deadline time.Time = time.Now().Add(timeout)
	for !done() {
		if time.Now().After(deadline) {
			e.t.Fatal("timed out waiting for jobs")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *queueEnv) openJobs() int {
	var count int
	var err error = e.runtime.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status IN ('pending', 'running')`).Scan(&count)
	if err != nil {
		e.t.Fatal(err)
	}
	return count
}

func (e *queueEnv) start(ctx context.Context, id string, handlers map[store.JobsAction]executor.Handler, tune func(*executor.Options)) <-chan error {
	e.t.Helper()
	var options executor.Options = executor.Options{
		DB: e.runtime, Handlers: handlers, ID: id, Workers: 4,
		PollInterval: 10 * time.Millisecond, RetryDelay: 10 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(testLogWriter{t: e.t}, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}
	if tune != nil {
		tune(&options)
	}
	var running *executor.Executor
	var err error
	running, err = executor.New(options)
	if err != nil {
		e.t.Fatal(err)
	}
	var finished chan error = make(chan error, 1)
	go func() { finished <- running.Run(ctx) }()
	return finished
}

// TestTwoExecutorsNeverRunTheSameJob: 3 executors × 4 workers drain 200
// jobs over 10 sites. Every job runs exactly once, and never two jobs of
// one site at the same time.
func TestTwoExecutorsNeverRunTheSameJob(t *testing.T) {
	var env *queueEnv = newQueueEnv(t, 10)
	var jobIDs []uint64
	for i := 0; i < 200; i++ {
		jobIDs = append(jobIDs, env.queue(env.sites[i%len(env.sites)], store.JobsActionRestart))
	}
	var mutex sync.Mutex
	var runs map[uint64]int = map[uint64]int{}
	var bySite map[uint64]string = map[uint64]string{}
	var order map[uint64][]uint64 = map[uint64][]uint64{}
	var overlap atomic.Int32
	var handler executor.Handler = func(_ context.Context, job executor.Job) error {
		var self string = fmt.Sprint(job.ID)
		mutex.Lock()
		runs[job.ID]++
		if bySite[job.SiteID] != "" {
			overlap.Add(1)
		}
		bySite[job.SiteID] = self
		order[job.SiteID] = append(order[job.SiteID], job.ID)
		mutex.Unlock()
		time.Sleep(2 * time.Millisecond)
		mutex.Lock()
		bySite[job.SiteID] = ""
		mutex.Unlock()
		return nil
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var stopped []<-chan error
	for _, id := range []string{"executor-a", "executor-b", "executor-c"} {
		stopped = append(stopped, env.start(ctx, id, map[store.JobsAction]executor.Handler{store.JobsActionRestart: handler}, nil))
	}
	env.waitForJobs(60*time.Second, func() bool { return env.openJobs() == 0 })
	cancel()
	for _, done := range stopped {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for _, id := range jobIDs {
		if runs[id] != 1 {
			t.Errorf("job %d ran %d times", id, runs[id])
		}
		var status string
		status, _, _ = env.jobStatus(id)
		if status != "done" {
			t.Errorf("job %d: status %s", id, status)
		}
	}
	if overlap.Load() != 0 {
		t.Errorf("%d times two jobs of one site ran at once", overlap.Load())
	}
	for site, ids := range order {
		for i := 1; i < len(ids); i++ {
			if ids[i] < ids[i-1] {
				t.Errorf("site %d: jobs ran out of order: %v", site, ids)
				break
			}
		}
	}
	var lockers int
	var err error = env.runtime.QueryRow(`SELECT COUNT(DISTINCT locked_by) FROM jobs WHERE locked_by IS NOT NULL`).Scan(&lockers)
	if err != nil || lockers != 0 {
		t.Errorf("finished jobs still locked: %d, %v", lockers, err)
	}
}

// TestOneRunningJobPerSiteInTheDatabase: MySQL itself refuses a second
// running job of a site, whatever the executors do.
func TestOneRunningJobPerSiteInTheDatabase(t *testing.T) {
	var env *queueEnv = newQueueEnv(t, 1)
	var first uint64 = env.queue(env.sites[0], store.JobsActionStart)
	var second uint64 = env.queue(env.sites[0], store.JobsActionStop)
	var err error
	_, err = env.runtime.Exec(`UPDATE jobs SET status = 'running', running_site_id = site_id WHERE id = ?`, first)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.runtime.Exec(`UPDATE jobs SET status = 'running', running_site_id = site_id WHERE id = ?`, second)
	requireMySQLError(t, err, 1062)
	// Running without the marker, or the marker without running, is refused.
	_, err = env.runtime.Exec(`UPDATE jobs SET status = 'running' WHERE id = ?`, second)
	requireMySQLError(t, err, 3819)
	_, err = env.runtime.Exec(`UPDATE jobs SET running_site_id = site_id WHERE id = ?`, second)
	requireMySQLError(t, err, 3819)
}

// TestRetriesAndPermanentFailures: errors are retried up to MaxAttempts,
// Permanent errors fail at once, a panic fails the job.
func TestRetriesAndPermanentFailures(t *testing.T) {
	var env *queueEnv = newQueueEnv(t, 3)
	var flaky uint64 = env.queue(env.sites[0], store.JobsActionDeploy)
	var broken uint64 = env.queue(env.sites[1], store.JobsActionRebuild)
	var panics uint64 = env.queue(env.sites[2], store.JobsActionCheck)
	var unknown uint64 = env.queue(env.sites[2], store.JobsActionRollback)
	var flakyCalls atomic.Int32
	var brokenCalls atomic.Int32
	var handlers map[store.JobsAction]executor.Handler = map[store.JobsAction]executor.Handler{
		store.JobsActionDeploy: func(context.Context, executor.Job) error {
			if flakyCalls.Add(1) < 3 {
				return errors.New("registry timeout")
			}
			return nil
		},
		store.JobsActionRebuild: func(context.Context, executor.Job) error {
			brokenCalls.Add(1)
			return executor.Permanent(errors.New("syntax error in requirements.txt"))
		},
		store.JobsActionCheck: func(context.Context, executor.Job) error {
			panic("boom")
		},
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var done <-chan error = env.start(ctx, "executor-retry", handlers, nil)
	env.waitForJobs(30*time.Second, func() bool { return env.openJobs() == 0 })
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}

	var status string
	var attempts uint32
	var jobError string
	status, attempts, _ = env.jobStatus(flaky)
	if status != "done" || attempts != 3 || flakyCalls.Load() != 3 {
		t.Errorf("flaky job: %s after %d attempts, %d calls", status, attempts, flakyCalls.Load())
	}
	status, attempts, jobError = env.jobStatus(broken)
	if status != "failed" || attempts != 1 || brokenCalls.Load() != 1 || jobError != "syntax error in requirements.txt" {
		t.Errorf("permanent failure: %s, %d attempts, %q", status, attempts, jobError)
	}
	status, _, jobError = env.jobStatus(panics)
	if status != "failed" || jobError != "internal error in the check handler" {
		t.Errorf("panic: %s, %q", status, jobError)
	}
	status, _, jobError = env.jobStatus(unknown)
	if status != "failed" || jobError != `no handler for action "rollback"` {
		t.Errorf("unknown action: %s, %q", status, jobError)
	}
}

// TestShutdownAndStaleLeases: a job still running when the grace period
// ends is released for the next executor, and a job of an executor that
// died is taken over once its lease runs out.
func TestShutdownAndStaleLeases(t *testing.T) {
	var env *queueEnv = newQueueEnv(t, 2)
	var slow uint64 = env.queue(env.sites[0], store.JobsActionDeploy)
	var started chan struct{} = make(chan struct{})
	var once sync.Once
	var slowHandler executor.Handler = func(ctx context.Context, _ executor.Job) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	var done <-chan error = env.start(ctx, "executor-stopping", map[store.JobsAction]executor.Handler{store.JobsActionDeploy: slowHandler},
		func(options *executor.Options) { options.GracePeriod = 100 * time.Millisecond })
	<-started
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	var status string
	var attempts uint32
	status, attempts, _ = env.jobStatus(slow)
	if status != "pending" || attempts != 0 {
		t.Errorf("interrupted job: %s, %d attempts; want pending, 0", status, attempts)
	}

	// A dead executor: running, lease from long ago.
	var orphan uint64 = env.queue(env.sites[1], store.JobsActionStart)
	var err error
	_, err = env.runtime.Exec(`UPDATE jobs SET status = 'running', running_site_id = site_id, locked_by = 'dead-executor', locked_at = ?, attempts = 1 WHERE id = ?`,
		time.Now().UTC().Add(-time.Hour), orphan)
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int32
	var quick executor.Handler = func(context.Context, executor.Job) error { ran.Add(1); return nil }
	ctx, cancel = context.WithCancel(context.Background())
	done = env.start(ctx, "executor-new", map[store.JobsAction]executor.Handler{store.JobsActionDeploy: quick, store.JobsActionStart: quick}, nil)
	env.waitForJobs(30*time.Second, func() bool { return env.openJobs() == 0 })
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	status, attempts, _ = env.jobStatus(orphan)
	if status != "done" || attempts != 2 {
		t.Errorf("orphaned job: %s after %d attempts; want done after 2", status, attempts)
	}
	status, _, _ = env.jobStatus(slow)
	if status != "done" || ran.Load() != 2 {
		t.Errorf("released job: %s, %d runs", status, ran.Load())
	}
}
