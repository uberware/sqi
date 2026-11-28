-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- Indexes the reads every lease request makes; see the SQLite migration of the same number.
-- Pure indexes; no data change.
CREATE INDEX jobs_lease_order ON jobs (priority DESC, created_at, id)
    WHERE status NOT IN ('paused','completed','failed','canceled');

CREATE INDEX tasks_ready_step ON tasks (step_id, required_cores, created_at, id) WHERE status = 'ready';

CREATE INDEX tasks_worker_open ON tasks (assigned_worker_id)
    WHERE status IN ('assigned','running');

-- +goose Down

DROP INDEX IF EXISTS tasks_worker_open;
DROP INDEX IF EXISTS tasks_ready_step;
DROP INDEX IF EXISTS jobs_lease_order;
