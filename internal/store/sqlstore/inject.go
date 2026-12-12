// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// InjectTaskAttempt inserts attempt as given, with no state checks; a zero
// CreatedAt is stamped now.
//
// Corruption injection for invariant, recovery and repair tests: it exists to
// build states production cannot reach, and must never be used to seed a
// reachable one — seed through CreateJobSubmission and production writes
// instead (internal/store/storetest). It is not part of store.Store. Foreign
// keys still apply: the attempt's task must exist. The task's stored run time
// (tasks.run_ms) is recomputed after the insert, so a timing fixture built from
// injected attempts reads as the attempts say.
func (s *Store) InjectTaskAttempt(ctx context.Context, attempt store.TaskAttempt) (store.TaskAttempt, error) {
	if attempt.CreatedAt.IsZero() {
		attempt.CreatedAt = time.Now().UTC()
	}
	var exitCode sql.NullInt64
	if attempt.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*attempt.ExitCode), Valid: true}
	}
	var out store.TaskAttempt
	err := s.write(ctx, "inject task attempt", func(w writer) (err error) {
		out, err = scanAttempt(w.QueryRowContext(ctx, sqlInsertAttempt,
			attempt.ID, attempt.TaskID, attempt.WorkerID,
			nullString(attempt.SessionID), attempt.AttemptNumber, string(attempt.Status),
			exitCode, TimeText(attempt.StartedAt), nullTimeToText(attempt.EndedAt),
			TimeText(attempt.CreatedAt), attempt.Message))
		if err != nil {
			return err
		}
		// The new attempt may now be its task's latest; keep the task's stored
		// run time what the attempts say, as a production write would.
		return refreshTaskRunMs(ctx, w, attempt.TaskID)
	})
	return out, mapErr(err)
}

// InjectClaim inserts claim active, with no capacity or state checks; a zero
// ClaimedAt is stamped now and ReleasedAt is ignored. Same contract as
// [Store.InjectTaskAttempt]: corruption injection only, not part of
// store.Store. Foreign keys still apply: the claim's pool and attempt must
// exist.
func (s *Store) InjectClaim(ctx context.Context, claim store.UsageClaim) (store.UsageClaim, error) {
	if claim.ClaimedAt.IsZero() {
		claim.ClaimedAt = time.Now().UTC()
	}
	claim.ReleasedAt = nil
	if _, err := s.exec(ctx, "inject claim", sqlInsertClaim,
		claim.ID, claim.PoolID, claim.TaskAttemptID, TimeText(claim.ClaimedAt)); err != nil {
		return store.UsageClaim{}, mapErr(err)
	}
	return claim, nil
}

// InjectWorkerPowerState sets worker workerID's power state, its time and its
// reason as given. Same contract as [Store.InjectTaskAttempt]: it stands in for
// the power-transition writers where a test needs a state, and is not part of
// store.Store. It returns [store.ErrNotFound] for an unknown worker.
func (s *Store) InjectWorkerPowerState(
	ctx context.Context, workerID string, state store.PowerState, at time.Time, reason string,
) error {
	res, err := s.exec(ctx, "inject worker power state", sqlInjectWorkerPowerState,
		string(state), TimeText(at), reason, workerID)
	if err != nil {
		return mapErr(err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return mapErr(err)
		}
		return store.ErrNotFound
	}
	return nil
}

const sqlInjectWorkerPowerState = `
UPDATE workers SET power_state = ?, power_state_at = ?, power_reason = ? WHERE id = ?`

// sqlExclusionRows lists the exclusion rows of a job and a worker, either empty
// for every one. Binds: job ID twice, worker ID twice.
const sqlExclusionRows = `
SELECT ` + sqlExclusionCols + `
FROM   job_worker_exclusions
WHERE  (? = '' OR job_id = ?) AND (? = '' OR worker_id = ?)
ORDER BY job_id, worker_id`

// ExclusionRows returns the exclusion rows of jobID and workerID, either ""
// for every one, ordered by job ID then worker ID, including the rows whose
// failures have not reached an exclusion. A test inspection read; it is not
// part of store.Store.
func (s *Store) ExclusionRows(ctx context.Context, jobID, workerID string) ([]store.WorkerJobExclusion, error) {
	rows, err := s.r.QueryContext(ctx, sqlExclusionRows, jobID, jobID, workerID, workerID)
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

// InjectWorkerJobFailure counts one failure of jobID on workerID, and one
// worker fault too when workerFault, under p at now, as the failure count of
// [Store.RecordTaskFailure] does, in one transaction under the job's anchor
// row. It returns [store.ErrNotFound] when the job does not exist.
//
// Production counts a failure only as it closes a failed attempt, and always
// at server time; this lets a test count one at a chosen time without an
// attempt. It is not part of store.Store.
func (s *Store) InjectWorkerJobFailure(
	ctx context.Context, jobID, workerID string, workerFault bool, p store.ExclusionPolicy, now time.Time,
) (store.ExclusionUpdate, error) {
	return inTxValue(ctx, s, "inject worker job failure", func(tx *dbTx) (store.ExclusionUpdate, txOutcome, error) {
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
