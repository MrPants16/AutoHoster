-- Site reads and status writes of the executor. The executor acts for
-- every account; the web server never uses these to show a site.

-- name: GetSiteForExecutor :one
SELECT id, owner_id, name, folder_name, repo_url, branch, site_type, type_config, host_port,
       data_mount_path, container_port, health_check_path, status, stopped_by_admin, container_id,
       deployed_sha, archived_at, deploy_key, env_vars
FROM sites WHERE id = ?;

-- name: SetSiteStatus :exec
-- MySQL assigns left to right, so status_checked_at gets the new updated_at.
UPDATE sites SET status = sqlc.arg(status), updated_at = sqlc.arg(now), status_checked_at = updated_at
WHERE id = sqlc.arg(id) AND archived_at IS NULL;

-- name: SetSiteRunning :exec
-- A container was (re)created or started and answered its health check.
UPDATE sites SET status = 'up', container_id = sqlc.arg(container_id), started_at = sqlc.arg(started_at),
                 updated_at = sqlc.arg(now), status_checked_at = updated_at
WHERE id = sqlc.arg(id) AND archived_at IS NULL;

-- name: SetSiteDeployed :exec
UPDATE sites SET deployed_sha = sqlc.narg(deployed_sha), last_deployed_at = sqlc.arg(now), restart_count = 0
WHERE id = sqlc.arg(id);

-- name: SetSiteStopped :exec
UPDATE sites SET status = 'stopped', started_at = NULL, updated_at = sqlc.arg(now), status_checked_at = updated_at
WHERE id = sqlc.arg(id) AND archived_at IS NULL;

-- name: GetArchivedSite :one
-- An archived site, for the 'remove' job (GetSiteForExecutor skips them).
SELECT id FROM sites WHERE id = ? AND archived_at IS NOT NULL;
