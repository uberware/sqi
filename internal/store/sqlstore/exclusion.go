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
	sqlExclusionCols = `job_id, worker_id, failures, worker_faults, excluded_until, cooldown_seconds, first_excluded_at,
first_failed_at, updated_at`

	// sqlJobExists reports whether a job row exists. Binds: job ID.
	sqlJobExists = `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = ?)`

	// sqlCountWorkerJobFailure counts one failure, and one worker fault when
	// its worker-fault bind is 1, creating the row at the first with
	// first_failed_at the failure's instant, which a later failure leaves
	// alone, and returns the row. A worker fault on a row that already holds
	// one and was last counted after the window start, while the window is on,
	// counts as a worker fault only: failures and updated_at stay as they are
	// (store.ExclusionPolicy.FaultWindow). Binds: job ID, worker ID, worker
	// faults (0 or 1), first_failed_at, updated_at (both the failure's
	// instant), then twice: window on (0 or 1), window start.
	sqlCountWorkerJobFailure = `
INSERT INTO job_worker_exclusions (job_id, worker_id, failures, worker_faults, cooldown_seconds, first_failed_at, updated_at)
VALUES (?, ?, 1, ?, 0, ?, ?)
ON CONFLICT (job_id, worker_id) DO UPDATE SET
	failures      = CASE WHEN ? > 0 AND excluded.worker_faults > 0 AND job_worker_exclusions.worker_faults > 0
		AND job_worker_exclusions.updated_at > ?
		THEN job_worker_exclusions.failures ELSE job_worker_exclusions.failures + 1 END,
	worker_faults = job_worker_exclusions.worker_faults + excluded.worker_faults,
	updated_at    = CASE WHEN ? > 0 AND excluded.worker_faults > 0 AND job_worker_exclusions.worker_faults > 0
		AND job_worker_exclusions.updated_at > ?
		THEN job_worker_exclusions.updated_at ELSE excluded.updated_at END
RETURNING ` + sqlExclusionCols

	// sqlExcludeWorker writes an exclusion. Binds: excluded_until,
	// cooldown_seconds, first_excluded_at, job ID, worker ID.
	sqlExcludeWorker = `
UPDATE job_worker_exclusions
SET    excluded_until = ?, cooldown_seconds = ?, first_excluded_at = ?
WHERE  job_id = ? AND worker_id = ?`

	// sqlDeleteWorkerJobExclusion deletes the row of a job and an attempt's
	// worker. Binds: job ID, attempt ID.
	sqlDeleteWorkerJobExclusion = `
DELETE FROM job_worker_exclusions
WHERE  job_id    = ?
  AND  worker_id = (SELECT worker_id FROM task_attempts WHERE id = ?)`

	// sqlNamedExclusionCols are a row x's sqlExclusionCols, its job's name
	// and owner, and its worker's name, else its hostname, '' for a worker
	// no longer registered. sqlNamedExclusionFrom joins them.
	sqlNamedExclusionCols = `
x.job_id, x.worker_id, x.failures, x.worker_faults, x.excluded_until, x.cooldown_seconds,
x.first_excluded_at, x.first_failed_at, x.updated_at, j.name, j.owner, COALESCE(NULLIF(w.name, ''), w.hostname, '')`
	sqlNamedExclusionFrom = `
FROM   job_worker_exclusions x
JOIN   jobs j ON j.id = x.job_id
LEFT JOIN workers w ON w.id = x.worker_id`

	// sqlListJobExclusions lists a job's rows that have excluded their worker
	// through the primary key. Binds: job ID.
	sqlListJobExclusions = `SELECT ` + sqlNamedExclusionCols + sqlNamedExclusionFrom + `
WHERE  x.job_id = ? AND x.excluded_until IS NOT NULL
ORDER BY x.worker_id`

	// sqlListWorkerExclusions lists the rows of unfinished jobs that have
	// excluded a worker through job_worker_exclusions_worker. Binds: worker
	// ID.
	sqlListWorkerExclusions = `SELECT ` + sqlNamedExclusionCols + sqlNamedExclusionFrom + `
WHERE  x.worker_id = ? AND x.excluded_until IS NOT NULL
  AND  j.status NOT IN ('completed', 'failed', 'canceled')
ORDER BY x.job_id`

	// sqlCountsTowardQuarantine is the condition under which a row x counts
	// toward its worker's quarantine: its job first excluded the worker at or
	// after a cutoff, and fewer than two workers reported worker faults on
	// the job. Binds: cutoff.
	sqlCountsTowardQuarantine = `
x.first_excluded_at IS NOT NULL AND x.first_excluded_at >= ?
AND (SELECT COUNT(*) FROM job_worker_exclusions y WHERE y.job_id = x.job_id AND y.worker_faults > 0) < 2`

	// sqlListWorkerExclusionsSince lists the rows counting toward a worker's
	// quarantine. Rows are one per (job, worker), so a worker's rows are
	// distinct jobs. Binds: worker ID, cutoff.
	sqlListWorkerExclusionsSince = `SELECT ` + sqlNamedExclusionCols + sqlNamedExclusionFrom + `
WHERE  x.worker_id = ? AND ` + sqlCountsTowardQuarantine + `
ORDER BY x.first_excluded_at, x.job_id`

	// sqlCountJobFaultWorkers counts the workers but one that reported a
	// worker fault on a job. Binds: job ID, the worker left out ('' = none).
	sqlCountJobFaultWorkers = `
SELECT COUNT(*) FROM job_worker_exclusions
WHERE  job_id = ? AND worker_faults > 0 AND worker_id <> ?`

	// sqlListProbingJobs lists a worker's exclusions of unfinished jobs,
	// ended or not, through job_worker_exclusions_worker (worker_id,
	// excluded_until), each with its end and whether the worker holds an
	// assigned or running task of the job, which tasks_worker_open answers.
	// The caller splits them at now. Binds: worker ID.
	sqlListProbingJobs = `
SELECT x.job_id, x.excluded_until,
       EXISTS (SELECT 1 FROM tasks t
               WHERE t.assigned_worker_id = x.worker_id AND t.job_id = x.job_id
                 AND t.status IN ('assigned', 'running'))
FROM   job_worker_exclusions x
JOIN   jobs j ON j.id = x.job_id
WHERE  x.worker_id = ? AND x.excluded_until IS NOT NULL
  AND  j.status NOT IN ('completed', 'failed', 'canceled')
ORDER BY x.job_id`

	// sqlListJobsWithExclusions lists the unfinished jobs holding a row with
	// an exclusion set, with the columns their retry policy is resolved from
	// and the fewest failures among those rows. Binds: none.
	sqlListJobsWithExclusions = `
SELECT j.id, j.queue_id, j.farm_id, j.max_attempts, j.retry_delay_seconds, j.failure_limit,
       j.worker_failure_limit, j.worker_failure_cooldown_seconds, MIN(x.failures)
FROM   jobs j
JOIN   job_worker_exclusions x ON x.job_id = j.id
WHERE  x.excluded_until IS NOT NULL
  AND  j.status NOT IN ('completed', 'failed', 'canceled')
GROUP BY j.id, j.queue_id, j.farm_id, j.max_attempts, j.retry_delay_seconds, j.failure_limit,
       j.worker_failure_limit, j.worker_failure_cooldown_seconds
ORDER BY j.id`

	// sqlReleaseJobExclusions clears the exclusion of a job's rows below a
	// limit, or of every row when the limit is 0 or less. Binds: job ID,
	// limit, limit.
	sqlReleaseJobExclusions = `
UPDATE job_worker_exclusions SET excluded_until = NULL
WHERE  job_id = ? AND excluded_until IS NOT NULL AND (? <= 0 OR failures < ?)`

	// sqlClearJobAvoidance clears the avoidance of a job's tasks. Binds: job
	// ID.
	sqlClearJobAvoidance = `
UPDATE tasks SET avoid_worker_id = '', avoid_worker_until = NULL
WHERE  job_id = ? AND (avoid_worker_id <> '' OR avoid_worker_until IS NOT NULL)`
)

// exclusionRow holds the raw values of one sqlExclusionCols row.
type exclusionRow struct {
	x                      store.WorkerJobExclusion
	until, first           sql.NullString
	cooldownSecs           int64
	firstFailed, updatedAt string
	failures, workerFaults int64
}

func (r *exclusionRow) dest() []any {
	return []any{
		&r.x.JobID, &r.x.WorkerID, &r.failures, &r.workerFaults, &r.until, &r.cooldownSecs, &r.first,
		&r.firstFailed, &r.updatedAt,
	}
}

func (r *exclusionRow) decode() (store.WorkerJobExclusion, error) {
	x := r.x
	x.Failures, x.WorkerFaults = int(r.failures), int(r.workerFaults)
	x.Cooldown = time.Duration(r.cooldownSecs) * time.Second
	var err error
	if x.ExcludedUntil, err = nullTextToTimeStrict(r.until); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	if x.FirstExcludedAt, err = nullTextToTimeStrict(r.first); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	if x.FirstFailedAt, err = textToTime(r.firstFailed); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	if x.UpdatedAt, err = textToTime(r.updatedAt); err != nil {
		return store.WorkerJobExclusion{}, err
	}
	return x, nil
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
	window := 0
	if p.FaultWindow > 0 {
		window = 1
	}
	var raw exclusionRow
	stamp, windowStart := TimeText(now), TimeText(now.Add(-p.FaultWindow))
	if err := tx.QueryRowContext(ctx, sqlCountWorkerJobFailure, jobID, workerID, faults, stamp, stamp,
		window, windowStart, window, windowStart).Scan(raw.dest()...); err != nil {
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

// deleteWorkerJobExclusionTx deletes the exclusion row of jobID and the
// worker of attemptID, inside a transaction that holds the job's anchor.
func deleteWorkerJobExclusionTx(ctx context.Context, tx *dbTx, jobID, attemptID string) error {
	if _, err := tx.ExecContext(ctx, sqlDeleteWorkerJobExclusion, jobID, attemptID); err != nil {
		return fmt.Errorf("store: clear exclusion for attempt %s: %w", attemptID, mapErr(err))
	}
	return nil
}

// ListJobExclusions implements [store.ExclusionStore].
func (s *Store) ListJobExclusions(ctx context.Context, jobID string) ([]store.NamedExclusion, error) {
	return s.listNamedExclusions(ctx, sqlListJobExclusions, jobID)
}

// ListWorkerExclusions implements [store.ExclusionStore].
func (s *Store) ListWorkerExclusions(ctx context.Context, workerID string) ([]store.NamedExclusion, error) {
	return s.listNamedExclusions(ctx, sqlListWorkerExclusions, workerID)
}

// ListWorkerExclusionsSince implements [store.ExclusionStore].
func (s *Store) ListWorkerExclusionsSince(ctx context.Context, workerID string, since time.Time) ([]store.NamedExclusion, error) {
	return s.listNamedExclusions(ctx, sqlListWorkerExclusionsSince, workerID, TimeText(since))
}

// listNamedExclusions runs query, which selects sqlNamedExclusionCols.
func (s *Store) listNamedExclusions(ctx context.Context, query string, args ...any) ([]store.NamedExclusion, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []store.NamedExclusion
	for rows.Next() {
		var (
			raw exclusionRow
			n   store.NamedExclusion
		)
		if err := rows.Scan(append(raw.dest(), &n.JobName, &n.JobOwner, &n.WorkerName)...); err != nil {
			return nil, mapErr(err)
		}
		if n.WorkerJobExclusion, err = raw.decode(); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, mapErr(rows.Err())
}

// CountJobFaultWorkers implements [store.ExclusionStore].
func (s *Store) CountJobFaultWorkers(ctx context.Context, jobID, excludeWorkerID string) (int, error) {
	var n int
	err := s.r.QueryRowContext(ctx, sqlCountJobFaultWorkers, jobID, excludeWorkerID).Scan(&n)
	return n, mapErr(err)
}

// ListProbingJobs implements [store.ExclusionStore].
func (s *Store) ListProbingJobs(
	ctx context.Context, workerID string, now time.Time,
) (probes []store.ProbingJob, nextEnd *time.Time, err error) {
	rows, err := s.r.QueryContext(ctx, sqlListProbingJobs, workerID)
	if err != nil {
		return nil, nil, mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			p        store.ProbingJob
			until    string
			inFlight dbBool
		)
		if err := rows.Scan(&p.JobID, &until, &inFlight); err != nil {
			return nil, nil, mapErr(err)
		}
		end, err := textToTime(until)
		if err != nil {
			return nil, nil, err
		}
		if end.After(now) {
			if nextEnd == nil || end.Before(*nextEnd) {
				nextEnd = &end
			}
			continue
		}
		p.InFlight = bool(inFlight)
		probes = append(probes, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, mapErr(err)
	}
	return probes, nextEnd, nil
}

// ListJobsWithExclusions implements [store.ExclusionStore].
func (s *Store) ListJobsWithExclusions(ctx context.Context) ([]store.ExcludingJob, error) {
	rows, err := s.r.QueryContext(ctx, sqlListJobsWithExclusions)
	if err != nil {
		return nil, fmt.Errorf("store: list jobs with exclusions: %w", mapErr(err))
	}
	defer rows.Close()
	var jobs []store.ExcludingJob
	for rows.Next() {
		var x store.ExcludingJob
		var maxAtt, delay, failLim, workerLim, workerCool sql.NullInt64
		var minFailures int64
		if err := rows.Scan(&x.Job.ID, &x.Job.QueueID, &x.Job.FarmID, &maxAtt, &delay, &failLim,
			&workerLim, &workerCool, &minFailures); err != nil {
			return nil, fmt.Errorf("store: list jobs with exclusions: %w", mapErr(err))
		}
		x.Job.MaxAttempts, x.Job.RetryDelaySeconds, x.Job.FailureLimit = intPtr(maxAtt), intPtr(delay), intPtr(failLim)
		x.Job.WorkerFailureLimit, x.Job.WorkerFailureCooldownSeconds = intPtr(workerLim), intPtr(workerCool)
		x.MinFailures = int(minFailures)
		jobs = append(jobs, x)
	}
	return jobs, mapErr(rows.Err())
}

// ReleaseJobExclusions implements [store.ExclusionStore].
//
// Anchor: the job row, under which every exclusion and avoidance of the job
// is written.
func (s *Store) ReleaseJobExclusions(ctx context.Context, jobID string, limit int) (int, error) {
	return inTxValue(ctx, s, "release job exclusions", func(tx *dbTx) (int, txOutcome, error) {
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return 0, txRollback, err
		}
		res, err := tx.ExecContext(ctx, sqlReleaseJobExclusions, jobID, limit, limit)
		if err != nil {
			return 0, txRollback, fmt.Errorf("store: release exclusions of job %s: %w", jobID, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, txRollback, fmt.Errorf("store: release exclusions of job %s: %w", jobID, mapErr(err))
		}
		if limit <= 0 {
			if _, err := tx.ExecContext(ctx, sqlClearJobAvoidance, jobID); err != nil {
				return 0, txRollback, fmt.Errorf("store: clear avoidance of job %s: %w", jobID, mapErr(err))
			}
		}
		return int(n), txCommit, nil
	})
}
