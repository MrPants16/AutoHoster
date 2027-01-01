package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/audit"
	"github.com/mrpants16/autohoster/backend/internal/authz"
	"github.com/mrpants16/autohoster/backend/internal/db/store"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Monitoring views (ROADMAP Step 13): usage tiles, the live container log
// and the admin usage table. Everything here reads what the executor's
// monitor wrote to MySQL; `serve` never talks to Docker.
const (
	// usageFreshFor: older numbers aren't shown (the executor may be down).
	usageFreshFor time.Duration = 2 * time.Minute
	// sparkBuckets is the number of points of a sparkline.
	sparkBuckets int64 = 60
	// warnShare of a limit marks CPU or memory with ⚠ for admins.
	warnShare float64 = 0.9
	// warnRestarts marks a site restarted this often with ⚠.
	warnRestarts uint32 = 3
	// The live log's watch: the executor follows the container until
	// logWatchFor after the last refresh.
	logWatchFor     time.Duration = 45 * time.Second
	logWatchRefresh time.Duration = 15 * time.Second
	defaultLogTail  int           = 100
	maxLogTail      int           = 500
)

// usageRange is a time range of the usage charts.
type usageRange struct {
	label string
	span  time.Duration
}

// usageRanges are the ranges ROUTES.md §3 allows; the default is 1h.
var usageRanges map[string]usageRange = map[string]usageRange{
	"1h":  {label: "last hour", span: time.Hour},
	"24h": {label: "last 24 hours", span: 24 * time.Hour},
	"7d":  {label: "last 7 days", span: 7 * 24 * time.Hour},
}

// usageColumns are a site's newest usage numbers as the monitor stored
// them, from whichever query read them.
type usageColumns struct {
	status    string
	cpu       *float64
	cpuLimit  *float64
	memBytes  *uint64
	memLimit  *uint64
	rxGbps    *float64
	txGbps    *float64
	healthMS  *uint32
	metricsAt *time.Time
	startedAt *time.Time
	dataBytes *uint64
	restarts  uint32
	// dataWarnBytes is the admin's warning size for data folders (0 = none).
	dataWarnBytes uint64
}

// fresh reports whether the numbers are recent enough to show.
func (u usageColumns) fresh(now time.Time) bool {
	if u.metricsAt == nil || (u.status != string(store.SitesStatusUp) && u.status != string(store.SitesStatusDown)) {
		return false
	}
	var age time.Duration = now.Sub(*u.metricsAt)
	return age <= usageFreshFor && age >= -usageFreshFor
}

// numbers formats the columns for the tiles and tables.
func (u usageColumns) numbers(now time.Time) components.UsageNumbers {
	var out components.UsageNumbers = components.UsageNumbers{
		CPU: "—", Memory: "—", NetRx: "—", NetTx: "—", Data: "—", Health: "—", Uptime: "—",
		Restarts: strconv.FormatUint(uint64(u.restarts), 10), Fresh: u.fresh(now),
	}
	if u.dataBytes != nil {
		out.Data = formatBytes(*u.dataBytes)
	}
	if u.startedAt != nil && u.status == string(store.SitesStatusUp) {
		out.Uptime = formatUptime(now.Sub(*u.startedAt))
	}
	if !out.Fresh {
		return out
	}
	if u.cpu != nil {
		out.CPU = formatPercent(*u.cpu)
	}
	if u.cpuLimit != nil && *u.cpuLimit > 0 {
		out.CPUOf = "of " + formatPercent(*u.cpuLimit)
	}
	if u.memBytes != nil {
		out.Memory = formatBytes(*u.memBytes)
	}
	if u.memLimit != nil && *u.memLimit > 0 {
		out.MemoryOf = "of " + formatBytes(*u.memLimit)
	}
	if u.rxGbps != nil && u.txGbps != nil {
		out.NetRx = formatGbps(*u.rxGbps)
		out.NetTx = formatGbps(*u.txGbps)
	}
	if u.healthMS != nil && u.status == string(store.SitesStatusUp) {
		out.Health = strconv.FormatUint(uint64(*u.healthMS), 10) + " ms"
	}
	return out
}

// warnings are the admin table's ⚠ reasons (PLANNING.md §4.5): down, CPU
// or memory near the limit, many restarts.
func (u usageColumns) warnings(now time.Time) components.UsageWarnings {
	var out components.UsageWarnings
	if u.status == string(store.SitesStatusDown) {
		out.Status = "the site is down"
	}
	if u.fresh(now) {
		if u.cpu != nil && u.cpuLimit != nil && *u.cpuLimit > 0 && *u.cpu >= warnShare**u.cpuLimit {
			out.CPU = "CPU near its limit"
		}
		if u.memBytes != nil && u.memLimit != nil && *u.memLimit > 0 && float64(*u.memBytes) >= warnShare*float64(*u.memLimit) {
			out.Memory = "memory near its limit"
		}
	}
	if u.restarts >= warnRestarts {
		out.Restarts = "restarted " + strconv.FormatUint(uint64(u.restarts), 10) + " times"
	}
	if u.dataWarnBytes > 0 && u.dataBytes != nil && *u.dataBytes >= u.dataWarnBytes {
		out.Data = "data folder over " + formatBytes(u.dataWarnBytes)
	}
	return out
}

// formatPercent shows a CPU share ("3.2 %", "97 %"); 100 % is one core.
func formatPercent(value float64) string {
	if value < 0 || math.IsNaN(value) {
		value = 0
	}
	if value < 10 {
		return strconv.FormatFloat(value, 'f', 1, 64) + " %"
	}
	return strconv.FormatFloat(value, 'f', 0, 64) + " %"
}

// formatGbps shows a rate in Gbps ("0.001", "12.5").
func formatGbps(value float64) string {
	if value < 0 || math.IsNaN(value) {
		value = 0
	}
	if value < 10 {
		return strconv.FormatFloat(value, 'f', 3, 64)
	}
	return strconv.FormatFloat(value, 'f', 1, 64)
}

// nullFloat turns a nullable number into a pointer.
func nullFloat(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	var copied float64 = value.Float64
	return &copied
}

// nullTime turns a nullable time into a pointer.
func nullTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	var copied time.Time = value.Time
	return &copied
}

// ownUsage reads the usage columns of an owner's site.
func ownUsage(site authz.Site) usageColumns {
	return usageColumns{
		status: string(site.Status), cpu: nullFloat(site.CpuPercent), cpuLimit: nullFloat(site.CpuLimitPercent),
		memBytes: site.MemBytes, memLimit: site.MemLimit, rxGbps: nullFloat(site.NetRxGbps), txGbps: nullFloat(site.NetTxGbps),
		healthMS: site.HealthMs, metricsAt: nullTime(site.MetricsAt), startedAt: nullTime(site.StartedAt),
		dataBytes: site.DataSizeBytes, restarts: site.RestartCount,
	}
}

// listUsage reads the usage columns of a site list row.
func listUsage(row store.ListOwnSitesRow) usageColumns {
	return usageColumns{
		status: string(row.Status), cpu: nullFloat(row.CpuPercent), memBytes: row.MemBytes,
		rxGbps: nullFloat(row.NetRxGbps), txGbps: nullFloat(row.NetTxGbps), metricsAt: nullTime(row.MetricsAt),
		startedAt: nullTime(row.StartedAt), restarts: row.RestartCount,
	}
}

// adminUsage reads the usage an admin may see.
func adminUsage(site accounts.SiteUsage) usageColumns {
	return usageColumns{
		status: site.Status, cpu: site.CPUPercent, cpuLimit: site.CPULimitPercent, memBytes: site.MemBytes,
		memLimit: site.MemLimit, rxGbps: site.NetRxGbps, txGbps: site.NetTxGbps, metricsAt: site.MetricsAt,
		startedAt: site.StartedAt, dataBytes: site.DataSizeBytes, restarts: site.RestartCount,
	}
}

// netText is "rx/tx" in Gbps, or "—".
func netText(numbers components.UsageNumbers) string {
	if numbers.NetRx == "—" {
		return "—"
	}
	return numbers.NetRx + "/" + numbers.NetTx
}

// ── usage tiles (site page) ────────────────────────────────────────────────

// handleSiteMetrics is the usage tiles fragment (GET /sites/{id}/metrics).
func (s *Server) handleSiteMetrics(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var view components.UsageView
	var err error
	view, err = s.usageView(r.Context(), site, r.URL.Query().Get("range"))
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.render(w, r, http.StatusOK, components.SiteUsage(view))
}

// usageView reads a site's usage tiles for a range (unknown: 1h).
func (s *Server) usageView(ctx context.Context, site authz.Site, rangeKey string) (components.UsageView, error) {
	var chosen usageRange
	var ok bool
	chosen, ok = usageRanges[rangeKey]
	if !ok {
		rangeKey = "1h"
		chosen = usageRanges[rangeKey]
	}
	var now time.Time = s.options.Now().UTC()
	var columns usageColumns = ownUsage(site)
	var view components.UsageView = components.UsageView{
		SiteID: site.ID, Range: rangeKey, RangeLabel: chosen.label, Numbers: columns.numbers(now),
	}
	var bucketSeconds int64 = max(int64(chosen.span.Seconds())/sparkBuckets, 1)
	var since time.Time = now.Add(-chosen.span)
	var rows []store.ListSiteMetricBucketsRow
	var err error
	rows, err = s.options.Queries.ListSiteMetricBuckets(ctx, store.ListSiteMetricBucketsParams{
		BucketSeconds: bucketSeconds, SiteID: site.ID, Since: since,
	})
	if err != nil {
		return view, fmt.Errorf("read usage samples: %w", err)
	}
	var chart sparkChart = sparkChart{since: since, span: chosen.span, bucketSeconds: bucketSeconds}
	var cpuMax float64 = 0
	if columns.cpuLimit != nil {
		cpuMax = *columns.cpuLimit
	}
	var memMax float64 = 0
	if columns.memLimit != nil {
		memMax = float64(*columns.memLimit)
	}
	var cpu []sparkPoint
	var memory []sparkPoint
	var rx []sparkPoint
	var tx []sparkPoint
	for _, row := range rows {
		cpu = append(cpu, sparkPoint{bucket: row.Bucket, value: row.CpuPercent})
		memory = append(memory, sparkPoint{bucket: row.Bucket, value: float64(row.MemBytes)})
		rx = append(rx, sparkPoint{bucket: row.Bucket, value: row.NetRxGbps})
		tx = append(tx, sparkPoint{bucket: row.Bucket, value: row.NetTxGbps})
	}
	view.CPU = components.Sparkline{Label: "CPU, " + chosen.label, Lines: []components.SparkLine{chart.line("spark-cpu", cpu, peak(cpuMax, cpu))}}
	view.Memory = components.Sparkline{Label: "Memory, " + chosen.label, Lines: []components.SparkLine{chart.line("spark-memory", memory, peak(memMax, memory))}}
	var netMax float64 = max(peak(0, rx), peak(0, tx))
	view.Network = components.Sparkline{Label: "Network received and sent, " + chosen.label, Lines: []components.SparkLine{
		chart.line("spark-rx", rx, netMax), chart.line("spark-tx", tx, netMax),
	}}
	return view, nil
}

// sparkPoint is one bucket's value.
type sparkPoint struct {
	bucket int64 // unix time / bucketSeconds
	value  float64
}

// sparkChart turns buckets into sparkline coordinates (x 0–100 over the
// range, y 0–SparkHeight, larger values higher).
type sparkChart struct {
	since         time.Time
	span          time.Duration
	bucketSeconds int64
}

// peak is the top of a chart's scale: the limit, or the largest value
// when that is higher (never 0).
func peak(limit float64, points []sparkPoint) float64 {
	var top float64 = limit
	for _, point := range points {
		top = max(top, point.value)
	}
	if top <= 0 || math.IsNaN(top) {
		return 1
	}
	return top
}

// line builds one series; a missing bucket (site not running) ends a
// polyline and the next point starts a new one.
func (c sparkChart) line(class string, points []sparkPoint, top float64) components.SparkLine {
	var out components.SparkLine = components.SparkLine{Class: class}
	var height float64 = float64(components.SparkHeight)
	var current []string
	var last int64 = math.MinInt64
	var flush = func() {
		switch len(current) {
		case 0:
			return
		case 1:
			// One point: a short flat line so it shows.
			var parts []string = strings.SplitN(current[0], ",", 2)
			var x float64
			x, _ = strconv.ParseFloat(parts[0], 64)
			current = []string{coordinate(max(x-0.5, 0)) + "," + parts[1], coordinate(min(x+0.5, 100)) + "," + parts[1]}
		}
		out.Points = append(out.Points, strings.Join(current, " "))
		current = nil
	}
	for _, point := range points {
		if last != math.MinInt64 && point.bucket != last+1 {
			flush()
		}
		last = point.bucket
		var middle float64 = (float64(point.bucket*c.bucketSeconds) + float64(c.bucketSeconds)/2) - float64(c.since.Unix())
		var x float64 = min(max(middle/c.span.Seconds()*100, 0), 100)
		var share float64 = min(max(point.value/top, 0), 1)
		// Keep a line at 0 or at the top inside the box.
		var y float64 = 1 + (height-2)*(1-share)
		current = append(current, coordinate(x)+","+coordinate(y))
	}
	flush()
	return out
}

// coordinate formats an SVG coordinate.
func coordinate(value float64) string {
	return strconv.FormatFloat(value, 'f', 2, 64)
}

// ── live container log (SSE) ───────────────────────────────────────────────

// handleContainerLogStream relays the container's output
// (GET /sites/{id}/logs/stream?tail=n). It asks the executor to follow the
// container (log_watches) and sends the lines it writes. Each event has an
// id, so a reconnecting browser (Last-Event-ID) goes on where it stopped.
func (s *Server) handleContainerLogStream(w http.ResponseWriter, r *http.Request) {
	var site authz.Site
	var ok bool
	site, ok = s.loadOwnSite(w, r)
	if !ok {
		return
	}
	var tail int = defaultLogTail
	var err error
	if value := r.URL.Query().Get("tail"); value != "" {
		tail, err = strconv.Atoi(value)
		if err != nil || tail < 0 || tail > maxLogTail || len(value) > 3 {
			s.renderError(w, r, http.StatusBadRequest, nil)
			return
		}
	}
	var after uint64 = 0
	var resumed bool = false
	if lastID := r.Header.Get("Last-Event-ID"); lastID != "" {
		after, err = strconv.ParseUint(lastID, 10, 64)
		resumed = err == nil
		if !resumed {
			after = 0
		}
	}
	var identity accounts.Identity = identityOf(r)
	if !s.siteLimits.streams.acquire(userKey(identity)) {
		s.renderError(w, r, http.StatusTooManyRequests, nil)
		return
	}
	defer s.siteLimits.streams.release(userKey(identity))
	var ctx context.Context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(r.Context(), streamMaxDuration)
	defer cancel()
	var watchedAt time.Time = s.options.Now()
	err = s.watchLog(ctx, site.ID, watchedAt)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var newestFirst bool = !resumed && tail > 0
	if !resumed && tail == 0 {
		// Only new lines: start after the newest stored one.
		var newest []store.ListNewestContainerLogsRow
		newest, err = s.options.Queries.ListNewestContainerLogs(ctx, store.ListNewestContainerLogsParams{SiteID: site.ID, AfterID: 0, Limit: 1})
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		if len(newest) > 0 {
			after = newest[0].ID
		}
	}
	var controller *http.ResponseController = http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = controller.Flush()
	var ticker *time.Ticker = time.NewTicker(streamPoll)
	defer ticker.Stop()
	for {
		var lines []components.LogLine
		var ids []uint64
		if newestFirst {
			// The first lines: the newest `tail` ones, oldest first.
			var rows []store.ListNewestContainerLogsRow
			rows, err = s.options.Queries.ListNewestContainerLogs(ctx, store.ListNewestContainerLogsParams{
				SiteID: site.ID, AfterID: after, Limit: int32(tail), // #nosec G109 G115 -- checked: 0..maxLogTail
			})
			slices.Reverse(rows)
			for _, row := range rows {
				lines = append(lines, containerLogLine(string(row.Stream), row.Line, row.LoggedAt))
				ids = append(ids, row.ID)
			}
		} else {
			var rows []store.ListContainerLogsRow
			rows, err = s.options.Queries.ListContainerLogs(ctx, store.ListContainerLogsParams{SiteID: site.ID, AfterID: after, Limit: logPageLines})
			for _, row := range rows {
				lines = append(lines, containerLogLine(string(row.Stream), row.Line, row.LoggedAt))
				ids = append(ids, row.ID)
			}
		}
		if err != nil {
			return
		}
		if len(lines) > 0 {
			newestFirst = false
		}
		for index, line := range lines {
			if !s.writeEventWithID(ctx, w, controller, "line", strconv.FormatUint(ids[index], 10), components.LogLineView(line)) {
				return
			}
			after = ids[index]
		}
		if s.options.Now().Sub(watchedAt) >= logWatchRefresh {
			watchedAt = s.options.Now()
			if s.watchLog(ctx, site.ID, watchedAt) != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// watchLog asks the executor to follow the site's container a while
// longer.
func (s *Server) watchLog(ctx context.Context, siteID uint64, now time.Time) error {
	return s.options.Queries.WatchContainerLog(ctx, store.WatchContainerLogParams{SiteID: siteID, WatchedUntil: now.UTC().Add(logWatchFor)})
}

// containerLogLine is one container log line with its time ("05:10:31").
func containerLogLine(stream string, text string, logged time.Time) components.LogLine {
	return components.LogLine{Stream: stream, Text: logged.UTC().Format(time.TimeOnly) + "  " + text}
}

// ── admin usage table and controls ─────────────────────────────────────────

// siteUsageRow formats one site of an admin's usage table: name, port,
// status and numbers only.
func siteUsageRow(site accounts.SiteUsage, userID uint64, accountIsAdmin bool, dataWarnBytes uint64, now time.Time) components.SiteUsageRow {
	var columns usageColumns = adminUsage(site)
	columns.dataWarnBytes = dataWarnBytes
	var numbers components.UsageNumbers = columns.numbers(now)
	var row components.SiteUsageRow = components.SiteUsageRow{
		ID:             site.ID,
		UserID:         userID,
		Name:           site.Name,
		Port:           portText(site.HostPort),
		Status:         site.Status,
		StoppedByAdmin: site.StoppedByAdmin,
		CPU:            numbers.CPU,
		Memory:         numbers.Memory,
		Net:            netText(numbers),
		DataSize:       numbers.Data,
		Uptime:         numbers.Uptime,
		Restarts:       numbers.Restarts,
		Warnings:       columns.warnings(now),
		Controls:       !accountIsAdmin,
	}
	return row
}

// handleAdminUsageRows is the polled usage table body
// (GET /admin/accounts/{userID}/sites/rows).
func (s *Server) handleAdminUsageRows(w http.ResponseWriter, r *http.Request) {
	var userID uint64
	var ok bool
	userID, ok = s.profileUserID(w, r)
	if !ok {
		return
	}
	var profile accounts.AccountProfile
	var err error
	profile, err = s.accounts.Profile(r.Context(), userID)
	if errors.Is(err, accounts.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, nil)
		return
	}
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, err)
		return
	}
	var now time.Time = s.options.Now()
	var rows []components.SiteUsageRow
	for _, site := range profile.Sites {
		rows = append(rows, siteUsageRow(site, profile.ID, profile.IsAdmin, s.dataWarnBytes(r.Context()), now))
	}
	s.render(w, r, http.StatusOK, components.UsageRows(profile.ID, rows))
}

// adminSiteActions are the admin's audit actions per job.
var adminSiteActions map[store.JobsAction]string = map[store.JobsAction]string{
	store.JobsActionStart:   audit.ActionAdminSiteStart,
	store.JobsActionStop:    audit.ActionAdminSiteStop,
	store.JobsActionRestart: audit.ActionAdminSiteRestart,
}

// handleAdminSiteAction is an admin's Start / Stop / Restart of a user's
// site (POST /admin/accounts/{userID}/sites/{siteID}/start|stop|restart).
// It goes through loadSiteForAdminControl only, which can queue nothing
// but these three jobs, and answers with the updated usage row.
func (s *Server) handleAdminSiteAction(action store.JobsAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var userID uint64
		var ok bool
		userID, ok = s.profileUserID(w, r)
		if !ok {
			return
		}
		var siteID uint64
		var err error
		siteID, err = authz.ParseID(chi.URLParam(r, "siteID"))
		if err != nil {
			s.renderError(w, r, http.StatusNotFound, nil)
			return
		}
		var identity accounts.Identity = identityOf(r)
		if !s.allow(w, r, s.siteLimits.actions, userKey(identity)) {
			return
		}
		var status int = http.StatusAccepted
		var message string = string(action) + " queued"
		var problem bool = false
		err = s.loadSiteForAdminControl(r.Context(), identity, userID, siteID, action)
		switch {
		case errors.Is(err, authz.ErrNotFound):
			s.renderError(w, r, http.StatusNotFound, nil)
			return
		case errors.Is(err, errJobOpen):
			status = http.StatusConflict
			message = "a job is already waiting or running for this site; try again when it's done"
			problem = true
		case err != nil:
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		var site accounts.SiteUsage
		site, err = s.accounts.SiteUsage(r.Context(), userID, siteID)
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, err)
			return
		}
		var row components.SiteUsageRow = siteUsageRow(site, userID, false, s.dataWarnBytes(r.Context()), s.options.Now())
		row.Message = message
		row.Problem = problem
		s.render(w, r, status, components.UsageRow(row))
	}
}

// loadSiteForAdminControl queues an admin's Start / Stop / Restart. The
// site must belong to the account, which must be a user (not an admin).
// Stop sets stopped_by_admin, Start and Restart clear it. The admin's own
// audit entry names the account and site; the owner's entry says only
// "admin", never who or from where.
func (s *Server) loadSiteForAdminControl(ctx context.Context, identity accounts.Identity, userID uint64, siteID uint64, action store.JobsAction) error {
	var adminAction string
	var ok bool
	adminAction, ok = adminSiteActions[action]
	if !ok {
		return authz.ErrNotFound
	}
	var now time.Time = s.options.Now().UTC()
	return s.inTx(ctx, func(queries *store.Queries) error {
		var target store.LockSiteForAdminControlRow
		var err error
		target, err = queries.LockSiteForAdminControl(ctx, store.LockSiteForAdminControlParams{ID: siteID, OwnerID: &userID})
		if errors.Is(err, sql.ErrNoRows) {
			return authz.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock site: %w", err)
		}
		_, err = queries.OpenJobForSite(ctx, siteID)
		if err == nil {
			return errJobOpen
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read jobs: %w", err)
		}
		err = queries.SetStoppedByAdmin(ctx, store.SetStoppedByAdminParams{
			StoppedByAdmin: action == store.JobsActionStop, Now: now, ID: siteID, OwnerID: &userID,
		})
		if err != nil {
			return err
		}
		_, err = queries.QueueJob(ctx, store.QueueJobParams{SiteID: siteID, Action: action, CreatedAt: now})
		if err != nil {
			return err
		}
		err = audit.Write(ctx, queries, now, audit.Entry{
			UserID: &identity.UserID, Action: adminAction, SiteID: &siteID, IP: ClientIP(ctx).String(),
			Detail: map[string]string{"username": target.Username, "site": target.Name},
		})
		if err != nil {
			return err
		}
		return audit.Write(ctx, queries, now, audit.Entry{
			UserID: &userID, Action: siteActions[action], SiteID: &siteID, IP: audit.SourceAdmin,
			Detail: map[string]string{"by": "an admin"},
		})
	})
}
