-- Automatic deploys (ROADMAP Phase 2): a site's secrets, deploy key drafts,
-- webhook deliveries, polling and the admin's limits. Encrypted columns are
-- opened with internal/sitesecrets.

-- name: GetOwnSiteSecrets :one
SELECT deploy_key, webhook_secret, env_vars FROM sites
WHERE id = ? AND owner_id = ? AND archived_at IS NULL;

-- name: LockOwnSiteEnv :one
SELECT env_vars FROM sites
WHERE id = ? AND owner_id = ? AND archived_at IS NULL FOR UPDATE;

-- name: SetOwnSiteEnv :execrows
UPDATE sites SET env_vars = sqlc.narg(env_vars), updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND archived_at IS NULL;

-- name: SetOwnSiteWebhookSecret :execrows
UPDATE sites SET webhook_secret = sqlc.arg(webhook_secret), webhook_at = NULL, updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND archived_at IS NULL AND repo_url IS NOT NULL;

-- name: SetOwnSiteDeployKey :execrows
UPDATE sites SET deploy_key = sqlc.arg(deploy_key), deploy_key_public = sqlc.arg(deploy_key_public), updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND archived_at IS NULL AND repo_url IS NOT NULL;

-- name: CreateDeployKeyDraft :exec
INSERT INTO deploy_key_drafts (id, user_id, private_key, public_key, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: GetDeployKeyDraft :one
-- Only for the account that made it, and only until it expires.
SELECT id, private_key, public_key FROM deploy_key_drafts
WHERE id = ? AND user_id = ? AND expires_at > ?;

-- name: DeleteDeployKeyDraft :exec
DELETE FROM deploy_key_drafts WHERE id = ? AND user_id = ?;

-- name: DeleteExpiredDeployKeyDrafts :execrows
DELETE FROM deploy_key_drafts WHERE expires_at <= ?;

-- name: GetSiteForWebhook :one
SELECT id, repo_url, webhook_secret FROM sites
WHERE id = ? AND archived_at IS NULL;

-- name: LockSiteForAutoDeploy :one
-- Locks a site while a webhook or the poller decides to deploy it.
SELECT id, branch, auto_deploy, status, deployed_sha, seen_sha FROM sites
WHERE id = ? AND archived_at IS NULL AND repo_url IS NOT NULL FOR UPDATE;

-- name: SetSiteWebhookAt :exec
UPDATE sites SET webhook_at = sqlc.arg(now) WHERE id = sqlc.arg(id);

-- name: PendingDeployExists :one
-- A deploy that hasn't started yet will fetch the newest commit anyway, so
-- a second one isn't needed.
SELECT EXISTS (SELECT 1 FROM jobs WHERE site_id = ? AND status = 'pending' AND action = 'deploy');

-- name: ListSitesToPoll :many
-- Sites due for a poll: automatic deploys on, not stopped, no job waiting.
SELECT s.id, s.repo_url, s.branch, s.deploy_key, s.deployed_sha, s.seen_sha
FROM sites s
WHERE s.auto_deploy AND s.poll_interval_sec IS NOT NULL AND s.repo_url IS NOT NULL
  AND s.archived_at IS NULL AND s.status <> 'stopped'
  AND (s.polled_at IS NULL OR TIMESTAMPDIFF(SECOND, s.polled_at, sqlc.arg(now)) >= s.poll_interval_sec)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.site_id = s.id AND j.status IN ('pending', 'running'))
ORDER BY s.polled_at, s.id
LIMIT ?;

-- name: SetSitePolled :exec
UPDATE sites SET polled_at = sqlc.arg(now), poll_error = sqlc.narg(poll_error) WHERE id = sqlc.arg(id);

-- name: SetSiteSeen :exec
-- A deploy checked this commit out: the poller won't try it again by
-- itself, whether the deploy works or not.
UPDATE sites SET seen_sha = sqlc.arg(seen_sha) WHERE id = sqlc.arg(id);

-- name: GetLimitSettings :one
SELECT l.cpu_milli, l.memory_mib, l.pids, l.data_warn_mib, l.updated_at, u.username AS updated_by_name
FROM limit_settings l
LEFT JOIN users u ON u.id = l.updated_by
WHERE l.id = 1;

-- name: SaveLimitSettings :exec
INSERT INTO limit_settings (id, cpu_milli, memory_mib, pids, data_warn_mib, updated_at, updated_by)
VALUES (1, sqlc.arg(cpu_milli), sqlc.arg(memory_mib), sqlc.arg(pids), sqlc.arg(data_warn_mib), sqlc.arg(updated_at), sqlc.arg(updated_by))
ON DUPLICATE KEY UPDATE cpu_milli = VALUES(cpu_milli), memory_mib = VALUES(memory_mib), pids = VALUES(pids),
                        data_warn_mib = VALUES(data_warn_mib), updated_at = VALUES(updated_at), updated_by = VALUES(updated_by);

-- name: KeepDeployedAsSeen :exec
-- Before a rollback: the commit that ran until now counts as tried, so the
-- poller doesn't deploy it again right away.
UPDATE sites SET seen_sha = COALESCE(seen_sha, deployed_sha) WHERE id = ?;
