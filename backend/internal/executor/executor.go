package executor

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
)

// Defaults for Options.
const (
	DefaultWorkers      int           = 2
	DefaultPollInterval time.Duration = 2 * time.Second
	DefaultLease        time.Duration = 2 * time.Minute
	DefaultMaxAttempts  uint32        = 3
	DefaultRetryDelay   time.Duration = 30 * time.Second
	DefaultGracePeriod  time.Duration = 60 * time.Second
	DefaultJobTimeout   time.Duration = 30 * time.Minute
	// jobRetention is how long finished jobs stay in the table.
	jobRetention time.Duration = 30 * 24 * time.Hour
	// maxExecutorIDBytes fits jobs.locked_by (VARCHAR(128)).
	maxExecutorIDBytes int = 128
)

// Handler runs one job. A returned error is retried (up to MaxAttempts)
// unless it is wrapped with Permanent.
type Handler func(ctx context.Context, job Job) error

// permanentError marks an error that a retry can't fix.
type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent wraps err so the job fails at once instead of being retried
// (for example a build error in the site's own code).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err: err}
}

// IsPermanent reports whether err was wrapped with Permanent.
func IsPermanent(err error) bool {
	var permanent permanentError
	return errors.As(err, &permanent)
}

// Options configures an Executor. Zero values take the defaults above.
type Options struct {
	DB           *sql.DB
	Handlers     map[store.JobsAction]Handler
	Logger       *slog.Logger
	ID           string // executor id; generated when empty
	Workers      int
	PollInterval time.Duration
	Lease        time.Duration // a running job's lease; renewed every Lease/3
	MaxAttempts  uint32
	RetryDelay   time.Duration // delay before attempt n+1 is RetryDelay·n
	GracePeriod  time.Duration // how long running jobs may finish after a stop signal
	JobTimeout   time.Duration
	Now          func() time.Time
}

// Executor claims and runs jobs.
type Executor struct {
	options Options
	queue   queue
	logger  *slog.Logger
	now     func() time.Time
}

// New checks the options and fills in defaults.
func New(options Options) (*Executor, error) {
	if options.DB == nil {
		return nil, errors.New("executor: no database")
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	if options.ID == "" {
		var err error
		options.ID, err = NewID()
		if err != nil {
			return nil, err
		}
	}
	if len(options.ID) > maxExecutorIDBytes {
		return nil, fmt.Errorf("executor: id longer than %d bytes", maxExecutorIDBytes)
	}
	if options.Workers <= 0 {
		options.Workers = DefaultWorkers
	}
	if options.PollInterval <= 0 {
		options.PollInterval = DefaultPollInterval
	}
	if options.Lease <= 0 {
		options.Lease = DefaultLease
	}
	if options.MaxAttempts == 0 {
		options.MaxAttempts = DefaultMaxAttempts
	}
	if options.RetryDelay <= 0 {
		options.RetryDelay = DefaultRetryDelay
	}
	if options.GracePeriod <= 0 {
		options.GracePeriod = DefaultGracePeriod
	}
	if options.JobTimeout <= 0 {
		options.JobTimeout = DefaultJobTimeout
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	var executor *Executor = &Executor{
		options: options,
		queue:   queue{db: options.DB, queries: store.New(options.DB), executorID: options.ID},
		logger:  options.Logger.With("executor", options.ID),
	}
	executor.now = func() time.Time { return options.Now().UTC() }
	return executor, nil
}

// NewID returns "<hostname>-<pid>-<random>", unique per executor process.
func NewID() (string, error) {
	var host string
	var err error
	host, err = os.Hostname()
	if err != nil || host == "" {
		host = "executor"
	}
	if len(host) > 64 {
		host = host[:64]
	}
	var random []byte = make([]byte, 4)
	_, err = rand.Read(random)
	if err != nil {
		return "", fmt.Errorf("executor id: %w", err)
	}
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(random)), nil
}

// ID returns the executor id written to jobs.locked_by.
func (e *Executor) ID() string {
	return e.options.ID
}

// Run claims and runs jobs until ctx is canceled. Then it stops claiming,
// gives running jobs GracePeriod to finish, cancels the rest and puts them
// back in the queue for the next executor.
func (e *Executor) Run(ctx context.Context) error {
	e.logger.Info("executor started", "workers", e.options.Workers)
	// Jobs get their own context: a stop signal doesn't cancel them at once.
	var jobCtx context.Context
	var cancelJobs context.CancelFunc
	jobCtx, cancelJobs = context.WithCancel(context.WithoutCancel(ctx))
	defer cancelJobs()

	var slots chan struct{} = make(chan struct{}, e.options.Workers)
	var running sync.WaitGroup
	var lastRecovery time.Time
	var wake *time.Timer = time.NewTimer(0)
	defer wake.Stop()

	for {
		select {
		case <-ctx.Done():
			return e.shutdown(&running, cancelJobs)
		case <-wake.C:
		}
		if e.now().Sub(lastRecovery) >= e.options.Lease/3 {
			lastRecovery = e.now()
			e.housekeeping(ctx)
		}
		// Claim while there are free slots and due jobs.
		var claimed bool = false
		for {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return e.shutdown(&running, cancelJobs)
			}
			var job Job
			var ok bool
			var err error
			job, ok, err = e.queue.claim(ctx, e.now())
			if err != nil && ctx.Err() == nil {
				e.logger.Error("claim failed", "err", err)
			}
			if !ok {
				<-slots
				break
			}
			claimed = true
			running.Add(1)
			go func(job Job) {
				defer running.Done()
				defer func() { <-slots }()
				e.runJob(jobCtx, job)
			}(job)
		}
		var delay time.Duration = e.options.PollInterval
		if claimed {
			delay = 0
		}
		wake.Reset(delay)
	}
}

// shutdown waits for running jobs, at most GracePeriod, then cancels them.
func (e *Executor) shutdown(running *sync.WaitGroup, cancelJobs context.CancelFunc) error {
	e.logger.Info("stopping: no new jobs; waiting for running jobs", "grace", e.options.GracePeriod)
	var done chan struct{} = make(chan struct{})
	go func() {
		running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(e.options.GracePeriod):
		e.logger.Warn("grace period over; canceling running jobs, they will run again")
		cancelJobs()
		<-done
	}
	e.logger.Info("executor stopped")
	return nil
}

// housekeeping requeues jobs of dead executors and deletes old finished jobs.
func (e *Executor) housekeeping(ctx context.Context) {
	var changed int64
	var err error
	changed, err = e.queue.recoverStale(ctx, e.now(), e.options.Lease, e.options.MaxAttempts)
	if err != nil && ctx.Err() == nil {
		e.logger.Error("recovering stale jobs failed", "err", err)
	} else if changed > 0 {
		e.logger.Warn("recovered jobs of an executor that stopped", "jobs", changed)
	}
	_, err = e.queue.queries.DeleteOldJobs(ctx, sql.NullTime{Time: e.now().Add(-jobRetention), Valid: true})
	if err != nil && ctx.Err() == nil {
		e.logger.Error("deleting old jobs failed", "err", err)
	}
}

// runJob runs a claimed job with lease renewal and records the result.
func (e *Executor) runJob(ctx context.Context, job Job) {
	var logger *slog.Logger = e.logger.With("job", job.ID, "action", string(job.Action), "site", job.SiteID, "attempt", job.Attempt)
	logger.Info("job started")
	var started time.Time = time.Now()

	var runCtx context.Context
	var cancelRun context.CancelCauseFunc
	runCtx, cancelRun = context.WithCancelCause(ctx)
	defer cancelRun(nil)
	var timeoutCtx context.Context
	var cancelTimeout context.CancelFunc
	timeoutCtx, cancelTimeout = context.WithTimeout(runCtx, e.options.JobTimeout)
	defer cancelTimeout()

	var leaseLost error = errors.New("lease lost: the job was given to another executor")
	var renewDone chan struct{} = make(chan struct{})
	go func() {
		defer close(renewDone)
		var ticker *time.Ticker = time.NewTicker(e.options.Lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				var ok bool
				var err error
				ok, err = e.queue.renew(context.WithoutCancel(runCtx), job.ID, e.now())
				if err != nil {
					logger.Error("renewing lease failed", "err", err)
					continue
				}
				if !ok {
					cancelRun(leaseLost)
					return
				}
			}
		}
	}()

	var err error = e.call(timeoutCtx, job)
	cancelRun(nil)
	<-renewDone

	// Record the outcome even if ctx is canceled.
	var recordCtx context.Context
	var cancelRecord context.CancelFunc
	recordCtx, cancelRecord = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRecord()
	var elapsed slog.Attr = slog.Duration("took", time.Since(started).Round(time.Millisecond))
	switch {
	case errors.Is(context.Cause(runCtx), leaseLost):
		logger.Warn("job abandoned", "err", leaseLost, elapsed)
	case err == nil:
		logger.Info("job done", elapsed)
		e.record(recordCtx, logger, e.queue.finish(recordCtx, job.ID, nil, e.now()))
	case ctx.Err() != nil:
		// Stopped by shutdown: the next executor runs it again.
		logger.Warn("job interrupted by shutdown; released", elapsed)
		e.record(recordCtx, logger, e.queue.release(recordCtx, job.ID))
	case IsPermanent(err) || job.Attempt >= e.options.MaxAttempts:
		logger.Error("job failed", "err", err, elapsed)
		e.record(recordCtx, logger, e.queue.finish(recordCtx, job.ID, err, e.now()))
	default:
		var runAfter time.Time = e.now().Add(e.options.RetryDelay * time.Duration(job.Attempt))
		logger.Warn("job failed; will retry", "err", err, "retryAt", runAfter, elapsed)
		e.record(recordCtx, logger, e.queue.retry(recordCtx, job.ID, err, runAfter))
	}
}

// call runs the handler, turning a panic into a permanent error.
func (e *Executor) call(ctx context.Context, job Job) (err error) {
	var handler Handler = e.options.Handlers[job.Action]
	if handler == nil {
		return Permanent(fmt.Errorf("no handler for action %q", job.Action))
	}
	defer func() {
		var recovered any = recover()
		if recovered != nil {
			e.logger.Error("job handler panicked", "job", job.ID, "panic", recovered)
			err = Permanent(fmt.Errorf("internal error in the %s handler", job.Action))
		}
	}()
	return handler(ctx, job)
}

// record logs a failure to write a job's outcome.
func (e *Executor) record(ctx context.Context, logger *slog.Logger, err error) {
	if err != nil && ctx.Err() == nil {
		logger.Error("recording the job result failed", "err", err)
	}
}
