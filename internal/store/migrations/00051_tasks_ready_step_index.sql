-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- Indexes each step's ready tasks in the order a lease pages them.
-- ListReadyTasksInStep (sqlListReadyTasksInStep in
-- internal/store/sqlstore/task.go) runs on every lease request for every step
-- the lease walk drains, and asks for the first few ready tasks of one step by
-- (created_at, id). With only tasks_step_status it reads and sorts every ready
-- task of the step to return a page; with this index it reads the step's
-- ready entries in page order and stops at the page's LIMIT. Partial, so a
-- task leaves the index once it is leased. Pure index; no data change.
CREATE INDEX tasks_ready_step ON tasks (step_id, created_at, id) WHERE status = 'ready';

-- +goose Down

DROP INDEX IF EXISTS tasks_ready_step;
