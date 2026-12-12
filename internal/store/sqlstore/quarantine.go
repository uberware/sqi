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

	// sqlCountAutoDisabledInFarm counts the workers still auto-disabled
	// whose disable was charged to a farm within the quarantine window,
	// wherever the worker is now. Binds: farm ID, window start.
	sqlCountAutoDisabledInFarm = `
SELECT COUNT(*) FROM workers
WHERE  disabled AND disabled_auto AND disabled_farm_id = ? AND disabled_at >= ?`

	// sqlQuarantinePopulation is the WHERE body shared by the eligible count
	// and the candidate list: online workers that can run a farm's jobs,
	// whatever queues they serve, since quarantine disables a worker for
	// every queue. Binds: farm ID.
	sqlQuarantinePopulation = `(farm_id = ? OR farm_id IS NULL) AND status = 'online'`

	// sqlQuarantineCandidateCounts groups, by worker, the exclusions
	// ListWorkerExclusionsSince lists and keeps the workers at or over a
	// threshold. Binds: cutoff, threshold.
	sqlQuarantineCandidateCounts = `
SELECT x.worker_id FROM job_worker_exclusions x
WHERE ` + sqlCountsTowardQuarantine + `
GROUP BY x.worker_id
HAVING COUNT(*) >= ?`

	// sqlAutoDisableWorker disables a worker for the server, charged to a
	// farm. Binds: disabled (true), disabled_auto (true), reason,
	// disabled_at, disabled_farm_id, updated_at, worker ID.
	sqlAutoDisableWorker = `
UPDATE workers SET disabled = ?, disabled_auto = ?, disabled_reason = ?, disabled_at = ?, disabled_farm_id = ?,
       updated_at = ? WHERE id = ?`

	// sqlSetFarmFailureAlert raises a farm's alert. Binds: reason,
	// failure_alert_at, farm ID.
	sqlSetFarmFailureAlert = `UPDATE farms SET failure_alert_reason = ?, failure_alert_at = ? WHERE id = ?`

	// sqlClaimFarmFailureAlert claims a farm's alert reason for writing when
	// it was not written within the refresh. Binds: now, farm ID, refresh
	// cutoff.
	sqlClaimFarmFailureAlert = `
UPDATE farms SET failure_alert_reason_at = ?
WHERE id = ? AND (failure_alert_reason_at IS NULL OR failure_alert_reason_at <= ?)`

	// sqlTouchFarmFailureAlert moves an alert that is up to a later trip.
	// Binds: now, farm ID, now.
	sqlTouchFarmFailureAlert = `
UPDATE farms SET failure_alert_at = ?
WHERE id = ? AND failure_alert_at IS NOT NULL AND failure_alert_at < ?`

	// sqlClearFarmFailureAlert clears a farm's alert raised before a cutoff,
	// and the claim on its reason. Binds: farm ID, cutoff.
	sqlClearFarmFailureAlert = `
UPDATE farms SET failure_alert_reason = '', failure_alert_at = NULL, failure_alert_reason_at = NULL
WHERE id = ? AND failure_alert_at IS NOT NULL AND failure_alert_at < ?`
)

// AutoDisableWorker implements [store.WorkerStore]. The worker row and then
// the farm row are held. Every write that charges a disable to the farm holds
// that row too, so the count the cap is judged against cannot change before
// the write that raises it.
func (s *Store) AutoDisableWorker(
	ctx context.Context, workerID, farmID, reason string, maxAuto int, since, now time.Time,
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
		if err := tx.QueryRowContext(ctx, sqlCountAutoDisabledInFarm, farmID, TimeText(since.UTC())).Scan(&held); err != nil {
			return false, txRollback, fmt.Errorf("store: count auto-disabled workers: %w", mapErr(err))
		}
		if held >= maxAuto {
			return false, txRollback, nil
		}
		at := TimeText(now.UTC())
		if _, err := tx.ExecContext(ctx, sqlAutoDisableWorker, true, true, reason, at, farmID, at, workerID); err != nil {
			return false, txRollback, fmt.Errorf("store: auto-disable worker %s: %w", workerID, mapErr(err))
		}
		return true, txCommit, nil
	})
}

// SetFarmFailureAlert implements [store.FarmStore].
func (s *Store) SetFarmFailureAlert(ctx context.Context, farmID, reason string, now time.Time) error {
	res, err := s.exec(ctx, "set farm failure alert", sqlSetFarmFailureAlert, reason, TimeText(now.UTC()), farmID)
	if err != nil {
		return fmt.Errorf("store: set farm %s failure alert: %w", farmID, mapErr(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ClaimFarmFailureAlert implements [store.FarmStore]. Both writes run under
// the farm row, so two servers' trips cannot both claim one refresh.
func (s *Store) ClaimFarmFailureAlert(ctx context.Context, farmID string, now, refreshBefore time.Time) (bool, error) {
	return inTxValue(ctx, s, "claim farm failure alert", func(tx *dbTx) (bool, txOutcome, error) {
		if err := tx.lockAnchors(ctx, farmAnchor(farmID)); err != nil {
			return false, txRollback, err
		}
		at := TimeText(now.UTC())
		res, err := tx.ExecContext(ctx, sqlClaimFarmFailureAlert, at, farmID, TimeText(refreshBefore.UTC()))
		if err != nil {
			return false, txRollback, fmt.Errorf("store: claim farm %s failure alert: %w", farmID, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, txRollback, err
		}
		if n == 1 {
			return true, txCommit, nil
		}
		if _, err := tx.ExecContext(ctx, sqlTouchFarmFailureAlert, at, farmID, at); err != nil {
			return false, txRollback, fmt.Errorf("store: refresh farm %s failure alert: %w", farmID, mapErr(err))
		}
		return false, txCommit, nil
	})
}

// ClearFarmFailureAlert implements [store.FarmStore].
func (s *Store) ClearFarmFailureAlert(ctx context.Context, farmID string, quietSince time.Time) (bool, error) {
	res, err := s.exec(ctx, "clear farm failure alert", sqlClearFarmFailureAlert, farmID, TimeText(quietSince.UTC()))
	if err != nil {
		return false, fmt.Errorf("store: clear farm %s failure alert: %w", farmID, mapErr(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// CountQuarantineEligibleWorkers implements [store.WorkerStore].
func (s *Store) CountQuarantineEligibleWorkers(ctx context.Context, farmID string) (int, error) {
	const q = `SELECT COUNT(*) FROM workers WHERE ` + sqlQuarantinePopulation + ` AND (NOT disabled OR disabled_auto)`
	var n int
	err := s.r.QueryRowContext(ctx, q, farmID).Scan(&n)
	return n, mapErr(err)
}

// ListQuarantineCandidates implements [store.WorkerStore].
func (s *Store) ListQuarantineCandidates(
	ctx context.Context, farmID string, since time.Time, minJobs int,
) ([]store.Worker, error) {
	const q = `SELECT ` + workerCols + ` FROM workers WHERE id IN (` + sqlQuarantineCandidateCounts + `) AND ` +
		sqlQuarantinePopulation + ` AND NOT disabled ORDER BY id`
	rows, err := s.r.QueryContext(ctx, q, TimeText(since.UTC()), minJobs, farmID)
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
