-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- Indexes each step's ready tasks in the order a lease pages them; see the
-- SQLite migration of the same number. Partial, so a task leaves the index
-- once it is leased. Pure index; no data change.
CREATE INDEX tasks_ready_step ON tasks (step_id, created_at, id) WHERE status = 'ready';

-- +goose Down

DROP INDEX IF EXISTS tasks_ready_step;
