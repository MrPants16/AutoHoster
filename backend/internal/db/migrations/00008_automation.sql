-- +goose Up
-- Automatic deploys (ROADMAP Phase 2): deploy keys, webhooks, polling, and
-- the admin's resource limits.

ALTER TABLE sites
    ADD COLUMN deploy_key_public VARCHAR(255) NULL AFTER deploy_key,     -- public half, shown to the owner
    ADD COLUMN seen_sha          CHAR(40)     NULL AFTER deployed_sha,   -- newest commit a deploy tried; the poller skips it
    ADD COLUMN polled_at         DATETIME(6)  NULL AFTER poll_interval_sec,
    ADD COLUMN poll_error        VARCHAR(255) NULL AFTER polled_at,      -- why the last poll failed, NULL = it worked
    ADD COLUMN webhook_at        DATETIME(6)  NULL AFTER webhook_secret; -- last correctly signed delivery

-- Sites that asked for automatic deploys get them now: every 5 minutes.
UPDATE sites SET poll_interval_sec = 300
WHERE auto_deploy AND repo_url IS NOT NULL AND poll_interval_sec IS NULL AND archived_at IS NULL;

-- A deploy key made on the "Host a site" form, before its site exists.
CREATE TABLE deploy_key_drafts (
    id          CHAR(32)        NOT NULL,      -- random, in the form
    user_id     BIGINT UNSIGNED NOT NULL,
    private_key VARBINARY(4096) NOT NULL,      -- encrypted
    public_key  VARCHAR(255)    NOT NULL,
    created_at  DATETIME(6)     NOT NULL,
    expires_at  DATETIME(6)     NOT NULL,
    PRIMARY KEY (id),
    KEY idx_deploy_key_drafts_expires (expires_at),
    CONSTRAINT fk_deploy_key_drafts_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- The admin's limits for every site container; no row = the .env values.
CREATE TABLE limit_settings (
    id            TINYINT UNSIGNED NOT NULL,
    cpu_milli     INT UNSIGNED     NOT NULL,   -- 1000 = one core
    memory_mib    INT UNSIGNED     NOT NULL,
    pids          INT UNSIGNED     NOT NULL,
    data_warn_mib INT UNSIGNED     NOT NULL,   -- 0 = no warning
    updated_at    DATETIME(6)      NOT NULL,
    updated_by    BIGINT UNSIGNED  NULL,
    PRIMARY KEY (id),
    CONSTRAINT fk_limit_settings_updated_by FOREIGN KEY (updated_by) REFERENCES users (id) ON DELETE SET NULL,
    CONSTRAINT chk_limit_settings_single_row CHECK (id = 1),
    CONSTRAINT chk_limit_settings_ranges CHECK (cpu_milli BETWEEN 100 AND 16000 AND memory_mib BETWEEN 64 AND 65536 AND pids BETWEEN 32 AND 4096)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE limit_settings;
DROP TABLE deploy_key_drafts;
ALTER TABLE sites
    DROP COLUMN webhook_at,
    DROP COLUMN poll_error,
    DROP COLUMN polled_at,
    DROP COLUMN seen_sha,
    DROP COLUMN deploy_key_public;
