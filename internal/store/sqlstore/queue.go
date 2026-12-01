// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const queueCols = `
	id, farm_id, name, description, priority, max_concurrent_tasks, paused,
	max_attempts, retry_delay_seconds, failure_limit, run_as_user, run_as_group,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds,
	created_at, updated_at`

const (
	sqlInsertQueue = `
INSERT INTO queues (
	id, farm_id, name, description, priority, max_concurrent_tasks, paused,
	max_attempts, retry_delay_seconds, failure_limit, run_as_user, run_as_group,
	worker_failure_limit, worker_failure_cooldown_seconds, stall_timeout_seconds,
	created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING ` + queueCols

	sqlGetQueue = `SELECT ` + queueCols + ` FROM queues WHERE id = ?`

	// run_as_user and run_as_group are written with a self-referential CASE so
	// a "preserve this column" update stays inside the same atomic statement
	// as every other field, rather than requiring a prior read of the current
	// value (which would open a lost-update race against a concurrent write
	// to that column — see [store.Queue.PreserveRunAsUser]). The placeholder
	// in each CASE WHEN is a preserve flag, bound as a Go bool: the SQLite
	// dialect binds 1 or 0, which CASE WHEN reads as true or false, and
	// PostgreSQL takes the boolean directly.
	sqlUpdateQueue = `
UPDATE queues
SET farm_id = ?, name = ?, description = ?, priority = ?, max_concurrent_tasks = ?, paused = ?,
	max_attempts = ?, retry_delay_seconds = ?, failure_limit = ?,
	worker_failure_limit = ?, worker_failure_cooldown_seconds = ?, stall_timeout_seconds = ?,
	run_as_user = CASE WHEN ? THEN run_as_user ELSE ? END,
	run_as_group = CASE WHEN ? THEN run_as_group ELSE ? END,
	updated_at = ?
WHERE id = ?
RETURNING ` + queueCols

	sqlSetQueuePaused = `
UPDATE queues SET paused = ?, updated_at = ? WHERE id = ?
RETURNING ` + queueCols

	sqlDeleteQueue = `DELETE FROM queues WHERE id = ?`
)

// queueSortColumns maps [store.QueueSortField] values to safe SQL column names.
var queueSortColumns = map[store.QueueSortField]string{
	store.QueueSortByName:      "name",
	store.QueueSortByPriority:  "priority",
	store.QueueSortByCreatedAt: "created_at",
}

func scanQueue(row scanner) (store.Queue, error) {
	var q store.Queue
	var paused dbBool
	var createdAt, updatedAt string
	var maxAtt, delay, failLim, workerLim, workerCool, stall sql.NullInt64
	var runAsUser, runAsGroup sql.NullString
	if err := row.Scan(
		&q.ID, &q.FarmID, &q.Name, &q.Description,
		&q.Priority, &q.MaxConcurrentTasks, &paused,
		&maxAtt, &delay, &failLim, &runAsUser, &runAsGroup, &workerLim, &workerCool, &stall,
		&createdAt, &updatedAt,
	); err != nil {
		return store.Queue{}, err
	}
	q.Paused = bool(paused)
	q.MaxAttempts, q.RetryDelaySeconds, q.FailureLimit = intPtr(maxAtt), intPtr(delay), intPtr(failLim)
	q.WorkerFailureLimit, q.WorkerFailureCooldownSeconds = intPtr(workerLim), intPtr(workerCool)
	q.StallTimeoutSeconds = intPtr(stall)
	q.RunAsUser, q.RunAsGroup = strPtr(runAsUser), strPtr(runAsGroup)
	q.CreatedAt = mustTime(createdAt)
	q.UpdatedAt = mustTime(updatedAt)
	return q, nil
}

// CreateQueue implements [store.QueueStore].
func (s *Store) CreateQueue(ctx context.Context, queue store.Queue) (store.Queue, error) {
	if !store.RunAsComboValid(queue.RunAsUser, queue.RunAsGroup) {
		return store.Queue{}, store.ErrRunAsGroupWithoutUser
	}
	now := TimeText(time.Now().UTC())
	out, err := writeRow(ctx, s, "create queue", scanQueue, s.stmtInsertQueue,
		queue.ID, queue.FarmID, queue.Name, queue.Description,
		queue.Priority, queue.MaxConcurrentTasks, queue.Paused,
		nullInt(queue.MaxAttempts), nullInt(queue.RetryDelaySeconds), nullInt(queue.FailureLimit),
		nullStrPtr(queue.RunAsUser), nullStrPtr(queue.RunAsGroup),
		nullInt(queue.WorkerFailureLimit), nullInt(queue.WorkerFailureCooldownSeconds),
		nullInt(queue.StallTimeoutSeconds),
		now, now)
	return out, mapErr(err)
}

// GetQueue implements [store.QueueStore].
func (s *Store) GetQueue(ctx context.Context, id string) (store.Queue, error) {
	row := s.stmtGetQueue.QueryRowContext(ctx, id)
	out, err := scanQueue(row)
	return out, mapErr(err)
}

// ListQueues implements [store.QueueStore].
// Dynamic filters use parameterised ad-hoc queries; the sort column is looked
// up from a hard-coded allow-list to prevent injection.
func (s *Store) ListQueues(ctx context.Context, opts store.ListQueuesOptions) (store.Page[store.Queue], error) {
	opts.Pagination.Validate() //nolint:errcheck // Validate only clamps; never errors

	where := ` WHERE 1=1`
	args := make([]any, 0, 3)

	if opts.FarmID != "" {
		where += ` AND farm_id = ?`
		args = append(args, opts.FarmID)
	}
	if opts.Paused != nil {
		where += ` AND paused = ?`
		args = append(args, *opts.Paused)
	}

	var total int
	if err := s.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM queues`+where, args...).Scan(&total); err != nil {
		return store.Page[store.Queue]{}, mapErr(err)
	}

	col, ok := queueSortColumns[opts.SortBy]
	if !ok {
		col = "name"
	}
	dir := sortDirKeyword(opts.SortDir)

	// col comes from queueSortColumns (hard-coded allow-list); dir is "ASC" or
	// "DESC" from sortDirKeyword; orderByClause renders both, with an id
	// tie-break; where uses only ? placeholders for user values.
	q := `SELECT ` + queueCols + ` FROM queues` + where +
		orderByClause(col, dir, false) +
		` LIMIT ? OFFSET ?`
	rows, err := s.r.QueryContext(ctx, q, append(args, opts.Pagination.Limit, opts.Pagination.Offset)...)
	if err != nil {
		return store.Page[store.Queue]{}, mapErr(err)
	}
	defer rows.Close()

	queues := make([]store.Queue, 0)
	for rows.Next() {
		q, err := scanQueue(rows)
		if err != nil {
			return store.Page[store.Queue]{}, err
		}
		queues = append(queues, q)
	}
	if err := rows.Err(); err != nil {
		return store.Page[store.Queue]{}, err
	}
	return store.Page[store.Queue]{
		Items:  queues,
		Total:  total,
		Limit:  opts.Pagination.Limit,
		Offset: opts.Pagination.Offset,
	}, nil
}

// UpdateQueue implements [store.QueueStore]. See the type's doc comment for
// PreserveRunAsUser/PreserveRunAsGroup semantics.
//
// Wrapped in an explicit transaction (rather than the single QueryRowContext
// every other Update* uses) because [store.ErrRunAsGroupWithoutUser] must be
// checked against the resolved run_as_user/run_as_group, after the
// statement's own CASE WHEN preserve substitution, rather than the raw request
// fields: a PUT that omits run_as_user/run_as_group cannot tell from the
// request alone whether the preserved column will end up empty. RETURNING
// yields those resolved values from the very statement that would commit
// them, so the invalid-combo check and the write see identical data with no
// separate read and therefore no read-then-write race. An invalid combo
// rolls the transaction back so the update has no effect at all, rather than
// committing a queue update while reporting an error.
func (s *Store) UpdateQueue(ctx context.Context, queue store.Queue) (store.Queue, error) {
	now := TimeText(time.Now().UTC())

	return inTxValue(ctx, s, "update queue", func(tx *dbTx) (store.Queue, txOutcome, error) {
		txStmt := tx.Stmt(ctx, s.stmtUpdateQueue)
		defer txStmt.Close()

		row := txStmt.QueryRowContext(ctx,
			queue.FarmID, queue.Name, queue.Description,
			queue.Priority, queue.MaxConcurrentTasks, queue.Paused,
			nullInt(queue.MaxAttempts), nullInt(queue.RetryDelaySeconds), nullInt(queue.FailureLimit),
			nullInt(queue.WorkerFailureLimit), nullInt(queue.WorkerFailureCooldownSeconds),
			nullInt(queue.StallTimeoutSeconds),
			queue.PreserveRunAsUser, nullStrPtr(queue.RunAsUser),
			queue.PreserveRunAsGroup, nullStrPtr(queue.RunAsGroup),
			now, queue.ID)
		out, err := scanQueue(row)
		if err != nil {
			return store.Queue{}, txRollback, mapErr(err)
		}
		if !store.RunAsComboValid(out.RunAsUser, out.RunAsGroup) {
			return store.Queue{}, txRollback, store.ErrRunAsGroupWithoutUser
		}
		return out, txCommit, nil
	})
}

// SetQueuePaused implements [store.QueueStore].
func (s *Store) SetQueuePaused(ctx context.Context, id string, paused bool) (store.Queue, error) {
	out, err := writeRow(ctx, s, "set queue paused", scanQueue, s.stmtSetQueuePaused,
		paused, TimeText(time.Now().UTC()), id)
	return out, mapErr(err)
}

// DeleteQueue implements [store.QueueStore].
func (s *Store) DeleteQueue(ctx context.Context, id string) error {
	res, err := s.execStmt(ctx, "delete queue", s.stmtDeleteQueue, id)
	if err != nil {
		return mapErr(err)
	}
	return checkRowsAffected(res)
}
