-- Queries of the admin pages (Accounts, user profiles). Every query that
-- changes an account refuses admin accounts in SQL as well: admins are
-- managed only in MySQL (PLANNING.md §4.5).

-- name: ListInvites :many
-- The newest invites with the names of their creator and user.
SELECT i.id, i.label, i.created_at, i.expires_at, i.used_at, i.revoked_at,
       creator.username AS created_by_name, invitee.username AS used_by_name
FROM invites i
LEFT JOIN users creator ON creator.id = i.created_by
LEFT JOIN users invitee ON invitee.id = i.used_by
ORDER BY i.id DESC
LIMIT ?;

-- name: GetInviteByID :one
SELECT id, used_at, revoked_at FROM invites WHERE id = ?;

-- name: RevokeInvite :execrows
UPDATE invites SET revoked_at = sqlc.arg(revoked_at)
WHERE id = sqlc.arg(id) AND used_at IS NULL AND revoked_at IS NULL;

-- name: ListAccounts :many
-- Accounts for the Accounts page; sign-ups that never finished 2FA are left
-- out. filter: 'all', 'waiting' (active, site limit 0) or 'disabled'.
SELECT u.id, u.username, u.status, u.max_sites, u.site_creation_blocked, u.created_at, u.last_login_at,
       EXISTS (SELECT 1 FROM admins a WHERE a.user_id = u.id) AS is_admin,
       (SELECT COUNT(*) FROM sites s WHERE s.owner_id = u.id) AS site_count
FROM users u
WHERE u.status <> 'setup'
  AND (sqlc.arg(filter) = 'all'
       OR (sqlc.arg(filter) = 'waiting' AND u.status = 'active' AND u.max_sites = 0
           AND NOT EXISTS (SELECT 1 FROM admins a2 WHERE a2.user_id = u.id))
       OR (sqlc.arg(filter) = 'disabled' AND u.status = 'disabled'))
ORDER BY u.username;

-- name: GetAccountProfile :one
SELECT u.id, u.username, u.status, u.max_sites, u.site_creation_blocked, u.created_at, u.last_login_at,
       u.totp_secret IS NOT NULL AS totp_enabled,
       u.reset_token_hash IS NOT NULL AS reset_pending,
       EXISTS (SELECT 1 FROM admins a WHERE a.user_id = u.id) AS is_admin,
       (SELECT COUNT(*) FROM sites s WHERE s.owner_id = u.id) AS site_count
FROM users u
WHERE u.id = ? AND u.status <> 'setup';

-- name: SetSiteLimit :execrows
UPDATE users SET max_sites = sqlc.arg(max_sites)
WHERE id = sqlc.arg(id) AND status <> 'setup'
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id);

-- name: SetSiteCreationBlocked :execrows
UPDATE users SET site_creation_blocked = sqlc.arg(blocked)
WHERE id = sqlc.arg(id) AND status <> 'setup'
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id);

-- name: DisableUser :execrows
UPDATE users SET status = 'disabled'
WHERE id = ? AND status = 'active'
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id);

-- name: EnableUser :execrows
UPDATE users SET status = 'active', failed_logins = 0, locked_until = NULL
WHERE id = ? AND status = 'disabled'
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id);

-- name: ListSiteUsageForOwner :many
-- What an admin may see of another account's sites: name, port, status and
-- usage numbers. Nothing else (no folder, repo, settings or secrets), so a
-- template can't show more by mistake.
SELECT id, name, host_port, status, data_size_bytes, started_at, restart_count, stopped_by_admin,
       cpu_percent, cpu_limit_percent, mem_bytes, mem_limit, net_rx_gbps, net_tx_gbps, metrics_at
FROM sites
WHERE owner_id = ? AND archived_at IS NULL
ORDER BY name;

-- name: GetSiteUsageForOwner :one
-- One row of the usage table (after an admin's Start / Stop / Restart).
SELECT id, name, host_port, status, data_size_bytes, started_at, restart_count, stopped_by_admin,
       cpu_percent, cpu_limit_percent, mem_bytes, mem_limit, net_rx_gbps, net_tx_gbps, metrics_at
FROM sites
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND archived_at IS NULL;

-- name: LockSiteForAdminControl :one
-- loadSiteForAdminControl (PLANNING.md §5): a site of a user (never of an
-- admin, who are managed in MySQL) that an admin may start, stop or
-- restart. Only the name is read, for the audit log.
SELECT s.id, s.name, u.username
FROM sites s
JOIN users u ON u.id = s.owner_id
WHERE s.id = sqlc.arg(id) AND s.owner_id = sqlc.arg(owner_id) AND s.archived_at IS NULL
  AND u.status <> 'setup'
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = s.owner_id)
FOR UPDATE;
