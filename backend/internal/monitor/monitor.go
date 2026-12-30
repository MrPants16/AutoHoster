// Package monitor is the executor's status monitor and metrics sampler
// (ROADMAP Step 13, PLANNING.md §2 and §4.5), and the live container log
// (logs.go). Like the rest of the executor it is the only side that talks
// to Docker; the web server reads what it writes to MySQL.
package monitor

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/dockerapi"
	siteruntime "github.com/mrpants16/autohoster/backend/internal/runtime"
)

// Defaults of Options.
const (
	DefaultInterval      time.Duration = 15 * time.Second
	DefaultRetention     time.Duration = 7 * 24 * time.Hour
	defaultHealthTimeout time.Duration = 5 * time.Second
	defaultDataSizeEvery time.Duration = 5 * time.Minute
	defaultWorkers       int           = 4
	cleanupEvery         time.Duration = time.Hour
	dataSizeTimeout      time.Duration = 2 * time.Minute
	deleteBatch          int64         = 10000
)

// Containers is what the monitor needs from Docker (runtime.Docker).
type Containers interface {
	State(ctx context.Context, siteID uint64) (dockerapi.ContainerState, error)
	Stats(ctx context.Context, siteID uint64) (dockerapi.Stats, error)
	CPULimitPercent() float64
}

// DataSizer measures a site's data folder (sitedata.Store).
type DataSizer interface {
	Size(ctx context.Context, siteID uint64) (uint64, error)
}

// Options configure a Monitor.
type Options struct {
	DB            *sql.DB
	Docker        Containers
	Data          DataSizer // nil: data sizes aren't measured
	Logger        *slog.Logger
	Now           func() time.Time
	Interval      time.Duration // between checks of every site
	Retention     time.Duration // how long metric samples are kept
	HealthHost    string        // where the sites' ports are reached
	HealthTimeout time.Duration // one health check
	DataSizeEvery time.Duration // between measurements of a data folder
	Workers       int           // sites checked at the same time
}

// sample is the previous reading of a site's counters, for rates.
type sample struct {
	containerID string
	at          time.Time
	cpuTotal    uint64
	systemCPU   uint64
	onlineCPUs  uint64
	rxBytes     uint64
	txBytes     uint64
}

// Monitor checks every site's container and health, samples its resource
// use and keeps the metrics table to its retention.
type Monitor struct {
	options   Options
	queries   *store.Queries
	mutex     sync.Mutex
	previous  map[uint64]sample
	sizedAt   map[uint64]time.Time
	cleanedAt time.Time
}

// New returns a monitor with the defaults filled in.
func New(options Options) (*Monitor, error) {
	if options.DB == nil || options.Docker == nil || options.Logger == nil {
		return nil, errors.New("monitor: DB, Docker and Logger are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Interval <= 0 {
		options.Interval = DefaultInterval
	}
	if options.Retention <= 0 {
		options.Retention = DefaultRetention
	}
	if options.HealthHost == "" {
		options.HealthHost = "127.0.0.1"
	}
	if options.HealthTimeout <= 0 {
		options.HealthTimeout = defaultHealthTimeout
	}
	if options.DataSizeEvery <= 0 {
		options.DataSizeEvery = defaultDataSizeEvery
	}
	if options.Workers <= 0 {
		options.Workers = defaultWorkers
	}
	return &Monitor{
		options:  options,
		queries:  store.New(options.DB),
		previous: map[uint64]sample{},
		sizedAt:  map[uint64]time.Time{},
	}, nil
}

// Run checks every site once per interval until ctx ends.
func (m *Monitor) Run(ctx context.Context) error {
	var ticker *time.Ticker = time.NewTicker(m.options.Interval)
	defer ticker.Stop()
	for {
		var err error = m.Tick(ctx)
		if err != nil && ctx.Err() == nil {
			m.options.Logger.Warn("site check failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Tick checks every site once and, once an hour, deletes old samples.
func (m *Monitor) Tick(ctx context.Context) error {
	var sites []store.ListSitesForMonitorRow
	var err error
	sites, err = m.queries.ListSitesForMonitor(ctx)
	if err != nil {
		return err
	}
	var work chan store.ListSitesForMonitorRow = make(chan store.ListSitesForMonitorRow)
	var group sync.WaitGroup
	for range m.options.Workers {
		group.Go(func() {
			for site := range work {
				var siteCtx context.Context
				var cancel context.CancelFunc
				siteCtx, cancel = context.WithTimeout(ctx, m.options.Interval+m.options.HealthTimeout)
				m.checkSite(siteCtx, site)
				cancel()
			}
		})
	}
	var listed map[uint64]bool = map[uint64]bool{}
	for _, site := range sites {
		listed[site.ID] = true
		if site.Busy {
			// A job runs: the pipeline owns the status, and the container
			// may be swapped, so the counters start over afterwards.
			m.forget(site.ID)
			continue
		}
		select {
		case work <- site:
		case <-ctx.Done():
		}
	}
	close(work)
	group.Wait()
	m.mutex.Lock()
	for id := range m.previous {
		if !listed[id] {
			delete(m.previous, id)
		}
	}
	for id := range m.sizedAt {
		if !listed[id] {
			delete(m.sizedAt, id)
		}
	}
	var cleanup bool = m.options.Now().Sub(m.cleanedAt) >= cleanupEvery
	m.mutex.Unlock()
	if cleanup && ctx.Err() == nil {
		err = m.cleanup(ctx)
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// cleanup deletes the samples older than the retention, in batches.
func (m *Monitor) cleanup(ctx context.Context) error {
	var now time.Time = m.options.Now()
	var before time.Time = now.Add(-m.options.Retention).UTC()
	for {
		var deleted int64
		var err error
		deleted, err = m.queries.DeleteOldMetrics(ctx, before)
		if err != nil {
			return err
		}
		if deleted < deleteBatch {
			break
		}
	}
	m.mutex.Lock()
	m.cleanedAt = now
	m.mutex.Unlock()
	return nil
}

// forget drops a site's previous counters.
func (m *Monitor) forget(siteID uint64) {
	m.mutex.Lock()
	delete(m.previous, siteID)
	m.mutex.Unlock()
}

// Observation is what one check saw of a container.
type Observation struct {
	Exists     bool
	Running    bool
	Restarting bool
	Healthy    bool
}

// DecideStatus maps a check to the site's status. A container that is
// running and answers its health check is up. A stopped site stays
// stopped (the Stop button stopped it), and a site that never had a
// container stays unknown. Anything else that isn't running is down.
func DecideStatus(current store.SitesStatus, seen Observation) store.SitesStatus {
	switch {
	case seen.Running && seen.Healthy:
		return store.SitesStatusUp
	case seen.Running || seen.Restarting:
		return store.SitesStatusDown
	case current == store.SitesStatusStopped:
		return store.SitesStatusStopped
	case !seen.Exists && current == store.SitesStatusUnknown:
		return store.SitesStatusUnknown
	default:
		return store.SitesStatusDown
	}
}

// Usage is the resource use between two samples.
type Usage struct {
	CPUPercent float64 // 100 = one core, as `docker stats` shows it
	RxGbps     float64
	TxGbps     float64
}

// rates works out the use between two readings of the same container. ok
// is false for the first reading or when the counters started over.
func rates(previous sample, current sample) (Usage, bool) {
	if previous.containerID == "" || previous.containerID != current.containerID {
		return Usage{}, false
	}
	var seconds float64 = current.at.Sub(previous.at).Seconds()
	if seconds <= 0 || current.cpuTotal < previous.cpuTotal || current.systemCPU <= previous.systemCPU ||
		current.rxBytes < previous.rxBytes || current.txBytes < previous.txBytes {
		return Usage{}, false
	}
	var cpus float64 = float64(current.onlineCPUs)
	if cpus == 0 {
		cpus = 1
	}
	var usage Usage = Usage{
		CPUPercent: float64(current.cpuTotal-previous.cpuTotal) / float64(current.systemCPU-previous.systemCPU) * cpus * 100,
		RxGbps:     float64(current.rxBytes-previous.rxBytes) * 8 / seconds / 1e9,
		TxGbps:     float64(current.txBytes-previous.txBytes) * 8 / seconds / 1e9,
	}
	return usage, true
}

// checkSite checks one site and writes its status and numbers.
func (m *Monitor) checkSite(ctx context.Context, site store.ListSitesForMonitorRow) {
	var state dockerapi.ContainerState
	var err error
	state, err = m.options.Docker.State(ctx, site.ID)
	if err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
		// Docker didn't answer: say nothing rather than something wrong.
		m.options.Logger.Debug("can't inspect a site's container", "site", site.ID, "err", err)
		return
	}
	var seen Observation = Observation{Exists: err == nil}
	var now time.Time = m.options.Now().UTC()
	var params store.SetSiteMonitoredParams = store.SetSiteMonitoredParams{
		ID: site.ID, SeenStatus: site.Status, Now: sql.NullTime{Time: now, Valid: true}, RestartCount: site.RestartCount,
	}
	if seen.Exists {
		seen.Restarting = state.Restarting
		seen.Running = state.Running && !state.Restarting
		params.RestartCount = clampCount(state.RestartCount)
	}
	var metric *store.AddSiteMetricParams
	if seen.Running {
		if !state.StartedAt.IsZero() {
			params.StartedAt = sql.NullTime{Time: state.StartedAt.UTC(), Valid: true}
		}
		var healthMS uint32
		seen.Healthy, healthMS = m.health(ctx, site)
		if seen.Healthy {
			params.HealthMs = &healthMS
		}
		metric = m.sample(ctx, site.ID, state.ID, &params)
		if metric != nil && seen.Healthy {
			metric.HealthMs = &healthMS
		}
	} else {
		m.forget(site.ID)
	}
	params.Status = DecideStatus(site.Status, seen)
	_, err = m.queries.SetSiteMonitored(ctx, params)
	if err != nil {
		m.options.Logger.Warn("can't save a site's status", "site", site.ID, "err", err)
		return
	}
	if metric != nil {
		err = m.queries.AddSiteMetric(ctx, *metric)
		if err != nil {
			m.options.Logger.Warn("can't save a site's usage", "site", site.ID, "err", err)
		}
	}
	m.measureData(ctx, site.ID)
}

// health asks the site's health check once; healthy and the answer time.
func (m *Monitor) health(ctx context.Context, site store.ListSitesForMonitorRow) (bool, uint32) {
	if site.HostPort == nil {
		return true, 0
	}
	var checkCtx context.Context
	var cancel context.CancelFunc
	checkCtx, cancel = context.WithTimeout(ctx, m.options.HealthTimeout)
	defer cancel()
	var started time.Time = time.Now()
	var err error = siteruntime.HealthCheck(checkCtx, m.options.HealthHost, *site.HostPort, site.HealthCheckPath, 0, nil)
	if err != nil {
		return false, 0
	}
	var elapsed int64 = time.Since(started).Milliseconds()
	return true, uint32(min(max(elapsed, 0), math.MaxUint32)) // #nosec G115 -- clamped
}

// sample reads the container's counters, fills the usage columns of params
// and returns the metric row to store (nil until two readings exist).
func (m *Monitor) sample(ctx context.Context, siteID uint64, containerID string, params *store.SetSiteMonitoredParams) *store.AddSiteMetricParams {
	var stats dockerapi.Stats
	var err error
	stats, err = m.options.Docker.Stats(ctx, siteID)
	if err != nil {
		m.options.Logger.Debug("can't read a site's usage", "site", siteID, "err", err)
		return nil
	}
	var now time.Time = m.options.Now().UTC()
	var current sample = sample{
		containerID: containerID, at: now, cpuTotal: stats.CPUTotal, systemCPU: stats.SystemCPU,
		onlineCPUs: stats.OnlineCPUs, rxBytes: stats.NetRxBytes, txBytes: stats.NetTxBytes,
	}
	m.mutex.Lock()
	var previous sample = m.previous[siteID]
	m.previous[siteID] = current
	m.mutex.Unlock()

	var memBytes uint64 = stats.MemBytes
	params.MemBytes = &memBytes
	if stats.MemLimit > 0 {
		var memLimit uint64 = stats.MemLimit
		params.MemLimit = &memLimit
	}
	var limit float64 = m.options.Docker.CPULimitPercent()
	if limit <= 0 {
		limit = float64(max(stats.OnlineCPUs, 1)) * 100
	}
	params.CpuLimitPercent = sql.NullFloat64{Float64: limit, Valid: true}
	params.MetricsAt = sql.NullTime{Time: now, Valid: true}
	var usage Usage
	var ok bool
	usage, ok = rates(previous, current)
	if !ok {
		return nil
	}
	params.CpuPercent = sql.NullFloat64{Float64: usage.CPUPercent, Valid: true}
	params.NetRxGbps = sql.NullFloat64{Float64: usage.RxGbps, Valid: true}
	params.NetTxGbps = sql.NullFloat64{Float64: usage.TxGbps, Valid: true}
	return &store.AddSiteMetricParams{
		SiteID: siteID, SampledAt: now, CpuPercent: usage.CPUPercent, MemBytes: memBytes,
		MemLimit: params.MemLimit, NetRxGbps: usage.RxGbps, NetTxGbps: usage.TxGbps,
	}
}

// measureData measures the site's data folder when it's due.
func (m *Monitor) measureData(ctx context.Context, siteID uint64) {
	if m.options.Data == nil {
		return
	}
	var now time.Time = m.options.Now()
	m.mutex.Lock()
	var last time.Time = m.sizedAt[siteID]
	var due bool = now.Sub(last) >= m.options.DataSizeEvery
	if due {
		m.sizedAt[siteID] = now
	}
	m.mutex.Unlock()
	if !due {
		return
	}
	var sizeCtx context.Context
	var cancel context.CancelFunc
	sizeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), dataSizeTimeout)
	defer cancel()
	var size uint64
	var err error
	size, err = m.options.Data.Size(sizeCtx, siteID)
	if err != nil {
		m.options.Logger.Warn("can't measure a site's data folder", "site", siteID, "err", err)
		return
	}
	err = m.queries.SetSiteDataSize(sizeCtx, store.SetSiteDataSizeParams{DataSizeBytes: &size, ID: siteID})
	if err != nil {
		m.options.Logger.Warn("can't save a site's data size", "site", siteID, "err", err)
	}
}

// clampCount fits Docker's restart count into the column.
func clampCount(count int) uint32 {
	return uint32(min(max(count, 0), math.MaxUint32)) // #nosec G115 -- clamped
}
