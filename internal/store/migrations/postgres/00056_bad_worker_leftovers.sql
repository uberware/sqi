-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- Schema additions for bad-worker protection.
--
-- workers.disabled_farm_id is the farm whose quarantine cap an auto-disable was
-- charged to: the farm of the job whose failures tripped it. Empty otherwise.
-- Workers already auto-disabled get their own farm, which may differ from the
-- farm that was charged.
--
-- farms.failure_alert_reason_at is when the farm's failure alert reason was
-- last claimed for writing, NULL when it never was or the alert has cleared.
--
-- idx_tasks_avoid_worker_id lets the lease walk find the tasks held away from a
-- worker without scanning every task; most rows have no avoided worker, so the
-- index is partial.
--
-- jobs_unfinished and job_worker_exclusions_set let the exclusion release pass
-- find the unfinished jobs holding an exclusion without scanning every finished
-- job the farm retains or every released exclusion row.
ALTER TABLE workers ADD COLUMN disabled_farm_id TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE farms   ADD COLUMN failure_alert_reason_at ts;
CREATE INDEX idx_tasks_avoid_worker_id ON tasks (avoid_worker_id) WHERE avoid_worker_id <> '';
CREATE INDEX jobs_unfinished ON jobs (id) WHERE status NOT IN ('completed', 'failed', 'canceled');
CREATE INDEX job_worker_exclusions_set ON job_worker_exclusions (job_id) WHERE excluded_until IS NOT NULL;
UPDATE workers SET disabled_farm_id = COALESCE(farm_id, '') WHERE disabled_auto;

-- +goose Down
DROP INDEX job_worker_exclusions_set;
DROP INDEX jobs_unfinished;
DROP INDEX idx_tasks_avoid_worker_id;
ALTER TABLE farms   DROP COLUMN failure_alert_reason_at;
ALTER TABLE workers DROP COLUMN disabled_farm_id;
