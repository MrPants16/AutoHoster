-- Work queue between `serve` and `executor` (the executor comes in ROADMAP Step 9).

-- name: QueueJob :execlastid
INSERT INTO jobs (site_id, action, created_at) VALUES (sqlc.arg(site_id), sqlc.arg(action), sqlc.arg(created_at));

-- name: ListJobsForSite :many
SELECT id, action, status, created_at FROM jobs WHERE site_id = ? ORDER BY id;
