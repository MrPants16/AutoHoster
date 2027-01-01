-- +goose Up
-- The port proxy (ROADMAP Phase 3, PLANNING.md §5). `autohoster proxy` owns
-- the sites' public ports and sends each one to the site's current
-- container. The executor writes the routes, the proxy reads them and
-- writes back what it has applied.
CREATE TABLE proxy_routes (
    site_id            BIGINT UNSIGNED   NOT NULL PRIMARY KEY,
    listen_port        SMALLINT UNSIGNED NOT NULL,
    target             VARCHAR(64)       NOT NULL, -- the container's loopback address, ip:port
    generation         BIGINT UNSIGNED   NOT NULL DEFAULT 1, -- +1 with every change
    applied_generation BIGINT UNSIGNED   NOT NULL DEFAULT 0, -- written by the proxy
    draining           INT UNSIGNED      NOT NULL DEFAULT 0, -- requests still running on earlier targets
    error              VARCHAR(255)      NULL,               -- why the port can't be opened
    updated_at         DATETIME(6)       NOT NULL,
    UNIQUE KEY uq_proxy_routes_port (listen_port),
    CONSTRAINT chk_proxy_routes_port CHECK (listen_port >= 1024),
    CONSTRAINT fk_proxy_routes_site FOREIGN KEY (site_id) REFERENCES sites (id) ON DELETE CASCADE
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- One row: when the proxy last reported, by MySQL's clock.
CREATE TABLE proxy_state (
    id         TINYINT UNSIGNED NOT NULL PRIMARY KEY,
    started_at DATETIME(6)      NOT NULL,
    seen_at    DATETIME(6)      NOT NULL,
    CONSTRAINT chk_proxy_state_single_row CHECK (id = 1)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE proxy_state;
DROP TABLE proxy_routes;
