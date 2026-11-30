// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"fmt"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const (
	// sqlWorkerDisabledState reads whether a worker is disabled. Binds: worker ID.
	sqlWorkerDisabledState = `SELECT disabled FROM workers WHERE id = ?`

	// sqlCountAutoDisabledInFarm counts the workers the server disabled that
	// can run a farm's jobs: the farm's own and those with no farm, as
	// ListWorkers' IncludeUnaffiliated reads them. Binds: farm ID.
	sqlCountAutoDisabledInFarm = `
SELECT COUNT(*) FROM workers
WHERE  (farm_id = ? OR farm_id IS NULL) AND disabled AND disabled_auto`

	// sqlQuarantinePopulation is the WHERE body shared by the eligible count
	// and the candidate list: online workers that can run a farm's jobs and
	// serve no queue list or one holding the queue. The queue's JSON test is
	// appended per dialect. Binds: farm ID, then the queue ID (in the test).
	sqlQuarantinePopulation = `
(farm_id = ? OR farm_id IS NULL) AND status = 'online' AND (queue_ids = '[]' OR `

	// sqlQuarantineCandidateCounts groups, by worker, the exclusions
	// CountWorkerExclusionsSince counts and keeps the workers at or over a
	// threshold. Binds: cutoff, threshold.
	sqlQuarantineCandidateCounts = `
SELECT x.worker_id FROM job_worker_exclusions x
WHERE  x.first_excluded_at IS NOT NULL AND x.first_excluded_at >= ?
  AND  (SELECT COUNT(*) FROM job_worker_exclusions y WHERE y.job_id = x.job_id AND y.worker_faults > 0) < 2
GROUP BY x.worker_id
HAVING COUNT(*) >= ?`

	// sqlAutoDisableWorker disables a worker for the server. Binds: reason,
	// disabled_at, updated_at, worker ID.
	sqlAutoDisableWorker = `
UPDATE workers SET disabled = ?, disabled_auto = ?, disabled_reason = ?, disabled_at = ?, updated_at = ? WHERE id = ?`

	// sqlSetFarmFailureAlert raises a farm's alert. Binds: reason,
	// failure_alert_at, farm ID.
	sqlSetFarmFailureAlert = `UPDATE farms SET failure_alert_reason = ?, failure_alert_at = ? WHERE id = ?`

	// sqlClearFarmFailureAlert clears a farm's alert raised before a cutoff.
	// Binds: farm ID, cutoff.
	sqlClearFarmFailureAlert = `
UPDATE farms SET failure_alert_reason = '', failure_alert_at = NULL
WHERE id = ? AND failure_alert_at IS NOT NULL AND failure_alert_at < ?`
)

// AutoDisableWorker implements [store.WorkerStore]. The worker row and then
// the farm row are held, so the count the cap is judged against cannot change
// before the write that raises it.
func (s *Store) AutoDisableWorker(
	ctx context.Context, workerID, farmID, reason string, maxAuto int, now time.Time,
) (bool, error) {
	return inTxValue(ctx, s, "auto-disable worker", func(tx *dbTx) (bool, txOutcome, error) {
		if err := tx.lockAnchors(ctx, workerAnchor(workerID), farmAnchor(farmID)); err != nil {
			return false, txRollback, err
		}
		var disabled bool
		if err := tx.QueryRowContext(ctx, sqlWorkerDisabledState, workerID).Scan(&disabled); err != nil {
			return false, txRollback, fmt.Errorf("store: read worker %s: %w", workerID, mapErr(err))
		}
		if disabled {
			return false, txRollback, nil
		}
		var held int
		if err := tx.QueryRowContext(ctx, sqlCountAutoDisabledInFarm, farmID).Scan(&held); err != nil {
			return false, txRollback, fmt.Errorf("store: count auto-disabled workers: %w", mapErr(err))
		}
		if held >= maxAuto {
			return false, txRollback, nil
		}
		at := TimeText(now.UTC())
		if _, err := tx.ExecContext(ctx, sqlAutoDisableWorker, true, true, reason, at, at, workerID); err != nil {
			return false, txRollback, fmt.Errorf("store: auto-disable worker %s: %w", workerID, mapErr(err))
		}
		return true, txCommit, nil
	})
}

// SetFarmFailureAlert implements [store.FarmStore].
func (s *Store) SetFarmFailureAlert(ctx context.Context, farmID, reason string, now time.Time) error {
	_, err := inTxValue(ctx, s, "set farm failure alert", func(tx *dbTx) (struct{}, txOutcome, error) {
		res, err := tx.ExecContext(ctx, sqlSetFarmFailureAlert, reason, TimeText(now.UTC()), farmID)
		if err != nil {
			return struct{}{}, txRollback, fmt.Errorf("store: set farm %s failure alert: %w", farmID, mapErr(err))
		}
		if n, err := res.RowsAffected(); err != nil {
			return struct{}{}, txRollback, err
		} else if n == 0 {
			return struct{}{}, txRollback, store.ErrNotFound
		}
		return struct{}{}, txCommit, nil
	})
	return err
}

// ClearFarmFailureAlert implements [store.FarmStore].
func (s *Store) ClearFarmFailureAlert(ctx context.Context, farmID string, quietSince time.Time) (bool, error) {
	return inTxValue(ctx, s, "clear farm failure alert", func(tx *dbTx) (bool, txOutcome, error) {
		res, err := tx.ExecContext(ctx, sqlClearFarmFailureAlert, farmID, TimeText(quietSince.UTC()))
		if err != nil {
			return false, txRollback, fmt.Errorf("store: clear farm %s failure alert: %w", farmID, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, txRollback, err
		}
		return n == 1, txCommit, nil
	})
}

// quarantinePopulation renders sqlQuarantinePopulation with the dialect's
// queue test.
func (s *Store) quarantinePopulation() string {
	return sqlQuarantinePopulation + s.d.JSONArrayContains("queue_ids") + `)`
}

// CountQuarantineEligibleWorkers implements [store.WorkerStore].
func (s *Store) CountQuarantineEligibleWorkers(ctx context.Context, farmID, queueID string) (int, error) {
	q := `SELECT COUNT(*) FROM workers WHERE ` + s.quarantinePopulation() + ` AND (NOT disabled OR disabled_auto)`
	var n int
	err := s.r.QueryRowContext(ctx, q, farmID, queueID).Scan(&n)
	return n, mapErr(err)
}

// ListQuarantineCandidates implements [store.WorkerStore].
func (s *Store) ListQuarantineCandidates(
	ctx context.Context, farmID, queueID string, since time.Time, minJobs int,
) ([]store.Worker, error) {
	q := `SELECT ` + workerCols + ` FROM workers WHERE id IN (` + sqlQuarantineCandidateCounts + `) AND ` +
		s.quarantinePopulation() + ` AND NOT disabled ORDER BY id`
	rows, err := s.r.QueryContext(ctx, q, TimeText(since.UTC()), minJobs, farmID, queueID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []store.Worker
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, mapErr(err)
		}
		out = append(out, w)
	}
	return out, mapErr(rows.Err())
}
