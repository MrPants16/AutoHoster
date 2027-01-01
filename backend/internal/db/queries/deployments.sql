-- Deployments and their build logs (PLANNING.md §5).

-- name: CreateDeployment :execlastid
INSERT INTO deployments (site_id, commit_sha, commit_msg, trigger_type, triggered_by, status, artifact_ref, created_at)
VALUES (sqlc.arg(site_id), sqlc.narg(commit_sha), sqlc.narg(commit_msg), sqlc.arg(trigger_type), sqlc.narg(triggered_by), 'queued', sqlc.narg(artifact_ref), sqlc.arg(created_at));

-- name: GetDeployment :one
SELECT id, site_id, commit_sha, commit_msg, trigger_type, triggered_by, status, artifact_ref, error,
       started_at, finished_at, created_at
FROM deployments WHERE id = ?;

-- name: SetDeploymentStatus :exec
UPDATE deployments SET status = sqlc.arg(status), started_at = COALESCE(started_at, sqlc.arg(started_at)) WHERE id = sqlc.arg(id);

-- name: SetDeploymentCommit :exec
UPDATE deployments SET commit_sha = sqlc.narg(commit_sha), commit_msg = sqlc.narg(commit_msg) WHERE id = sqlc.arg(id);

-- name: SetDeploymentArtifact :exec
UPDATE deployments SET artifact_ref = sqlc.arg(artifact_ref) WHERE id = sqlc.arg(id);

-- name: FinishDeployment :exec
UPDATE deployments SET status = sqlc.arg(status), error = sqlc.narg(error), finished_at = sqlc.arg(now) WHERE id = sqlc.arg(id);

-- name: AddDeployLog :exec
INSERT INTO deploy_logs (deployment_id, stream, line, created_at) VALUES (?, ?, ?, ?);

-- name: ListDeployLogs :many
-- Lines after a given id (0 = from the start), for the stored log and the
-- live stream.
SELECT id, stream, line, created_at FROM deploy_logs
WHERE deployment_id = sqlc.arg(deployment_id) AND id > sqlc.arg(after_id)
ORDER BY id LIMIT ?;

-- name: ListDeploymentsForSite :many
SELECT id, commit_sha, commit_msg, trigger_type, triggered_by, status, artifact_ref, error,
       started_at, finished_at, created_at
FROM deployments WHERE site_id = ? ORDER BY id DESC LIMIT ? OFFSET ?;

-- name: GetSiteDeployment :one
-- A deployment, only if it belongs to the given site (the routes load the
-- site with authz first, then the deployment through this).
SELECT id, commit_sha, commit_msg, trigger_type, status, artifact_ref, error, started_at, finished_at, created_at
FROM deployments WHERE id = ? AND site_id = ?;

-- name: LatestHealthyArtifact :one
-- The image of the newest healthy deployment, to recreate a container (for
-- example after its port changed).
SELECT artifact_ref FROM deployments
WHERE site_id = ? AND status = 'healthy' AND artifact_ref IS NOT NULL
ORDER BY id DESC LIMIT 1;

-- name: FailUnfinishedDeployments :execrows
-- Older deployments left behind by a job that failed for good (or an
-- executor that died). Newer ones are still waiting for their turn.
UPDATE deployments SET status = 'failed', error = sqlc.arg(error), finished_at = sqlc.arg(now)
WHERE site_id = sqlc.arg(site_id) AND status IN ('queued', 'building', 'starting') AND id < sqlc.arg(before_id);

-- name: LatestHealthyDeployment :one
-- The deployment a site runs (or ran last).
SELECT id, artifact_ref FROM deployments WHERE site_id = ? AND status = 'healthy' ORDER BY id DESC LIMIT 1;

-- name: NewestArtifacts :many
-- The images of the newest healthy deployments, for rollback. Two
-- deployments of the same image count once.
SELECT artifact_ref FROM deployments
WHERE site_id = ? AND status = 'healthy' AND artifact_ref IS NOT NULL
GROUP BY artifact_ref ORDER BY MAX(id) DESC LIMIT ?;

-- name: ClearOldArtifacts :exec
-- Deployments whose image was deleted can't be rolled back to. Unfinished
-- ones keep theirs.
UPDATE deployments SET artifact_ref = NULL
WHERE site_id = sqlc.arg(site_id) AND artifact_ref IS NOT NULL AND status IN ('healthy', 'failed')
  AND artifact_ref NOT IN (sqlc.slice(kept));
