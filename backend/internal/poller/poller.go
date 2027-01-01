// Package poller looks for new commits of sites with automatic deploys
// (PLANNING.md §5): `git ls-remote` per site at its interval, for servers
// that git hosts can't reach with a webhook. It runs in the executor.
package poller

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/autodeploy"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/secrets"
	"github.com/mrpants16/autohoster/backend/internal/sitesecrets"
)

// Defaults of Options.
const (
	DefaultInterval time.Duration = 10 * time.Second
	defaultWorkers  int           = 4
	batchSize       int32         = 50
	maxErrorBytes   int           = 255 // sites.poll_error
)

// Options configure a Poller.
type Options struct {
	DB     *sql.DB
	Git    gitops.Runner
	Box    *secrets.Box
	Logger *slog.Logger
	Now    func() time.Time
	// Interval is how often due sites are looked up; each site's own
	// interval is in sites.poll_interval_sec.
	Interval time.Duration
	Workers  int // sites polled at the same time
}

// Poller polls repositories.
type Poller struct {
	options Options
	queries *store.Queries
}

// New returns a poller with the defaults filled in.
func New(options Options) (*Poller, error) {
	if options.DB == nil || options.Box == nil || options.Logger == nil {
		return nil, errors.New("poller: DB, Box and Logger are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Interval <= 0 {
		options.Interval = DefaultInterval
	}
	if options.Workers <= 0 {
		options.Workers = defaultWorkers
	}
	return &Poller{options: options, queries: store.New(options.DB)}, nil
}

// Run polls until ctx ends.
func (p *Poller) Run(ctx context.Context) error {
	var ticker *time.Ticker = time.NewTicker(p.options.Interval)
	defer ticker.Stop()
	for {
		var err error = p.Tick(ctx)
		if err != nil && ctx.Err() == nil {
			p.options.Logger.Warn("looking for new commits failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Tick polls every site that is due, once.
func (p *Poller) Tick(ctx context.Context) error {
	var sites []store.ListSitesToPollRow
	var err error
	sites, err = p.queries.ListSitesToPoll(ctx, store.ListSitesToPollParams{
		Now: p.options.Now().UTC(), Limit: batchSize,
	})
	if err != nil {
		return err
	}
	var work chan store.ListSitesToPollRow = make(chan store.ListSitesToPollRow)
	var group sync.WaitGroup
	for range min(p.options.Workers, len(sites)) {
		group.Go(func() {
			for site := range work {
				p.poll(ctx, site)
			}
		})
	}
	for _, site := range sites {
		select {
		case work <- site:
		case <-ctx.Done():
		}
	}
	close(work)
	group.Wait()
	return ctx.Err()
}

// poll checks one site and queues a deploy when its branch moved.
func (p *Poller) poll(ctx context.Context, site store.ListSitesToPollRow) {
	var err error = p.check(ctx, site)
	if ctx.Err() != nil {
		return // stopping: not the repository's fault
	}
	var problem sql.NullString
	if err != nil {
		p.options.Logger.Info("polling a site's repository failed", "site", site.ID, "err", err)
		var text string = gitops.Explain(err)
		if len(text) > maxErrorBytes {
			text = text[:maxErrorBytes]
		}
		problem = sql.NullString{String: text, Valid: true}
	}
	err = p.queries.SetSitePolled(ctx, store.SetSitePolledParams{
		Now: sql.NullTime{Time: p.options.Now().UTC(), Valid: true}, PollError: problem, ID: site.ID,
	})
	if err != nil && ctx.Err() == nil {
		p.options.Logger.Warn("can't save a poll", "site", site.ID, "err", err)
	}
}

// check asks the repository for the branch's newest commit.
func (p *Poller) check(ctx context.Context, site store.ListSitesToPollRow) error {
	var key []byte
	var err error
	key, err = sitesecrets.OpenDeployKey(p.options.Box, site.ID, site.DeployKey)
	if err != nil {
		return err
	}
	var commit string
	commit, err = p.options.Git.WithKey(key).RemoteHead(ctx, site.RepoUrl.String, site.Branch.String)
	if err != nil {
		return err
	}
	if commit == site.DeployedSha.String || commit == site.SeenSha.String {
		return nil
	}
	var result autodeploy.Result
	result, err = autodeploy.Queue(ctx, p.options.DB, p.options.Now(), autodeploy.Push{
		SiteID: site.ID, Trigger: store.DeploymentsTriggerTypePoll, Branch: site.Branch.String, Commit: commit,
	})
	if err != nil {
		return err
	}
	if result == autodeploy.Queued {
		p.options.Logger.Info("new commit found, deploy queued", "site", site.ID, "commit", commit[:12])
	}
	return nil
}
