-- Append-only audit log. The runtime account may only SELECT and INSERT here.
-- No foreign keys, so entries stay after users and sites are deleted.

-- +goose Up
CREATE TABLE audit_log (
    id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    user_id    BIGINT UNSIGNED NULL,
    action     VARCHAR(64)     NOT NULL,  -- login_ok, login_fail, site_stop, ...
    site_id    BIGINT UNSIGNED NULL,
    ip         VARCHAR(45)     NOT NULL,
    detail     JSON            NULL,      -- never contains secrets
    created_at DATETIME(6)     NOT NULL,
    PRIMARY KEY (id),
    KEY idx_audit_time (created_at),
    KEY idx_audit_user (user_id, created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE audit_log;
