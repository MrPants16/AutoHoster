-- name: CreateSession :exec
INSERT INTO sessions (id_hash, public_id, user_id, ip, user_agent, created_at, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetSessionUser :one
-- The session and its account. Admin rights are read here on every request,
-- never kept in the session.
SELECT s.id_hash, s.public_id, s.user_id, s.created_at, s.last_seen_at, s.reauth_at,
       u.username, u.status, u.max_sites, u.site_creation_blocked,
       CAST(EXISTS (SELECT 1 FROM admins a WHERE a.user_id = u.id) AS UNSIGNED) AS is_admin
FROM sessions s
JOIN users u ON u.id = s.user_id
WHERE s.id_hash = ?;

-- name: TouchSession :exec
UPDATE sessions SET last_seen_at = ? WHERE id_hash = ?;

-- name: SetSessionReauth :exec
UPDATE sessions SET reauth_at = ? WHERE id_hash = ?;

-- name: ListUserSessions :many
SELECT id_hash, public_id, ip, user_agent, created_at, last_seen_at
FROM sessions
WHERE user_id = ?
ORDER BY last_seen_at DESC;

-- name: DeleteSession :exec
DELETE FROM sessions WHERE id_hash = ?;

-- name: DeleteSessionByPublicID :execrows
DELETE FROM sessions WHERE public_id = ? AND user_id = ? AND id_hash <> ?;

-- name: DeleteOtherSessions :execrows
DELETE FROM sessions WHERE user_id = ? AND id_hash <> ?;

-- name: DeleteUserSessions :execrows
DELETE FROM sessions WHERE user_id = ?;

-- name: DeleteExpiredSessions :execrows
DELETE FROM sessions WHERE last_seen_at < sqlc.arg(idle_before) OR created_at < sqlc.arg(created_before);
