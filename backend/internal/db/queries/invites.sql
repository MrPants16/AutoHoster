-- name: CreateInvite :execlastid
INSERT INTO invites (token_hash, label, created_by, created_at, expires_at)
VALUES (?, ?, ?, ?, ?);

-- name: GetInviteByTokenHash :one
SELECT id, token_hash, label, created_by, created_at, expires_at, used_by, used_at, revoked_at
FROM invites
WHERE token_hash = ?;

-- name: UseInvite :execrows
-- Only one account can use an invite: of two sign-ups racing for it, only
-- the first changes a row.
UPDATE invites SET used_by = sqlc.arg(used_by), used_at = sqlc.arg(used_at)
WHERE id = sqlc.arg(id) AND used_at IS NULL AND revoked_at IS NULL AND expires_at > sqlc.arg(not_expired_at);
