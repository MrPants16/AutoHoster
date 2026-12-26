-- Work queue between `serve` and `executor` (PLANNING.md §2, ROADMAP Step 9).

-- name: QueueJob :execlastid
INSERT INTO jobs (site_id, action, created_at) VALUES (sqlc.arg(site_id), sqlc.arg(action), sqlc.arg(created_at));

-- name: QueueDeploymentJob :execlastid
INSERT INTO jobs (site_id, action, deployment_id, created_at)
VALUES (sqlc.arg(site_id), sqlc.arg(action), sqlc.arg(deployment_id), sqlc.arg(created_at));

-- name: ListJobsForSite :many
SELECT id, action, status, attempts, error, created_at, finished_at FROM jobs WHERE site_id = ? ORDER BY id;

-- name: OpenJobForSite :one
-- The oldest job of a site that hasn't finished, if any (the UI refuses a
-- second action while one is waiting or running).
SELECT id, action, status FROM jobs
WHERE site_id = ? AND status IN ('pending', 'running')
ORDER BY id LIMIT 1;

-- name: NextJob :one
-- The oldest due job whose site has no older open job, locked for this
-- transaction. Jobs locked by another executor are skipped, not waited for.
-- Taking only the oldest open job of each site keeps a site's jobs in order.
SELECT j.id, j.site_id, j.action, j.deployment_id, j.attempts
FROM jobs j
WHERE j.status = 'pending'
  AND (j.run_after IS NULL OR j.run_after <= sqlc.arg(now))
  AND j.id = (SELECT MIN(p.id) FROM jobs p WHERE p.site_id = j.site_id AND p.status IN ('pending', 'running'))
ORDER BY j.id
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- name: MarkJobRunning :execrows
UPDATE jobs SET status = 'running', running_site_id = site_id, locked_by = sqlc.arg(locked_by), locked_at = sqlc.arg(now),
                attempts = attempts + 1, run_after = NULL
WHERE id = sqlc.arg(id) AND status = 'pending';

-- name: RenewJobLease :execrows
UPDATE jobs SET locked_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND status = 'running' AND locked_by = sqlc.arg(locked_by);

-- name: FinishJob :execrows
UPDATE jobs SET status = sqlc.arg(status), running_site_id = NULL, error = sqlc.arg(error), finished_at = sqlc.arg(now), locked_by = NULL
WHERE id = sqlc.arg(id) AND status = 'running' AND locked_by = sqlc.arg(locked_by);

-- name: RetryJob :execrows
-- Back to the queue, to run again after run_after.
UPDATE jobs SET status = 'pending', running_site_id = NULL, error = sqlc.arg(error), run_after = sqlc.arg(run_after), locked_by = NULL, locked_at = NULL
WHERE id = sqlc.arg(id) AND status = 'running' AND locked_by = sqlc.arg(locked_by);

-- name: ReleaseJob :execrows
-- The executor stopped before the job finished: run it again, without
-- counting the interrupted attempt.
UPDATE jobs SET status = 'pending', running_site_id = NULL, locked_by = NULL, locked_at = NULL, attempts = GREATEST(attempts, 1) - 1
WHERE id = sqlc.arg(id) AND status = 'running' AND locked_by = sqlc.arg(locked_by);

-- name: RequeueStaleJobs :execrows
-- Jobs of an executor that died (its lease ran out) run again…
UPDATE jobs SET status = 'pending', running_site_id = NULL, locked_by = NULL, locked_at = NULL
WHERE status = 'running' AND locked_at < sqlc.arg(stale_before) AND attempts < sqlc.arg(max_attempts);

-- name: FailStaleJobs :execrows
-- …unless they already used up their attempts.
UPDATE jobs SET status = 'failed', running_site_id = NULL, error = 'the executor stopped while running this job', finished_at = sqlc.arg(now), locked_by = NULL
WHERE status = 'running' AND locked_at < sqlc.arg(stale_before) AND attempts >= sqlc.arg(max_attempts);

-- name: DeleteOldJobs :execrows
DELETE FROM jobs WHERE status IN ('done', 'failed') AND finished_at < sqlc.arg(finished_before);
