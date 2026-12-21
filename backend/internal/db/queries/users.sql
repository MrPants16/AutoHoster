-- name: CreateUser :execlastid
-- New accounts always start with max_sites = 0. Admin rights can't be set
-- here: they are a row in the admins table, which this account can't write.
INSERT INTO users (username, status, password_hash, pending_totp_secret, invite_id, created_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: GetUserByID :one
SELECT id, username, status, password_hash, totp_secret, totp_last_step, pending_totp_secret,
       reset_token_hash, reset_token_expires, max_sites, site_creation_blocked,
       failed_logins, locked_until, last_login_at, created_at,
       CAST(EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id) AS UNSIGNED) AS is_admin
FROM users
WHERE id = ?;

-- name: GetUserByUsername :one
SELECT id, username, status, password_hash, totp_secret, totp_last_step, pending_totp_secret,
       reset_token_hash, reset_token_expires, max_sites, site_creation_blocked,
       failed_logins, locked_until, last_login_at, created_at,
       CAST(EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id) AS UNSIGNED) AS is_admin
FROM users
WHERE username = ?;

-- name: GetUserByResetTokenHash :one
SELECT id, username, status, reset_token_expires
FROM users
WHERE reset_token_hash = ?;

-- name: UsernameExists :one
SELECT CAST(EXISTS (SELECT 1 FROM users WHERE username = ?) AS UNSIGNED) AS taken;

-- name: IsAdmin :one
SELECT CAST(EXISTS (SELECT 1 FROM admins WHERE user_id = ?) AS UNSIGNED) AS is_admin;

-- name: RecordLoginFailure :exec
UPDATE users SET failed_logins = failed_logins + 1, locked_until = ? WHERE id = ?;

-- name: RecordLoginSuccess :exec
UPDATE users SET failed_logins = 0, locked_until = NULL, last_login_at = ? WHERE id = ?;

-- name: UseTOTPStep :execrows
-- Replay protection in one atomic statement: of two requests with the same
-- code, only the first changes a row.
UPDATE users SET totp_last_step = sqlc.arg(step) WHERE id = sqlc.arg(id) AND totp_last_step < sqlc.arg(step);

-- name: SetPasswordHash :exec
UPDATE users SET password_hash = ? WHERE id = ?;

-- name: SetPendingTOTPSecret :exec
UPDATE users SET pending_totp_secret = ? WHERE id = ?;

-- name: ActivateTOTPSecret :execrows
-- The new secret replaces the old one; the step of the confirming code
-- counts as used.
UPDATE users SET totp_secret = ?, pending_totp_secret = NULL, totp_last_step = ?
WHERE id = ? AND pending_totp_secret IS NOT NULL;

-- name: ActivateUser :execrows
UPDATE users SET status = 'active' WHERE id = ? AND status = 'setup';

-- name: StartReset :execrows
-- Clears the password and 2FA and stores the reset link's hash. The account
-- can't log in until the reset is finished.
UPDATE users
SET password_hash = NULL, totp_secret = NULL, pending_totp_secret = NULL, totp_last_step = 0,
    reset_token_hash = ?, reset_token_expires = ?, failed_logins = 0, locked_until = NULL
WHERE id = ? AND status <> 'setup';

-- name: FinishReset :execrows
UPDATE users SET reset_token_hash = NULL, reset_token_expires = NULL
WHERE id = ? AND reset_token_hash IS NOT NULL;

-- name: DeleteUnfinishedSignup :exec
DELETE FROM users WHERE id = ? AND status = 'setup';

-- name: DeleteUnfinishedSignups :execrows
-- Sign-ups whose 2FA setup was never finished. Their invite stays usable.
DELETE FROM users
WHERE users.status = 'setup' AND users.created_at < ?
  AND NOT EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id);

-- name: DeleteUser :execrows
-- Fails with a foreign key error for admins and for users that still own sites.
DELETE FROM users WHERE id = ?;
