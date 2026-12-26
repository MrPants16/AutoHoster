-- Removing a site's container when its owner deletes it (ROADMAP Step 11).
-- The site itself is archived, not deleted (PLANNING.md §11): its files on
-- the NAS and its data folder stay.

-- +goose Up
ALTER TABLE jobs MODIFY action ENUM('check','deploy','rebuild','start','stop','restart','rollback','remove') NOT NULL;

-- +goose Down
DELETE FROM jobs WHERE action = 'remove';
ALTER TABLE jobs MODIFY action ENUM('check','deploy','rebuild','start','stop','restart','rollback') NOT NULL;
