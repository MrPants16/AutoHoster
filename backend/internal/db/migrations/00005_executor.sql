-- Executor (ROADMAP Step 9): retries with a delay, and "one running job per
-- site" enforced by MySQL itself: running_site_id holds the site id only
-- while a job runs, and it is UNIQUE, so a second job of the same site can't
-- be set to running, whatever the executors do. (A generated column can't be
-- used: site_id has an ON DELETE CASCADE foreign key. Instead, the CHECK
-- keeps the column in step with status; it uses <=> because a CHECK that
-- evaluates to NULL passes.)

-- +goose Up
ALTER TABLE jobs
    ADD COLUMN run_after       DATETIME(6)     NULL AFTER attempts, -- retry not before this time
    ADD COLUMN running_site_id BIGINT UNSIGNED NULL AFTER run_after,
    ADD CONSTRAINT chk_jobs_running_site CHECK (
        (status = 'running' AND running_site_id <=> site_id) OR (status <> 'running' AND running_site_id IS NULL)),
    ADD UNIQUE KEY uq_jobs_one_running_per_site (running_site_id),
    ADD KEY idx_jobs_running_lease (status, locked_at);

-- +goose Down
ALTER TABLE jobs
    DROP KEY idx_jobs_running_lease,
    DROP KEY uq_jobs_one_running_per_site,
    DROP CHECK chk_jobs_running_site,
    DROP COLUMN running_site_id,
    DROP COLUMN run_after;
