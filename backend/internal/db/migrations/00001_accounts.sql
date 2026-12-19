-- Accounts: users, admins, invites, sessions and the settings row.
-- All timestamps are UTC (the connection sets time_zone = '+00:00').

-- +goose Up
CREATE TABLE users (
    id                    BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    username              VARCHAR(64)      NOT NULL,
    status                ENUM('setup','active','disabled') NOT NULL DEFAULT 'setup', -- 'setup' until 2FA is confirmed
    password_hash         VARCHAR(255)     NULL,      -- argon2id; NULL only while a reset is pending
    totp_secret           VARBINARY(255)   NULL,      -- encrypted; NULL until 2FA is set up
    reset_token_hash      BINARY(32)       NULL,      -- SHA-256 of the one-time reset link token
    reset_token_expires   DATETIME(6)      NULL,
    invite_id             BIGINT UNSIGNED  NULL,      -- invite used to register
    max_sites             INT UNSIGNED     NOT NULL DEFAULT 0, -- 0 until an admin raises it
    site_creation_blocked BOOLEAN          NOT NULL DEFAULT FALSE, -- admin: may only manage existing sites
    failed_logins         INT UNSIGNED     NOT NULL DEFAULT 0,
    locked_until          DATETIME(6)      NULL,
    last_login_at         DATETIME(6)      NULL,
    created_at            DATETIME(6)      NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_users_username (username),
    UNIQUE KEY uq_users_reset_token (reset_token_hash)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- An account is an admin when it has a row here. Rows are added and removed
-- only by hand in MySQL; AutoHoster's runtime account can only read this table.
-- The foreign key has no ON DELETE action, so an admin's users row can't be
-- deleted (remove the admins row first).
--   Make admin:   INSERT INTO admins (user_id) SELECT id FROM users WHERE username = '…';
--   Remove admin: DELETE FROM admins WHERE user_id = (SELECT id FROM users WHERE username = '…');
CREATE TABLE admins (
    user_id    BIGINT UNSIGNED NOT NULL,
    created_at DATETIME(6)     NOT NULL DEFAULT CURRENT_TIMESTAMP(6), -- in the MySQL session time zone
    PRIMARY KEY (user_id),
    CONSTRAINT fk_admins_user FOREIGN KEY (user_id) REFERENCES users (id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

CREATE TABLE invites (
    id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    token_hash BINARY(32)      NOT NULL,  -- SHA-256; the raw token is only in the link
    label      VARCHAR(100)    NULL,      -- e.g. "for Sam", shown to admins only
    created_by BIGINT UNSIGNED NULL,      -- admin; NULL if created with the CLI or the account is gone
    created_at DATETIME(6)     NOT NULL,
    expires_at DATETIME(6)     NOT NULL,
    used_by    BIGINT UNSIGNED NULL,      -- account that registered with it
    used_at    DATETIME(6)     NULL,
    revoked_at DATETIME(6)     NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_invites_token (token_hash),
    CONSTRAINT fk_invites_created_by FOREIGN KEY (created_by) REFERENCES users (id) ON DELETE SET NULL,
    CONSTRAINT fk_invites_used_by FOREIGN KEY (used_by) REFERENCES users (id) ON DELETE SET NULL
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

ALTER TABLE users
    ADD CONSTRAINT fk_users_invite FOREIGN KEY (invite_id) REFERENCES invites (id) ON DELETE SET NULL;

CREATE TABLE sessions (
    id_hash      BINARY(32)      NOT NULL,  -- SHA-256 of the session token; the raw token is only in the cookie
    user_id      BIGINT UNSIGNED NOT NULL,
    csrf_token   BINARY(32)      NOT NULL,
    ip           VARCHAR(45)     NOT NULL,
    user_agent   VARCHAR(255)    NOT NULL,
    created_at   DATETIME(6)     NOT NULL,
    last_seen_at DATETIME(6)     NOT NULL,
    PRIMARY KEY (id_hash),
    CONSTRAINT fk_sessions_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- Single row (id = 1), created the first time an admin saves the port range.
CREATE TABLE settings (
    id               TINYINT UNSIGNED  NOT NULL,
    port_range_start SMALLINT UNSIGNED NOT NULL,
    port_range_end   SMALLINT UNSIGNED NOT NULL,
    updated_at       DATETIME(6)       NOT NULL,
    updated_by       BIGINT UNSIGNED   NULL,
    PRIMARY KEY (id),
    CONSTRAINT fk_settings_updated_by FOREIGN KEY (updated_by) REFERENCES users (id) ON DELETE SET NULL,
    CONSTRAINT chk_settings_single_row CHECK (id = 1),
    CONSTRAINT chk_settings_port_range CHECK (port_range_start >= 1024 AND port_range_start <= port_range_end)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE settings;
DROP TABLE sessions;
ALTER TABLE users DROP FOREIGN KEY fk_users_invite;
DROP TABLE invites;
DROP TABLE admins;
DROP TABLE users;
