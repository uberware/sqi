-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- When a job_worker_exclusions row's failure streak began; see the SQLite
-- migration of the same number.
ALTER TABLE job_worker_exclusions ADD COLUMN first_failed_at ts;
UPDATE job_worker_exclusions SET first_failed_at = updated_at;
ALTER TABLE job_worker_exclusions ALTER COLUMN first_failed_at SET NOT NULL;

-- +goose Down
ALTER TABLE job_worker_exclusions DROP COLUMN first_failed_at;
