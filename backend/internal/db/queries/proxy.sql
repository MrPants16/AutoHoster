-- The port proxy's routes (ROADMAP Phase 3): written by the executor, read
-- and acknowledged by `autohoster proxy`.

-- name: ListProxyRoutes :many
SELECT site_id, listen_port, target, generation, applied_generation, draining, error, updated_at FROM proxy_routes ORDER BY site_id;

-- name: GetProxyRoute :one
SELECT site_id, listen_port, target, generation, applied_generation, draining, error, updated_at FROM proxy_routes WHERE site_id = ?;

-- name: UpdateProxyRoute :execrows
UPDATE proxy_routes SET listen_port = sqlc.arg(listen_port), target = sqlc.arg(target), generation = generation + 1, updated_at = sqlc.arg(now)
WHERE site_id = sqlc.arg(site_id);

-- name: CreateProxyRoute :exec
INSERT INTO proxy_routes (site_id, listen_port, target, updated_at)
VALUES (sqlc.arg(site_id), sqlc.arg(listen_port), sqlc.arg(target), sqlc.arg(now));

-- name: DeleteProxyRoute :exec
DELETE FROM proxy_routes WHERE site_id = ?;

-- name: AckProxyRoute :exec
-- The proxy's report. Skipped when the route changed since it was read.
UPDATE proxy_routes SET applied_generation = sqlc.arg(generation), draining = sqlc.arg(draining), error = sqlc.narg(error)
WHERE site_id = sqlc.arg(site_id) AND generation = sqlc.arg(generation);

-- name: StartProxyState :exec
INSERT INTO proxy_state (id, started_at, seen_at) VALUES (1, NOW(6), NOW(6))
ON DUPLICATE KEY UPDATE started_at = NOW(6), seen_at = NOW(6);

-- name: TouchProxyState :exec
UPDATE proxy_state SET seen_at = NOW(6) WHERE id = 1;

-- name: ProxySeenSecondsAgo :one
-- How long ago the proxy last reported, by MySQL's clock.
SELECT CAST(TIMESTAMPDIFF(SECOND, seen_at, NOW(6)) AS SIGNED) AS seconds_ago FROM proxy_state WHERE id = 1;
