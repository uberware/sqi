// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const (
	// sqlFinalizeStep is invariant I4 for steps: the outcome is computed from
	// the tasks inside the statement that writes it, so a retry that revives a
	// task between a caller's read and this write is seen here.
	sqlFinalizeStep = `
UPDATE steps
SET    status = CASE
` + sqlStepOutcomeArms + `,
       updated_at = ?
WHERE  id = ?
  AND  status NOT IN ('completed', 'failed', 'canceled')
  AND  ` + sqlStepHasNoOpenTask + `
RETURNING status`

	// sqlStepOutcomeArms is the tail of the step-outcome CASE, computed from the
	// step's tasks: failed if any failed, else canceled if any was canceled,
	// else completed. sqlFinalizeStep and sqlCancelJobFinalizeSteps share it.
	sqlStepOutcomeArms = `         WHEN EXISTS (SELECT 1 FROM tasks t WHERE t.step_id = steps.id AND t.status = 'failed')   THEN 'failed'
         WHEN EXISTS (SELECT 1 FROM tasks t WHERE t.step_id = steps.id AND t.status = 'canceled') THEN 'canceled'
         ELSE 'completed' END`

	// sqlStepHasNoOpenTask holds when no task of the step is still open, the
	// guard every step finalization, and the stuck-step list, share. The open
	// statuses are listed rather than the terminal ones excluded, so the
	// tasks (step_id, status) index answers it with a few seeks instead of a
	// scan of the step's finished tasks; the stuck-step list runs it on every
	// sweep tick.
	sqlStepHasNoOpenTask = `NOT EXISTS (SELECT 1 FROM tasks t WHERE t.step_id = steps.id
                   AND t.status IN ('pending', 'ready', 'assigned', 'running'))`

	// sqlFinalizeJob is invariant I4 for jobs, computed over the job's steps.
	sqlFinalizeJob = `
UPDATE jobs
SET    status = CASE
         WHEN EXISTS (SELECT 1 FROM steps s WHERE s.job_id = jobs.id AND s.status = 'failed')   THEN 'failed'
         WHEN EXISTS (SELECT 1 FROM steps s WHERE s.job_id = jobs.id AND s.status = 'canceled') THEN 'canceled'
         ELSE 'completed' END,
       completed_at = ?,
       updated_at   = ?
WHERE  id = ?
  AND  status NOT IN ('completed', 'failed', 'canceled')
  AND  NOT EXISTS (SELECT 1 FROM steps s WHERE s.job_id = jobs.id
                   AND s.status NOT IN ('completed', 'failed', 'canceled'))
RETURNING status`

	// sqlCancelJobFinalizeSteps finalizes every open step of a job a cancel has
	// just emptied. A pending step, or one with no tasks, is canceled outright:
	// it never ran in its current life, and finalizing a pending step by its
	// tasks could write pending -> failed (a failed task can sit in a pending
	// step only in the retry crash window), which the step table does not
	// allow. Every other open step gets sqlFinalizeStep's outcome. The NOT
	// EXISTS guard is the same in-flight check: the cancel leaves no task in
	// flight, so it always holds, but a step is never finalized while one is.
	// Binds: updated_at, job id.
	sqlCancelJobFinalizeSteps = `
UPDATE steps
SET    status = CASE
         WHEN status = 'pending' THEN 'canceled'
         WHEN NOT EXISTS (SELECT 1 FROM tasks t WHERE t.step_id = steps.id) THEN 'canceled'
` + sqlStepOutcomeArms + `,
       updated_at = ?
WHERE  job_id = ?
  AND  status NOT IN ('completed', 'failed', 'canceled')
  AND  ` + sqlStepHasNoOpenTask

	// sqlListStuckSteps selects the steps sqlFinalizeStep would finalize now,
	// restricted to steps of a job that is not itself terminal. The job
	// condition keeps a healthy farm quiet: a terminal job has no downstream
	// that needs its steps finalized, and a job cancel finalizes its own steps
	// (migration 00033 finalizes open steps of jobs already terminal). Its
	// cross-job dependents follow the job's own status.
	sqlListStuckSteps = `SELECT ` + stepCols + `
FROM   steps
WHERE  status NOT IN ('completed', 'failed', 'canceled')
  AND  EXISTS     (SELECT 1 FROM jobs j WHERE j.id = steps.job_id
                   AND j.status NOT IN ('completed', 'failed', 'canceled'))
  AND  EXISTS     (SELECT 1 FROM tasks t WHERE t.step_id = steps.id)
  AND  ` + sqlStepHasNoOpenTask + `
ORDER BY job_id, step_order`

	// sqlListJobIDsWithPendingSteps selects the jobs whose pending steps the
	// start-up reconcile re-releases: live jobs, and none still holding its
	// cross-job dependencies (every blocked job, and a paused one still
	// waiting), since such a job's steps wait on another job rather than on a
	// step.
	sqlListJobIDsWithPendingSteps = `
SELECT DISTINCT j.id FROM jobs j JOIN steps s ON s.job_id = j.id
WHERE  j.status NOT IN ('completed', 'failed', 'canceled')
  AND  NOT j.dependency_hold
  AND  s.status = 'pending'
ORDER BY j.id`

	// sqlListJobIDsWithAllStepsTerminal selects the live jobs that have steps
	// and no open one: the per-tick sweep's finalize candidates. It reads jobs
	// and steps only, so it stays cheap on a farm with many tasks.
	sqlListJobIDsWithAllStepsTerminal = `
SELECT j.id FROM jobs j
WHERE  j.status NOT IN ('completed', 'failed', 'canceled')
  AND  EXISTS     (SELECT 1 FROM steps s WHERE s.job_id = j.id)
  AND  NOT EXISTS (SELECT 1 FROM steps s WHERE s.job_id = j.id
                   AND s.status NOT IN ('completed', 'failed', 'canceled'))
ORDER BY j.id`
)

// FinalizeStep implements [store.StepStore].
//
// Anchor: the step's job row. When the finalize writes nothing, the current
// status is read under the anchor to report an already-terminal step, so it is
// current against every job-anchored writer.
func (s *Store) FinalizeStep(ctx context.Context, id string, now time.Time) (store.StepStatus, bool, error) {
	type result struct {
		status    store.StepStatus
		finalized bool
	}
	r, err := inTxValue(ctx, s, "finalize step", func(tx *dbTx) (result, txOutcome, error) {
		var jobID string
		if err := tx.QueryRowContext(ctx, `SELECT job_id FROM steps WHERE id = ?`, id).Scan(&jobID); err != nil {
			return result{}, txRollback, mapErr(err)
		}
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return result{}, txRollback, err
		}
		var written string
		err := tx.QueryRowContext(ctx, sqlFinalizeStep, TimeText(now.UTC()), id).Scan(&written)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// Not finalized now: either a task is still in flight, or the step was
			// already terminal before this call. Nothing was written, so the
			// transaction rolls back and no commit can fail.
			var current string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM steps WHERE id = ?`, id).Scan(&current); err != nil {
				return result{}, txRollback, mapErr(err)
			}
			if store.StepStatus(current).IsTerminal() {
				return result{status: store.StepStatus(current)}, txRollback, nil
			}
			return result{}, txRollback, nil
		case err != nil:
			return result{}, txRollback, fmt.Errorf("store: finalize step %s: %w", id, mapErr(err))
		}
		return result{status: store.StepStatus(written), finalized: true}, txCommit, nil
	})
	return r.status, r.finalized, err
}

// FinalizeJob implements [store.JobStore].
//
// Anchor: the job row. As in [Store.FinalizeStep], the current status is read
// under the anchor, only when the finalize writes nothing.
func (s *Store) FinalizeJob(ctx context.Context, id string, now time.Time) (store.JobStatus, bool, error) {
	type result struct {
		status    store.JobStatus
		finalized bool
	}
	r, err := inTxValue(ctx, s, "finalize job", func(tx *dbTx) (result, txOutcome, error) {
		if err := tx.lockAnchors(ctx, jobAnchor(id)); err != nil {
			return result{}, txRollback, err
		}
		// A missing job ends here: its lock locked nothing, and the stamp read
		// finds no row (ErrNotFound).
		stamp, err := stampJobTx(ctx, tx, id, now)
		if err != nil {
			return result{}, txRollback, err
		}
		var written string
		err = tx.QueryRowContext(ctx, sqlFinalizeJob, TimeText(now.UTC()), stamp, id).Scan(&written)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// As in FinalizeStep, nothing was written.
			var current string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = ?`, id).Scan(&current); err != nil {
				return result{}, txRollback, mapErr(err)
			}
			if store.JobStatus(current).IsTerminal() {
				return result{status: store.JobStatus(current)}, txRollback, nil
			}
			return result{}, txRollback, nil
		case err != nil:
			return result{}, txRollback, fmt.Errorf("store: finalize job %s: %w", id, mapErr(err))
		}
		return result{status: store.JobStatus(written), finalized: true}, txCommit, nil
	})
	return r.status, r.finalized, err
}

// ListStuckSteps implements [store.StepStore].
func (s *Store) ListStuckSteps(ctx context.Context) ([]store.Step, error) {
	rows, err := s.r.QueryContext(ctx, sqlListStuckSteps)
	if err != nil {
		return nil, fmt.Errorf("store: list stuck steps: %w", mapErr(err))
	}
	defer rows.Close()
	var out []store.Step
	for rows.Next() {
		st, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ListJobIDsWithPendingSteps implements [store.StepStore].
func (s *Store) ListJobIDsWithPendingSteps(ctx context.Context) ([]string, error) {
	rows, err := s.r.QueryContext(ctx, sqlListJobIDsWithPendingSteps)
	if err != nil {
		return nil, fmt.Errorf("store: list jobs with pending steps: %w", mapErr(err))
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan job with pending steps: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListJobIDsWithAllStepsTerminal implements [store.StepStore].
func (s *Store) ListJobIDsWithAllStepsTerminal(ctx context.Context) ([]string, error) {
	return queryIDs(ctx, &s.r.dbConn, sqlListJobIDsWithAllStepsTerminal)
}

// sqlGuardStepPending is the I1 guard for releasing or canceling a step: it
// writes only a step that is still pending, so a step another writer already
// moved (finalized, canceled by a job cancel) is never overwritten. The task
// half of the move is [sqlTransitionStepPendingTasks].
const sqlGuardStepPending = `
UPDATE steps SET status = ?, updated_at = ? WHERE id = ? AND status = 'pending'`

// sqlGuardStepPendingUnheld is sqlGuardStepPending for a release: it also
// writes nothing while the step's job still holds its cross-job dependencies,
// which only the dependency release lifts.
const sqlGuardStepPendingUnheld = sqlGuardStepPending + `
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id = steps.job_id AND j.dependency_hold)`

// ReleaseStep implements [store.StepStore].
func (s *Store) ReleaseStep(ctx context.Context, id string, now time.Time) (bool, []store.Task, error) {
	return s.movePendingStep(ctx, id, store.StepStatusReady, store.TaskStatusReady, "", now)
}

// CancelPendingStep implements [store.StepStore].
func (s *Store) CancelPendingStep(ctx context.Context, id, reason string, now time.Time) (bool, []store.Task, error) {
	return s.movePendingStep(ctx, id, store.StepStatusCanceled, store.TaskStatusCanceled, reason, now)
}

// movePendingStep moves a pending step and its pending tasks together, in one
// transaction. The anchor is the job row (the step's parent), taken before the
// step is read or written, so a concurrent finalize, retry or cancel of the
// same job is ordered against this move. A cancel first re-checks, under the
// anchor, that one of the step's upstream steps is failed or canceled
// (invariant I4); a release needs no such check, because a completed step
// never reopens. The step row is then written and guards the task move: when
// the step is no longer pending nothing is written at all.
func (s *Store) movePendingStep(
	ctx context.Context, id string, stepTo store.StepStatus, taskTo store.TaskStatus, reason string, now time.Time,
) (bool, []store.Task, error) {
	type result struct {
		moved bool
		tasks []store.Task
	}
	r, err := inTxValue(ctx, s, "move pending step", func(tx *dbTx) (result, txOutcome, error) {
		var jobID, dependsOnJSON string
		if err := tx.QueryRowContext(ctx, `SELECT job_id, depends_on FROM steps WHERE id = ?`, id).Scan(&jobID, &dependsOnJSON); err != nil {
			return result{}, txRollback, mapErr(err)
		}
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return result{}, txRollback, err
		}
		if stepTo == store.StepStatusCanceled {
			failed, err := anyUpstreamUnsuccessfulTx(ctx, tx, jobID, dependsOnJSON)
			if err != nil {
				return result{}, txRollback, fmt.Errorf("store: upstreams of step %s: %w", id, err)
			}
			if !failed {
				return result{}, txRollback, nil
			}
		}
		guard := sqlGuardStepPending
		if stepTo == store.StepStatusReady {
			guard = sqlGuardStepPendingUnheld
		}
		nowText := TimeText(now.UTC())
		res, err := tx.ExecContext(ctx, guard, string(stepTo), nowText, id)
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: move pending step %s: %w", id, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: move pending step %s: %w", id, mapErr(err))
		}
		if n == 0 {
			return result{}, txRollback, nil
		}
		tasks, err := queryTasksTx(ctx, tx, sqlTransitionStepPendingTasks, string(taskTo), nowText, reason, id)
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: move pending tasks of step %s: %w", id, err)
		}
		return result{moved: true, tasks: tasks}, txCommit, nil
	})
	return r.moved, r.tasks, err
}

// anyUpstreamUnsuccessfulTx reports whether any step named in dependsOnJSON (a
// step's depends_on column) is, in jobID, failed or canceled as tx sees it.
func anyUpstreamUnsuccessfulTx(ctx context.Context, tx *dbTx, jobID, dependsOnJSON string) (bool, error) {
	deps, err := unmarshalJSON(dependsOnJSON, []string{})
	if err != nil {
		return false, err
	}
	if len(deps) == 0 {
		return false, nil
	}
	args := make([]any, 0, len(deps)+1)
	args = append(args, jobID)
	for _, d := range deps {
		args = append(args, d)
	}
	query := `SELECT EXISTS (SELECT 1 FROM steps WHERE job_id = ? AND status IN ('failed', 'canceled') AND name IN (` +
		qmarks(len(deps)) + `))`
	var failed bool
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&failed); err != nil {
		return false, mapErr(err)
	}
	return failed, nil
}

// queryTasksTx runs a task-returning statement inside tx and scans every row.
func queryTasksTx(ctx context.Context, tx *dbTx, query string, args ...any) ([]store.Task, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	// rows.Err is not a wrapper's error: classify it here, since the statement
	// is a write whose constraint error can surface while iterating.
	return out, mapErr(classifyErr(tx.d, rows.Err()))
}

const (
	// sqlReleaseBlockedJob is invariant I4 for cross-job dependencies: the
	// "every upstream completed" check is part of the statement that writes the
	// release, and the status guard (I1) means a job another writer already
	// canceled or released is never rewritten. An edge whose upstream no longer
	// exists counts as unsatisfied (the edge survives the upstream's deletion,
	// see migration 00020).
	sqlReleaseBlockedJob = `
UPDATE jobs SET status = 'pending', dependency_hold = false, updated_at = ?
WHERE  id = ? AND status = 'blocked'
  AND  NOT EXISTS (
         SELECT 1 FROM job_dependencies jd
         LEFT JOIN jobs u ON u.id = jd.depends_on_job_id
         WHERE jd.job_id = jobs.id AND (u.id IS NULL OR u.status != 'completed'))`

	sqlCancelBlockedJobRow = `
UPDATE jobs SET status = 'canceled', completed_at = ?, updated_at = ?
WHERE  id = ? AND status = 'blocked'`

	sqlCancelJobOpenSteps = `
UPDATE steps SET status = 'canceled', updated_at = ?
WHERE  job_id = ? AND status NOT IN ('completed', 'failed', 'canceled')`

	// sqlCancelJobPendingTasks is the job-wide twin of
	// [sqlTransitionStepPendingTasks]: same columns, same reason-stamping rule.
	sqlCancelJobPendingTasks = `
UPDATE tasks
SET    status = 'canceled', updated_at = ?, unschedulable_reason = '',
       failure_reason = CASE WHEN failure_reason = '' THEN ? ELSE failure_reason END
WHERE  job_id = ? AND status = 'pending'
RETURNING ` + taskCols
)

// ReleaseBlockedJob implements [store.JobStore].
//
// Anchors: the job row, then each upstream job row (a PostgreSQL store locks
// those FOR SHARE, so a concurrent finalize of an upstream is ordered against
// this release). The write is one guarded UPDATE; see [sqlReleaseBlockedJob].
func (s *Store) ReleaseBlockedJob(ctx context.Context, id string, now time.Time) (bool, error) {
	return inTxValue(ctx, s, "release blocked job", func(tx *dbTx) (bool, txOutcome, error) {
		anchors, err := blockedJobAnchorsTx(ctx, tx, id)
		if err != nil {
			return false, txRollback, err
		}
		if err := tx.lockAnchors(ctx, anchors...); err != nil {
			return false, txRollback, err
		}
		stamp, err := stampJobTx(ctx, tx, id, now)
		if err != nil {
			return false, txRollback, err
		}
		res, err := tx.ExecContext(ctx, sqlReleaseBlockedJob, stamp, id)
		if err != nil {
			return false, txRollback, fmt.Errorf("store: release blocked job %s: %w", id, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, txRollback, fmt.Errorf("store: release blocked job %s: %w", id, err)
		}
		return n == 1, txCommit, nil
	})
}

// CancelBlockedJob implements [store.JobStore].
//
// Anchors as for [Store.ReleaseBlockedJob]. The job row is written first and
// guards the rest: when the job is no longer blocked nothing is written at
// all, otherwise its open steps and pending tasks follow in the same
// transaction so a canceled job is never observed with live children.
func (s *Store) CancelBlockedJob(ctx context.Context, id, reason string, now time.Time) (bool, []store.Task, error) {
	type result struct {
		canceled bool
		tasks    []store.Task
	}
	r, err := inTxValue(ctx, s, "cancel blocked job", func(tx *dbTx) (result, txOutcome, error) {
		anchors, err := blockedJobAnchorsTx(ctx, tx, id)
		if err != nil {
			return result{}, txRollback, err
		}
		if err := tx.lockAnchors(ctx, anchors...); err != nil {
			return result{}, txRollback, err
		}
		stamp, err := stampJobTx(ctx, tx, id, now)
		if err != nil {
			return result{}, txRollback, err
		}
		nowText := TimeText(now.UTC())
		res, err := tx.ExecContext(ctx, sqlCancelBlockedJobRow, nowText, stamp, id)
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: cancel blocked job %s: %w", id, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: cancel blocked job %s: %w", id, err)
		}
		if n == 0 {
			return result{}, txRollback, nil
		}
		if _, err := tx.ExecContext(ctx, sqlCancelJobOpenSteps, nowText, id); err != nil {
			return result{}, txRollback, fmt.Errorf("store: cancel steps of blocked job %s: %w", id, mapErr(err))
		}
		tasks, err := queryTasksTx(ctx, tx, sqlCancelJobPendingTasks, nowText, reason, id)
		if err != nil {
			return result{}, txRollback, fmt.Errorf("store: cancel tasks of blocked job %s: %w", id, err)
		}
		return result{canceled: true, tasks: tasks}, txCommit, nil
	})
	return r.canceled, r.tasks, err
}

// blockedJobAnchorsTx returns the anchor list for a blocked-job operation: the
// job row, then each upstream job row in id order. It returns ErrNotFound for
// an unknown job.
func blockedJobAnchorsTx(ctx context.Context, tx *dbTx, id string) ([]Anchor, error) {
	var one int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE id = ?`, id).Scan(&one); err != nil {
		return nil, mapErr(err)
	}
	rows, err := tx.QueryContext(ctx, sqlListJobDependencyIDs, id)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	anchors := []Anchor{jobAnchor(id)}
	for rows.Next() {
		var up string
		if err := rows.Scan(&up); err != nil {
			return nil, err
		}
		anchors = append(anchors, sharedAnchor(jobAnchor(up)))
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr(err)
	}
	return anchors, nil
}

const (
	// sqlPromoteJobRunning is the I1 guard for the first start: only a pending
	// job is promoted, so a pause, cancel or completion that landed first is
	// never overwritten. started_at is kept when already set.
	sqlPromoteJobRunning = `
UPDATE jobs SET status = 'running', started_at = COALESCE(started_at, ?), updated_at = ?
WHERE id = ? AND status = 'pending'`

	// sqlJobStatusByID reads a job's status without a lock.
	sqlJobStatusByID = `SELECT status FROM jobs WHERE id = ?`

	// sqlPauseJob is the I1 guard for an administrative pause: only a pending
	// or running job is paused.
	sqlPauseJob = `
UPDATE jobs SET status = 'paused', updated_at = ?
WHERE id = ? AND status IN ('pending', 'running', 'blocked')`
)

// PromoteJobRunning implements [store.JobStore]. It is one guarded UPDATE
// under the job's anchor, which its stamp needs ([stampJobTx]): an unknown job
// and a job that is not pending both write nothing and return false. Every
// running report calls it and only the first finds the job pending, so the
// status is read first without a lock, and the anchor is taken only for a
// pending job; the guarded UPDATE checks the status again under it.
func (s *Store) PromoteJobRunning(ctx context.Context, id string, now time.Time) (bool, error) {
	var status string
	err := s.r.QueryRowContext(ctx, sqlJobStatusByID, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: promote job %s running: %w", id, mapErr(err))
	}
	if store.JobStatus(status) != store.JobStatusPending {
		return false, nil
	}
	return inTxValue(ctx, s, "promote job running", func(tx *dbTx) (bool, txOutcome, error) {
		if err := tx.lockAnchors(ctx, jobAnchor(id)); err != nil {
			return false, txRollback, err
		}
		stamp, err := stampJobTx(ctx, tx, id, now)
		if errors.Is(err, store.ErrNotFound) {
			return false, txRollback, nil
		}
		if err != nil {
			return false, txRollback, fmt.Errorf("store: promote job %s running: %w", id, err)
		}
		n, err := execRowsTx(ctx, tx, sqlPromoteJobRunning, TimeText(now.UTC()), stamp, id)
		if err != nil {
			return false, txRollback, fmt.Errorf("store: promote job %s running: %w", id, err)
		}
		if n == 0 {
			return false, txRollback, nil
		}
		return true, txCommit, nil
	})
}

// PauseJob implements [store.JobStore]. The guarded UPDATE does the work,
// under the job's anchor; an unknown job is [store.ErrNotFound] (from the
// stamp read, [stampJobTx]), and a zero-row result means a job in another
// status, [store.ErrConflict].
func (s *Store) PauseJob(ctx context.Context, id string, now time.Time) error {
	return s.inTx(ctx, "pause job", func(tx *dbTx) (txOutcome, error) {
		if err := tx.lockAnchors(ctx, jobAnchor(id)); err != nil {
			return txRollback, err
		}
		stamp, err := stampJobTx(ctx, tx, id, now)
		if err != nil {
			return txRollback, err
		}
		n, err := execRowsTx(ctx, tx, sqlPauseJob, stamp, id)
		if err != nil {
			return txRollback, fmt.Errorf("store: pause job %s: %w", id, err)
		}
		if n == 0 {
			return txRollback, store.ErrConflict
		}
		return txCommit, nil
	})
}
