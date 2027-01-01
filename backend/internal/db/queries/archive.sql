-- Account deletion and the archive (Step 14, PLANNING.md §4.5).

-- name: LockAccountForDelete :one
-- An account an admin may delete: finished sign-up, not an admin. Locked,
-- so a site can't be created for it while it is being deleted (the create
-- transaction locks the same row).
SELECT u.id, u.username FROM users u
WHERE u.id = ? AND u.status <> 'setup'
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = u.id)
FOR UPDATE;

-- name: LockSitesOfOwner :many
-- The account's sites, locked, to archive them.
SELECT id FROM sites
WHERE owner_id = ? AND archived_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: ListArchivedSites :many
-- The Archived sites page: only name, former owner, type and date
-- (PLANNING.md §4.5). One more than a page is read to know if there is
-- a next one.
SELECT id, name, archived_owner, site_type, archived_at
FROM sites
WHERE archived_at IS NOT NULL
ORDER BY archived_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: LockArchivedSite :one
SELECT id, name, archived_owner FROM sites
WHERE id = ? AND archived_at IS NOT NULL
FOR UPDATE;

-- name: LockTransferTarget :one
-- The account an archived site is given to, locked like the creator of a
-- new site (limit check).
SELECT u.id, u.username, u.status, u.max_sites, u.site_creation_blocked,
       EXISTS (SELECT 1 FROM admins a WHERE a.user_id = u.id) AS is_admin
FROM users u
WHERE u.username = ? AND u.status <> 'setup'
FOR UPDATE;

-- name: DeleteJobsForSite :exec
DELETE FROM jobs WHERE site_id = ?;

-- name: DeleteDeploymentsForSite :exec
-- Their build logs go with them (ON DELETE CASCADE).
DELETE FROM deployments WHERE site_id = ?;

-- name: DeleteMetricsForSite :exec
DELETE FROM site_metrics WHERE site_id = ?;

-- name: DeleteLogWatchForSite :exec
DELETE FROM log_watches WHERE site_id = ?;

-- name: TransferArchivedSite :execrows
-- Gives an archived site to an account: a new port, stopped, never
-- deployed for its new owner (the former owner's images were removed and
-- their history deleted), every runtime number cleared. The former owner's
-- secrets (env vars, deploy key, webhook secret) never go with it.
UPDATE sites
SET owner_id = sqlc.arg(owner_id), archived_at = NULL, archived_owner = NULL,
    host_port = sqlc.arg(host_port), status = 'stopped', stopped_by_admin = FALSE,
    status_checked_at = NULL, container_id = NULL, started_at = NULL, restart_count = 0,
    deployed_sha = NULL, last_deployed_at = NULL, seen_sha = NULL,
    env_vars = NULL, deploy_key = NULL, deploy_key_public = NULL, webhook_secret = NULL, webhook_at = NULL,
    poll_interval_sec = NULL, polled_at = NULL, poll_error = NULL,
    cpu_percent = NULL, cpu_limit_percent = NULL, mem_bytes = NULL, mem_limit = NULL,
    net_rx_gbps = NULL, net_tx_gbps = NULL, health_ms = NULL, metrics_at = NULL,
    updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND archived_at IS NOT NULL;
