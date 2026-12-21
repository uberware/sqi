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

const (
	// sqlCASTaskStatus is the I1 guard for a task status write: it lands only
	// while the task still holds the status the caller validated against.
	// unschedulable_reason is only meaningful while a task is ready (set by the
	// scheduler sweep), so it is cleared here so a task carries no stale
	// annotation once it leaves ready for any reason.
	sqlCASTaskStatus = `
UPDATE tasks SET status = ?, updated_at = ?, unschedulable_reason = ''
WHERE id = ? AND status = ?`

	// sqlCloseRunningAttempt closes an attempt only while it is still running,
	// so a redelivered terminal report never rewrites an attempt the server
	// already closed. An empty session or message leaves the stored value. Its
	// binds are status, exit_code, ended_at, session_id, message, id.
	sqlCloseRunningAttempt = `
UPDATE task_attempts
SET    status = ?, exit_code = ?, ended_at = ?,
       session_id = COALESCE(NULLIF(?, ''), session_id),
       message = COALESCE(NULLIF(?, ''), message)
WHERE  id = ? AND status = 'running'`

	sqlTaskJobID = `SELECT job_id FROM tasks WHERE id = ?`

	// sqlIsLatestAttempt reports whether an attempt is one of its task's attempts
	// with the highest attempt_number. An attempt that does not exist, or that
	// belongs to another task, is not. Its binds are attempt id, task id, task id.
	sqlIsLatestAttempt = `
SELECT EXISTS (
  SELECT 1 FROM task_attempts a
  WHERE  a.id = ? AND a.task_id = ?
    AND  a.attempt_number = (SELECT MAX(attempt_number) FROM task_attempts WHERE task_id = ?))`

	// casMaxAttempts bounds the compare-and-set loop. On SQLite the guarded
	// UPDATE can never miss, because the transaction is serialized; under
	// Postgres READ COMMITTED a miss means another writer moved the task
	// between this transaction's read and write, and re-reading inside the same
	// transaction sees the committed value.
	casMaxAttempts = 3
)

// casResult is the outcome of [casTaskStatusTx].
type casResult int

const (
	// casApplied means the task moved to the requested status.
	casApplied casResult = iota
	// casSame means the task already held the requested status; nothing was
	// written.
	casSame
	// casRejected means the status was not written: the state machine refused
	// the arrow, the task does not exist, or the status kept changing. The
	// error returned alongside says which.
	casRejected
)

// casWriteTaskStatus writes to only while the task still holds observed.
func casWriteTaskStatus(ctx context.Context, tx *dbTx, id string, observed, to store.TaskStatus, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, sqlCASTaskStatus, string(to), TimeText(now.UTC()), id, string(observed))
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, mapErr(err)
	}
	return n == 1, nil
}

// casTaskStatusTx is invariant I1 for tasks: read the status, validate the
// arrow, write only while the status is unchanged, and retry a bounded number
// of times when it was not. Writing the current status is casSame (a no-op);
// an illegal arrow is casRejected, with the validation error returned
// alongside it so callers can wrap it. An unknown task is casRejected with
// [store.ErrNotFound].
func casTaskStatusTx(ctx context.Context, tx *dbTx, id string, to store.TaskStatus, now time.Time) (casResult, error) {
	for range casMaxAttempts {
		var current string
		if err := tx.QueryRowContext(ctx, sqlSelectTaskStatus, id).Scan(&current); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return casRejected, store.ErrNotFound
			}
			return casRejected, fmt.Errorf("store: select task status: %w", mapErr(err))
		}
		if store.TaskStatus(current) == to {
			return casSame, nil
		}
		if err := store.ValidateTaskTransition(store.TaskStatus(current), to); err != nil {
			return casRejected, fmt.Errorf("store: task %s: %w", id, err)
		}
		ok, err := casWriteTaskStatus(ctx, tx, id, store.TaskStatus(current), to, now)
		if err != nil {
			return casRejected, err
		}
		if ok {
			return casApplied, nil
		}
	}
	return casRejected, fmt.Errorf("store: task %s: status kept changing under compare-and-set", id)
}

// closeAttemptAndReleaseTx is invariant I3 inside an open transaction: close
// the attempt if it is still running, then release every claim it holds. The
// release is unconditional so a redelivery (attempt already closed) and an
// attempt that never held a claim are both harmless no-ops. The attempt's
// ended_at is the worker's c.EndedAt; the claims' released_at is server time
// (releasedText), as for every claim release, so a skewed worker clock cannot
// put it before the claim's claimed_at.
func closeAttemptAndReleaseTx(ctx context.Context, tx *dbTx, c store.AttemptCompletion, endedText, releasedText string) error {
	if _, err := tx.ExecContext(ctx, sqlCloseRunningAttempt,
		string(c.AttemptStatus), nullInt(c.ExitCode), endedText, c.SessionID, c.Message, c.AttemptID); err != nil {
		return fmt.Errorf("store: close attempt %s: %w", c.AttemptID, mapErr(err))
	}
	if _, err := tx.ExecContext(ctx, sqlReleaseAttemptClaims, releasedText, c.AttemptID); err != nil {
		return fmt.Errorf("store: release claims of attempt %s: %w", c.AttemptID, mapErr(err))
	}
	return nil
}

// CompleteTaskAttempt implements [store.TaskStore].
//
// Anchor: the task's job row, the parent every job-level operation (cancel,
// retry, finalize) locks, so this is ordered against them on Postgres. The
// statements run in this order: close the attempt, release its claims, then
// move the task. The claims are released before the task row is touched, and
// the release commits even when the task move is refused, so a canceled task's
// late report still frees its pool slots. The latest-attempt check runs after
// the release and before the task move. The job anchor makes the two one step:
// LeaseTask holds the task's job row FOR SHARE, so a lease in flight is waited
// for and its attempt is seen by the check, and a later lease waits for this
// commit. No lease can add a newer attempt between the check and the
// compare-and-set's read (which would make a superseded report look current),
// so no task-row lock is needed. On SQLite the single write connection gives
// the same.
func (s *Store) CompleteTaskAttempt(ctx context.Context, c store.AttemptCompletion) (store.CompletionResult, error) {
	return inTxValue(ctx, s, "complete task attempt", func(tx *dbTx) (store.CompletionResult, txOutcome, error) {
		jobID, err := lockTaskJobTx(ctx, tx, c.TaskID)
		if err != nil {
			return store.CompletionResult{}, txRollback, err // no such task => ErrNotFound
		}
		// Server time stamps the claims' released_at and the task row's updated_at:
		// c.EndedAt comes from the worker's clock and belongs to the attempt only.
		now := time.Now().UTC()
		if err := closeAttemptAndReleaseTx(ctx, tx, c, TimeText(c.EndedAt.UTC()), TimeText(now)); err != nil {
			return store.CompletionResult{}, txRollback, err
		}
		result, err := applyCompletionTx(ctx, tx, c, jobID, now)
		if err != nil {
			return store.CompletionResult{}, txRollback, err
		}
		return result, txCommit, nil
	})
}

// applyCompletionTx is the task half of [Store.CompleteTaskAttempt], run after
// the attempt close and claim release in the same transaction. A report from an
// attempt that is not the task's latest is refused before the task is read: the
// reaper or an offline sweep closed that attempt and a new lease replaced it,
// and the legal arrow assigned/running -> succeeded/failed/canceled would
// otherwise end the task while the new attempt is open and holds its claims
// (I3), or undo a cancel-then-retry. A task out of flight (neither assigned nor
// running, and not already at the reported status) is refused the same way.
// Otherwise the task moves by compare-and-set, and the failure reason is
// stamped only when it lands. jobID is the task's job, whose anchor tx holds.
func applyCompletionTx(ctx context.Context, tx *dbTx, c store.AttemptCompletion, jobID string, now time.Time) (store.CompletionResult, error) {
	var latest bool
	if err := tx.QueryRowContext(ctx, sqlIsLatestAttempt, c.AttemptID, c.TaskID, c.TaskID).Scan(&latest); err != nil {
		return store.CompletionResult{}, fmt.Errorf("store: latest attempt of task %s: %w", c.TaskID, mapErr(err))
	}
	if !latest {
		return store.CompletionResult{Rejected: true}, nil
	}
	// A worker report moves only a task in flight. A task already holding the
	// reported status is a redelivery, or the echo of a server-side cancel, and
	// goes on to the compare-and-set's same-status no-op; any other
	// out-of-flight task (back in ready or pending through a retry, with no new
	// lease) is refused, so a late cancel echo cannot re-cancel a retried task.
	var current string
	if err := tx.QueryRowContext(ctx, sqlSelectTaskStatus, c.TaskID).Scan(&current); err != nil {
		return store.CompletionResult{}, mapErr(err)
	}
	if cur := store.TaskStatus(current); cur != c.TaskStatus && cur != store.TaskStatusAssigned && cur != store.TaskStatusRunning {
		return store.CompletionResult{Rejected: true}, nil
	}
	cas, err := casTaskStatusTx(ctx, tx, c.TaskID, c.TaskStatus, now)
	switch {
	case cas == casRejected && errors.Is(err, store.ErrInvalidTransition):
		// The task is in flight (the guard above) but the state machine refuses
		// the move. Only the task write is refused: the attempt close and claim
		// release before this still commit.
		return store.CompletionResult{Rejected: true}, nil
	case err != nil:
		return store.CompletionResult{}, err
	case c.FailureReason != "":
		if _, err := tx.ExecContext(ctx, sqlSetTaskFailureReason, c.FailureReason, TimeText(now), c.TaskID); err != nil {
			return store.CompletionResult{}, fmt.Errorf("store: stamp failure reason on task %s: %w", c.TaskID, mapErr(err))
		}
	}
	// A succeeded task's run time is stored once, here, from the attempt this
	// report just closed (the latest, checked above). Nothing moves a task out
	// of succeeded or gives it a newer attempt afterwards, so the stored value
	// stays the one the remaining-time read would derive from the attempts.
	// A success also clears the attempt's worker's failure record for the
	// job, under the job anchor RecordTaskFailure takes too.
	if c.TaskStatus == store.TaskStatusSucceeded {
		if err := refreshTaskRunMs(ctx, tx, c.TaskID); err != nil {
			return store.CompletionResult{}, err
		}
		if err := deleteWorkerJobExclusionTx(ctx, tx, jobID, c.AttemptID); err != nil {
			return store.CompletionResult{}, err
		}
	}
	return store.CompletionResult{Applied: true}, nil
}

const (
	// sqlSelectActiveJobTasks reads the tasks a job cancel is about to move out
	// of assigned/running, with their worker still set: the UPDATE that follows
	// clears it, and RETURNING cannot report the pre-update value (I2).
	sqlSelectActiveJobTasks = `SELECT ` + taskCols + ` FROM tasks WHERE job_id = ? AND status IN ('assigned', 'running')`

	// sqlReleaseClosedJobClaims releases the claims of the job's attempts that
	// are no longer running (I3). The status guard means a claim is never
	// released while its attempt is still open.
	sqlReleaseClosedJobClaims = `
UPDATE usage_claims SET released_at = ?
WHERE  released_at IS NULL
  AND  task_attempt_id IN (SELECT ta.id FROM task_attempts ta JOIN tasks t ON t.id = ta.task_id
                           WHERE t.job_id = ? AND ta.status != 'running')`

	// sqlCancelOneTask is the single-task cancel. Unlike [sqlCancelJobTasks] it
	// leaves assigned_worker_id and assigned_at in place, so a canceled task
	// still shows the worker that held it. The reason is stamped only on a task
	// with none yet.
	sqlCancelOneTask = `
UPDATE tasks
SET    status = 'canceled', updated_at = ?, unschedulable_reason = '',
       failure_reason = CASE WHEN failure_reason = '' THEN ? ELSE failure_reason END
WHERE  id = ? AND status IN ('pending', 'ready', 'assigned', 'running')`

	// sqlCloseTasksRunningAttempts closes the running attempts of the tasks
	// whose ids complete its IN list with the given status. An empty message
	// leaves the stored one, so a close that has nothing to say never blanks
	// what the attempt already recorded. Binds: status, ended_at, message, then
	// the task ids.
	sqlCloseTasksRunningAttempts = `
UPDATE task_attempts SET status = ?, ended_at = ?, message = COALESCE(NULLIF(?, ''), message)
WHERE  status = 'running' AND task_id IN (`

	// sqlReleaseClosedTasksClaims releases the claims of every attempt that is
	// no longer running of the tasks whose ids complete its IN list. Binds:
	// released_at, then the task ids.
	sqlReleaseClosedTasksClaims = `
UPDATE usage_claims SET released_at = ?
WHERE  released_at IS NULL
  AND  task_attempt_id IN (SELECT id FROM task_attempts WHERE status != 'running' AND task_id IN (`
)

// closeTaskAttemptsTx is invariant I3 for one task inside an open transaction:
// it closes the task's running attempts with status and message, then releases
// the claims of every attempt of the task that is no longer running. It is
// [closeTasksAttemptsTx] for one task. The release is by attempt status, so a
// claim is never released while its attempt is open, and it also releases a
// claim left on a finished attempt. A non-empty message is recorded over the
// attempt's own; an empty one leaves it.
//
// Callers run it after writing the task row in the same transaction (a cancel to
// canceled, a reap or an offline reclaim to ready). That write holds the task
// row until commit, so no lease can add an attempt to the task behind this
// close. A lease that has already committed needs no
// waiting: its attempt and claims are visible to the statements here. A lease
// still in flight is waited for only when the write's predicate matches the
// row's pre-lease version: a cancel's does (it matches ready), while the reaper's
// and the offline reclaim's do not (they match assigned/running), so those skip a
// row a lease is moving out of ready. A lease that starts after the write blocks
// until commit and then opens a new attempt of its own, which this close never
// sees.
func closeTaskAttemptsTx(ctx context.Context, tx *dbTx, taskID string, status store.AttemptStatus, message, nowText string) error {
	return closeTasksAttemptsTx(ctx, tx, []string{taskID}, status, message, nowText)
}

// closeTasksAttemptsTx is [closeTaskAttemptsTx] for every task in taskIDs, in
// two statements whatever their number, under the same rule: the caller has
// written each task's row in this transaction first. It does nothing for no
// tasks.
func closeTasksAttemptsTx(
	ctx context.Context, tx *dbTx, taskIDs []string, status store.AttemptStatus, message, nowText string,
) error {
	if len(taskIDs) == 0 {
		return nil
	}
	placeholders := qmarks(len(taskIDs))
	ids := make([]any, len(taskIDs))
	for i, id := range taskIDs {
		ids[i] = id
	}
	what := "task " + taskIDs[0]
	if len(taskIDs) > 1 {
		what = fmt.Sprintf("%d tasks", len(taskIDs))
	}
	// placeholders holds only "?" marks; every value is bound.
	closeArgs := slices.Concat([]any{string(status), nowText, message}, ids)
	if _, err := tx.ExecContext(ctx, sqlCloseTasksRunningAttempts+placeholders+`)`, closeArgs...); err != nil {
		return fmt.Errorf("store: close attempts of %s: %w", what, mapErr(err))
	}
	releaseArgs := slices.Concat([]any{nowText}, ids)
	if _, err := tx.ExecContext(ctx, sqlReleaseClosedTasksClaims+placeholders+`))`, releaseArgs...); err != nil {
		return fmt.Errorf("store: release claims of %s: %w", what, mapErr(err))
	}
	return nil
}

// taskIDs returns the ids of tasks, in order.
func taskIDs(tasks []store.Task) []string {
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	return ids
}

// CancelJobExecution implements [store.TaskStore].
//
// Anchor: the job row, the parent every job-level operation locks. The anchor
// comes before the SELECT that reports the active tasks (I2), and the writes
// run in the order Postgres requires: the tasks are canceled first, and only
// then are their attempts closed and their claims released. The job's steps are
// finalized after that, and the job row itself is canceled last, under the same
// guard as [Store.CancelJobStatus], so a job cancel is one write: no stop or
// failed second write can leave a job live with all of its work canceled. The
// task UPDATE's predicate matches a task both as ready and as assigned, and the
// attempts and claims are closed only after it, so whatever any writer
// committed to a task before the UPDATE is seen by the two statements after it.
// Closing attempts first would miss an attempt created in between.
//
// The anchor also makes the reported set exact. LeaseTask holds the job row FOR
// SHARE, so no lease commits between the SELECT and the task UPDATE: a lease in
// flight is waited for and its task is reported as assigned; a later lease
// waits for this commit, finds the job canceled and is Lost. Every task the
// UPDATE takes out of flight is in the returned set, so its worker can be sent
// a cancel signal. On SQLite the single write connection gives the same.
func (s *Store) CancelJobExecution(ctx context.Context, jobID, reason string, now time.Time) ([]store.Task, error) {
	return inTxValue(ctx, s, "cancel job execution", func(tx *dbTx) ([]store.Task, txOutcome, error) {
		// Order: anchor, then the SELECT of the active set, then tasks, attempts,
		// claims, steps, and the job row last. See the doc comment for why tasks
		// come first.
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return nil, txRollback, err
		}
		active, err := queryTasksTx(ctx, tx, sqlSelectActiveJobTasks, jobID)
		if err != nil {
			return nil, txRollback, fmt.Errorf("store: select active tasks of job %s: %w", jobID, err)
		}
		nowText := TimeText(now.UTC())
		if _, err := tx.ExecContext(ctx, sqlCancelJobTasks, nowText, reason, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: cancel tasks of job %s: %w", jobID, mapErr(err))
		}
		if _, err := tx.ExecContext(ctx, sqlCancelJobAttempts, nowText, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: close attempts of job %s: %w", jobID, mapErr(err))
		}
		if _, err := tx.ExecContext(ctx, sqlReleaseClosedJobClaims, nowText, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: release claims of job %s: %w", jobID, mapErr(err))
		}
		// Then the steps: the step write touches only steps, which no lease or
		// report writes, so it adds no lock-order inversion.
		if _, err := tx.ExecContext(ctx, sqlCancelJobFinalizeSteps, nowText, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: finalize steps of job %s: %w", jobID, mapErr(err))
		}
		// Then the job row, last: CancelJobStatus's own guarded statement, so a
		// completed, failed or already canceled job is left exactly as it is. The
		// anchor already holds this row, so the write adds no lock. A job that
		// does not exist has no row to write.
		stamp, err := stampJobTx(ctx, tx, jobID, now)
		if errors.Is(err, store.ErrNotFound) {
			return active, txCommit, nil
		}
		if err != nil {
			return nil, txRollback, fmt.Errorf("store: cancel job %s: %w", jobID, err)
		}
		if _, err := tx.ExecContext(ctx, sqlCancelJobStatus, nowText, stamp, jobID); err != nil {
			return nil, txRollback, fmt.Errorf("store: cancel job %s: %w", jobID, mapErr(err))
		}
		return active, txCommit, nil
	})
}

// CancelTaskExecution implements [store.TaskStore].
//
// Anchor and statement order are CancelJobExecution's: the task's job row first
// (the task's job id never changes, so it is read before the lock), then the
// task as it is under that lock, then the task is canceled before its attempt
// is closed and its claims released. The task row is read after the lock rather
// than before it, so on Postgres the returned prior task is current against
// every job-anchored writer. The "already terminal" answer comes from the
// guarded UPDATE itself, so it is exact on any store. The prior task is current
// against LeaseTask too, which holds the job row FOR SHARE: no lease commits
// between the read and the UPDATE, so a task leased just before the anchor is
// read as assigned to its worker, and a lease that waited for this commit finds
// the task canceled and is Lost.
func (s *Store) CancelTaskExecution(ctx context.Context, taskID, reason string, now time.Time) (store.Task, bool, error) {
	type result struct {
		prior    store.Task
		canceled bool
	}
	r, err := inTxValue(ctx, s, "cancel task execution", func(tx *dbTx) (result, txOutcome, error) {
		// Order: the task's job id, the anchor on that job row, the task as it is
		// under the anchor, then task, attempt, claims. See the doc comment.
		if _, err := lockTaskJobTx(ctx, tx, taskID); err != nil {
			return result{}, txRollback, err // no such task => ErrNotFound
		}
		prior, err := scanTask(tx.QueryRowContext(ctx, sqlGetTask, taskID))
		if err != nil {
			return result{}, txRollback, mapErr(err)
		}
		nowText := TimeText(now.UTC())
		res, err := tx.ExecContext(ctx, sqlCancelOneTask, nowText, reason, taskID)
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: cancel task %s: %w", taskID, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: cancel task %s: %w", taskID, mapErr(err))
		}
		if n == 0 {
			// Already terminal: nothing was written, and the rollback leaves the
			// attempts and claims for whatever closed the task.
			return result{prior: prior}, txRollback, nil
		}
		if err := closeTaskAttemptsTx(ctx, tx, taskID, store.AttemptStatusCanceled, "", nowText); err != nil {
			return result{}, txRollback, err
		}
		return result{prior: prior, canceled: true}, txCommit, nil
	})
	return r.prior, r.canceled, err
}

const (
	// sqlOfflineStaleWorker is the I1 guard for the heartbeat sweep's write: the
	// worker goes offline, and its tasks are reclaimed, only while its
	// heartbeat is still older than the cutoff and it is still online, or holds
	// an assigned or running task and was leased none since the cutoff (an
	// offline worker leased to while offline, which stays offline). It runs
	// after the worker row is locked, so it sees a lease that committed first.
	// A NULL heartbeat compares false, so a worker with no recorded heartbeat
	// is never stale. The disabled flag is neither read nor written: a dead
	// disabled worker goes offline and stays disabled. Binds: updated_at, id,
	// cutoff, cutoff.
	sqlOfflineStaleWorker = `
UPDATE workers SET status = 'offline', updated_at = ?
WHERE  id = ? AND (status = 'online' OR ` + sqlWorkerSilentSinceLease + `) AND last_heartbeat_at < ?`

	// sqlOfflineWorker is the write behind a graceful deregister. It ignores
	// the heartbeat; its one guard is the instance ID, so a deregister from a
	// superseded process cannot take a newer one offline (an empty ID on either
	// side matches). A disabled worker stays disabled: the flag is not written.
	// Binds: updated_at, id, instance id, instance id.
	sqlOfflineWorker = `
UPDATE workers SET status = 'offline', updated_at = ?
WHERE  id = ? AND (? = '' OR instance_id = '' OR instance_id = ?)`

	// sqlReclaimWorkerTasksReturning returns a worker's in-flight tasks to ready
	// and RETURNING hands back exactly the rows it changed, as they are after the
	// reset (I2). Its binds are updated_at, worker id.
	sqlReclaimWorkerTasksReturning = sqlReclaimWorkerTasks + `
RETURNING ` + taskCols

	// sqlWorkerInFlightJobIDs lists, sorted and without repeats, the jobs the
	// worker's assigned and running tasks belong to: the job rows an offline
	// transition anchors.
	sqlWorkerInFlightJobIDs = `
SELECT DISTINCT job_id FROM tasks
WHERE  assigned_worker_id = ? AND status IN ('assigned', 'running')
ORDER BY job_id`
)

// OfflineStaleWorker implements [store.WorkerStore].
func (s *Store) OfflineStaleWorker(ctx context.Context, id string, cutoff, now time.Time) ([]store.Task, bool, error) {
	before := TimeText(cutoff.UTC())
	return s.offlineWorker(ctx, id, now, sqlOfflineStaleWorker, TimeText(now.UTC()), id, before, before)
}

// OfflineWorker implements [store.WorkerStore].
func (s *Store) OfflineWorker(ctx context.Context, id, instanceID string, now time.Time) ([]store.Task, bool, error) {
	tasks, ok, err := s.offlineWorker(ctx, id, now, sqlOfflineWorker, TimeText(now.UTC()), id, instanceID, instanceID)
	if err != nil || ok {
		return tasks, ok, err
	}
	// The guard matched nothing: the worker is unknown, or its row belongs to
	// another process. Only the first is an error.
	if _, err := s.GetWorker(ctx, id); err != nil {
		return nil, false, err
	}
	return nil, false, nil
}

// offlineWorker takes the worker offline with the given guarded statement and,
// only if that statement matched, closes the attempts of its in-flight tasks,
// releases their claims and returns the tasks to ready, all in one transaction
// (invariants I1, I2 and I3). The bool is whether the worker was taken offline.
//
// Anchors and statement order: the worker row first, then each job row
// the worker's tasks belong to, sorted by id; the statements run worker, tasks,
// then attempts and claims. The tasks are reclaimed before their attempts are
// closed so that, on Postgres, a running or terminal report holding the row of an
// already assigned/running task is waited for by the reclaim's UPDATE (which then
// re-checks its predicate against the committed row), and the attempt and claims
// that report committed are seen by the statements after it. Closing attempts
// first would let a report move the task (assigned to running, say) after its
// attempt was already closed as failed.
//
// Against LeaseTask, the worker anchor orders the two: LeaseTask holds the
// worker row FOR SHARE until it commits. A lease in flight is waited for, and
// its task is in the in-flight set read after the lock and is reclaimed. A
// later lease waits for this commit. One that requires the worker online
// (the scheduler read it online before this transition) is then Lost. One
// that does not proceeds, because without that requirement LeaseTask refuses
// only a disabled worker, not an offline one: the sweep can take a live worker
// offline and nothing brings it back online (see "Known gaps" in
// docs/architecture.md). Such a task is served if the worker is alive. If the
// worker is dead, the heartbeat sweep reclaims the task once the lease is as
// old as the heartbeat timeout, since an offline worker holding a task is one
// of its candidates, and the stale-assignment reaper also recovers it while it
// is assigned. The anchor guarantees that
// this transition reclaims every task assigned to the worker when it commits.
//
// The in-flight job IDs are read without a lock, after the worker row is held and
// before any task row is touched, and the job rows are locked sorted before the
// reclaim UPDATE; a task row locked before its job row is the inversion every
// job-level operation would deadlock on. No lease can add a task for this
// worker while its row is held, so that read is the complete set. On SQLite
// the single write connection serializes every writer and LockAnchors does
// nothing.
func (s *Store) offlineWorker(ctx context.Context, id string, now time.Time, markSQL string, markArgs ...any) ([]store.Task, bool, error) {
	type result struct {
		reclaimed []store.Task
		offline   bool
	}
	r, err := inTxValue(ctx, s, "offline worker", func(tx *dbTx) (result, txOutcome, error) {
		// Order: the worker row, then the guarded mark, then the job rows, then the
		// tasks, attempts and claims. See the doc comment.
		if err := tx.lockAnchors(ctx, workerAnchor(id)); err != nil {
			return result{}, txRollback, err
		}
		res, err := tx.ExecContext(ctx, markSQL, markArgs...)
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: mark worker %s offline: %w", id, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: mark worker %s offline: %w", id, mapErr(err))
		}
		if n == 0 {
			// The guard did not match (unknown worker, offline and idle, a
			// fresh heartbeat, or another process's instance ID): nothing was
			// written and the rollback ends the transaction.
			return result{}, txRollback, nil
		}
		reclaimed, err := reclaimWorkerTasksTx(ctx, tx, id, store.FailureReasonWorkerOffline, now)
		if err != nil {
			return result{}, txRollback, err
		}
		return result{reclaimed: reclaimed, offline: true}, txCommit, nil
	})
	return r.reclaimed, r.offline, err
}

// reclaimWorkerTasksTx reclaims the worker's assigned and running tasks inside
// tx: the job-row anchors sorted by id, then the tasks back to ready, then
// their attempts closed as failed with message and their claims released. It
// returns the tasks as they are after the reset. The caller holds the worker
// row (its anchor, or the UPDATE that marked it).
func reclaimWorkerTasksTx(ctx context.Context, tx *dbTx, workerID, message string, now time.Time) ([]store.Task, error) {
	jobAnchors, err := workerJobAnchorsTx(ctx, tx, workerID)
	if err != nil {
		return nil, err
	}
	if err := tx.lockAnchors(ctx, jobAnchors...); err != nil {
		return nil, err
	}
	nowText := TimeText(now.UTC())
	reclaimed, err := queryTasksTx(ctx, tx, sqlReclaimWorkerTasksReturning, nowText, workerID)
	if err != nil {
		return nil, fmt.Errorf("store: reclaim tasks of worker %s: %w", workerID, err)
	}
	if err := closeTasksAttemptsTx(ctx, tx, taskIDs(reclaimed), store.AttemptStatusFailed, message, nowText); err != nil {
		return nil, err
	}
	return reclaimed, nil
}

// workerJobAnchorsTx returns the job-row anchors of the jobs the worker's
// assigned and running tasks belong to, sorted by id.
func workerJobAnchorsTx(ctx context.Context, tx *dbTx, workerID string) ([]Anchor, error) {
	rows, err := tx.QueryContext(ctx, sqlWorkerInFlightJobIDs, workerID)
	if err != nil {
		return nil, fmt.Errorf("store: list in-flight jobs of worker %s: %w", workerID, mapErr(err))
	}
	defer rows.Close()
	var anchors []Anchor
	for rows.Next() {
		var jobID string
		if err := rows.Scan(&jobID); err != nil {
			return nil, fmt.Errorf("store: scan in-flight job of worker %s: %w", workerID, err)
		}
		anchors = append(anchors, jobAnchor(jobID))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list in-flight jobs of worker %s: %w", workerID, mapErr(err))
	}
	return anchors, nil
}
