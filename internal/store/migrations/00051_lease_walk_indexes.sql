-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- Indexes the reads every lease request makes (ListReadySteps,
-- ListReadyTasksInStep and CommittedCores in internal/store/sqlstore/task.go),
-- so each costs what the lease reads rather than what the farm holds. Pure
-- indexes; no data change.

-- The leasable jobs in the lease's order. ListReadySteps walks it and stops at
-- the end of its page instead of grouping and sorting every ready task of the
-- farm on every request. Partial, so a job leaves it once it is paused or
-- finished; the predicate is written exactly as the query's job-status test
-- (sqlLeasableJob), which SQLite needs to use it.
CREATE INDEX jobs_lease_order ON jobs (priority DESC, created_at, id)
    WHERE status NOT IN ('paused','completed','failed','canceled');

-- Each step's ready tasks by declared reservation, in the order a lease pages
-- them. A step's least and greatest reservation, and whether one is
-- undeclared, are one seek each, and ListReadyTasksInStep reads one
-- reservation's tasks in page order and stops at the page's LIMIT. Partial, so
-- a task leaves it once it is leased.
CREATE INDEX tasks_ready_step ON tasks (step_id, required_cores, created_at, id) WHERE status = 'ready';

-- A worker's assigned and running tasks. CommittedCores sums their
-- reservations on every lease request, and the offline reclaim and its job
-- anchors read the same rows. Through tasks_assigned_worker_id those reads
-- would cover every task the worker has ever run, because a finished task
-- keeps its assigned_worker_id. Partial, so a task leaves it once it finishes
-- or is reclaimed, and a read costs the few tasks the worker is running.
CREATE INDEX tasks_worker_open ON tasks (assigned_worker_id)
    WHERE status IN ('assigned','running');

-- +goose Down

DROP INDEX IF EXISTS tasks_worker_open;
DROP INDEX IF EXISTS tasks_ready_step;
DROP INDEX IF EXISTS jobs_lease_order;
