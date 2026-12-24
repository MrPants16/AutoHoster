-- name: CreateSite :execlastid
INSERT INTO sites (owner_id, name, folder_name, repo_url, branch, site_type, type_config,
                   host_port, container_port, auto_deploy, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetOwnSite :one
-- The only way to load one site for its owner (authz.LoadOwnSite): a site of
-- another account returns no row, so the handler answers 404 (admins
-- included). Archived sites have no owner, so they never match.
SELECT id, owner_id, name, folder_name, repo_url, branch, site_type, type_config, run_on,
       host_port, data_mount_path, data_size_bytes, stopped_by_admin, container_port,
       health_check_path, auto_deploy, poll_interval_sec, status, status_checked_at,
       started_at, restart_count, deployed_sha, last_deployed_at, created_at, updated_at
FROM sites
WHERE id = ? AND owner_id = ?;

-- name: ListOwnSites :many
SELECT id, name, folder_name, repo_url, site_type, host_port, status, stopped_by_admin,
       last_deployed_at, created_at
FROM sites
WHERE owner_id = ?
ORDER BY name;
