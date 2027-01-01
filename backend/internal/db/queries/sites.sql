-- name: CreateSite :execlastid
INSERT INTO sites (owner_id, name, folder_name, repo_url, branch, site_type, type_config,
                   host_port, container_port, health_check_path, data_mount_path, auto_deploy,
                   poll_interval_sec, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOwnSite :one
-- The only way to load one site for its owner (authz.LoadOwnSite): a site of
-- another account returns no row, so the handler answers 404 (admins
-- included). Archived sites have no owner, so they never match.
SELECT id, owner_id, name, folder_name, repo_url, branch, site_type, type_config, run_on,
       host_port, data_mount_path, data_size_bytes, stopped_by_admin, container_port,
       health_check_path, auto_deploy, poll_interval_sec, polled_at, poll_error, webhook_at,
       deploy_key_public, webhook_secret IS NOT NULL AS has_webhook, status, status_checked_at,
       started_at, restart_count, deployed_sha, last_deployed_at, created_at, updated_at,
       cpu_percent, cpu_limit_percent, mem_bytes, mem_limit, net_rx_gbps, net_tx_gbps, health_ms, metrics_at
FROM sites
WHERE id = ? AND owner_id = ? AND archived_at IS NULL;

-- name: ListOwnSites :many
-- The site list (PLANNING.md §4.1): the account's own sites, admins too.
SELECT id, name, folder_name, repo_url, branch, site_type, host_port, status, stopped_by_admin,
       started_at, restart_count, deployed_sha, last_deployed_at, created_at,
       cpu_percent, mem_bytes, net_rx_gbps, net_tx_gbps, metrics_at
FROM sites
WHERE owner_id = ? AND archived_at IS NULL
ORDER BY name;

-- name: LockSiteCreator :one
-- Locks the account row while a site is created, so two forms sent at once
-- can't both pass the site limit.
SELECT max_sites, site_creation_blocked, status FROM users WHERE id = ? FOR UPDATE;

-- name: CountOwnSites :one
SELECT COUNT(*) FROM sites WHERE owner_id = ? AND archived_at IS NULL;

-- name: SiteNameTaken :one
-- Names are unique per owner (archived sites have no owner any more).
SELECT EXISTS(SELECT 1 FROM sites WHERE owner_id = sqlc.arg(owner_id) AND name = sqlc.arg(name) AND id <> sqlc.arg(except_id));

-- name: FolderNameTaken :one
-- Folder names are unique for good: an archived site keeps its folder.
SELECT EXISTS(SELECT 1 FROM sites WHERE folder_name = ?);

-- name: UpdateOwnSite :execrows
UPDATE sites
SET name = sqlc.arg(name), repo_url = sqlc.narg(repo_url), branch = sqlc.narg(branch),
    site_type = sqlc.arg(site_type), type_config = sqlc.arg(type_config),
    host_port = sqlc.arg(host_port), container_port = sqlc.narg(container_port),
    health_check_path = sqlc.arg(health_check_path), data_mount_path = sqlc.arg(data_mount_path),
    auto_deploy = sqlc.arg(auto_deploy), poll_interval_sec = sqlc.narg(poll_interval_sec),
    poll_error = NULL, updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND archived_at IS NULL;

-- name: ArchiveOwnSite :execrows
-- An owner deleting a site archives it, like the sites of a deleted account
-- (PLANNING.md §11): no owner, no port, files and data stay. The executor
-- then removes its container (job 'remove').
UPDATE sites
SET archived_at = sqlc.arg(now), archived_owner = sqlc.arg(owner_name), owner_id = NULL,
    host_port = NULL, status = 'archived', auto_deploy = FALSE, updated_at = archived_at
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND archived_at IS NULL;

-- name: SetStoppedByAdmin :exec
-- Set by an admin's Stop, cleared by any Start or Restart (owner or admin).
UPDATE sites SET stopped_by_admin = sqlc.arg(stopped_by_admin), updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id);

-- name: ListSiteActivity :many
-- One site's entries in its owner's audit log, newest first: what the owner
-- did, and what an admin did to the site (ip 'admin', never the admin's
-- name or address, which are only in the admin's own log).
SELECT id, action, ip, detail, created_at
FROM audit_log
WHERE site_id = sqlc.arg(site_id) AND user_id = sqlc.arg(owner_id)
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: LockOwnSite :one
-- Locks a site row while a job is queued for it, so two clicks can't both
-- pass the "no job is waiting" check.
SELECT id FROM sites WHERE id = ? AND owner_id = ? AND archived_at IS NULL FOR UPDATE;

-- name: ListSiteMetricBuckets :many
-- One site's samples since a time, averaged (memory: the highest) per
-- bucket of bucket_seconds, for the usage sparklines.
SELECT CAST(FLOOR(UNIX_TIMESTAMP(sampled_at) / CAST(sqlc.arg(bucket_seconds) AS UNSIGNED)) AS SIGNED) AS bucket,
       CAST(AVG(cpu_percent) AS DOUBLE) AS cpu_percent,
       CAST(MAX(mem_bytes) AS UNSIGNED) AS mem_bytes,
       CAST(AVG(net_rx_gbps) AS DOUBLE) AS net_rx_gbps,
       CAST(AVG(net_tx_gbps) AS DOUBLE) AS net_tx_gbps
FROM site_metrics
WHERE site_id = sqlc.arg(site_id) AND sampled_at >= sqlc.arg(since)
GROUP BY bucket
ORDER BY bucket;

-- name: WatchContainerLog :exec
-- The owner has the live log open: the executor follows the container's
-- output until watched_until (refreshed while the stream runs).
INSERT INTO log_watches (site_id, watched_until) VALUES (sqlc.arg(site_id), sqlc.arg(watched_until))
ON DUPLICATE KEY UPDATE watched_until = GREATEST(watched_until, VALUES(watched_until));

-- name: ListNewestContainerLogs :many
-- The newest lines after a given id, newest first (the stream reverses them).
SELECT id, stream, line, logged_at FROM container_logs
WHERE site_id = sqlc.arg(site_id) AND id > sqlc.arg(after_id)
ORDER BY id DESC LIMIT ?;

-- name: ListContainerLogs :many
SELECT id, stream, line, logged_at FROM container_logs
WHERE site_id = sqlc.arg(site_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT ?;
