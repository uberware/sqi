// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const (
	sqlExclusionCols = `job_id, worker_id, failures, worker_faults, excluded_until, cooldown_seconds, first_excluded_at, updated_at`

	// sqlJobExists reports whether a job row exists. Binds: job ID.
	sqlJobExists = `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = ?)`

	// sqlCountWorkerJobFailure counts one failure, and one worker fault when
	// its worker-fault bind is 1, creating the row at the first, and returns
	// the row. Binds: job ID, worker ID, worker faults (0 or 1), updated_at.
	sqlCountWorkerJobFailure = `
INSERT INTO job_worker_exclusions (job_id, worker_id, failures, worker_faults, cooldown_seconds, updated_at)
VALUES (?, ?, 1, ?, 0, ?)
ON CONFLICT (job_id, worker_id) DO UPDATE SET
	failures      = job_worker_exclusions.failures + 1,
	worker_faults = job_worker_exclusions.worker_faults + excluded.worker_faults,
	updated_at    = excluded.updated_at
RETURNING ` + sqlExclusionCols

	// sqlExcludeWorker writes an exclusion. Binds: excluded_until,
	// cooldown_seconds, first_excluded_at, job ID, worker ID.
	sqlExcludeWorker = `
UPDATE job_worker_exclusions
SET    excluded_until = ?, cooldown_seconds = ?, first_excluded_at = ?
WHERE  job_id = ? AND worker_id = ?`

	// sqlDeleteWorkerJobExclusion deletes the row of an attempt's task's job
	// and the attempt's worker. Binds: task ID, attempt ID.
	sqlDeleteWorkerJobExclusion = `
DELETE FROM job_worker_exclusions
WHERE  job_id    = (SELECT job_id FROM tasks WHERE id = ?)
  AND  worker_id = (SELECT worker_id FROM task_attempts WHERE id = ?)`

	// sqlListJobExclusions lists a job's rows through the primary key, of one
	// worker, or of every one for ''. Binds: job ID, worker ID twice.
	sqlListJobExclusions = `
SELECT ` + sqlExclusionCols + `
FROM   job_worker_exclusions
WHERE  job_id = ? AND (? = '' OR worker_id = ?)
ORDER BY job_id, worker_id`

	// sqlListWorkerExclusions lists a worker's rows through
	// job_worker_exclusions_worker. Binds: worker ID.
	sqlListWorkerExclusions = `
SELECT ` + sqlExclusionCols + `
FROM   job_worker_exclusions
WHERE  worker_id = ?
ORDER BY job_id, worker_id`

	// sqlListAllExclusions lists every row.
	sqlListAllExclusions = `
SELECT ` + sqlExclusionCols + `
FROM   job_worker_exclusions
ORDER BY job_id, worker_id`

	// sqlCountJobFaultWorkers counts the workers but one that reported a
	// worker fault on a job. Binds: job ID, the worker left out ('' = none).
	sqlCountJobFaultWorkers = `
SELECT COUNT(*) FROM job_worker_exclusions
WHERE  job_id = ? AND worker_faults > 0 AND worker_id <> ?`

	// sqlCountWorkerExclusionsSince counts the jobs that first excluded a
	// worker at or after a cutoff, less those with two or more fault workers.
	// Rows are one per (job, worker), so a worker's rows are distinct jobs.
	// Binds: worker ID, cutoff.
	sqlCountWorkerExclusionsSince = `
SELECT COUNT(*) FROM job_worker_exclusions x
WHERE  x.worker_id = ? AND x.first_excluded_at IS NOT NULL AND x.first_excluded_at >= ?
  AND  (SELECT COUNT(*) FROM job_worker_exclusions y WHERE y.job_id = x.job_id AND y.worker_faults > 0) < 2`

	// sqlListProbingJobs lists a worker's ended exclusions of unfinished jobs
	// through job_worker_exclusions_worker (worker_id, excluded_until), each
	// with whether the worker holds an assigned or running task of the job,
	// which tasks_worker_open answers. Binds: worker ID, now.
	sqlListProbingJobs = `
SELECT x.job_id,
       EXISTS (SELECT 1 FROM tasks t
               WHERE t.assigned_worker_id = x.worker_id AND t.job_id = x.job_id
                 AND t.status IN ('assigned', 'running'))
FROM   job_worker_exclusions x
JOIN   jobs j ON j.id = x.job_id
WHERE  x.worker_id = ? AND x.excluded_until IS NOT NULL AND x.excluded_until <= ?
  AND  j.status NOT IN ('completed', 'failed', 'canceled')
ORDER BY x.job_id`
)

// exclusionRow holds the raw values of one sqlExclusionCols row.
type exclusionRow struct {
	x                      store.WorkerJobExclusion
	until, first           sql.NullString
	cooldownSecs           int64
	updatedAt              string
	failures, workerFaults int64
}

func (r *exclusionRow) dest() []any {
	return []any{&r.x.JobID, &r.x.WorkerID, &r.failures, &r.workerFaults, &r.until, &r.cooldownSecs, &r.first, &r.updatedAt}
}

func (r *exclusionRow) decode() (store.WorkerJobExclusion, error) {
	x := r.x
	x.Failures, x.WorkerFaults = int(r.failures), int(r.workerFaults)
	x.Cooldown = time.Duration(r.cooldownSecs) * time.Second
	var err error
	if x.ExcludedUntil, err = nullTextTime(r.until); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	if x.FirstExcludedAt, err = nullTextTime(r.first); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	if x.UpdatedAt, err = textToTime(r.updatedAt); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	return x, nil
}

// nullTextTime parses a nullable timestamp column, reporting a malformed one
// rather than reading it as NULL.
func nullTextTime(s sql.NullString) (*time.Time, error) {
	if !s.Valid {
		return nil, nil
	}
	t, err := textToTime(s.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// RecordWorkerJobFailure implements [store.ExclusionStore]. Anchor: the job
// row, which the success delete in CompleteTaskAttempt also holds, so a
// failure and a success of one (job, worker) never interleave.
func (s *Store) RecordWorkerJobFailure(
	ctx context.Context, jobID, workerID string, workerFault bool, p store.ExclusionPolicy, now time.Time,
) (store.ExclusionUpdate, error) {
	return inTxValue(ctx, s, "record worker job failure", func(tx *dbTx) (store.ExclusionUpdate, txOutcome, error) {
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return store.ExclusionUpdate{}, txRollback, err
		}
		var exists dbBool
		if err := tx.QueryRowContext(ctx, sqlJobExists, jobID).Scan(&exists); err != nil {
			return store.ExclusionUpdate{}, txRollback, mapErr(err)
		}
		if !exists {
			return store.ExclusionUpdate{}, txRollback, store.ErrNotFound
		}
		up, err := recordWorkerJobFailureTx(ctx, tx, jobID, workerID, workerFault, p, now)
		if err != nil {
			return store.ExclusionUpdate{}, txRollback, err
		}
		return up, txCommit, nil
	})
}

// recordWorkerJobFailureTx counts one failure of jobID on workerID inside a
// transaction that holds the job's anchor, and writes the exclusion it earns.
func recordWorkerJobFailureTx(
	ctx context.Context, tx *dbTx, jobID, workerID string, workerFault bool, p store.ExclusionPolicy, now time.Time,
) (store.ExclusionUpdate, error) {
	faults := 0
	if workerFault {
		faults = 1
	}
	var raw exclusionRow
	if err := tx.QueryRowContext(ctx, sqlCountWorkerJobFailure, jobID, workerID, faults, TimeText(now)).Scan(raw.dest()...); err != nil {
		return store.ExclusionUpdate{}, fmt.Errorf("store: count failure of job %s on worker %s: %w", jobID, workerID, mapErr(err))
	}
	row, err := raw.decode()
	if err != nil {
		return store.ExclusionUpdate{}, err
	}
	up, changed := store.NextExclusion(row, p, now)
	if changed {
		x := up.Row
		if _, err := tx.ExecContext(ctx, sqlExcludeWorker, nullTimeToText(x.ExcludedUntil),
			int64(x.Cooldown/time.Second), nullTimeToText(x.FirstExcludedAt), jobID, workerID); err != nil {
			return store.ExclusionUpdate{}, fmt.Errorf("store: exclude worker %s from job %s: %w", workerID, jobID, mapErr(err))
		}
	}
	return up, nil
}

// deleteWorkerJobExclusionTx deletes the exclusion row of the job of taskID
// and the worker of attemptID, inside a transaction that holds the job's
// anchor.
func deleteWorkerJobExclusionTx(ctx context.Context, tx *dbTx, taskID, attemptID string) error {
	if _, err := tx.ExecContext(ctx, sqlDeleteWorkerJobExclusion, taskID, attemptID); err != nil {
		return fmt.Errorf("store: clear exclusion for attempt %s: %w", attemptID, mapErr(err))
	}
	return nil
}

// ListWorkerJobExclusions implements [store.ExclusionStore].
// A job's rows and a worker's are read by separate statements, each keyed by
// its own index, rather than by one with optional filters, which a generic
// plan on PostgreSQL cannot key on either.
func (s *Store) ListWorkerJobExclusions(ctx context.Context, jobID, workerID string) ([]store.WorkerJobExclusion, error) {
	query, args := sqlListAllExclusions, []any(nil)
	switch {
	case jobID != "":
		query, args = sqlListJobExclusions, []any{jobID, workerID, workerID}
	case workerID != "":
		query, args = sqlListWorkerExclusions, []any{workerID}
	}
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []store.WorkerJobExclusion
	for rows.Next() {
		var raw exclusionRow
		if err := rows.Scan(raw.dest()...); err != nil {
			return nil, mapErr(err)
		}
		x, err := raw.decode()
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, mapErr(rows.Err())
}

// CountJobFaultWorkers implements [store.ExclusionStore].
func (s *Store) CountJobFaultWorkers(ctx context.Context, jobID, excludeWorkerID string) (int, error) {
	var n int
	err := s.r.QueryRowContext(ctx, sqlCountJobFaultWorkers, jobID, excludeWorkerID).Scan(&n)
	return n, mapErr(err)
}

// CountWorkerExclusionsSince implements [store.ExclusionStore].
func (s *Store) CountWorkerExclusionsSince(ctx context.Context, workerID string, since time.Time) (int, error) {
	var n int
	err := s.r.QueryRowContext(ctx, sqlCountWorkerExclusionsSince, workerID, TimeText(since)).Scan(&n)
	return n, mapErr(err)
}

// ListProbingJobs implements [store.ExclusionStore].
func (s *Store) ListProbingJobs(ctx context.Context, workerID string, now time.Time) ([]store.ProbingJob, error) {
	rows, err := s.r.QueryContext(ctx, sqlListProbingJobs, workerID, TimeText(now))
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []store.ProbingJob
	for rows.Next() {
		var (
			p        store.ProbingJob
			inFlight dbBool
		)
		if err := rows.Scan(&p.JobID, &inFlight); err != nil {
			return nil, mapErr(err)
		}
		p.InFlight = bool(inFlight)
		out = append(out, p)
	}
	return out, mapErr(rows.Err())
}
