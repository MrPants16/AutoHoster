-- name: CreateInvite :execlastid
INSERT INTO invites (token_hash, label, created_by, created_at, expires_at)
VALUES (?, ?, ?, ?, ?);

-- name: GetInviteByTokenHash :one
SELECT id, token_hash, label, created_by, created_at, expires_at, used_by, used_at, revoked_at
FROM invites
WHERE token_hash = ?;
