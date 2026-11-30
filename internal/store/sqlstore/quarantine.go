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

	// sqlCountAutoDisabledInFarm counts a farm's workers the server disabled.
	// Binds: farm ID.
	sqlCountAutoDisabledInFarm = `SELECT COUNT(*) FROM workers WHERE farm_id = ? AND disabled AND disabled_auto`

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
