-- name: CreateAuthFlow :exec
INSERT INTO auth_flows (id_hash, kind, user_id, invite_id, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: GetAuthFlow :one
SELECT id_hash, kind, user_id, invite_id, failed_codes, created_at, expires_at
FROM auth_flows
WHERE id_hash = ?;

-- name: AddAuthFlowFailure :exec
UPDATE auth_flows SET failed_codes = failed_codes + 1 WHERE id_hash = ?;

-- name: DeleteAuthFlow :exec
DELETE FROM auth_flows WHERE id_hash = ?;

-- name: DeleteUserAuthFlows :exec
DELETE FROM auth_flows WHERE user_id = ?;

-- name: DeleteExpiredAuthFlows :execrows
DELETE FROM auth_flows WHERE expires_at < ?;
