-- The executor's status monitor, metrics sampler and live container log
-- (ROADMAP Step 13). They act for every account; the web server never uses
-- them to show a site.

-- name: ListSitesForMonitor :many
-- Every site that isn't archived. busy: a job is running for it, so the
-- pipeline owns its status for now.
SELECT s.id, s.host_port, s.health_check_path, s.status, s.restart_count,
       EXISTS (SELECT 1 FROM jobs j WHERE j.running_site_id = s.id) AS busy
FROM sites s
WHERE s.archived_at IS NULL
ORDER BY s.id;

-- name: SetSiteMonitored :execrows
-- One check's result. Skipped when the status changed since it was read or
-- a job started meanwhile, so a check never overwrites a deploy.
UPDATE sites
SET status = sqlc.arg(status), status_checked_at = sqlc.arg(now),
    started_at = sqlc.narg(started_at), restart_count = sqlc.arg(restart_count),
    cpu_percent = sqlc.narg(cpu_percent), cpu_limit_percent = sqlc.narg(cpu_limit_percent),
    mem_bytes = sqlc.narg(mem_bytes), mem_limit = sqlc.narg(mem_limit),
    net_rx_gbps = sqlc.narg(net_rx_gbps), net_tx_gbps = sqlc.narg(net_tx_gbps),
    health_ms = sqlc.narg(health_ms), metrics_at = sqlc.narg(metrics_at)
WHERE sites.id = sqlc.arg(id) AND sites.archived_at IS NULL AND sites.status = sqlc.arg(seen_status)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.running_site_id = sites.id);

-- name: AddSiteMetric :exec
INSERT INTO site_metrics (site_id, sampled_at, cpu_percent, mem_bytes, mem_limit, net_rx_gbps, net_tx_gbps, health_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: SetSiteDataSize :exec
UPDATE sites SET data_size_bytes = sqlc.arg(data_size_bytes) WHERE id = sqlc.arg(id) AND archived_at IS NULL;

-- name: DeleteOldMetrics :execrows
-- Retention: run until it deletes fewer rows than the limit.
DELETE FROM site_metrics WHERE sampled_at < sqlc.arg(before) LIMIT 10000;

-- name: ListWatchedSites :many
-- Sites whose owner has the live log open right now.
SELECT w.site_id FROM log_watches w
JOIN sites s ON s.id = w.site_id
WHERE w.watched_until > sqlc.arg(now) AND s.archived_at IS NULL
ORDER BY w.site_id;

-- name: AddContainerLog :exec
INSERT INTO container_logs (site_id, stream, line, logged_at, created_at) VALUES (?, ?, ?, ?, ?);

-- name: DeleteContainerLogsForSite :exec
DELETE FROM container_logs WHERE site_id = ?;

-- name: NthNewestContainerLog :one
-- The id of the line the per-site cap keeps last.
SELECT id FROM container_logs WHERE site_id = sqlc.arg(site_id) ORDER BY id DESC LIMIT 1 OFFSET ?;

-- name: DeleteContainerLogsUpTo :exec
DELETE FROM container_logs WHERE site_id = sqlc.arg(site_id) AND id <= sqlc.arg(id);

-- name: DeleteOldContainerLogs :execrows
-- Lines older than the limit, and every line of a site nobody watched
-- lately. Run until it deletes fewer rows than the limit.
DELETE FROM container_logs
WHERE created_at < sqlc.arg(before)
   OR site_id NOT IN (SELECT w.site_id FROM log_watches w WHERE w.watched_until > sqlc.arg(unwatched_before))
LIMIT 10000;

-- name: DeleteOldLogWatches :exec
DELETE FROM log_watches WHERE watched_until < ?;
