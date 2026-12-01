-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- When a job_worker_exclusions row's failure streak began: set when the row is
-- created by the worker's first failure at the job, and never moved by later
-- failures. A success of the worker at the job deletes the row, so the next
-- failure starts a new streak. Retrying a worker's failures from this instant
-- includes the failures that excluded it, which first_excluded_at (stamped
-- once they reached the limit) leaves out. A row that predates the column
-- takes its updated_at, the last failure it recorded.
ALTER TABLE job_worker_exclusions ADD COLUMN first_failed_at TEXT NOT NULL DEFAULT '';
UPDATE job_worker_exclusions SET first_failed_at = updated_at;

-- +goose Down
ALTER TABLE job_worker_exclusions DROP COLUMN first_failed_at;
