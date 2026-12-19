-- Sites and everything that belongs to one: deployments, jobs, build logs, metrics.

-- +goose Up
CREATE TABLE sites (
    id                BIGINT UNSIGNED   NOT NULL AUTO_INCREMENT,
    owner_id          BIGINT UNSIGNED   NULL,      -- NULL only when archived (owner account deleted)
    archived_at       DATETIME(6)       NULL,
    archived_owner    VARCHAR(64)       NULL,      -- former owner's username, for the Archived sites page
    name              VARCHAR(128)      NOT NULL,  -- unique per owner
    folder_name       VARCHAR(63)       NOT NULL,  -- SITES_ROOT/<folder_name>
    repo_url          VARCHAR(512)      NULL,      -- NULL = no repo: uploaded files, never auto-updates
    branch            VARCHAR(255)      NULL,      -- NULL when there is no repo
    site_type         ENUM('static','python_gunicorn','python_uvicorn','nodejs',
                           'php','custom_dockerfile','compose') NOT NULL,
    type_config       JSON              NOT NULL,  -- per-type settings: versions, app entry, commands, web root
    run_on            ENUM('docker','systemd','pm2') NOT NULL DEFAULT 'docker',
    host_port         SMALLINT UNSIGNED NULL,      -- from the port range; NULL when archived
    data_mount_path   VARCHAR(255)      NOT NULL DEFAULT '/data',
    data_size_bytes   BIGINT UNSIGNED   NULL,      -- measured by the monitor
    stopped_by_admin  BOOLEAN           NOT NULL DEFAULT FALSE,
    container_port    SMALLINT UNSIGNED NULL,      -- port the app listens on inside its container
    health_check_path VARCHAR(255)      NOT NULL DEFAULT '/',
    deploy_key        VARBINARY(4096)   NULL,      -- encrypted SSH private key
    webhook_secret    VARBINARY(255)    NULL,      -- encrypted
    env_vars          BLOB              NULL,      -- encrypted JSON
    auto_deploy       BOOLEAN           NOT NULL DEFAULT FALSE,
    poll_interval_sec INT UNSIGNED      NULL,      -- NULL = webhook only
    status            ENUM('unknown','up','down','deploying','stopped','archived') NOT NULL DEFAULT 'unknown',
    status_checked_at DATETIME(6)       NULL,
    container_id      VARCHAR(64)       NULL,
    started_at        DATETIME(6)       NULL,      -- for uptime
    restart_count     INT UNSIGNED      NOT NULL DEFAULT 0,
    deployed_sha      CHAR(40)          NULL,
    last_deployed_at  DATETIME(6)       NULL,
    created_at        DATETIME(6)       NOT NULL,
    updated_at        DATETIME(6)       NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_sites_owner_name (owner_id, name),
    UNIQUE KEY uq_sites_folder (folder_name),
    UNIQUE KEY uq_sites_host_port (host_port),
    -- No ON DELETE: sites are archived (owner_id = NULL) before their owner is deleted.
    CONSTRAINT fk_sites_owner FOREIGN KEY (owner_id) REFERENCES users (id),
    CONSTRAINT chk_sites_owner_or_archived CHECK (owner_id IS NOT NULL OR archived_at IS NOT NULL),
    -- Same rule as the form; also stops any path tricks reaching the folder name.
    CONSTRAINT chk_sites_folder_name CHECK (REGEXP_LIKE(folder_name, '^[a-z0-9][a-z0-9-]{0,62}$', 'c')),
    CONSTRAINT chk_sites_repo_branch CHECK ((repo_url IS NULL) = (branch IS NULL)),
    CONSTRAINT chk_sites_auto_deploy_needs_repo CHECK (repo_url IS NOT NULL OR auto_deploy = FALSE),
    CONSTRAINT chk_sites_host_port CHECK (host_port IS NULL OR host_port >= 1024)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

CREATE TABLE deployments (
    id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    site_id      BIGINT UNSIGNED NOT NULL,
    commit_sha   CHAR(40)        NULL,   -- NULL for sites without a repo
    commit_msg   VARCHAR(255)    NULL,
    trigger_type ENUM('webhook','poll','manual','rebuild','rollback') NOT NULL,
    triggered_by BIGINT UNSIGNED NULL,   -- user id for manual triggers
    status       ENUM('queued','building','starting','healthy','failed','rolled_back') NOT NULL,
    artifact_ref VARCHAR(255)    NULL,   -- e.g. image tag site-12:abc123
    error        TEXT            NULL,
    started_at   DATETIME(6)     NULL,
    finished_at  DATETIME(6)     NULL,
    created_at   DATETIME(6)     NOT NULL,
    PRIMARY KEY (id),
    KEY idx_deployments_site (site_id, created_at),
    CONSTRAINT fk_deployments_site FOREIGN KEY (site_id) REFERENCES sites (id) ON DELETE CASCADE,
    CONSTRAINT fk_deployments_triggered_by FOREIGN KEY (triggered_by) REFERENCES users (id) ON DELETE SET NULL
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- Work queue between `serve` and `executor`, claimed with SELECT … FOR UPDATE SKIP LOCKED.
CREATE TABLE jobs (
    id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    site_id       BIGINT UNSIGNED NOT NULL,
    action        ENUM('check','deploy','rebuild','start','stop','restart','rollback') NOT NULL,
    deployment_id BIGINT UNSIGNED NULL,
    status        ENUM('pending','running','done','failed') NOT NULL DEFAULT 'pending',
    locked_by     VARCHAR(128)    NULL,   -- executor id
    locked_at     DATETIME(6)     NULL,
    attempts      INT UNSIGNED    NOT NULL DEFAULT 0,
    error         VARCHAR(1024)   NULL,
    created_at    DATETIME(6)     NOT NULL,
    finished_at   DATETIME(6)     NULL,
    PRIMARY KEY (id),
    KEY idx_jobs_pending (status, created_at),
    KEY idx_jobs_site_status (site_id, status),
    CONSTRAINT fk_jobs_site FOREIGN KEY (site_id) REFERENCES sites (id) ON DELETE CASCADE,
    CONSTRAINT fk_jobs_deployment FOREIGN KEY (deployment_id) REFERENCES deployments (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

CREATE TABLE deploy_logs (
    id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    deployment_id BIGINT UNSIGNED NOT NULL,
    stream        ENUM('stdout','stderr','system') NOT NULL,
    line          TEXT            NOT NULL,
    created_at    DATETIME(6)     NOT NULL,
    PRIMARY KEY (id),
    KEY idx_logs_deployment (deployment_id, id),
    CONSTRAINT fk_deploy_logs_deployment FOREIGN KEY (deployment_id) REFERENCES deployments (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- Sampled every 15 s, kept 7 days.
CREATE TABLE site_metrics (
    site_id     BIGINT UNSIGNED NOT NULL,
    sampled_at  DATETIME(6)     NOT NULL,
    cpu_percent FLOAT           NOT NULL,
    mem_bytes   BIGINT UNSIGNED NOT NULL,
    mem_limit   BIGINT UNSIGNED NULL,
    net_rx_gbps DOUBLE          NOT NULL,
    net_tx_gbps DOUBLE          NOT NULL,
    health_ms   INT UNSIGNED    NULL,
    PRIMARY KEY (site_id, sampled_at),
    CONSTRAINT fk_site_metrics_site FOREIGN KEY (site_id) REFERENCES sites (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE site_metrics;
DROP TABLE deploy_logs;
DROP TABLE jobs;
DROP TABLE deployments;
DROP TABLE sites;
