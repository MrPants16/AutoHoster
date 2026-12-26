// Package executor runs the jobs that `autohoster serve` queues (PLANNING.md
// §2, ROADMAP Step 9). The executor is the only process that talks to
// Docker; the web server only inserts rows into `jobs`.
package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// MySQL error numbers the queue handles.
const (
	mysqlErrDuplicateEntry uint16 = 1062
	mysqlErrDeadlock       uint16 = 1213
	mysqlErrLockWait       uint16 = 1205
)

// MaxErrorBytes is the longest error text stored on a job (jobs.error is
// VARCHAR(1024)).
const MaxErrorBytes int = 1000

// Job is one claimed job.
type Job struct {
	ID           uint64
	SiteID       uint64
	Action       store.JobsAction
	DeploymentID *uint64
	Attempt      uint32 // 1 for the first run
}

// String names the job in log lines.
func (j Job) String() string {
	return fmt.Sprintf("job %d (%s, site %d, attempt %d)", j.ID, j.Action, j.SiteID, j.Attempt)
}

// queue wraps the job queries for one executor.
type queue struct {
	db         *sql.DB
	queries    *store.Queries
	executorID string
}

// claim locks the oldest due job, marks it running for this executor and
// commits. It returns ok=false when there is nothing to do, including when
// another executor got there first.
func (q *queue) claim(ctx context.Context, now time.Time) (Job, bool, error) {
	var tx *sql.Tx
	var err error
	tx, err = q.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, fmt.Errorf("begin claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var queries *store.Queries = q.queries.WithTx(tx)
	var row store.NextJobRow
	row, err = queries.NextJob(ctx, sql.NullTime{Time: now, Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if isContention(err) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("find next job: %w", err)
	}
	var changed int64
	changed, err = queries.MarkJobRunning(ctx, store.MarkJobRunningParams{
		LockedBy: sql.NullString{String: q.executorID, Valid: true},
		Now:      sql.NullTime{Time: now, Valid: true},
		ID:       row.ID,
	})
	if isContention(err) {
		// Another executor runs a job of this site (the unique key on
		// running_site_id refused the second one) or holds a lock.
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("mark job %d running: %w", row.ID, err)
	}
	if changed != 1 {
		return Job{}, false, nil
	}
	err = tx.Commit()
	if isContention(err) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("commit claim of job %d: %w", row.ID, err)
	}
	return Job{ID: row.ID, SiteID: row.SiteID, Action: row.Action, DeploymentID: row.DeploymentID, Attempt: row.Attempts + 1}, true, nil
}

// isContention reports errors that only mean "someone else was faster".
func isContention(err error) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	switch mysqlErr.Number {
	case mysqlErrDuplicateEntry, mysqlErrDeadlock, mysqlErrLockWait:
		return true
	}
	return false
}

// renew extends the lease of a running job. ok=false means the job is no
// longer this executor's (it was requeued after the lease ran out).
func (q *queue) renew(ctx context.Context, jobID uint64, now time.Time) (bool, error) {
	var changed int64
	var err error
	changed, err = q.queries.RenewJobLease(ctx, store.RenewJobLeaseParams{
		Now:      sql.NullTime{Time: now, Valid: true},
		ID:       jobID,
		LockedBy: sql.NullString{String: q.executorID, Valid: true},
	})
	if err != nil {
		return false, err
	}
	return changed == 1, nil
}

// finish marks a job done or failed.
func (q *queue) finish(ctx context.Context, jobID uint64, failure error, now time.Time) error {
	var params store.FinishJobParams = store.FinishJobParams{
		Status:   store.JobsStatusDone,
		Now:      sql.NullTime{Time: now, Valid: true},
		ID:       jobID,
		LockedBy: sql.NullString{String: q.executorID, Valid: true},
	}
	if failure != nil {
		params.Status = store.JobsStatusFailed
		params.Error = sql.NullString{String: errorText(failure), Valid: true}
	}
	var err error
	_, err = q.queries.FinishJob(ctx, params)
	return err
}

// retry puts a job back in the queue, due at runAfter.
func (q *queue) retry(ctx context.Context, jobID uint64, failure error, runAfter time.Time) error {
	var err error
	_, err = q.queries.RetryJob(ctx, store.RetryJobParams{
		Error:    sql.NullString{String: errorText(failure), Valid: true},
		RunAfter: sql.NullTime{Time: runAfter, Valid: true},
		ID:       jobID,
		LockedBy: sql.NullString{String: q.executorID, Valid: true},
	})
	return err
}

// release puts an interrupted job back without counting the attempt.
func (q *queue) release(ctx context.Context, jobID uint64) error {
	var err error
	_, err = q.queries.ReleaseJob(ctx, store.ReleaseJobParams{
		ID:       jobID,
		LockedBy: sql.NullString{String: q.executorID, Valid: true},
	})
	return err
}

// recoverStale requeues (or fails, after maxAttempts) the jobs of executors
// whose lease ran out.
func (q *queue) recoverStale(ctx context.Context, now time.Time, lease time.Duration, maxAttempts uint32) (int64, error) {
	var staleBefore sql.NullTime = sql.NullTime{Time: now.Add(-lease), Valid: true}
	var requeued int64
	var failed int64
	var err error
	requeued, err = q.queries.RequeueStaleJobs(ctx, store.RequeueStaleJobsParams{StaleBefore: staleBefore, MaxAttempts: maxAttempts})
	if err != nil {
		return 0, fmt.Errorf("requeue stale jobs: %w", err)
	}
	failed, err = q.queries.FailStaleJobs(ctx, store.FailStaleJobsParams{Now: sql.NullTime{Time: now, Valid: true}, StaleBefore: staleBefore, MaxAttempts: maxAttempts})
	if err != nil {
		return requeued, fmt.Errorf("fail stale jobs: %w", err)
	}
	return requeued + failed, nil
}

// errorText shortens an error for jobs.error, on a UTF-8 boundary.
func errorText(err error) string {
	var text string = err.Error()
	if len(text) <= MaxErrorBytes {
		return text
	}
	var cut int = MaxErrorBytes
	for cut > 0 && !utf8RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

// utf8RuneStart reports whether b starts a UTF-8 sequence.
func utf8RuneStart(b byte) bool {
	return b&0xC0 != 0x80
}
