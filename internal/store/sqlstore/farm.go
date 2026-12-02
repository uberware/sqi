// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const (
	sqlInsertFarm = `
INSERT INTO farms (
	id, name, description, max_concurrent_tasks,
	max_attempts, retry_delay_seconds, failure_limit,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds,
	created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id, name, description, max_concurrent_tasks,
	max_attempts, retry_delay_seconds, failure_limit,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds, failure_alert_reason, failure_alert_at,
	created_at, updated_at`

	sqlGetFarm = `
SELECT id, name, description, max_concurrent_tasks,
	max_attempts, retry_delay_seconds, failure_limit,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds, failure_alert_reason, failure_alert_at,
	created_at, updated_at
FROM farms WHERE id = ?`

	sqlListFarms = `
SELECT id, name, description, max_concurrent_tasks,
	max_attempts, retry_delay_seconds, failure_limit,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds, failure_alert_reason, failure_alert_at,
	created_at, updated_at
FROM farms ORDER BY name`

	sqlUpdateFarm = `
UPDATE farms
SET name = ?, description = ?, max_concurrent_tasks = ?,
	max_attempts = ?, retry_delay_seconds = ?, failure_limit = ?,
	worker_failure_limit = ?, worker_failure_cooldown_seconds = ?, stall_timeout_seconds = ?, updated_at = ?
WHERE id = ?
RETURNING id, name, description, max_concurrent_tasks,
	max_attempts, retry_delay_seconds, failure_limit,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds, failure_alert_reason, failure_alert_at,
	created_at, updated_at`

	sqlDeleteFarm = `DELETE FROM farms WHERE id = ?`
)

func scanFarm(row scanner) (store.Farm, error) {
	var f store.Farm
	var createdAt, updatedAt string
	var maxAtt, delay, failLim, workerLim, workerCool, stall sql.NullInt64
	var alertAt sql.NullString
	if err := row.Scan(&f.ID, &f.Name, &f.Description, &f.MaxConcurrentTasks,
		&maxAtt, &delay, &failLim, &workerLim, &workerCool, &stall, &f.FailureAlertReason, &alertAt,
		&createdAt, &updatedAt); err != nil {
		return store.Farm{}, err
	}
	f.MaxAttempts, f.RetryDelaySeconds, f.FailureLimit = intPtr(maxAtt), intPtr(delay), intPtr(failLim)
	f.WorkerFailureLimit, f.WorkerFailureCooldownSeconds = intPtr(workerLim), intPtr(workerCool)
	f.StallTimeoutSeconds = intPtr(stall)
	f.FailureAlertAt = nullTextToTime(alertAt)
	f.CreatedAt = mustTime(createdAt)
	f.UpdatedAt = mustTime(updatedAt)
	return f, nil
}

// CreateFarm implements [store.FarmStore].
func (s *Store) CreateFarm(ctx context.Context, farm store.Farm) (store.Farm, error) {
	now := TimeText(time.Now().UTC())
	out, err := writeRow(ctx, s, "create farm", scanFarm, s.stmtInsertFarm,
		farm.ID, farm.Name, farm.Description, farm.MaxConcurrentTasks,
		nullInt(farm.MaxAttempts), nullInt(farm.RetryDelaySeconds), nullInt(farm.FailureLimit),
		nullInt(farm.WorkerFailureLimit), nullInt(farm.WorkerFailureCooldownSeconds),
		nullInt(farm.StallTimeoutSeconds), now, now)
	return out, mapErr(err)
}

// GetFarm implements [store.FarmStore].
func (s *Store) GetFarm(ctx context.Context, id string) (store.Farm, error) {
	row := s.stmtGetFarm.QueryRowContext(ctx, id)
	out, err := scanFarm(row)
	return out, mapErr(err)
}

// ListFarms implements [store.FarmStore].
func (s *Store) ListFarms(ctx context.Context) ([]store.Farm, error) {
	rows, err := s.stmtListFarms.QueryContext(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var farms []store.Farm
	for rows.Next() {
		f, err := scanFarm(rows)
		if err != nil {
			return nil, err
		}
		farms = append(farms, f)
	}
	return farms, rows.Err()
}

// UpdateFarm implements [store.FarmStore].
func (s *Store) UpdateFarm(ctx context.Context, farm store.Farm) (store.Farm, error) {
	now := TimeText(time.Now().UTC())
	out, err := writeRow(ctx, s, "update farm", scanFarm, s.stmtUpdateFarm,
		farm.Name, farm.Description, farm.MaxConcurrentTasks,
		nullInt(farm.MaxAttempts), nullInt(farm.RetryDelaySeconds), nullInt(farm.FailureLimit),
		nullInt(farm.WorkerFailureLimit), nullInt(farm.WorkerFailureCooldownSeconds),
		nullInt(farm.StallTimeoutSeconds), now, farm.ID)
	return out, mapErr(err)
}

// DeleteFarm implements [store.FarmStore].
func (s *Store) DeleteFarm(ctx context.Context, id string) error {
	res, err := s.execStmt(ctx, "delete farm", s.stmtDeleteFarm, id)
	if err != nil {
		return mapErr(err)
	}
	return checkRowsAffected(res)
}
