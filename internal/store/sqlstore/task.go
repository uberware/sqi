// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const taskCols = `
	id, job_id, step_id, name, parameters, status,
	assigned_worker_id, assigned_at, created_at, updated_at, required_cores,
	unschedulable_reason, failed_attempts, retry_after, failure_reason,
	avoid_worker_id, avoid_worker_until`

// taskColsT is taskCols qualified by the alias t, for queries that join tasks.
const taskColsT = `
	t.id, t.job_id, t.step_id, t.name, t.parameters, t.status,
	t.assigned_worker_id, t.assigned_at, t.created_at, t.updated_at, t.required_cores,
	t.unschedulable_reason, t.failed_attempts, t.retry_after, t.failure_reason,
	t.avoid_worker_id, t.avoid_worker_until`

// taskInsertColumns is how many values one task's insert binds: the "?" count
// of [sqlTaskRowPlaceholders].
const taskInsertColumns = 15

const (
	// sqlInsertTask is one row's insert; it is the three parts below joined, so
	// the batched insert (insertTasksBatchedTx) and this one cannot name
	// different columns.
	sqlInsertTask = sqlInsertTasksHead + sqlTaskRowPlaceholders + sqlInsertTasksTail

	sqlInsertTasksHead = `
INSERT INTO tasks (
	id, job_id, step_id, name, parameters, status,
	assigned_worker_id, assigned_at, created_at, updated_at, required_cores,
	unschedulable_reason, failed_attempts, retry_after, failure_reason)
VALUES `
	// sqlTaskRowPlaceholders is one task's VALUES row: one "?" per column of
	// sqlInsertTasksHead.
	sqlTaskRowPlaceholders = `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	sqlInsertTasksTail     = `
RETURNING ` + taskCols

	sqlGetTask = `SELECT ` + taskCols + ` FROM tasks WHERE id = ?`

	// sqlSelectTaskStatus reads the current status inside the transaction of a
	// compare-and-set ([casTaskStatusTx]), so the state-machine check and the
	// guarded write share one transaction.
	sqlSelectTaskStatus = `
SELECT status FROM tasks WHERE id = ?`

	// sqlSetTaskUnschedulableReason writes only while the task is ready: the
	// sweep reads its candidates before it writes, and a task a lease took in
	// between must not be stamped with a reason that says it cannot be
	// scheduled. The status test is evaluated inside the UPDATE (I1).
	sqlSetTaskUnschedulableReason = `
UPDATE tasks SET unschedulable_reason = ?, updated_at = ? WHERE id = ? AND status = 'ready'`

	sqlSetTaskFailureReason = `
UPDATE tasks SET failure_reason = ?, updated_at = ? WHERE id = ?`

	// Joins to jobs, queues, and steps to apply the full selection ordering:
	//   1. j.priority DESC        — highest-priority jobs first
	//   2. j.created_at ASC       — earlier-submitted jobs win ties
	//   3. s.step_order ASC       — within a job, earlier steps run first
	//   4. t.created_at ASC       — stable tiebreaker within a step
	//
	// All task columns are fully qualified (t.) to avoid ambiguity because
	// the steps join introduces columns with overlapping names (name, status,
	// created_at, updated_at, job_id).
	// sqlListReadyTasks fetches tasks eligible for assignment.
	// farmID = '' means "all farms" (used when the scheduler manages every farm).
	// Two bind parameters are required for farmID: one for the empty check and
	// one for the value filter. A task backing off (retry_after in the
	// future) or belonging to a paused/terminal job is excluded. A
	// queue-scoped list inserts its "j.queue_id IN (…)" filter between the two
	// halves, so the filter applies before the LIMIT.
	sqlListReadyTasks = sqlListReadyTasksScope + sqlListReadyTasksOrder

	sqlListReadyTasksScope = `
SELECT ` + taskColsT + `
FROM   tasks  t
JOIN   jobs   j ON t.job_id   = j.id
JOIN   queues q ON j.queue_id = q.id
JOIN   steps  s ON t.step_id  = s.id
WHERE  (? = '' OR j.farm_id = ?)
  AND  ` + sqlLeasableTask

	// sqlListTasksFailedOnWorker selects failed tasks whose latest attempt
	// failed on one worker at or after a cutoff, strictly after a (job, task)
	// cursor (binds: worker, since, cursor job, cursor job, cursor task, limit).
	sqlListTasksFailedOnWorker = `
SELECT t.id, t.job_id FROM tasks t
JOIN task_attempts a ON a.task_id = t.id
WHERE t.status = 'failed' AND a.worker_id = ? AND a.status = 'failed' AND a.ended_at >= ?
  AND a.attempt_number = (SELECT MAX(a2.attempt_number) FROM task_attempts a2 WHERE a2.task_id = t.id)
  AND (t.job_id > ? OR (t.job_id = ? AND t.id > ?))
ORDER BY t.job_id, t.id
LIMIT ?`

	// sqlListParkedJobsFailedOnWorker groups the failed attempts since a cutoff
	// of each auto-parked job the worker failed in since then, so a large
	// parked job the worker never touched is not aggregated (binds: worker,
	// since, worker, since).
	sqlListParkedJobsFailedOnWorker = `
SELECT j.id, SUM(CASE WHEN a.worker_id = ? THEN 1 ELSE 0 END), COUNT(*)
FROM jobs j
JOIN tasks t ON t.job_id = j.id
JOIN task_attempts a ON a.task_id = t.id
WHERE j.status = 'paused' AND j.park_reason <> '' AND a.status = 'failed' AND a.ended_at >= ?
  AND j.id IN (
    SELECT t2.job_id FROM tasks t2
    JOIN task_attempts a2 ON a2.task_id = t2.id
    WHERE a2.worker_id = ? AND a2.status = 'failed' AND a2.ended_at >= ?)
GROUP BY j.id
ORDER BY j.id`

	sqlListReadyTasksOrder = `
ORDER BY j.priority DESC, j.created_at ASC, s.step_order ASC, t.created_at ASC
LIMIT ?`

	// sqlLeasableTask is the eligibility predicate a task must pass to be
	// leased, over the aliases t (tasks), j (jobs) and q (queues): the task is
	// ready and its backoff has elapsed (its one bind parameter is now), its
	// queue is unpaused, and its job is neither paused nor terminal.
	// sqlListReadyTasks, sqlLeasableReadyScope (so sqlCountReadyTasksByQueue,
	// sqlListReadyStepDemand and sqlListReadyTasksInStep), sqlListReadyStepsScope
	// and sqlLeaseTaskGuarded (lease.go) all embed it, so the lease's guard
	// cannot drift from the list the scheduler chose the task from.
	sqlLeasableTask = `t.status  = 'ready'
  AND  ` + sqlLeasableJob + `
  AND  (t.retry_after IS NULL OR t.retry_after <= ?)`

	// sqlLeasableJob is the part of sqlLeasableTask that judges the job and
	// queue alone. The job-status test is written exactly as the predicate of
	// the jobs_lease_order index (migration 00051), which SQLite uses only for
	// a query whose WHERE carries that term.
	sqlLeasableJob = `NOT q.paused
  AND  j.status NOT IN ('paused','completed','failed','canceled')`

	// sqlReclaimTaskSet is the reset every reclaim writes: the task goes back to
	// ready with no worker. Its one bind parameter is updated_at.
	sqlReclaimTaskSet = `
UPDATE tasks
SET    status = 'ready', assigned_worker_id = NULL, assigned_at = NULL, updated_at = ?, unschedulable_reason = ''`

	sqlReclaimWorkerTasks = sqlReclaimTaskSet + `
WHERE assigned_worker_id = ?
  AND status IN ('assigned', 'running')`

	// sqlStaleAssignedCandidates lists the stale assignments and their jobs,
	// unlocked: the reaper locks the jobs and then resets each candidate under
	// sqlReclaimStaleAssignedSuffix's re-check. Only 'assigned' (never
	// 'running'), so an in-progress task is never disturbed by the timer.
	sqlStaleAssignedCandidates = `
SELECT id, job_id FROM tasks
WHERE  status = 'assigned' AND assigned_at IS NOT NULL AND assigned_at < ?
ORDER BY id`

	// sqlReclaimStaleAssignedSuffix follows "WHERE id IN (…)": the candidates are
	// reset only if still stale and assigned, re-checked against the committed
	// row, and RETURNING hands back exactly the rows changed (I2). Binds: cutoff.
	sqlReclaimStaleAssignedSuffix = `
  AND  status = 'assigned' AND assigned_at IS NOT NULL AND assigned_at < ?
RETURNING ` + taskCols

	// Counts tasks in 'assigned' or 'running' state for per-queue policy.
	// Joins to jobs so we can filter by queue_id.
	sqlCountActiveTasksInQueue = `
SELECT COUNT(*)
FROM   tasks t
JOIN   jobs  j ON t.job_id = j.id
WHERE  j.queue_id = ?
  AND  t.status IN ('assigned', 'running')`

	// Counts tasks in 'assigned' or 'running' state for per-farm policy.
	sqlCountActiveTasksInFarm = `
SELECT COUNT(*)
FROM   tasks t
JOIN   jobs  j ON t.job_id = j.id
WHERE  j.farm_id = ?
  AND  t.status IN ('assigned', 'running')`

	// Per-queue count of leasable ready tasks for a given farm, by the same
	// eligibility predicate as sqlListReadyTasks (sqlLeasableTask: backoff
	// elapsed, queue unpaused, job schedulable), so the sweep neither reports
	// depth for nor wakes lease waiters on queues whose only ready work is
	// backing off or held under a paused/parked job.
	// Used for the sqi_scheduler_queue_depth Prometheus gauge and the
	// heartbeat-sweep queue wake. farmID = '' means "all farms".
	sqlCountReadyTasksByQueue = `
SELECT j.queue_id, j.farm_id, COUNT(*)
` + sqlLeasableReadyScope + `
GROUP BY j.queue_id, j.farm_id`

	// sqlLeasableReadyScope is the FROM and WHERE of a read of a farm's
	// leasable ready tasks: sqlCountReadyTasksByQueue,
	// sqlListReadyStepDemand and sqlListReadyTasksInStep share it, so they
	// cannot disagree about which tasks count. Binds: farm ID twice ('' = all
	// farms), then now.
	sqlLeasableReadyScope = `FROM   tasks  t
JOIN   jobs   j ON t.job_id   = j.id
JOIN   queues q ON j.queue_id = q.id
WHERE  (? = '' OR j.farm_id = ?)
  AND  ` + sqlLeasableTask

	// sqlListReadyStepDemand groups the leasable ready tasks by step and
	// declared core reservation (0 = undeclared; the scheduler never stores a
	// reservation below 1), in the database, so a farm of millions of ready
	// tasks yields one row per (step, reservation). It then joins each group to
	// its step and job for the columns the capacity sweep needs, and orders the
	// rows as sqlListReadySteps does. Binds: farm ID twice ('' = all farms),
	// now.
	sqlListReadyStepDemand = `
SELECT ` + stepColsS + `,
       j.queue_id, j.farm_id, j.priority, j.created_at, j.declared_extensions, d.cores, d.ready
FROM (
  SELECT t.step_id AS step_id, COALESCE(t.required_cores, 0) AS cores, COUNT(*) AS ready
  ` + sqlLeasableReadyScope + `
  GROUP BY t.step_id, COALESCE(t.required_cores, 0)
) d
JOIN steps s ON s.id = d.step_id
JOIN jobs  j ON j.id = s.job_id
ORDER BY j.priority DESC, j.created_at ASC, j.id ASC, s.step_order ASC, s.id ASC, d.cores ASC`

	// sqlListReadyStepsScope lists the steps holding a leasable ready task, one
	// row per step, walking the leasable jobs in the lease's order through the
	// partial index jobs_lease_order (migration 00051) and sorting only each
	// job's own steps, so a LIMIT stops the read at the page's end instead of
	// after every ready task is grouped and sorted. The
	// CROSS JOINs fix that join order on SQLite, which plans with no table
	// statistics and otherwise drives the read from steps or tasks; on
	// PostgreSQL a CROSS JOIN constrained in WHERE is an inner join its planner
	// orders by cost.
	//
	// Each row carries the step's least and greatest declared reservation
	// among its ready tasks and whether any is undeclared, each one seek on
	// tasks_ready_step, from which ListReadySteps derives the step's
	// reservations: one value when they agree, otherwise a read of the step's
	// leasable reservations (sqlReadyStepReservations). They are read over the
	// ready tasks, backing off or not, and only sqlLeasableTask's EXISTS test
	// applies the backoff, so they agree exactly when every ready task, and so
	// every leasable one, has the same reservation.
	//
	// sqlListReadyStepsScope ends inside the EXISTS, so a page for a worker
	// can add sqlReadyTaskNotAvoided to the task test before
	// sqlListReadyStepsExistsEnd closes it, then sqlReadyStepJobNotExcluding.
	//
	// Binds: farm ID twice ('' = all farms), now; for a worker, now and the
	// worker (sqlReadyTaskNotAvoided), then the worker and now
	// (sqlReadyStepJobNotExcluding); then the queue IDs and the cursor
	// (sqlListReadyStepsAfter) when given; then the limit
	// (sqlListReadyStepsOrder).
	sqlListReadyStepsScope = `
SELECT ` + stepColsS + `,
       j.queue_id, j.farm_id, j.priority, j.created_at, j.declared_extensions,
       (SELECT MIN(r.required_cores) FROM tasks r WHERE r.step_id = s.id AND r.status = 'ready'),
       (SELECT MAX(r.required_cores) FROM tasks r WHERE r.step_id = s.id AND r.status = 'ready'),
       EXISTS (SELECT 1 FROM tasks r WHERE r.step_id = s.id AND r.status = 'ready' AND r.required_cores IS NULL)
FROM   jobs j
CROSS JOIN queues q
CROSS JOIN steps  s
WHERE  q.id = j.queue_id
  AND  s.job_id = j.id
  AND  (? = '' OR j.farm_id = ?)
  AND  ` + sqlLeasableJob + `
  AND  EXISTS (SELECT 1 FROM tasks t WHERE t.step_id = s.id AND ` + sqlLeasableTask

	sqlListReadyStepsExistsEnd = `)`

	// sqlReadyTaskNotAvoided leaves out a task that avoids the worker until
	// after now, over the alias t. It is a row filter on the tasks the read
	// already reaches through tasks_ready_step, like the retry_after test.
	// Binds: now, worker.
	sqlReadyTaskNotAvoided = `
  AND  (t.avoid_worker_until IS NULL OR t.avoid_worker_until <= ? OR t.avoid_worker_id <> ?)`

	// sqlReadyStepJobNotExcluding leaves out a step whose job excludes the
	// worker until after now: one primary-key seek of job_worker_exclusions
	// per job the walk reaches. Binds: worker, now.
	sqlReadyStepJobNotExcluding = `
  AND  NOT EXISTS (SELECT 1 FROM job_worker_exclusions x
                   WHERE x.job_id = j.id AND x.worker_id = ? AND x.excluded_until > ?)`

	// sqlListReadyStepsQueues narrows sqlListReadyStepsScope to a queue list,
	// followed by qmarks for the IN list. The "|| ''" keeps the test off
	// the jobs_queue_id index: on SQLite an IN over an indexed column outranks
	// the ordered walk of jobs_lease_order, and reading every job of the queues,
	// terminal ones included, to sort them is the cost the walk avoids.
	sqlListReadyStepsQueues = `
  AND  j.queue_id || '' IN (`

	// sqlListReadyStepsAfter continues after a cursor: the steps after
	// (priority, created_at, job ID, step order, step ID) in the order
	// priority descending, the rest ascending. The first two terms name only
	// the job, so the walk skips a job ahead of the cursor without reading its
	// steps, and the first is a range on jobs_lease_order's leading column.
	// Binds: the priority; then the priority, created_at twice and the job
	// ID; then the priority, created_at, the job ID, the step order twice and
	// the step ID.
	sqlListReadyStepsAfter = `
  AND  j.priority <= ?
  AND  (j.priority < ? OR j.created_at > ? OR (j.created_at = ? AND j.id >= ?))
  AND  (j.priority < ? OR j.created_at > ? OR j.id > ? OR s.step_order > ? OR (s.step_order = ? AND s.id > ?))`

	sqlListReadyStepsOrder = `
ORDER BY j.priority DESC, j.created_at ASC, j.id ASC, s.step_order ASC, s.id ASC
LIMIT ?`

	// sqlReadyStepReservations lists the declared reservations (0 =
	// undeclared) among one step's leasable ready tasks, ascending, for a step
	// whose ready tasks do not all share one (see sqlListReadyStepsScope). The
	// job and queue were judged by the page that listed the step. A read for
	// a worker adds sqlReadyTaskNotAvoided before sqlReadyStepReservationsGroup,
	// so it lists only the reservations that still hold a task the worker may
	// take. Binds: step ID, now, then for a worker now and the worker.
	sqlReadyStepReservations = `
SELECT COALESCE(t.required_cores, 0)
FROM   tasks t
WHERE  t.step_id = ?
  AND  t.status = 'ready'
  AND  (t.retry_after IS NULL OR t.retry_after <= ?)`

	sqlReadyStepReservationsGroup = `
GROUP BY COALESCE(t.required_cores, 0)
ORDER BY 1`

	// sqlListReadyTasksInStepScope pages one step's leasable ready tasks at
	// one reservation by (created_at, id), through tasks_ready_step. The
	// reservation is tested on the column itself, as "IS NULL" for an
	// undeclared one (sqlReadyTasksUndeclared) and "= ?" otherwise
	// (sqlReadyTasksDeclared), so the index answers it; then the cursor
	// (sqlReadyTasksAfter) when there is one, and sqlListReadyTasksInStepOrder.
	// The cursor is a row-value comparison so it is a range on the index: a
	// page starts at the cursor instead of reading past every task before it.
	// A page for a worker adds sqlReadyTaskNotAvoided after the reservation.
	// Binds: farm ID twice (always ''), now, step ID, [reservation,]
	// [now, worker,] [created_at, id,] limit.
	sqlListReadyTasksInStepScope = `
SELECT ` + taskColsT + `
` + sqlLeasableReadyScope + `
  AND  t.step_id = ?`

	sqlReadyTasksUndeclared = `
  AND  t.required_cores IS NULL`

	sqlReadyTasksDeclared = `
  AND  t.required_cores = ?`

	sqlReadyTasksAfter = `
  AND  (t.created_at, t.id) > (?, ?)`

	sqlListReadyTasksInStepOrder = `
ORDER BY t.created_at ASC, t.id ASC
LIMIT ?`

	// sqlWorkerCommitments is sqlGetWorkerCommitment for every worker of a farm
	// at once, one row per worker and step. The assigned_worker_id test is
	// implied by the status test and does not narrow the scan: a finished task
	// keeps its assigned_worker_id. On SQLite, with no ANALYZE statistics, the
	// planner reads the tasks through the tasks_status index (status = ?), so
	// the cost is in the number of assigned and running tasks. Binds: farm ID
	// twice ('' = all farms).
	sqlWorkerCommitments = `
SELECT ` + commitmentCols + `
FROM   tasks
JOIN   jobs  j ON tasks.job_id = j.id
JOIN   steps s ON tasks.step_id = s.id
WHERE  tasks.assigned_worker_id IS NOT NULL
  AND  tasks.status IN ('assigned', 'running')
  AND  (? = '' OR j.farm_id = ?)
GROUP BY tasks.assigned_worker_id, s.id`

	// Counts tasks for a given job grouped by status.
	// Used by the REST layer to include aggregate task counts in job detail responses.
	sqlCountTasksByJob = `
SELECT status, COUNT(*)
FROM   tasks
WHERE  job_id = ?
GROUP BY status`

	// Counts ready tasks for a given job that carry a non-empty unschedulable
	// reason. Used by the REST layer to surface an "unschedulable" count
	// alongside the per-status task counts in job responses.
	sqlCountUnschedulableTasksByJob = `
SELECT COUNT(*)
FROM   tasks
WHERE  job_id = ? AND status = 'ready' AND unschedulable_reason <> ''`

	// Groups a job's failed tasks by failure_reason, ordered by frequency
	// descending then reason ascending so the first row is deterministically
	// the dominant reason (see FailureReasonSummary).
	sqlFailureReasonSummary = `
SELECT failure_reason, COUNT(*) AS n
FROM   tasks
WHERE  job_id = ? AND status = 'failed' AND failure_reason != ''
GROUP  BY failure_reason
ORDER  BY n DESC, failure_reason ASC`

	// Cancels all non-terminal tasks for a job. [Store.CancelJobExecution] runs
	// it after SELECTing the active tasks within the same transaction to capture
	// worker IDs before this UPDATE clears them.
	// The reason is stamped only on rows with no failure_reason yet, so a more
	// specific cause recorded earlier (e.g. a cascade-cancel) survives.
	sqlCancelJobTasks = `
UPDATE tasks
SET    status = 'canceled', assigned_worker_id = NULL, assigned_at = NULL, updated_at = ?, unschedulable_reason = '',
       failure_reason = CASE WHEN failure_reason = '' THEN ? ELSE failure_reason END
WHERE  job_id = ?
  AND  status IN ('pending', 'ready', 'assigned', 'running')`

	// Transitions all pending tasks of a step to a new status and returns the
	// affected rows. A pending task has never been assigned, so there is no worker
	// assignment to clear. Single statement — not bounded by MaxLimit.
	// The failure reason (empty when promoting to ready) is stamped only on rows
	// with no failure_reason yet, so a more specific cause survives.
	sqlTransitionStepPendingTasks = `
UPDATE tasks
SET    status = ?, updated_at = ?, unschedulable_reason = '',
       failure_reason = CASE WHEN failure_reason = '' THEN ? ELSE failure_reason END
WHERE  step_id = ? AND status = 'pending'
RETURNING ` + taskCols

	// commitmentCols are the worker and what one step's open tasks hold on it,
	// for workerCommitments: the step's host requirements, the tasks, the cores
	// they declared and how many declared none.
	commitmentCols = `tasks.assigned_worker_id, s.host_requirements, COUNT(*),
       COALESCE(SUM(tasks.required_cores), 0),
       SUM(CASE WHEN tasks.required_cores IS NULL THEN 1 ELSE 0 END)`

	// sqlGetWorkerCommitment reads what one worker's open tasks hold, one row
	// per step. Being one statement, it reads cores, memory and GPUs at one
	// moment. Binds: worker ID.
	sqlGetWorkerCommitment = `
SELECT ` + commitmentCols + `
FROM   tasks
JOIN   steps s ON tasks.step_id = s.id
WHERE  tasks.assigned_worker_id = ?
  AND  tasks.status IN ('assigned', 'running')
GROUP BY tasks.assigned_worker_id, s.id`

	// sqlLeaseTaskWrite is the ready → assigned write that sqlLeaseTaskGuarded
	// (lease.go) appends its guard to. The target is aliased t so the guard can
	// use sqlLeasableTask's t.-qualified columns.
	sqlLeaseTaskWrite = `
UPDATE tasks AS t
SET    status = 'assigned', assigned_worker_id = ?, assigned_at = ?, updated_at = ?, unschedulable_reason = ''
WHERE  t.id = ?`

	// sqlCloseAttemptAsFailed closes a running attempt as failed, stamping
	// ended_at, and coalescing exit_code/session_id/message so a nil exit code
	// or empty session/message leaves the existing value intact, and returns
	// the attempt's worker. The `status = 'running'` guard makes this a no-op
	// (no row) on a redelivery whose attempt is already terminal — the signal
	// RecordTaskFailure uses to avoid double-counting.
	sqlCloseAttemptAsFailed = `
UPDATE task_attempts
SET    status = 'failed',
       ended_at = ?,
       exit_code = COALESCE(?, exit_code),
       session_id = COALESCE(NULLIF(?, ''), session_id),
       message = COALESCE(NULLIF(?, ''), message)
WHERE  id = ? AND status = 'running'
RETURNING worker_id`

	sqlRecordTaskFailure = `
UPDATE tasks SET failed_attempts = failed_attempts + 1, updated_at = ?
WHERE id = ? RETURNING failed_attempts`

	sqlIncrementJobFailure = `
UPDATE jobs SET failed_attempts = failed_attempts + 1, updated_at = ?
WHERE id = ? RETURNING failed_attempts`

	// sqlReadFailureCounts reads the current task and job FailedAttempts without
	// incrementing — used on a redelivery where the attempt is already terminal
	// so the caller's retry/park decision stays stable. No rows ⇒ ErrNotFound.
	sqlReadFailureCounts = `
SELECT t.failed_attempts, j.failed_attempts
FROM   tasks t JOIN jobs j ON t.job_id = j.id
WHERE  t.id = ?`

	// sqlRequeueTaskForRetry returns a task to ready, clearing its worker
	// assignment and stamping retry_after so [Store.ListReadyTasks] excludes it
	// until the backoff elapses. Guarded to assigned/running — the only states
	// a genuine in-flight failure can arrive from — so a stale or redelivered
	// failure report can never resurrect a canceled/succeeded task or yank a
	// task that has already been returned to ready. Also guarded on the
	// reporting attempt still being the task's latest (sqlIsLatestAttempt,
	// embedded): a reclaim and a new lease landing between RecordTaskFailure
	// and this statement must not return the new lease to ready. The attempt
	// need not still be running: a crash-recovery redelivery finds it already
	// closed as failed by the first delivery, yet still the latest, and must
	// requeue.
	//
	// It sets the avoidance too: avoid_worker_until to its bind (NULL for
	// none) and avoid_worker_id to the worker of the attempt its bind names,
	// '' when that names none, which the caller passes for no avoidance. The
	// guard proves the attempt is the task's latest.
	//
	// Binds: retry_after, updated_at, avoid_worker_until, the avoided attempt
	// ('' for none), the task, then sqlIsLatestAttempt's attempt, task, task.
	sqlRequeueTaskForRetry = `
UPDATE tasks
SET status = 'ready', assigned_worker_id = NULL, assigned_at = NULL,
    retry_after = ?, updated_at = ?, failure_reason = '',
    avoid_worker_until = ?,
    avoid_worker_id = COALESCE((SELECT a.worker_id FROM task_attempts a WHERE a.id = ?), '')
WHERE id = ? AND status IN ('assigned', 'running')
  AND (` + sqlIsLatestAttempt + `)`

	// sqlRequeueTaskForWorkerFault is sqlRequeueTaskForRetry for a worker
	// fault: no backoff, and the avoidance left as it is, so a worker fault
	// on one worker keeps the avoidance an earlier job failure set on another.
	//
	// Binds: updated_at, the task, then sqlIsLatestAttempt's attempt, task,
	// task.
	sqlRequeueTaskForWorkerFault = `
UPDATE tasks
SET status = 'ready', assigned_worker_id = NULL, assigned_at = NULL,
    retry_after = NULL, updated_at = ?, failure_reason = ''
WHERE id = ? AND status IN ('assigned', 'running')
  AND (` + sqlIsLatestAttempt + `)`

	// sqlRequeueTaskForWorkerFaultAvoiding is sqlRequeueTaskForWorkerFault that
	// also makes the task avoid the faulting worker until the bound instant,
	// unless it already avoids a worker until later. Both columns test the
	// row's old avoid_worker_until (SET reads values from before the update).
	//
	// Binds: updated_at, the new avoid_worker_until (for the id's test), the
	// faulting attempt, the new avoid_worker_until twice (test and value), the
	// task, then sqlIsLatestAttempt's attempt, task, task.
	sqlRequeueTaskForWorkerFaultAvoiding = `
UPDATE tasks
SET status = 'ready', assigned_worker_id = NULL, assigned_at = NULL,
    retry_after = NULL, updated_at = ?, failure_reason = '',
    avoid_worker_id = CASE WHEN avoid_worker_until > ?
        THEN avoid_worker_id
        ELSE COALESCE((SELECT a.worker_id FROM task_attempts a WHERE a.id = ?), '') END,
    avoid_worker_until = CASE WHEN avoid_worker_until > ?
        THEN avoid_worker_until ELSE ? END
WHERE id = ? AND status IN ('assigned', 'running')
  AND (` + sqlIsLatestAttempt + `)`

	// sqlRetryTasksSet revives a task, clearing the genuine-failure state a
	// retry gives a clean slate: failed_attempts back to zero and any backoff
	// stamp removed. A task whose step is still ready (a sibling in flight) is
	// revived ready, since nothing releases a pending task in a ready step; any
	// other is revived pending for ResolveDependencies to release. 'running' is
	// treated as ready for rows written outside the store operations (no store
	// operation writes it). sqlRetryTasksPrefix and
	// sqlRetryTasksKeepAvoidancePrefix complete it.
	sqlRetryTasksSet = `
UPDATE tasks
SET    status = CASE WHEN (SELECT s.status FROM steps s WHERE s.id = tasks.step_id) IN ('ready', 'running')
                     THEN 'ready' ELSE 'pending' END,
       updated_at = ?, unschedulable_reason = '',
       failed_attempts = 0, retry_after = NULL, failure_reason = ''`

	// sqlRetryTasksWhere selects the job's failed/canceled tasks.
	sqlRetryTasksWhere = `
WHERE  job_id = ? AND status IN ('failed', 'canceled')`

	// sqlRetryTasksPrefix is RetryTasks' revive: the operator's retry, which
	// also clears the task's avoidance of the worker that last failed it. An
	// optional suffix (an "AND id IN (?, …)" chunk) and sqlRetryTasksReturning
	// are appended at call time.
	sqlRetryTasksPrefix = sqlRetryTasksSet + `,
       avoid_worker_id = '', avoid_worker_until = NULL` + sqlRetryTasksWhere

	// sqlRetryTasksKeepAvoidancePrefix is RetryTasksAndDependents' revive: the
	// retry of what a worker failed, which keeps the avoidance so the retried
	// tasks still keep off that worker. An optional suffix (an "AND id IN (?,
	// …)" chunk, or sqlRetryUpstreamCanceled) and sqlRetryTasksReturning are
	// appended at call time.
	sqlRetryTasksKeepAvoidancePrefix = sqlRetryTasksSet + sqlRetryTasksWhere

	// sqlRetryTasksReturning hands back exactly the revived rows, as they are
	// after the update (I2).
	sqlRetryTasksReturning = ` RETURNING ` + taskCols

	// sqlRetryUpstreamCanceled narrows sqlRetryTasksKeepAvoidancePrefix to the
	// tasks a failed upstream step cascade-canceled; the reason is bound.
	sqlRetryUpstreamCanceled = ` AND status = 'canceled' AND failure_reason = ?`

	// sqlRetryResetSteps resets any terminal step that now owns a pending task
	// (i.e. a task this retry just revived) back to pending.
	sqlRetryResetSteps = `
UPDATE steps
SET    status = 'pending', updated_at = ?
WHERE  job_id = ? AND status IN ('failed', 'canceled')
  AND  EXISTS (SELECT 1 FROM tasks t WHERE t.step_id = steps.id AND t.status = 'pending')`

	// sqlRetryResetJob resets the job to pending when it is currently terminal
	// or auto-parked (paused with a park_reason), also clearing its
	// genuine-failure state so the job restarts with a clean failure count and
	// no stale park reason. A manually paused job (empty park_reason) is left
	// paused — retrying its tasks must not override the operator's pause.
	// A retried job is pending, so its dependency hold is cleared.
	sqlRetryResetJob = `
UPDATE jobs
SET    status = 'pending', completed_at = NULL, updated_at = ?,
       failed_attempts = 0, park_reason = '', dependency_hold = false
WHERE  id = ?
  AND  (status IN ('failed', 'canceled') OR (status = 'paused' AND park_reason != ''))`
)

func scanTask(row scanner) (store.Task, error) {
	var t store.Task
	var paramsJSON, status string
	var assignedWorkerID, assignedAt sql.NullString
	var createdAt, updatedAt string
	var reqCores sql.NullInt64
	var retryAfter, avoidUntil sql.NullString

	if err := row.Scan(
		&t.ID, &t.JobID, &t.StepID, &t.Name, &paramsJSON, &status,
		&assignedWorkerID, &assignedAt, &createdAt, &updatedAt, &reqCores,
		&t.UnschedulableReason, &t.FailedAttempts, &retryAfter, &t.FailureReason,
		&t.AvoidWorkerID, &avoidUntil,
	); err != nil {
		return store.Task{}, err
	}

	t.Status = store.TaskStatus(status)
	t.AssignedWorkerID = assignedWorkerID.String
	t.AssignedAt = nullTextToTime(assignedAt)
	t.CreatedAt = mustTime(createdAt)
	t.UpdatedAt = mustTime(updatedAt)
	t.RetryAfter = nullTextToTime(retryAfter)
	t.AvoidWorkerUntil = nullTextToTime(avoidUntil)
	if reqCores.Valid {
		v := int(reqCores.Int64)
		t.RequiredCores = &v
	}

	params, err := unmarshalJSON(paramsJSON, map[string]string{})
	if err != nil {
		return store.Task{}, err
	}
	t.Parameters = params

	return t, nil
}

// GetTask implements [store.TaskStore].
func (s *Store) GetTask(ctx context.Context, id string) (store.Task, error) {
	row := s.stmtGetTask.QueryRowContext(ctx, id)
	out, err := scanTask(row)
	return out, mapErr(err)
}

// taskSortColumns maps [store.TaskSortField] values to safe SQL column names.
var taskSortColumns = map[store.TaskSortField]string{
	store.TaskSortByCreatedAt: "created_at",
	store.TaskSortByStatus:    "status",
	store.TaskSortByUpdatedAt: "updated_at",
	store.TaskSortByName:      "name",
}

// ListTasks implements [store.TaskStore].
// Dynamic filters use parameterised ad-hoc queries due to the variable WHERE
// clause. The sort column is looked up from a hard-coded allow-list.
func (s *Store) ListTasks(ctx context.Context, opts store.ListTasksOptions) (store.Page[store.Task], error) {
	opts.Pagination.Validate() //nolint:errcheck // Validate only clamps; never errors

	where := ` WHERE 1=1`
	args := make([]any, 0, 4)

	if opts.JobID != "" {
		where += ` AND job_id = ?`
		args = append(args, opts.JobID)
	}
	if opts.StepID != "" {
		where += ` AND step_id = ?`
		args = append(args, opts.StepID)
	}
	if len(opts.Statuses) > 0 {
		// Build a parameterised IN clause: status IN (?, ?, …)
		placeholders := make([]byte, 0, 2*len(opts.Statuses)-1)
		for i, s := range opts.Statuses {
			if i > 0 {
				placeholders = append(placeholders, ',')
			}
			placeholders = append(placeholders, '?')
			args = append(args, string(s))
		}
		where += ` AND status IN (` + string(placeholders) + `)`
	} else if opts.Status != "" {
		where += ` AND status = ?`
		args = append(args, string(opts.Status))
	}
	if opts.WorkerID != "" {
		where += ` AND assigned_worker_id = ?`
		args = append(args, opts.WorkerID)
	}

	var total int
	if err := s.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`+where, args...).Scan(&total); err != nil {
		return store.Page[store.Task]{}, mapErr(err)
	}

	col, ok := taskSortColumns[opts.SortBy]
	if !ok {
		col = "created_at"
	}
	dir := sortDirKeyword(opts.SortDir)

	// col comes from taskSortColumns (hard-coded allow-list); dir is "ASC" or
	// "DESC" from sortDirKeyword; orderByClause renders both, with an id
	// tie-break; where uses only ? placeholders for user values.
	q := `SELECT ` + taskCols + ` FROM tasks` + where +
		orderByClause(col, dir, false) +
		` LIMIT ? OFFSET ?`
	rows, err := s.r.QueryContext(ctx, q, append(args, opts.Pagination.Limit, opts.Pagination.Offset)...)
	if err != nil {
		return store.Page[store.Task]{}, mapErr(err)
	}
	defer rows.Close()

	tasks := make([]store.Task, 0)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return store.Page[store.Task]{}, err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return store.Page[store.Task]{}, err
	}
	return store.Page[store.Task]{
		Items:  tasks,
		Total:  total,
		Limit:  opts.Pagination.Limit,
		Offset: opts.Pagination.Offset,
	}, nil
}

// SetTaskUnschedulableReason implements [store.TaskStore]. A task that is no
// longer ready is a guarded no-op returning (false, nil); only an unknown task
// is an error.
func (s *Store) SetTaskUnschedulableReason(ctx context.Context, id, reason string) (bool, error) {
	res, err := s.execStmt(ctx, "set task unschedulable reason", s.stmtSetTaskUnschedulableReason,
		reason, TimeText(time.Now().UTC()), id)
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		return true, nil
	}
	if _, err := s.GetTask(ctx, id); err != nil {
		return false, err // ErrNotFound
	}
	return false, nil // no longer ready: a guarded no-op
}

// reclaimBatch bounds how many candidates one transaction resets, keeping
// the IN list and the locks one transaction holds small.
const reclaimBatch = 500

// ReclaimStaleAssignedTasks implements [store.TaskStore].
//
// It lists the stale assignments unlocked, then, a batch at a time, locks the
// batch's job rows sorted by id and resets the batch with a re-guarded UPDATE
// … RETURNING, then closes each reset task's running attempts and releases
// their claims (I3). The returned set is the RETURNING set: exactly what was
// reset (I2), so the scheduler never has to look an attempt up after the fact
// and cannot close the new attempt of a task leased again in between. Each
// batch commits on its own, so on error the result lists the tasks earlier
// batches reclaimed. Candidates named in skip are dropped before batching.
//
// Order: no task row is locked before its job row (every job-level operation
// locks the job first, so the reverse would deadlock), and the job lock is what
// orders the reaper against CompleteTaskAttempt, which writes the attempt
// before the task, the reverse of the reaper. Within the transaction the tasks
// are reset before their attempts are closed, so a worker's report already
// holding a task row is waited for and the re-check then skips the task it
// moved; closing attempts first would let a report move the task (assigned to
// running, say) after its attempt was already closed as failed. A LeaseTask is
// not a competitor: it moves a ready row, which the re-check does not match,
// and the task it leaves assigned is not stale.
func (s *Store) ReclaimStaleAssignedTasks(ctx context.Context, cutoff time.Time, skip map[string]bool) ([]store.Task, error) {
	cutoffText := TimeText(cutoff.UTC())
	cands, err := s.staleAssignedCandidates(ctx, cutoffText)
	if err != nil {
		return nil, err
	}
	cands = slices.DeleteFunc(cands, func(c staleCandidate) bool { return skip[c.taskID] })
	var reclaimed []store.Task
	for batch := range slices.Chunk(cands, reclaimBatch) {
		got, err := s.reclaimStaleBatch(ctx, batch, cutoffText)
		if err != nil {
			return reclaimed, err
		}
		reclaimed = append(reclaimed, got...)
	}
	return reclaimed, nil
}

// staleCandidate is a stale assignment the reaper will re-check under its job
// row's lock.
type staleCandidate struct{ taskID, jobID string }

// staleAssignedCandidates lists, in task id order, the stale assignments and
// their jobs, unlocked. The read goes through the write pool so that it sees
// this store's own committed writes. The list need not be fresh: each
// candidate is reset only under its job's lock and the UPDATE's re-check, so a
// stale entry is skipped and a missing one is found by the next sweep.
func (s *Store) staleAssignedCandidates(ctx context.Context, cutoffText string) ([]staleCandidate, error) {
	rows, err := s.w.QueryContext(ctx, sqlStaleAssignedCandidates, cutoffText)
	if err != nil {
		return nil, fmt.Errorf("store: list stale assigned tasks: %w", mapErr(err))
	}
	defer rows.Close()
	var out []staleCandidate
	for rows.Next() {
		var c staleCandidate
		if err := rows.Scan(&c.taskID, &c.jobID); err != nil {
			return nil, fmt.Errorf("store: scan stale assigned task: %w", err)
		}
		out = append(out, c)
	}
	return out, mapErr(classifyErr(s.d, rows.Err()))
}

// reclaimStaleBatch resets one batch of candidates in one transaction: their
// job rows locked sorted by id, then the re-guarded reset, then each reset
// task's attempts and claims. Server time stamps updated_at, ended_at and
// released_at alike.
func (s *Store) reclaimStaleBatch(ctx context.Context, batch []staleCandidate, cutoffText string) ([]store.Task, error) {
	jobIDs := make([]string, 0, len(batch))
	args := make([]any, 0, len(batch)+2)
	nowText := TimeText(time.Now().UTC())
	args = append(args, nowText) // sqlReclaimTaskSet's updated_at
	for _, c := range batch {
		jobIDs = append(jobIDs, c.jobID)
		args = append(args, c.taskID)
	}
	args = append(args, cutoffText)
	anchors, _ := jobAnchors(jobIDs)
	placeholders := qmarks(len(batch))
	// placeholders holds only "?" marks; every value is bound.
	query := sqlReclaimTaskSet + ` WHERE id IN (` + placeholders + `)` + sqlReclaimStaleAssignedSuffix

	return inTxValue(ctx, s, "reclaim stale assigned tasks", func(tx *dbTx) ([]store.Task, txOutcome, error) {
		if err := tx.lockAnchors(ctx, anchors...); err != nil {
			return nil, txRollback, err
		}
		reclaimed, err := queryTasksTx(ctx, tx, query, args...)
		if err != nil {
			return nil, txRollback, fmt.Errorf("store: reclaim stale assigned tasks: %w", err)
		}
		if len(reclaimed) == 0 {
			return nil, txRollback, nil // every candidate moved on; the rollback ends the transaction
		}
		if err := closeTasksAttemptsTx(ctx, tx, taskIDs(reclaimed), store.AttemptStatusFailed, "", nowText); err != nil {
			return nil, txRollback, err
		}
		return reclaimed, txCommit, nil
	})
}

// ListReadyTasks implements [store.TaskStore].
func (s *Store) ListReadyTasks(ctx context.Context, farmID string, queueIDs []string, now time.Time, limit int) ([]store.Task, error) {
	var rows *sql.Rows
	var err error
	if len(queueIDs) == 0 {
		rows, err = s.stmtListReadyTasks.QueryContext(ctx, farmID, farmID, TimeText(now), limit)
	} else {
		args := append([]any{farmID, farmID, TimeText(now)}, stringArgs(queueIDs)...)
		args = append(args, limit)
		// qmarks holds only "?" marks; every queue ID is bound.
		query := sqlListReadyTasksScope + `
  AND  j.queue_id IN (` + qmarks(len(queueIDs)) + `)` + sqlListReadyTasksOrder
		rows, err = s.r.QueryContext(ctx, query, args...)
	}
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var tasks []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// ListTasksFailedOnWorker implements [store.TaskStore].
func (s *Store) ListTasksFailedOnWorker(ctx context.Context, workerID string, since time.Time, after store.FailedOnWorker, limit int) ([]store.FailedOnWorker, error) {
	page := store.Pagination{Limit: limit}
	page.Validate() //nolint:errcheck // Validate only clamps; never errors
	rows, err := s.r.QueryContext(ctx, sqlListTasksFailedOnWorker, workerID, TimeText(since), after.JobID, after.JobID, after.TaskID, page.Limit)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var out []store.FailedOnWorker
	for rows.Next() {
		var f store.FailedOnWorker
		if err := rows.Scan(&f.TaskID, &f.JobID); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, f)
	}
	return out, mapErr(rows.Err())
}

// ListParkedJobsFailedOnWorker implements [store.TaskStore].
func (s *Store) ListParkedJobsFailedOnWorker(ctx context.Context, workerID string, since time.Time) ([]store.ParkedJobFailureShare, error) {
	rows, err := s.r.QueryContext(ctx, sqlListParkedJobsFailedOnWorker, workerID, TimeText(since), workerID, TimeText(since))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var out []store.ParkedJobFailureShare
	for rows.Next() {
		var p store.ParkedJobFailureShare
		if err := rows.Scan(&p.JobID, &p.WorkerFailures, &p.TotalFailures); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, p)
	}
	return out, mapErr(rows.Err())
}

// CountActiveTasksInQueue implements [store.TaskStore].
func (s *Store) CountActiveTasksInQueue(ctx context.Context, queueID string) (int, error) {
	var n int
	err := s.stmtCountActiveTasksInQueue.QueryRowContext(ctx, queueID).Scan(&n)
	return n, mapErr(err)
}

// CountActiveTasksInFarm implements [store.TaskStore].
func (s *Store) CountActiveTasksInFarm(ctx context.Context, farmID string) (int, error) {
	var n int
	err := s.stmtCountActiveTasksInFarm.QueryRowContext(ctx, farmID).Scan(&n)
	return n, mapErr(err)
}

// CountReadyTasksByQueue implements [store.TaskStore].
// Returns a map of (queue ID, job farm ID) → leasable ready-task count for the
// given farm's jobs. Queues with zero leasable tasks are omitted.
func (s *Store) CountReadyTasksByQueue(ctx context.Context, farmID string, now time.Time) (map[store.QueueFarm]int, error) {
	rows, err := s.stmtCountReadyTasksByQueue.QueryContext(ctx, farmID, farmID, TimeText(now.UTC()))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	counts := make(map[store.QueueFarm]int)
	for rows.Next() {
		var k store.QueueFarm
		var n int
		if err := rows.Scan(&k.QueueID, &k.FarmID, &n); err != nil {
			return nil, err
		}
		counts[k] = n
	}
	return counts, rows.Err()
}

// readyStepRow holds the raw values of one sqlListReadyStepsScope or
// sqlListReadyStepDemand row up to its job's extensions, in select order.
type readyStepRow struct {
	sr        stepRow
	r         store.ReadyStep
	createdAt string
	exts      string
}

func (x *readyStepRow) dest() []any {
	return append(x.sr.dest(), &x.r.QueueID, &x.r.FarmID, &x.r.JobPriority, &x.createdAt, &x.exts)
}

func (x *readyStepRow) decode() (store.ReadyStep, error) {
	r := x.r
	var err error
	if r.Step, err = x.sr.decode(); err != nil {
		return store.ReadyStep{}, err
	}
	if r.JobCreatedAt, err = textToTime(x.createdAt); err != nil {
		return store.ReadyStep{}, err
	}
	var job store.Job
	if err := decodeDeclaredExtensions(x.exts, &job); err != nil {
		return store.ReadyStep{}, err
	}
	r.DeclaredExtensions, r.ExtensionsRecorded = job.DeclaredExtensions, job.ExtensionsRecorded
	return r, nil
}

// ListReadySteps implements [store.TaskStore].
func (s *Store) ListReadySteps(
	ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	nowText := TimeText(now.UTC())
	args := []any{farmID, farmID, nowText}
	if workerID != "" {
		args = append(args, nowText, workerID, workerID, nowText)
	}
	args = append(args, stringArgs(queueIDs)...)
	if after.JobID != "" {
		p, c := after.JobPriority, TimeText(after.JobCreatedAt)
		args = append(args, p, p, c, c, after.JobID, p, c, after.JobID, after.StepOrder, after.StepOrder, after.StepID)
	}
	args = append(args, limit)

	steps, err := s.readyStepsPage(ctx, readyStepsQuery(len(queueIDs), after.JobID != "", workerID != ""), args)
	if err != nil {
		return nil, err
	}
	out := make([]store.ReadyStep, 0, len(steps))
	for _, st := range steps {
		cores, err := s.readyStepReservations(ctx, st, workerID, nowText)
		if err != nil {
			return nil, err
		}
		for _, c := range cores {
			r := st.ReadyStep
			r.RequiredCores = c
			out = append(out, r)
		}
	}
	return out, nil
}

// readyStepsQuery is the ListReadySteps page query for a list of n queue IDs
// (0 = no queue filter), continuing after a cursor when after is set, and
// filtered for one worker's exclusions and avoidances when worker is set.
func readyStepsQuery(n int, after, worker bool) string {
	query := sqlListReadyStepsScope
	if worker {
		query += sqlReadyTaskNotAvoided + sqlListReadyStepsExistsEnd + sqlReadyStepJobNotExcluding
	} else {
		query += sqlListReadyStepsExistsEnd
	}
	if n > 0 {
		// qmarks holds only "?" marks; every queue ID is bound.
		query += sqlListReadyStepsQueues + qmarks(n) + ")"
	}
	if after {
		query += sqlListReadyStepsAfter
	}
	return query + sqlListReadyStepsOrder
}

// readyTasksInStepQuery is the ListReadyTasksInStep query for a declared
// reservation (declared) or an undeclared one, leaving out the tasks that avoid
// the worker when worker is set, continuing after a cursor when after is set.
func readyTasksInStepQuery(declared, after, worker bool) string {
	query := sqlListReadyTasksInStepScope + sqlReadyTasksUndeclared
	if declared {
		query = sqlListReadyTasksInStepScope + sqlReadyTasksDeclared
	}
	if worker {
		query += sqlReadyTaskNotAvoided
	}
	if after {
		query += sqlReadyTasksAfter
	}
	return query + sqlListReadyTasksInStepOrder
}

// pagedStep is one sqlListReadyStepsScope row: a step with the least and
// greatest declared reservation among its ready tasks and whether any is
// undeclared.
type pagedStep struct {
	store.ReadyStep

	minCores, maxCores sql.NullInt64
	undeclared         bool
}

// readyStepsPage runs a ListReadySteps page query and reads all its rows, so
// the rows are closed before any per-step read takes another connection.
func (s *Store) readyStepsPage(ctx context.Context, query string, args []any) ([]pagedStep, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var out []pagedStep
	for rows.Next() {
		var (
			x          readyStepRow
			p          pagedStep
			undeclared dbBool
		)
		if err := rows.Scan(append(x.dest(), &p.minCores, &p.maxCores, &undeclared)...); err != nil {
			return nil, mapErr(err)
		}
		if p.ReadyStep, err = x.decode(); err != nil {
			return nil, err
		}
		p.undeclared = bool(undeclared)
		out = append(out, p)
	}
	return out, mapErr(rows.Err())
}

// readyStepReservations returns the declared reservations (0 = undeclared)
// among st's leasable ready tasks, ascending, and for a worker ("" = none)
// only among those that do not avoid it. When every ready task of the step
// has the same one, the page's bounds name it: the page listed the step only
// for a task the worker may take, which has that reservation. Otherwise the
// step's leasable ready tasks are grouped by reservation.
func (s *Store) readyStepReservations(ctx context.Context, st pagedStep, workerID, nowText string) ([]int, error) {
	switch {
	case st.undeclared && !st.minCores.Valid:
		return []int{0}, nil
	case !st.undeclared && st.minCores.Valid && st.minCores.Int64 == st.maxCores.Int64:
		return []int{int(st.minCores.Int64)}, nil
	}
	query, args := sqlReadyStepReservations+sqlReadyStepReservationsGroup, []any{st.Step.ID, nowText}
	if workerID != "" {
		query = sqlReadyStepReservations + sqlReadyTaskNotAvoided + sqlReadyStepReservationsGroup
		args = append(args, nowText, workerID)
	}
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var cores []int
	for rows.Next() {
		var c int
		if err := rows.Scan(&c); err != nil {
			return nil, mapErr(err)
		}
		cores = append(cores, c)
	}
	return cores, mapErr(rows.Err())
}

// ListReadyStepDemand implements [store.TaskStore].
func (s *Store) ListReadyStepDemand(ctx context.Context, farmID string, now time.Time) ([]store.StepDemand, error) {
	rows, err := s.r.QueryContext(ctx, sqlListReadyStepDemand, farmID, farmID, TimeText(now.UTC()))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var out []store.StepDemand
	for rows.Next() {
		var (
			x readyStepRow
			d store.StepDemand
		)
		if err := rows.Scan(append(x.dest(), &x.r.RequiredCores, &d.Ready)...); err != nil {
			return nil, mapErr(err)
		}
		if d.ReadyStep, err = x.decode(); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, mapErr(rows.Err())
}

// ListReadyTasksInStep implements [store.TaskStore].
func (s *Store) ListReadyTasksInStep(
	ctx context.Context, stepID string, requiredCores int, workerID string, now time.Time, after store.TaskCursor, limit int,
) ([]store.Task, error) {
	nowText := TimeText(now.UTC())
	args := []any{"", "", nowText, stepID}
	if requiredCores != 0 {
		args = append(args, requiredCores)
	}
	if workerID != "" {
		args = append(args, nowText, workerID)
	}
	hasCursor := !after.CreatedAt.IsZero() || after.ID != ""
	if hasCursor {
		args = append(args, TimeText(after.CreatedAt), after.ID)
	}
	args = append(args, limit)
	query := readyTasksInStepQuery(requiredCores != 0, hasCursor, workerID != "")
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var tasks []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, mapErr(rows.Err())
}

// ListWorkerCommitments implements [store.TaskStore].
func (s *Store) ListWorkerCommitments(ctx context.Context, farmID string) (map[string]store.WorkerCommitment, error) {
	return s.workerCommitments(ctx, sqlWorkerCommitments, farmID, farmID)
}

// workerCommitments runs a query of commitmentCols and returns the commitments
// it reads, keyed by worker ID.
func (s *Store) workerCommitments(ctx context.Context, query string, args ...any) (map[string]store.WorkerCommitment, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	out := make(map[string]store.WorkerCommitment)
	for rows.Next() {
		var workerID, hostReqJSON string
		var tasks, declaredCores, undeclared int
		if err := rows.Scan(&workerID, &hostReqJSON, &tasks, &declaredCores, &undeclared); err != nil {
			return nil, mapErr(err)
		}
		req, err := unmarshalJSON(hostReqJSON, (*store.StepHostRequirements)(nil))
		if err != nil {
			return nil, err
		}
		out[workerID] = out[workerID].AddStep(req, tasks, declaredCores, undeclared)
	}
	return out, mapErr(rows.Err())
}

// retryChunkSize is how many task IDs one revive statement binds. A job's
// retry can name every task of a job (up to the million-task cap), far past the bind
// limit of either database, so the IDs are revived a chunk at a time inside
// the one transaction.
var retryChunkSize = 1000

// RetryTasks implements [store.TaskStore].
func (s *Store) RetryTasks(ctx context.Context, jobID string, taskIDs []string, now time.Time) ([]store.Task, error) {
	return s.retryTasks(ctx, jobID, taskIDs, false, now)
}

// RetryTasksAndDependents implements [store.TaskStore].
func (s *Store) RetryTasksAndDependents(ctx context.Context, jobID string, taskIDs []string, now time.Time) ([]store.Task, error) {
	if len(taskIDs) == 0 {
		return nil, nil
	}
	return s.retryTasks(ctx, jobID, taskIDs, true, now)
}

// retryTasks revives the job's failed/canceled tasks (all of them when
// taskIDs is nil, else the named ones, a chunk per statement) and, when
// dependents is set, refuses a canceled job and, once a named task revived,
// revives its upstream-failed cascade-canceled tasks; then it resets the
// steps and the job once, all under the job-row anchor in one transaction.
func (s *Store) retryTasks(ctx context.Context, jobID string, taskIDs []string, dependents bool, now time.Time) ([]store.Task, error) {
	// A non-nil but empty slice means "filter to exactly these (zero) IDs" →
	// nothing to revive. Short-circuit so we never emit "AND id IN ()".
	if taskIDs != nil && len(taskIDs) == 0 {
		return nil, nil
	}
	nowText := TimeText(now.UTC())

	return inTxValue(ctx, s, "retry tasks", func(tx *dbTx) ([]store.Task, txOutcome, error) {
		// The anchor is the job row, taken first. Each revive UPDATE ... RETURNING
		// yields the returned set itself, so no separate SELECT can miss a
		// concurrent writer.
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return nil, txRollback, err
		}
		if dependents {
			if err := refuseCanceledJobTx(ctx, tx, jobID); err != nil {
				return nil, txRollback, err
			}
		}
		revived, err := reviveTasksTx(ctx, tx, jobID, nowText, taskIDs, dependents)
		if err != nil {
			return nil, txRollback, err
		}
		if len(revived) == 0 {
			return nil, txCommit, nil
		}

		if _, err := tx.ExecContext(ctx, sqlRetryResetSteps, nowText, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: reset steps for job %s: %w", jobID, mapErr(err))
		}
		stamp, err := stampJobTx(ctx, tx, jobID, now)
		if err != nil {
			return nil, txRollback, fmt.Errorf("store: reset job %s: %w", jobID, err)
		}
		if _, err := tx.ExecContext(ctx, sqlRetryResetJob, stamp, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: reset job %s: %w", jobID, mapErr(err))
		}
		return revived, txCommit, nil
	})
}

// refuseCanceledJobTx returns [store.ErrJobCanceled] when the job is
// canceled. The caller holds the job-row anchor, so a cancel cannot commit
// between this read and the revive.
func refuseCanceledJobTx(ctx context.Context, tx *dbTx, jobID string) error {
	var status string
	if err := tx.QueryRowContext(ctx, sqlJobStatusByID, jobID).Scan(&status); err != nil {
		return fmt.Errorf("store: read job %s: %w", jobID, mapErr(err))
	}
	if store.JobStatus(status) == store.JobStatusCanceled {
		return store.ErrJobCanceled
	}
	return nil
}

// reviveTasksTx runs the revive statements of [Store.retryTasks]: the whole
// job when taskIDs is nil, else a statement per chunk of IDs, then, when
// dependents is set and a named task revived, the upstream-failed cascade.
func reviveTasksTx(ctx context.Context, tx *dbTx, jobID, nowText string, taskIDs []string, dependents bool) ([]store.Task, error) {
	var revived []store.Task
	revive := func(inSuffix string, args ...any) error {
		query := sqlRetryTasksPrefix + inSuffix + sqlRetryTasksReturning
		if dependents {
			query = sqlRetryTasksKeepAvoidancePrefix + inSuffix + sqlRetryTasksReturning
		}
		rows, err := queryTasksTx(ctx, tx, query, append([]any{nowText, jobID}, args...)...)
		if err != nil {
			return fmt.Errorf("store: retry tasks for job %s: %w", jobID, err)
		}
		revived = append(revived, rows...)
		return nil
	}
	if taskIDs == nil {
		if err := revive(""); err != nil {
			return nil, err
		}
	}
	for chunk := range slices.Chunk(taskIDs, retryChunkSize) {
		placeholders := qmarks(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if err := revive(" AND id IN ("+placeholders+")", args...); err != nil {
			return nil, err
		}
	}
	if dependents && len(revived) > 0 {
		if err := revive(sqlRetryUpstreamCanceled, store.FailureReasonUpstreamFailed); err != nil {
			return nil, err
		}
	}
	return revived, nil
}

// CountTasksByJob implements [store.TaskStore].
// Returns the number of tasks for the given job keyed by status.
// Statuses with zero tasks are omitted from the returned map.
func (s *Store) CountTasksByJob(ctx context.Context, jobID string) (map[store.TaskStatus]int, error) {
	rows, err := s.stmtCountTasksByJob.QueryContext(ctx, jobID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	counts := make(map[store.TaskStatus]int)
	for rows.Next() {
		var status store.TaskStatus
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

const sqlCountTasksByJobSteps = `
SELECT step_id, status, COUNT(*)
FROM   tasks
WHERE  job_id = ?
GROUP BY step_id, status`

// CountTasksByJobSteps implements [store.TaskStore].
func (s *Store) CountTasksByJobSteps(ctx context.Context, jobID string) (map[string]map[store.TaskStatus]int, error) {
	rows, err := s.r.QueryContext(ctx, sqlCountTasksByJobSteps, jobID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	counts := make(map[string]map[store.TaskStatus]int)
	for rows.Next() {
		var stepID string
		var status store.TaskStatus
		var n int
		if err := rows.Scan(&stepID, &status, &n); err != nil {
			return nil, mapErr(err)
		}
		if counts[stepID] == nil {
			counts[stepID] = make(map[store.TaskStatus]int)
		}
		counts[stepID][status] = n
	}
	return counts, mapErr(rows.Err())
}

// CountUnschedulableTasksByJob implements [store.TaskStore].
// Returns the number of ready tasks for the given job that carry a non-empty
// unschedulable reason.
func (s *Store) CountUnschedulableTasksByJob(ctx context.Context, jobID string) (int, error) {
	var n int
	err := s.stmtCountUnschedulableTasksByJob.QueryRowContext(ctx, jobID).Scan(&n)
	if err != nil {
		return 0, mapErr(err)
	}
	return n, nil
}

// FailureReasonSummary implements [store.TaskStore].
func (s *Store) FailureReasonSummary(ctx context.Context, jobID string) (store.FailureSummary, error) {
	rows, err := s.r.QueryContext(ctx, sqlFailureReasonSummary, jobID)
	if err != nil {
		return store.FailureSummary{}, mapErr(err)
	}
	defer rows.Close()

	var sum store.FailureSummary
	for rows.Next() {
		var reason string
		var n int
		if err := rows.Scan(&reason, &n); err != nil {
			return store.FailureSummary{}, err
		}
		if sum.DistinctReasons == 0 {
			sum.DominantReason = reason // first row = highest n (query is ordered)
		}
		sum.DistinctReasons++
		sum.FailedCount += n
	}
	return sum, mapErr(rows.Err())
}

// GetWorkerCommitment implements [store.TaskStore].
func (s *Store) GetWorkerCommitment(ctx context.Context, workerID string) (store.WorkerCommitment, error) {
	held, err := s.workerCommitments(ctx, sqlGetWorkerCommitment, workerID)
	return held[workerID], err
}

// closeFailedAttemptTx closes attemptID as failed if it is still running,
// then releases every claim it holds (invariant I3). The release is
// unconditional, so a redelivery is also safe; the UPDATE is a no-op when
// nothing is active. closed reports that this call closed the attempt, and
// workerID is then the attempt's worker. endedText stamps the attempt and
// serverText the claims' released_at.
func closeFailedAttemptTx(
	ctx context.Context, tx *dbTx, attemptID string, exitCode *int, sessionID, message, endedText, serverText string,
) (workerID string, closed bool, err error) {
	err = tx.QueryRowContext(ctx, sqlCloseAttemptAsFailed, endedText, nullInt(exitCode), sessionID, message, attemptID).Scan(&workerID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", false, mapErr(err)
	default:
		closed = true
	}
	if _, err = tx.ExecContext(ctx, sqlReleaseAttemptClaims, serverText, attemptID); err != nil {
		return "", false, mapErr(err)
	}
	return workerID, closed, nil
}

// requeueTaskTx runs sqlRequeueTaskForRetry, reporting whether it returned
// the task to ready. avoidAttempt is empty for no avoidance.
func requeueTaskTx(
	ctx context.Context, tx *dbTx, taskID, attemptID string, retryAfter, avoidUntil sql.NullString, avoidAttempt, updatedText string,
) (bool, error) {
	return execRequeueTx(ctx, tx, sqlRequeueTaskForRetry,
		retryAfter, updatedText, avoidUntil, avoidAttempt, taskID, attemptID, taskID, taskID)
}

// execRequeueTx runs a requeue statement, reporting whether it returned the
// task to ready.
func execRequeueTx(ctx context.Context, tx *dbTx, query string, args ...any) (bool, error) {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RecordTaskFailure implements [store.TaskStore].
//
// The attempt close, task increment, job increment and exclusion count run
// inside a single transaction. The counts are gated on the attempt's
// running→failed transition: closing the attempt (which only affects a row
// while it is still running) authorizes them, so an at-least-once redelivery
// of the same status message, whose attempt is already terminal, counts zero
// rows, skips every count, and returns the current counters instead. The
// failure is therefore counted exactly once per attempt, on the task, the job
// and the job's exclusion of the attempt's worker alike: all of them or none.
//
// Invariant I3: the same transaction releases the attempt's claims, so a
// closed attempt never keeps a usage slot. Anchor: the task's job row, taken
// before the first write; the exclusion row needs no anchor of its own. The
// statements run attempt close, claim release, then the counters; the claim
// release does not depend on the counters.
func (s *Store) RecordTaskFailure(
	ctx context.Context,
	attemptID, taskID string,
	exitCode *int,
	sessionID, message string,
	workerFault bool,
	p store.ExclusionPolicy,
	now time.Time,
) (store.TaskFailureResult, error) {
	// now is the worker's reported time and stamps only the attempt. The
	// claims' released_at, the task and job rows' updated_at and the
	// exclusion take server time: a skewed worker clock could otherwise put a
	// release before its claim, or date a row after the server-stamped writes
	// that follow it.
	endedText := TimeText(now.UTC())
	serverNow := time.Now().UTC()
	serverText := TimeText(serverNow)

	return inTxValue(ctx, s, "record task failure", func(tx *dbTx) (store.TaskFailureResult, txOutcome, error) {
		var out store.TaskFailureResult
		jobID, err := lockTaskJobTx(ctx, tx, taskID)
		if err != nil {
			return out, txRollback, err // no such task => ErrNotFound
		}
		workerID, closed, err := closeFailedAttemptTx(ctx, tx, attemptID, exitCode, sessionID, message, endedText, serverText)
		if err != nil {
			return out, txRollback, err
		}

		if !closed {
			// Redelivery (or unknown attempt): the attempt is already terminal, so
			// do not re-count. Return the current counters so the caller's decision
			// is identical to the first delivery. No matching task ⇒ ErrNotFound.
			if err = tx.QueryRowContext(ctx, sqlReadFailureCounts, taskID).Scan(&out.TaskFailed, &out.JobFailed); err != nil {
				return store.TaskFailureResult{}, txRollback, mapErr(err)
			}
			return out, txCommit, nil
		}

		// First close of this attempt: count the failure exactly once.
		if err = tx.QueryRowContext(ctx, sqlRecordTaskFailure, serverText, taskID).Scan(&out.TaskFailed); err != nil {
			return store.TaskFailureResult{}, txRollback, mapErr(err)
		}
		jobStamp, err := stampJobTx(ctx, tx, jobID, serverNow)
		if err != nil {
			return store.TaskFailureResult{}, txRollback, err
		}
		if err = tx.QueryRowContext(ctx, sqlIncrementJobFailure, jobStamp, jobID).Scan(&out.JobFailed); err != nil {
			return store.TaskFailureResult{}, txRollback, mapErr(err)
		}
		if out.Exclusion, err = recordWorkerJobFailureTx(ctx, tx, jobID, workerID, workerFault, p, serverNow); err != nil {
			return store.TaskFailureResult{}, txRollback, err
		}
		out.FirstClose = true
		return out, txCommit, nil
	})
}

// RecordWorkerFault implements [store.TaskStore]: the attempt close and claim
// release of RecordTaskFailure without its task and job counters, its
// exclusion count (as a worker fault) when this call closed the attempt, then
// the requeue of RequeueTaskForRetry with no backoff and the avoidance the
// interface describes, in one transaction under the task's job-row anchor. The requeue
// guard runs whether or not this call closed the attempt, so a crash-recovery
// redelivery still requeues. now is the worker's reported time and stamps
// only the attempt, as for RecordTaskFailure; everything else takes server
// time.
func (s *Store) RecordWorkerFault(
	ctx context.Context,
	attemptID, taskID string,
	exitCode *int,
	sessionID, message string,
	p store.ExclusionPolicy,
	avoidUntil, now time.Time,
) (requeued, firstClose bool, ex store.ExclusionUpdate, err error) {
	endedText := TimeText(now.UTC())
	serverNow := time.Now().UTC()
	serverText := TimeText(serverNow)

	type result struct {
		requeued, firstClose bool
		ex                   store.ExclusionUpdate
	}
	r, err := inTxValue(ctx, s, "record worker fault", func(tx *dbTx) (result, txOutcome, error) {
		jobID, err := lockTaskJobTx(ctx, tx, taskID)
		if err != nil {
			return result{}, txRollback, err // no such task => ErrNotFound
		}
		workerID, closed, err := closeFailedAttemptTx(ctx, tx, attemptID, exitCode, sessionID, message, endedText, serverText)
		if err != nil {
			return result{}, txRollback, err
		}
		var out result
		if closed {
			if out.ex, err = recordWorkerJobFailureTx(ctx, tx, jobID, workerID, true, p, serverNow); err != nil {
				return result{}, txRollback, err
			}
			out.firstClose = true
		}
		if avoidUntil.IsZero() {
			out.requeued, err = execRequeueTx(ctx, tx, sqlRequeueTaskForWorkerFault,
				serverText, taskID, attemptID, taskID, taskID)
		} else {
			until := TimeText(avoidUntil)
			out.requeued, err = execRequeueTx(ctx, tx, sqlRequeueTaskForWorkerFaultAvoiding,
				serverText, until, attemptID, until, until, taskID, attemptID, taskID, taskID)
		}
		if err != nil {
			return result{}, txRollback, err
		}
		return out, txCommit, nil
	})
	return r.requeued, r.firstClose, r.ex, err
}

// RequeueTaskForRetry implements [store.TaskStore]. Zero rows (task missing,
// no longer assigned/running, or attemptID not the task's latest attempt) is a
// no-op reported as false, not an error, so a stale redelivery never naks into
// a redelivery loop.
//
// Anchor: the task's job row, so the latest-attempt check in the guard cannot
// be overtaken by a lease committing a new attempt (a lease holds the job row
// shared).
func (s *Store) RequeueTaskForRetry(ctx context.Context, taskID, attemptID string, retryAfter, avoidUntil, now time.Time) (bool, error) {
	avoidAttempt, until := "", sql.NullString{}
	if !avoidUntil.IsZero() {
		avoidAttempt, until = attemptID, nullTimeToText(&avoidUntil)
	}
	return inTxValue(ctx, s, "requeue task for retry", func(tx *dbTx) (bool, txOutcome, error) {
		if _, err := lockTaskJobTx(ctx, tx, taskID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, txRollback, nil // missing task: a no-op, not an error
			}
			return false, txRollback, err
		}
		requeued, err := requeueTaskTx(ctx, tx, taskID, attemptID, nullTimeToText(&retryAfter), until, avoidAttempt, TimeText(now.UTC()))
		if err != nil {
			return false, txRollback, err
		}
		return requeued, txCommit, nil
	})
}
