-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- Indexes the lease walk's reads (ListReadySteps and ListReadyTasksInStep in
-- internal/store/sqlstore/task.go), which run on every lease request, so each
-- costs what the walk reads rather than what the farm holds. Pure indexes; no
-- data change.

-- The leasable jobs in the lease's order. ListReadySteps walks it and stops at
-- the end of its page, where grouping and sorting every ready task of the farm
-- would cost a read of all of them on every request. Partial, so a job leaves
-- it once it is paused or finished; the predicate is written exactly as the
-- query's job-status test (sqlLeasableJob), which SQLite needs to use it.
CREATE INDEX jobs_lease_order ON jobs (priority DESC, created_at, id)
    WHERE status NOT IN ('paused','completed','failed','canceled');

-- Each step's ready tasks by declared reservation, in the order a lease pages
-- them. A step's least and greatest reservation, and whether one is
-- undeclared, are one seek each, and ListReadyTasksInStep reads one
-- reservation's tasks in page order and stops at the page's LIMIT. Partial, so
-- a task leaves it once it is leased.
CREATE INDEX tasks_ready_step ON tasks (step_id, required_cores, created_at, id) WHERE status = 'ready';

-- +goose Down

DROP INDEX IF EXISTS tasks_ready_step;
DROP INDEX IF EXISTS jobs_lease_order;
