-- Monitoring (ROADMAP Step 13, PLANNING.md §4.5):
--   * the newest usage numbers on the site row, so the site list and the
--     admin usage table read one row per site;
--   * the live container log. The executor follows a container's output
--     only while its owner has the site page open (log_watches) and writes
--     it to container_logs; `serve` relays it and never talks to Docker.
--     Lines are deleted a few minutes after nobody watches (PLANNING.md §7).

-- +goose Up
ALTER TABLE sites
    ADD COLUMN cpu_percent       FLOAT           NULL AFTER restart_count,
    ADD COLUMN cpu_limit_percent FLOAT           NULL AFTER cpu_percent,
    ADD COLUMN mem_bytes         BIGINT UNSIGNED NULL AFTER cpu_limit_percent,
    ADD COLUMN mem_limit         BIGINT UNSIGNED NULL AFTER mem_bytes,
    ADD COLUMN net_rx_gbps       DOUBLE          NULL AFTER mem_limit,
    ADD COLUMN net_tx_gbps       DOUBLE          NULL AFTER net_rx_gbps,
    ADD COLUMN health_ms         INT UNSIGNED    NULL AFTER net_tx_gbps,
    ADD COLUMN metrics_at        DATETIME(6)     NULL AFTER health_ms;

-- The retention cleanup deletes by time across all sites.
ALTER TABLE site_metrics ADD KEY idx_site_metrics_sampled (sampled_at);

CREATE TABLE log_watches (
    site_id       BIGINT UNSIGNED NOT NULL,
    watched_until DATETIME(6)     NOT NULL,
    PRIMARY KEY (site_id),
    KEY idx_log_watches_until (watched_until),
    CONSTRAINT fk_log_watches_site FOREIGN KEY (site_id) REFERENCES sites (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

CREATE TABLE container_logs (
    id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    site_id    BIGINT UNSIGNED NOT NULL,
    stream     ENUM('stdout','stderr','system') NOT NULL,
    line       TEXT            NOT NULL,
    logged_at  DATETIME(6)     NOT NULL,
    created_at DATETIME(6)     NOT NULL,
    PRIMARY KEY (id),
    KEY idx_container_logs_site (site_id, id),
    KEY idx_container_logs_created (created_at),
    CONSTRAINT fk_container_logs_site FOREIGN KEY (site_id) REFERENCES sites (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE container_logs;
DROP TABLE log_watches;
ALTER TABLE site_metrics DROP KEY idx_site_metrics_sampled;
ALTER TABLE sites
    DROP COLUMN metrics_at,
    DROP COLUMN health_ms,
    DROP COLUMN net_tx_gbps,
    DROP COLUMN net_rx_gbps,
    DROP COLUMN mem_limit,
    DROP COLUMN mem_bytes,
    DROP COLUMN cpu_limit_percent,
    DROP COLUMN cpu_percent;
