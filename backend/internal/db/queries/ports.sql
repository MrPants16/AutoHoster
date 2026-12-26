-- Port range settings and port assignment (PLANNING.md §4.4).

-- name: GetSettings :one
SELECT s.port_range_start, s.port_range_end, s.updated_at, u.username AS updated_by_name
FROM settings s
LEFT JOIN users u ON u.id = s.updated_by
WHERE s.id = 1;

-- name: LockPortRange :one
-- Taken at the start of every port assignment and range change: it
-- serializes them, so two sites can never get the same port.
SELECT port_range_start, port_range_end FROM settings WHERE id = 1 FOR UPDATE;

-- name: SavePortRange :exec
INSERT INTO settings (id, port_range_start, port_range_end, updated_at, updated_by)
VALUES (1, sqlc.arg(port_range_start), sqlc.arg(port_range_end), sqlc.arg(updated_at), sqlc.arg(updated_by))
ON DUPLICATE KEY UPDATE port_range_start = VALUES(port_range_start), port_range_end = VALUES(port_range_end),
                        updated_at = VALUES(updated_at), updated_by = VALUES(updated_by);

-- name: ListUsedPorts :many
-- Every port held by a site (archived sites hold none).
SELECT host_port FROM sites WHERE host_port IS NOT NULL ORDER BY host_port;

-- name: PortInUse :one
SELECT EXISTS (SELECT 1 FROM sites WHERE host_port = sqlc.arg(host_port)) AS in_use;

-- name: ListSitesOutsideRange :many
-- Sites a narrower range would leave out. An admin may see their names,
-- ports and owners (PLANNING.md §4.5), nothing else.
SELECT s.id, s.name, s.host_port, s.status, s.owner_id, u.username AS owner_name
FROM sites s
LEFT JOIN users u ON u.id = s.owner_id
WHERE s.host_port IS NOT NULL
  AND (s.host_port < sqlc.arg(range_start) OR s.host_port > sqlc.arg(range_end))
ORDER BY s.host_port;

-- name: SetSitePort :execrows
UPDATE sites SET host_port = sqlc.arg(host_port), updated_at = sqlc.arg(updated_at) WHERE id = sqlc.arg(id);
