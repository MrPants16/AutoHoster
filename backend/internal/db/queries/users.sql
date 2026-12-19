-- name: CreateUser :execlastid
-- New accounts always start with max_sites = 0. Admin rights can't be set
-- here: they are a row in the admins table, which this account can't write.
INSERT INTO users (username, status, password_hash, totp_secret, invite_id, created_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: GetUserByID :one
SELECT id, username, status, password_hash, totp_secret, max_sites, site_creation_blocked,
       failed_logins, locked_until, last_login_at, created_at,
       CAST(EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id) AS UNSIGNED) AS is_admin
FROM users
WHERE id = ?;

-- name: GetUserByUsername :one
SELECT id, username, status, password_hash, totp_secret, max_sites, site_creation_blocked,
       failed_logins, locked_until, last_login_at, created_at,
       CAST(EXISTS (SELECT 1 FROM admins a WHERE a.user_id = users.id) AS UNSIGNED) AS is_admin
FROM users
WHERE username = ?;

-- name: IsAdmin :one
SELECT CAST(EXISTS (SELECT 1 FROM admins WHERE user_id = ?) AS UNSIGNED) AS is_admin;

-- name: DeleteUser :execrows
-- Fails with a foreign key error for admins and for users that still own sites.
DELETE FROM users WHERE id = ?;
