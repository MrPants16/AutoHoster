-- name: InsertAuditLog :exec
-- detail must never contain secrets.
INSERT INTO audit_log (user_id, action, site_id, ip, detail, created_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: ListAuditForUser :many
-- One account's own entries, newest first.
SELECT a.id, a.user_id, u.username, a.action, a.site_id, a.ip, a.detail, a.created_at
FROM audit_log a
LEFT JOIN users u ON u.id = a.user_id
WHERE a.user_id = sqlc.arg(user_id)
  AND (sqlc.arg(action_filter) = '' OR a.action = sqlc.arg(action_filter))
ORDER BY a.id DESC
LIMIT ? OFFSET ?;

-- name: ListAuditForAdmin :many
-- An admin's own entries plus every account's account-level events.
SELECT a.id, a.user_id, u.username, a.action, a.site_id, a.ip, a.detail, a.created_at
FROM audit_log a
LEFT JOIN users u ON u.id = a.user_id
WHERE (a.user_id = sqlc.arg(user_id) OR a.action IN (sqlc.slice(account_actions)))
  AND (sqlc.arg(action_filter) = '' OR a.action = sqlc.arg(action_filter))
ORDER BY a.id DESC
LIMIT ? OFFSET ?;
