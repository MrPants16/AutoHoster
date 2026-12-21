-- Authentication (ROADMAP Step 5): TOTP replay protection, 2FA re-enrolment,
-- half-finished logins / sign-ups / resets, and session details.

-- +goose Up
ALTER TABLE users
    ADD COLUMN totp_last_step      BIGINT         NOT NULL DEFAULT 0 AFTER totp_secret, -- last TOTP time step used; older or equal codes are refused (replay protection)
    ADD COLUMN pending_totp_secret VARBINARY(255) NULL AFTER totp_last_step;             -- encrypted; a new 2FA secret waiting for its first correct code

ALTER TABLE sessions
    DROP COLUMN csrf_token,                                  -- CSRF tokens are derived: HMAC of the CSRF cookie and the session
    ADD COLUMN public_id CHAR(22) NOT NULL AFTER id_hash,    -- random ID for "end this session"; never the token
    ADD COLUMN reauth_at DATETIME(6) NULL AFTER last_seen_at, -- last re-authentication (password or 2FA code)
    ADD UNIQUE KEY uq_sessions_public_id (public_id);

-- Half-finished authentication: the password step of a login, a sign-up
-- waiting for its 2FA setup, a reset waiting for its new 2FA. The raw token
-- is only in the __Host-flow cookie.
CREATE TABLE auth_flows (
    id_hash      BINARY(32)                        NOT NULL, -- SHA-256 of the flow token
    kind         ENUM('login','register','reset')  NOT NULL,
    user_id      BIGINT UNSIGNED                   NOT NULL,
    invite_id    BIGINT UNSIGNED                   NULL,     -- register: the invite used up on success
    failed_codes INT UNSIGNED                      NOT NULL DEFAULT 0,
    created_at   DATETIME(6)                       NOT NULL,
    expires_at   DATETIME(6)                       NOT NULL,
    PRIMARY KEY (id_hash),
    KEY idx_auth_flows_expires (expires_at),
    CONSTRAINT fk_auth_flows_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_auth_flows_invite FOREIGN KEY (invite_id) REFERENCES invites (id) ON DELETE CASCADE,
    CONSTRAINT chk_auth_flows_invite CHECK ((kind = 'register') = (invite_id IS NOT NULL))
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE auth_flows;
ALTER TABLE sessions
    DROP KEY uq_sessions_public_id,
    DROP COLUMN reauth_at,
    DROP COLUMN public_id,
    ADD COLUMN csrf_token BINARY(32) NOT NULL AFTER user_id;
ALTER TABLE users
    DROP COLUMN pending_totp_secret,
    DROP COLUMN totp_last_step;
