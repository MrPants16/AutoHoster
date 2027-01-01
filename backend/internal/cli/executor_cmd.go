package cli

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/config"
	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
	"github.com/mrpants16/autohoster/backend/internal/executor"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/monitor"
	"github.com/mrpants16/autohoster/backend/internal/poller"
	"github.com/mrpants16/autohoster/backend/internal/portproxy"
	siteruntime "github.com/mrpants16/autohoster/backend/internal/runtime"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	"github.com/mrpants16/autohoster/backend/internal/sitedata"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
)

// bytesPerMB converts the MB settings.
const bytesPerMB int64 = 1024 * 1024

// runExecutor runs the job executor (ROADMAP Step 9) until a stop signal.
// It is the only AutoHoster process that talks to Docker.
func (a *app) runExecutor(ctx context.Context, args []string) int {
	if !a.parseNoFlags("executor", args) {
		return exitUsage
	}
	var settings config.Config
	var logger *slog.Logger
	var code int
	var ok bool
	settings, logger, code, ok = a.loadConfig(config.CommandExecutor)
	if !ok {
		return code
	}
	var database *sql.DB
	database, ok = openRuntimeDB(ctx, settings, logger)
	if !ok {
		return exitError
	}
	defer func() { _ = database.Close() }()

	var pipeline *executor.Pipeline
	var err error
	pipeline, err = NewPipeline(ctx, settings, database, logger)
	if err != nil {
		logger.Error("the executor can't start", "err", err)
		return exitError
	}
	defer pipeline.Docker.Client().Close()

	var running *executor.Executor
	running, err = executor.New(executor.Options{
		DB: database, Handlers: pipeline.Handlers(), Logger: logger, Workers: settings.Executor.Workers,
		JobTimeout: settings.Executor.BuildTimeout + 2*settings.Executor.HealthTimeout + 5*time.Minute,
	})
	if err != nil {
		logger.Error("the executor can't start", "err", err)
		return exitError
	}
	var sites *monitor.Monitor
	sites, err = monitor.New(monitor.Options{
		DB: database, Docker: pipeline.Docker, Data: pipeline.Data, Logger: logger,
		Interval: settings.Executor.MonitorInterval, Retention: settings.Executor.MetricsRetention,
		HealthHost: executor.HealthHostFor(settings.Executor.SiteBindAddr),
	})
	if err != nil {
		logger.Error("the executor can't start", "err", err)
		return exitError
	}
	var logs *monitor.LogFollower
	logs, err = monitor.NewLogFollower(monitor.LogOptions{DB: database, Docker: pipeline.Docker, Logger: logger})
	if err != nil {
		logger.Error("the executor can't start", "err", err)
		return exitError
	}

	var commits *poller.Poller
	commits, err = poller.New(poller.Options{DB: database, Git: pipeline.Git, Box: pipeline.Box, Logger: logger})
	if err != nil {
		logger.Error("the executor can't start", "err", err)
		return exitError
	}

	// The job queue, the status monitor, the live logs and the poller run
	// side by side;
	// when one stops with an error, the others are stopped too.
	var runCtx context.Context
	var stop context.CancelFunc
	runCtx, stop = context.WithCancel(ctx)
	defer stop()
	var group sync.WaitGroup
	var failed atomic.Bool
	for name, run := range map[string]func(context.Context) error{"executor": running.Run, "monitor": sites.Run, "live logs": logs.Run, "poller": commits.Run} {
		group.Go(func() {
			var runErr error = run(runCtx)
			if runErr != nil {
				logger.Error(name+" stopped with an error", "err", runErr)
				failed.Store(true)
			}
			stop()
		})
	}
	group.Wait()
	if failed.Load() {
		return exitError
	}
	return exitOK
}

// NewPipeline connects to Docker and checks the folders, then returns the
// job pipeline with the settings applied.
func NewPipeline(ctx context.Context, settings config.Config, database *sql.DB, logger *slog.Logger) (*executor.Pipeline, error) {
	var client *dockerapi.Client
	var err error
	client, err = dockerapi.New(settings.DockerHost)
	if err != nil {
		return nil, err
	}
	var versionCtx context.Context
	var cancel context.CancelFunc
	versionCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var version dockerapi.Version
	version, err = client.Version(versionCtx)
	if err != nil {
		client.Close()
		return nil, errors.New("Docker does not answer at " + settings.DockerHost + " (is docker-socket-proxy running?): " + err.Error())
	}
	logger.Info("connected to Docker", "version", version.Version, "api", version.APIVersion)

	var sites *sitefs.Root
	sites, err = sitefs.New(settings.SitesRoot)
	if err != nil {
		client.Close()
		return nil, err
	}
	err = sites.CheckMounted()
	if err != nil {
		// Not fatal: jobs wait (and retry) until the NAS is mounted.
		logger.Warn("the sites folder is not mounted; jobs will fail until it is", "err", err)
	}
	var data *sitedata.Store
	data, err = sitedata.New(settings.DataRoot)
	if err == nil {
		err = data.CheckRoot()
	}
	if err != nil {
		client.Close()
		return nil, err
	}
	var box *secrets.Box
	box, err = secrets.NewBox(settings.MasterKey.Reveal())
	if err != nil {
		client.Close()
		return nil, err
	}
	var limits siteruntime.Limits = siteruntime.Limits{
		MemoryBytes:      int64(settings.Executor.SiteMemoryMB) * bytesPerMB,
		NanoCPUs:         int64(settings.Executor.SiteCPUs * 1e9),
		Pids:             int64(settings.Executor.SitePids),
		BuildMemoryBytes: int64(settings.Executor.BuildMemoryMB) * bytesPerMB,
	}
	return &executor.Pipeline{
		DB:            database,
		Docker:        siteruntime.NewDocker(client, limits),
		Routes:        portproxy.Routes{DB: database},
		Sites:         sites,
		Data:          data,
		Git:           gitops.Runner{CAFile: settings.Executor.GitCAFile, KnownHostsFile: settings.Executor.GitKnownHostsFile, Timeout: settings.Executor.BuildTimeout},
		Box:           box,
		Logger:        logger,
		Now:           time.Now,
		BuildTimeout:  settings.Executor.BuildTimeout,
		HealthTimeout: settings.Executor.HealthTimeout,
		MaxAttempts:   executor.DefaultMaxAttempts,
	}, nil
}
