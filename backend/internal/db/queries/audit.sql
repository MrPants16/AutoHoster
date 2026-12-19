-- name: InsertAuditLog :exec
-- detail must never contain secrets.
INSERT INTO audit_log (user_id, action, site_id, ip, detail, created_at)
VALUES (?, ?, ?, ?, ?, ?);
