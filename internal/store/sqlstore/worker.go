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

const workerCols = `
	id, farm_id, queue_ids, name, hostname, ip_address, compute_location,
	os, os_version, arch, version, cpu_count, ram_mb, scratch_gb, gpu_info, tags, expr_limits, extensions, status,
	last_heartbeat_at, registered_at, updated_at, instance_id, disabled, registration_broker_at,
	heartbeat_broker_at, capacity_group_id, ephemeral,
	power_state, power_state_at, power_reason, interfaces, cloud_instance_id, started_at,
	health_reason, disabled_reason, disabled_auto, disabled_at, disabled_farm_id`

// sqlWorkerHasWorkInFlight is true when the worker row's id holds an assigned
// or running task. It is a fragment for a WHERE clause over workers.
const sqlWorkerHasWorkInFlight = `EXISTS (SELECT 1 FROM tasks t
  WHERE t.assigned_worker_id = workers.id AND t.status IN ('assigned', 'running'))`

// sqlWorkerSilentSinceLease is true when the worker row's id holds an assigned
// or running task and was assigned none at or after the cutoff it binds: being
// leased a task is evidence the worker was alive then, newer than the
// heartbeat of a worker leased to while offline. It is a fragment for a WHERE
// clause over workers.
const sqlWorkerSilentSinceLease = `(` + sqlWorkerHasWorkInFlight + `
  AND NOT EXISTS (SELECT 1 FROM tasks t
    WHERE t.assigned_worker_id = workers.id AND t.status IN ('assigned', 'running') AND t.assigned_at >= ?))`

// sqlWorkerEffectiveStatus is [store.Worker.EffectiveStatus] in SQL, for the
// status filter and sort: 'disabled' while the flag is set, else the liveness.
const sqlWorkerEffectiveStatus = `CASE WHEN disabled THEN 'disabled' ELSE status END`

// sqlDeleteEphemeralWorkerWhere deletes the ephemeral worker id while it is
// offline and holds no task. It binds only the id, so a statement extending
// it binds its own placeholders after.
const sqlDeleteEphemeralWorkerWhere = `
DELETE FROM workers
WHERE id = ? AND ephemeral AND status = 'offline'
  AND NOT ` + sqlWorkerHasWorkInFlight

const (
	// ON CONFLICT preserves registered_at, so re-registration does not reset it,
	// and an empty instance_id (a worker that sends none) keeps the stored one,
	// as a NULL registration_broker_at does. disabled, heartbeat_broker_at,
	// capacity_group_id, ephemeral, power_reason and the power-state columns
	// are not in the column list, so a new worker is enabled, in no group and
	// awake, and a re-registration never changes disabled, heartbeat_broker_at,
	// capacity_group_id or ephemeral.
	//
	// started_at is set on insert and when a non-empty instance ID differs
	// from the stored one (a new process), and kept otherwise.
	//
	// interfaces and cloud_instance_id are written from the registration, except
	// that an empty report ('[]', '') keeps the stored value: a failed interface
	// or metadata read on one start must not erase the only record of the
	// machine's wake address and instance. The power state is decided in the
	// same statement: a waking, asleep or wake-failed worker has registered, so
	// it is awake as of now with no reason; a retiring worker is kept retiring
	// (its machine is still going to sleep); an awake one is unchanged.
	sqlUpsertWorker = `
INSERT INTO workers (
	id, farm_id, queue_ids, name, hostname, ip_address, compute_location,
	os, os_version, arch, version, cpu_count, ram_mb, scratch_gb, gpu_info, tags, expr_limits, extensions, status,
	last_heartbeat_at, registered_at, updated_at, instance_id, registration_broker_at,
	interfaces, cloud_instance_id, started_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
	farm_id           = excluded.farm_id,
	queue_ids         = excluded.queue_ids,
	name              = excluded.name,
	hostname          = excluded.hostname,
	ip_address        = excluded.ip_address,
	compute_location  = excluded.compute_location,
	os                = excluded.os,
	os_version        = excluded.os_version,
	arch              = excluded.arch,
	version           = excluded.version,
	cpu_count         = excluded.cpu_count,
	ram_mb            = excluded.ram_mb,
	scratch_gb        = excluded.scratch_gb,
	gpu_info          = excluded.gpu_info,
	tags              = excluded.tags,
	expr_limits       = excluded.expr_limits,
	extensions        = excluded.extensions,
	status            = excluded.status,
	last_heartbeat_at = excluded.last_heartbeat_at,
	updated_at        = excluded.updated_at,
	instance_id       = CASE WHEN excluded.instance_id = '' THEN workers.instance_id ELSE excluded.instance_id END,
	started_at        = CASE WHEN excluded.instance_id <> '' AND excluded.instance_id <> workers.instance_id
	                         THEN excluded.started_at ELSE workers.started_at END,
	registration_broker_at = COALESCE(excluded.registration_broker_at, workers.registration_broker_at),
	interfaces        = CASE WHEN excluded.interfaces = '[]' THEN workers.interfaces ELSE excluded.interfaces END,
	cloud_instance_id = CASE WHEN excluded.cloud_instance_id = '' THEN workers.cloud_instance_id
	                         ELSE excluded.cloud_instance_id END,
	health_reason     = '',
	power_state_at    = CASE WHEN workers.power_state IN ('waking', 'asleep', 'wake_failed')
	                         THEN excluded.updated_at ELSE workers.power_state_at END,
	power_reason      = CASE WHEN workers.power_state IN ('waking', 'asleep', 'wake_failed')
	                         THEN '' ELSE workers.power_reason END,
	power_state       = CASE WHEN workers.power_state IN ('waking', 'asleep', 'wake_failed')
	                         THEN 'awake' ELSE workers.power_state END
RETURNING ` + workerCols

	sqlGetWorker = `SELECT ` + workerCols + ` FROM workers WHERE id = ?`

	// sqlGetWorkerRegistration reads what RegisterWorker compares a
	// registration with: the instance it last came from and its broker stamp.
	sqlGetWorkerRegistration = `SELECT instance_id, registration_broker_at, power_state, power_state_at FROM workers WHERE id = ?`

	// sqlSetWorkerDisabled writes an operator's disable or enable, which
	// leaves no quarantine charge. Binds: disabled, disabled_auto, reason,
	// disabled_at, updated_at, worker ID.
	sqlSetWorkerDisabled = `
UPDATE workers SET disabled = ?, disabled_auto = ?, disabled_reason = ?, disabled_at = ?, disabled_farm_id = '',
       updated_at = ? WHERE id = ?
RETURNING ` + workerCols

	// sqlDeleteWorkerExclusions deletes every job exclusion of a worker.
	sqlDeleteWorkerExclusions = `DELETE FROM job_worker_exclusions WHERE worker_id = ?`

	// sqlReenableJobIDs lists, without repeats, the jobs holding an exclusion
	// row of a worker or a task that avoids it: the job rows a re-enable
	// anchors before it deletes those rows and clears that avoidance. The
	// "<> ''" term lets the partial index idx_tasks_avoid_worker_id serve a
	// bound worker ID. Binds: worker ID, worker ID.
	sqlReenableJobIDs = `
SELECT job_id FROM job_worker_exclusions WHERE worker_id = ?
UNION
SELECT job_id FROM tasks WHERE avoid_worker_id = ? AND avoid_worker_id <> ''`

	// sqlDeleteWorkerExclusionsOfJobsIn deletes a worker's exclusion rows of the
	// jobs whose IDs complete its IN list (closed with ")").
	sqlDeleteWorkerExclusionsOfJobsIn = `
DELETE FROM job_worker_exclusions WHERE worker_id = ? AND job_id IN (`

	// sqlClearWorkerAvoidanceIn clears a worker's avoidance on the tasks of the
	// jobs whose IDs complete its IN list (closed with ")").
	sqlClearWorkerAvoidanceIn = `
UPDATE tasks SET avoid_worker_id = '', avoid_worker_until = NULL
WHERE  avoid_worker_id = ? AND avoid_worker_id <> '' AND job_id IN (`

	// sqlDeleteWorkersExclusionsIn deletes every job exclusion of the workers
	// whose IDs complete its IN list.
	sqlDeleteWorkersExclusionsIn = `DELETE FROM job_worker_exclusions WHERE worker_id IN (`

	// sqlUpdateWorkerHeartbeat orders heartbeats by the broker's stamp, not by
	// the time recorded: one stamped earlier than heartbeat_broker_at (a late
	// redelivery) matches no row, and any other is recorded whatever its
	// last_heartbeat_at. A NULL stamp (both stamp arguments) matches as the
	// stored one does, so an unstamped heartbeat is recorded unconditionally
	// and keeps the stored stamp. It returns the status and power state the
	// row holds, which the heartbeat does not change.
	//
	// started_at takes the process-start estimate when it is earlier than the
	// stored value or the stored value is NULL, unless the heartbeat's stamp
	// is earlier than registration_broker_at; a NULL estimate keeps it. The stamp is bound three times (heartbeat_broker_at,
	// the registration guard, the WHERE) and the estimate twice. The health
	// reason is bound once, after them and before the id.
	//
	// A heartbeat from another process than the registered one (both instance
	// IDs non-empty and different) matches no row either. The heartbeat's
	// instance ID is bound twice, last.
	sqlUpdateWorkerHeartbeat = `
UPDATE workers SET last_heartbeat_at = ?, updated_at = ?,
	heartbeat_broker_at = COALESCE(?, heartbeat_broker_at),
	started_at = CASE
		WHEN ? < registration_broker_at THEN started_at
		WHEN started_at IS NULL OR ? < started_at THEN COALESCE(?, started_at)
		ELSE started_at END,
	health_reason = ?
WHERE id = ? AND (heartbeat_broker_at IS NULL OR heartbeat_broker_at <= COALESCE(?, heartbeat_broker_at))
	AND (instance_id = '' OR ? = '' OR instance_id = ?)
RETURNING status, power_state`

	// sqlWorkerInstanceID reads a worker's stored instance ID, to tell an
	// unknown worker, a late heartbeat and one from another instance apart.
	sqlWorkerInstanceID = `SELECT instance_id FROM workers WHERE id = ?`

	// sqlListStaleWorkers lists the heartbeat sweep's candidates: workers,
	// disabled or not, whose heartbeat is older than the cutoff and that are
	// online, or hold an assigned or running task and were leased none since
	// the cutoff (an offline worker holds one when it was leased to while
	// offline). Binds: cutoff, cutoff.
	sqlListStaleWorkers = `SELECT ` + workerCols + `
FROM workers WHERE (status = 'online' OR ` + sqlWorkerSilentSinceLease + `) AND last_heartbeat_at < ?`

	// Online, enabled workers with no active (assigned or running) task.
	// An empty farmID is handled in Go by choosing the appropriate variant.
	sqlCountIdleWorkers = `
SELECT COUNT(*)
FROM   workers w
WHERE  w.farm_id = ?
  AND  w.status  = 'online' AND NOT w.disabled
  AND  NOT EXISTS (
         SELECT 1 FROM tasks t
         WHERE  t.assigned_worker_id = w.id
           AND  t.status IN ('assigned', 'running')
       )`

	sqlCountIdleWorkersAllFarms = `
SELECT COUNT(*)
FROM   workers w
WHERE  w.status = 'online' AND NOT w.disabled
  AND  NOT EXISTS (
         SELECT 1 FROM tasks t
         WHERE  t.assigned_worker_id = w.id
           AND  t.status IN ('assigned', 'running')
       )`

	// sqlDeleteWorkerIfRemovable carries the removability rule in its WHERE so
	// the check and the delete are one statement. It mirrors
	// [store.Worker.Removable], the one Go statement of the rule: SQL cannot
	// call Go, so the two are kept in step by hand and pinned against each
	// other by TestDeleteWorkerIfRemovable. The in-flight arm is the one
	// condition a Worker value cannot see, so it is stated here and in the
	// fake, not in Removable.
	sqlDeleteWorkerIfRemovable = `
DELETE FROM workers
WHERE id = ? AND status = 'offline'
  AND NOT ` + sqlWorkerHasWorkInFlight

	// sqlOfflineRetentionWhere matches the workers offline retention deletes:
	// enabled, offline, last seen before the cutoff it binds, in no capacity
	// group and holding no task. A disabled worker is kept until an operator
	// removes it, and a group member is left to the capacity sweep, which
	// revokes an ephemeral member's credential as it deletes the row. A worker
	// leased to while offline keeps its row until it holds no task. NULL
	// last_heartbeat_at never matches (NULL < ? is NULL), so a never-seen
	// worker is left alone.
	sqlOfflineRetentionWhere = `status = 'offline' AND NOT disabled AND last_heartbeat_at < ?
  AND capacity_group_id IS NULL
  AND NOT ` + sqlWorkerHasWorkInFlight

	// sqlListOfflineWorkersBefore lists, in id order, the workers offline
	// retention would delete, for the transaction to lock before it deletes.
	sqlListOfflineWorkersBefore = `
SELECT id FROM workers
WHERE ` + sqlOfflineRetentionWhere + `
ORDER BY id`

	// sqlDeleteOfflineWorkersHead and sqlDeleteOfflineWorkersTail delete the
	// workers of an IN list that still match retention's rule and return the
	// removed rows so the caller can emit notifications. They bind the cutoff
	// before the list.
	sqlDeleteOfflineWorkersHead = `
DELETE FROM workers
WHERE ` + sqlOfflineRetentionWhere + `
  AND id IN (`
	sqlDeleteOfflineWorkersTail = `) RETURNING ` + workerCols

	sqlGetCapacityGroupExists = `SELECT 1 FROM capacity_groups WHERE id = ?`

	// sqlSetWorkerCapacityGroup writes the membership.
	sqlSetWorkerCapacityGroup = `
UPDATE workers SET capacity_group_id = ?, ephemeral = ?, updated_at = ? WHERE id = ?
RETURNING ` + workerCols

	// sqlLeaveWorkerCapacityGroup clears the membership and the ephemeral flag
	// and returns the worker to awake: power state belongs to the group, and a
	// worker outside one is not asleep. The state's time moves only when the
	// state does. Binds: ephemeral (false), the time, updated_at, worker.
	sqlLeaveWorkerCapacityGroup = `
UPDATE workers SET capacity_group_id = NULL, ephemeral = ?,
	power_state_at = CASE WHEN power_state <> 'awake' THEN ? ELSE power_state_at END,
	power_reason = '', power_state = 'awake', updated_at = ?
WHERE id = ?
RETURNING ` + workerCols

	sqlListCapacityGroupMembers = `SELECT ` + workerCols + `
FROM workers WHERE capacity_group_id = ? ORDER BY hostname, id`

	// sqlDeleteEphemeralWorker carries the whole rule in its WHERE, so the
	// check and the delete are one statement.
	sqlDeleteEphemeralWorker = sqlDeleteEphemeralWorkerWhere + `
RETURNING ` + workerCols

	// sqlDeleteVanishedEphemeralWorker adds the capacity sweep's conditions to
	// sqlDeleteEphemeralWorker's: not disabled, and last seen before the
	// cutoff. NULL last_heartbeat_at never matches (NULL < ? is NULL).
	sqlDeleteVanishedEphemeralWorker = sqlDeleteEphemeralWorkerWhere + `
  AND NOT disabled AND last_heartbeat_at < ?
RETURNING ` + workerCols
)

func scanWorker(row scanner) (store.Worker, error) {
	var w store.Worker
	var farmID, lastHeartbeat, registrationBroker, heartbeatBroker, capacityGroupID, powerAt, startedAt sql.NullString
	var queueJSON, gpuJSON, tagsJSON, exprJSON, extJSON, ifaceJSON, status, powerState string
	var registeredAt, updatedAt string
	var disabled, ephemeral, disabledAuto dbBool
	var disabledAt sql.NullString

	if err := row.Scan(
		&w.ID, &farmID, &queueJSON, &w.Name, &w.Hostname, &w.IPAddress, &w.ComputeLocation,
		&w.OS, &w.OSVersion, &w.Arch, &w.Version, &w.CPUCount, &w.RAMMb, &w.ScratchGB, &gpuJSON, &tagsJSON, &exprJSON, &extJSON, &status,
		&lastHeartbeat, &registeredAt, &updatedAt, &w.InstanceID, &disabled, &registrationBroker,
		&heartbeatBroker, &capacityGroupID, &ephemeral,
		&powerState, &powerAt, &w.PowerReason, &ifaceJSON, &w.CloudInstanceID, &startedAt,
		&w.HealthReason, &w.DisabledReason, &disabledAuto, &disabledAt, &w.DisabledFarmID,
	); err != nil {
		return store.Worker{}, err
	}

	w.FarmID = farmID.String
	w.Status = store.WorkerStatus(status)
	w.LastHeartbeatAt = nullTextToTime(lastHeartbeat)
	w.RegistrationBrokerAt = nullTextToTime(registrationBroker)
	w.HeartbeatBrokerAt = nullTextToTime(heartbeatBroker)
	w.RegisteredAt = mustTime(registeredAt)
	w.UpdatedAt = mustTime(updatedAt)
	w.Disabled = bool(disabled)
	w.CapacityGroupID = capacityGroupID.String
	w.Ephemeral = bool(ephemeral)
	w.PowerState = store.PowerState(powerState)
	w.PowerStateAt = nullTextToTime(powerAt)
	w.StartedAt = nullTextToTime(startedAt)
	w.DisabledAuto = bool(disabledAuto)
	w.DisabledAt = nullTextToTime(disabledAt)

	gpu, err := unmarshalJSON(gpuJSON, store.GPUInfo{})
	if err != nil {
		return store.Worker{}, err
	}
	w.GPUInfo = gpu

	tags, err := unmarshalJSON(tagsJSON, map[string]string{})
	if err != nil {
		return store.Worker{}, err
	}
	w.Tags = tags

	exprLimits, err := unmarshalJSON(exprJSON, store.WorkerExprLimits{})
	if err != nil {
		return store.Worker{}, err
	}
	w.ExprLimits = exprLimits

	queueIDs, err := unmarshalJSON(queueJSON, []string(nil))
	if err != nil {
		return store.Worker{}, err
	}
	if len(queueIDs) > 0 {
		w.QueueIDs = queueIDs
	}

	extensions, err := unmarshalJSON(extJSON, []string(nil))
	if err != nil {
		return store.Worker{}, err
	}
	w.Extensions = extensions

	interfaces, err := unmarshalJSON(ifaceJSON, []store.NetInterface(nil))
	if err != nil {
		return store.Worker{}, err
	}
	if len(interfaces) > 0 {
		w.Interfaces = interfaces
	}

	return w, nil
}

// workerJSON holds the worker columns stored as JSON TEXT.
type workerJSON struct {
	queueIDs, gpu, tags, expr, extensions, interfaces string
}

// workerJSONCols marshals the worker columns stored as JSON TEXT.
//
// They are marshaled in this one function so that a JSON column added here
// reaches every write path that persists a worker; a column marshaled inline
// in one write path would still compile and be dropped by any other.
// A nil list marshals as "null"; the list columns hold '[]' when empty, as
// their defaults do.
func workerJSONCols(w store.Worker) (workerJSON, error) {
	var out workerJSON
	var err error
	if out.queueIDs, err = marshalJSON(emptyIfNil(w.QueueIDs)); err != nil {
		return workerJSON{}, err
	}
	if out.gpu, err = marshalJSON(w.GPUInfo); err != nil {
		return workerJSON{}, err
	}
	if out.tags, err = marshalJSON(w.Tags); err != nil {
		return workerJSON{}, err
	}
	if out.expr, err = marshalJSON(w.ExprLimits); err != nil {
		return workerJSON{}, err
	}
	if out.extensions, err = marshalJSON(emptyIfNil(w.Extensions)); err != nil {
		return workerJSON{}, err
	}
	if out.interfaces, err = marshalJSON(emptyIfNil(w.Interfaces)); err != nil {
		return workerJSON{}, err
	}
	return out, nil
}

// emptyIfNil returns s, or an empty slice for nil, so it marshals as [].
func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// workerBindArgs are the arguments of sqlUpsertWorker, in its column order.
func workerBindArgs(w store.Worker, now string) ([]any, error) {
	j, err := workerJSONCols(w)
	if err != nil {
		return nil, err
	}
	return []any{
		w.ID, nullString(w.FarmID), j.queueIDs, w.Name, w.Hostname, w.IPAddress, w.ComputeLocation,
		w.OS, w.OSVersion, w.Arch, w.Version, w.CPUCount, w.RAMMb, w.ScratchGB, j.gpu, j.tags, j.expr, j.extensions, string(w.Status),
		nullTimeToText(w.LastHeartbeatAt), now, now, w.InstanceID, nullTimeToText(w.RegistrationBrokerAt),
		j.interfaces, w.CloudInstanceID, now,
	}, nil
}

// RegisterWorker implements [store.WorkerStore].
//
// Anchor: the worker row, then (on a restart) the reclaim's job rows, the same
// order as offlineWorker. A restart's reclaim is ordered against leases the way
// offlineWorker is: LeaseTask holds the worker row FOR SHARE, so a lease in
// flight is waited for and its task reclaimed.
func (s *Store) RegisterWorker(ctx context.Context, worker store.Worker) (store.Worker, store.Registration, error) {
	now := time.Now().UTC()
	args, err := workerBindArgs(worker, TimeText(now))
	if err != nil {
		return store.Worker{}, store.Registration{}, err
	}

	type result struct {
		worker store.Worker
		reg    store.Registration
		stale  bool
	}
	r, err := inTxValue(ctx, s, "register worker", func(tx *dbTx) (result, txOutcome, error) {
		if err := tx.lockAnchors(ctx, workerAnchor(worker.ID)); err != nil {
			return result{}, txRollback, err
		}
		prior, found, err := readRegistrationPrior(ctx, tx, worker.ID)
		if err != nil {
			return result{}, txRollback, err
		}
		if found && store.StaleRegistration(prior, worker) {
			// Nothing is written; the refusal returns the worker as stored.
			// Committing runs the fence check, so a deposed leader gets
			// ErrFenced here as it does for any other write.
			stored, err := scanWorker(tx.QueryRowContext(ctx, sqlGetWorker, worker.ID))
			if err != nil {
				return result{}, txRollback, fmt.Errorf("store: read worker %s: %w", worker.ID, mapErr(err))
			}
			return result{worker: stored, stale: true}, txCommit, nil
		}
		upsert := tx.Stmt(ctx, s.stmtUpsertWorker)
		defer upsert.Close()
		var out result
		out.worker, err = scanWorker(upsert.QueryRowContext(ctx, args...))
		if err != nil {
			return result{}, txRollback, mapErr(err)
		}
		if out.worker.PowerState == store.PowerAwake {
			out.reg.WokeFrom, out.reg.WokeFromAt = store.RegistrationWake(prior.PowerState, prior.PowerStateAt)
		}
		if store.OtherInstance(prior.InstanceID, worker.InstanceID) {
			if out.reg.Reclaimed, err = reclaimWorkerTasksTx(ctx, tx, worker.ID, store.FailureReasonWorkerRestarted, now); err != nil {
				return result{}, txRollback, err
			}
		}
		return out, txCommit, nil
	})
	if err == nil && r.stale {
		err = fmt.Errorf("store: register worker %s stamped %s, recorded %s: %w", worker.ID,
			worker.RegistrationBrokerAt.Format(time.RFC3339Nano), r.worker.RegistrationBrokerAt.Format(time.RFC3339Nano),
			store.ErrStaleRegistration)
	}
	return r.worker, r.reg, err
}

// readRegistrationPrior reads, under the worker's anchor, what RegisterWorker
// needs of the row it replaces: its instance ID, its registration's broker
// time and its power state since when. found is false when there is no row.
func readRegistrationPrior(ctx context.Context, tx *dbTx, workerID string) (prior store.Worker, found bool, err error) {
	var brokerAt, powerAt sql.NullString
	var power string
	err = tx.QueryRowContext(ctx, sqlGetWorkerRegistration, workerID).Scan(&prior.InstanceID, &brokerAt, &power, &powerAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return store.Worker{}, false, nil
	case err != nil:
		return store.Worker{}, false, fmt.Errorf("store: read worker %s: %w", workerID, mapErr(err))
	}
	prior.RegistrationBrokerAt, prior.PowerState, prior.PowerStateAt = nullTextToTime(brokerAt), store.PowerState(power), nullTextToTime(powerAt)
	return prior, true, nil
}

// GetWorker implements [store.WorkerStore].
func (s *Store) GetWorker(ctx context.Context, id string) (store.Worker, error) {
	row := s.stmtGetWorker.QueryRowContext(ctx, id)
	out, err := scanWorker(row)
	return out, mapErr(err)
}

// workerSortColumns maps [store.WorkerSortField] values to safe SQL column names.
var workerSortColumns = map[store.WorkerSortField]string{
	store.WorkerSortByHostname:        "hostname",
	store.WorkerSortByStatus:          sqlWorkerEffectiveStatus,
	store.WorkerSortByRegisteredAt:    "registered_at",
	store.WorkerSortByLastHeartbeatAt: "last_heartbeat_at",
}

// ListWorkers implements [store.WorkerStore].
// Dynamic filters are applied via parameterised ad-hoc queries because the
// WHERE clause varies; this is safe as all values are bound via placeholders.
// The sort column is looked up from a hard-coded allow-list.
func (s *Store) ListWorkers(ctx context.Context, opts store.ListWorkersOptions) (store.Page[store.Worker], error) {
	opts.Pagination.Validate() //nolint:errcheck // Validate only clamps; never errors

	where := ` WHERE 1=1`
	args := make([]any, 0, 4)

	if opts.FarmID != "" {
		if opts.IncludeUnaffiliated {
			where += ` AND (farm_id = ? OR farm_id IS NULL)`
		} else {
			where += ` AND farm_id = ?`
		}
		args = append(args, opts.FarmID)
	}
	if opts.QueueID != "" {
		where += ` AND ` + s.d.JSONArrayContains("queue_ids")
		args = append(args, opts.QueueID)
	}
	if opts.ComputeLocation != "" {
		where += ` AND compute_location = ?`
		args = append(args, opts.ComputeLocation)
	}
	if opts.CapacityGroupID != "" {
		where += ` AND capacity_group_id = ?`
		args = append(args, opts.CapacityGroupID)
	}
	if opts.Status != "" {
		where += ` AND ` + sqlWorkerEffectiveStatus + ` = ?`
		args = append(args, string(opts.Status))
	}
	if frag, sargs := searchClause(s.d, []string{"name", "hostname", "id", "compute_location"}, opts.Search); frag != "" {
		where += frag
		args = append(args, sargs...)
	}

	var total int
	if err := s.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers`+where, args...).Scan(&total); err != nil {
		return store.Page[store.Worker]{}, mapErr(err)
	}

	col, ok := workerSortColumns[opts.SortBy]
	if !ok {
		col = "hostname"
	}
	dir := sortDirKeyword(opts.SortDir)

	// col comes from workerSortColumns (hard-coded allow-list); dir is "ASC" or
	// "DESC" from sortDirKeyword; orderByClause renders both, with an id
	// tie-break; where uses only ? placeholders for user values.
	q := `SELECT ` + workerCols + ` FROM workers` + where +
		orderByClause(col, dir, opts.SortBy == store.WorkerSortByLastHeartbeatAt) +
		` LIMIT ? OFFSET ?`
	rows, err := s.r.QueryContext(ctx, q, append(args, opts.Pagination.Limit, opts.Pagination.Offset)...)
	if err != nil {
		return store.Page[store.Worker]{}, mapErr(err)
	}
	defer rows.Close()

	workers := make([]store.Worker, 0)
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return store.Page[store.Worker]{}, err
		}
		workers = append(workers, w)
	}
	if err := rows.Err(); err != nil {
		return store.Page[store.Worker]{}, err
	}
	return store.Page[store.Worker]{
		Items:  workers,
		Total:  total,
		Limit:  opts.Pagination.Limit,
		Offset: opts.Pagination.Offset,
	}, nil
}

// SetWorkerDisabled implements [store.WorkerStore].
func (s *Store) SetWorkerDisabled(ctx context.Context, id string, disabled bool, reason string) (store.Worker, error) {
	now := time.Now().UTC()
	at := sql.NullString{}
	if disabled {
		at = nullTimeToText(&now)
	} else {
		reason = ""
	}
	w, err := inTxValue(ctx, s, "set worker disabled", func(tx *dbTx) (store.Worker, txOutcome, error) {
		if err := tx.lockAnchors(ctx, workerAnchor(id)); err != nil {
			return store.Worker{}, txRollback, err
		}
		if disabled {
			// Disabling a disabled worker keeps how and why it was disabled,
			// so an auto-disable is not turned into an operator's.
			cur, err := scanWorker(tx.QueryRowContext(ctx, sqlGetWorker, id))
			if err != nil {
				return store.Worker{}, txRollback, mapErr(err)
			}
			if cur.Disabled {
				return cur, txRollback, nil
			}
		}
		w, err := scanWorker(tx.QueryRowContext(ctx, sqlSetWorkerDisabled, disabled, false, reason, at, TimeText(now), id))
		if err != nil {
			return store.Worker{}, txRollback, mapErr(err)
		}
		if !disabled {
			if err := clearWorkerExclusionsTx(ctx, tx, id); err != nil {
				return store.Worker{}, txRollback, err
			}
		}
		return w, txCommit, nil
	})
	return w, err
}

// clearWorkerExclusionsTx deletes workerID's exclusion rows and clears every
// task's avoidance of it. The caller holds the worker's anchor; the rows of
// the jobs holding either are locked after it, in id order, because both are
// written under the job's anchor: a failure or success the worker reports
// takes its job's row before it writes the job's exclusion row, so deleting
// that row first would make the report wait on it while holding the job's
// row, which the delete's transaction then waits for. The delete and the
// clear are limited to the jobs locked. A failure takes no worker anchor, so
// a job can gain an exclusion row or an avoidance of the worker after the
// read (a failure of a task it held before it was disabled), and that row or
// avoidance is kept, as if it had followed the enable.
func clearWorkerExclusionsTx(ctx context.Context, tx *dbTx, workerID string) error {
	jobIDs, err := queryIDs(ctx, &tx.dbConn, sqlReenableJobIDs, workerID, workerID)
	if err != nil {
		return fmt.Errorf("store: list jobs excluding or avoiding worker %s: %w", workerID, err)
	}
	anchors, jobIDs := jobAnchors(jobIDs)
	if err := tx.lockAnchors(ctx, anchors...); err != nil {
		return err
	}
	for chunk := range slices.Chunk(jobIDs, retryChunkSize) {
		placeholders := qmarks(len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, workerID)
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, sqlDeleteWorkerExclusionsOfJobsIn+placeholders+")", args...); err != nil {
			return fmt.Errorf("store: delete exclusions of worker %s: %w", workerID, mapErr(err))
		}
		if _, err := tx.ExecContext(ctx, sqlClearWorkerAvoidanceIn+placeholders+")", args...); err != nil {
			return fmt.Errorf("store: clear avoidance of worker %s: %w", workerID, mapErr(err))
		}
	}
	return nil
}

// UpdateWorkerHeartbeat implements [store.WorkerStore].
func (s *Store) UpdateWorkerHeartbeat(
	ctx context.Context, id, instanceID string, at time.Time, brokerAt, startedAt *time.Time, healthReason string,
) (store.HeartbeatOutcome, error) {
	now, beat, stamp := TimeText(time.Now().UTC()), TimeText(at), nullTimeToText(brokerAt)
	// An unstamped heartbeat cannot be ordered against the registration, so
	// its estimate is dropped ([store.WorkerStore.UpdateWorkerHeartbeat]).
	var start any
	if brokerAt != nil {
		start = nullTimeToText(startedAt)
	}
	var (
		out     store.HeartbeatOutcome
		unknown bool
	)
	err := s.write(ctx, "update worker heartbeat", func(w writer) error {
		out, unknown = store.HeartbeatOutcome{}, false
		var status, power string
		err := w.Stmt(ctx, s.stmtUpdateWorkerHeartbeat).
			QueryRowContext(ctx, beat, now, stamp, stamp, start, start, healthReason, id, stamp, instanceID, instanceID).
			Scan(&status, &power)
		if err == nil {
			out = store.HeartbeatOutcome{
				Recorded: true, Status: store.WorkerStatus(status), PowerState: store.PowerState(power),
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Nothing matched: an unknown worker, a heartbeat from another
		// instance, or one the broker stamped before the recorded one, which
		// is ignored. Not-found is carried out rather than returned, so a
		// leadership context's fence check still runs and a deposed leader
		// gets ErrFenced for it.
		var stored string
		switch err := w.QueryRowContext(ctx, sqlWorkerInstanceID, id).Scan(&stored); {
		case errors.Is(err, sql.ErrNoRows):
			unknown = true
			return nil
		case err != nil:
			return err
		}
		out.OtherInstance = store.OtherInstance(stored, instanceID)
		return nil
	})
	if err != nil {
		return store.HeartbeatOutcome{}, mapErr(err)
	}
	if unknown {
		return store.HeartbeatOutcome{}, store.ErrNotFound
	}
	return out, nil
}

// ListStaleWorkers implements [store.WorkerStore].
func (s *Store) ListStaleWorkers(ctx context.Context, before time.Time) ([]store.Worker, error) {
	cutoff := TimeText(before)
	rows, err := s.stmtListStaleWorkers.QueryContext(ctx, cutoff, cutoff)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var workers []store.Worker
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		workers = append(workers, w)
	}
	return workers, rows.Err()
}

// CountIdleWorkers implements [store.WorkerStore].
// When farmID is empty all farms are counted.
func (s *Store) CountIdleWorkers(ctx context.Context, farmID string) (int, error) {
	var (
		n   int
		err error
	)
	if farmID == "" {
		err = s.stmtCountIdleWorkersAllFarms.QueryRowContext(ctx).Scan(&n)
	} else {
		err = s.stmtCountIdleWorkers.QueryRowContext(ctx, farmID).Scan(&n)
	}
	return n, mapErr(err)
}

// DeleteWorkerIfRemovable implements [store.WorkerStore].
//
// The zero-rows case is told apart by a read after the delete: a worker that
// exists but did not match is [store.ErrConflict], one that is gone is
// [store.ErrNotFound]. A concurrent change between the two statements can only
// move the answer between those two errors, never delete a row the rule refused.
func (s *Store) DeleteWorkerIfRemovable(ctx context.Context, id string) error {
	deleted, err := inTxValue(ctx, s, "delete worker", func(tx *dbTx) (bool, txOutcome, error) {
		if err := tx.lockAnchors(ctx, workerAnchor(id)); err != nil {
			return false, txRollback, err
		}
		res, err := tx.ExecContext(ctx, sqlDeleteWorkerIfRemovable, id)
		if err != nil {
			return false, txRollback, fmt.Errorf("store: delete worker %s: %w", id, mapErr(err))
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return false, txRollback, err
		}
		if _, err := tx.ExecContext(ctx, sqlDeleteWorkerExclusions, id); err != nil {
			return false, txRollback, fmt.Errorf("store: delete exclusions of worker %s: %w", id, mapErr(err))
		}
		return true, txCommit, nil
	})
	if err != nil || deleted {
		return err
	}
	if _, err := s.GetWorker(ctx, id); err != nil {
		return err // ErrNotFound
	}
	return store.ErrConflict
}

// deleteWorkersChunkSize is how many worker IDs one delete of
// DeleteOfflineWorkersBefore binds, below the bind limit of either database.
const deleteWorkersChunkSize = 1000

// DeleteOfflineWorkersBefore implements [store.WorkerStore].
//
// Anchors: each candidate worker, in id order. The candidates are listed,
// locked, then deleted by a statement that re-checks the rule, so a lease that
// holds a candidate's row (shared) commits its task before the delete reads
// the tasks, and the delete keeps that worker. The workers and their
// exclusions are deleted in one transaction, fenced or not, so a failure
// leaves no exclusion row of a deleted worker behind.
func (s *Store) DeleteOfflineWorkersBefore(ctx context.Context, cutoff time.Time) ([]store.Worker, error) {
	before := TimeText(cutoff)
	return inTxValue(ctx, s, "delete offline workers", func(tx *dbTx) ([]store.Worker, txOutcome, error) {
		ids, err := queryIDs(ctx, &tx.dbConn, sqlListOfflineWorkersBefore, before)
		if err != nil {
			return nil, txRollback, err
		}
		if ids, err = lockWorkerAnchorsTx(ctx, tx, ids); err != nil {
			return nil, txRollback, err
		}
		var workers []store.Worker
		for chunk := range slices.Chunk(ids, deleteWorkersChunkSize) {
			deleted, err := deleteOfflineWorkersTx(ctx, tx, before, chunk)
			if err != nil {
				return nil, txRollback, err
			}
			workers = append(workers, deleted...)
		}
		return workers, txCommit, nil
	})
}

// deleteOfflineWorkersTx deletes the workers in ids that still match
// retention's rule for the cutoff before, then their exclusions, and returns
// the deleted rows. The rows are read in full, and the cursor closed, before the
// exclusions are deleted.
func deleteOfflineWorkersTx(ctx context.Context, tx *dbTx, before string, ids []string) ([]store.Worker, error) {
	placeholders := qmarks(len(ids))
	rows, err := tx.QueryContext(ctx, sqlDeleteOfflineWorkersHead+placeholders+sqlDeleteOfflineWorkersTail,
		append([]any{before}, stringArgs(ids)...)...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var workers []store.Worker
	for rows.Next() {
		worker, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		workers = append(workers, worker)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil || len(workers) == 0 {
		return workers, err
	}
	deleted := make([]string, len(workers))
	for i, worker := range workers {
		deleted[i] = worker.ID
	}
	placeholders = qmarks(len(deleted))
	if _, err := tx.ExecContext(ctx, sqlDeleteWorkersExclusionsIn+placeholders+")", stringArgs(deleted)...); err != nil {
		return nil, mapErr(err)
	}
	return workers, nil
}

// SetWorkerCapacityGroup implements [store.WorkerStore].
//
// Anchor: the worker row. The group is read, not locked: deleting it while
// this transaction runs makes the foreign key refuse the write, which is
// [store.ErrConflict].
func (s *Store) SetWorkerCapacityGroup(ctx context.Context, workerID, groupID string, ephemeral bool) (store.Worker, error) {
	now := TimeText(time.Now().UTC())
	out, err := inTxValue(ctx, s, "set worker capacity group", func(tx *dbTx) (store.Worker, txOutcome, error) {
		if err := tx.lockAnchors(ctx, workerAnchor(workerID)); err != nil {
			return store.Worker{}, txRollback, err
		}
		current, err := scanWorker(tx.QueryRowContext(ctx, sqlGetWorker, workerID))
		if err != nil {
			return store.Worker{}, txRollback, mapErr(err)
		}
		if groupID != "" {
			var one int
			if err := tx.QueryRowContext(ctx, sqlGetCapacityGroupExists, groupID).Scan(&one); err != nil {
				return store.Worker{}, txRollback, mapErr(err)
			}
			if current.CapacityGroupID != "" && current.CapacityGroupID != groupID {
				return store.Worker{}, txRollback, fmt.Errorf("store: worker %s is already in capacity group %s: %w",
					workerID, current.CapacityGroupID, store.ErrConflict)
			}
		}
		var row scanner
		if groupID == "" {
			row = tx.QueryRowContext(ctx, sqlLeaveWorkerCapacityGroup, false, now, now, workerID)
		} else {
			row = tx.QueryRowContext(ctx, sqlSetWorkerCapacityGroup, groupID, ephemeral, now, workerID)
		}
		updated, err := scanWorker(row)
		if err != nil {
			return store.Worker{}, txRollback, mapErr(err)
		}
		return updated, txCommit, nil
	})
	return out, err
}

// ListCapacityGroupMembers implements [store.WorkerStore].
func (s *Store) ListCapacityGroupMembers(ctx context.Context, groupID string) ([]store.Worker, error) {
	rows, err := s.r.QueryContext(ctx, sqlListCapacityGroupMembers, groupID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var workers []store.Worker
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		workers = append(workers, w)
	}
	return workers, mapErr(rows.Err())
}

// DeleteEphemeralWorker implements [store.WorkerStore].
//
// Anchor: the worker row, which orders the delete against a lease (LeaseTask
// holds it FOR SHARE) so a task leased to the worker is seen by the in-flight
// condition. The credential is revoked in the same transaction, only when the
// worker was deleted.
func (s *Store) DeleteEphemeralWorker(ctx context.Context, id string, now time.Time) (store.Worker, bool, error) {
	return s.deleteEphemeralWorker(ctx, "delete ephemeral worker", id, now, sqlDeleteEphemeralWorker, id)
}

// DeleteVanishedEphemeralWorker implements [store.WorkerStore], as
// [Store.DeleteEphemeralWorker] does.
func (s *Store) DeleteVanishedEphemeralWorker(ctx context.Context, id string, cutoff, now time.Time) (store.Worker, bool, error) {
	return s.deleteEphemeralWorker(ctx, "delete vanished ephemeral worker", id, now,
		sqlDeleteVanishedEphemeralWorker, id, TimeText(cutoff.UTC()))
}

// deleteEphemeralWorker runs query, a DELETE of worker id returning its row,
// under the worker's anchor and revokes the worker's credential at now when it
// deleted the row.
func (s *Store) deleteEphemeralWorker(
	ctx context.Context, op, id string, now time.Time, query string, args ...any,
) (store.Worker, bool, error) {
	type result struct {
		worker  store.Worker
		deleted bool
	}
	r, err := inTxValue(ctx, s, op, func(tx *dbTx) (result, txOutcome, error) {
		if err := tx.lockAnchors(ctx, workerAnchor(id)); err != nil {
			return result{}, txRollback, err
		}
		w, deleted, err := deleteEphemeralWorkerTx(ctx, tx, id, now, query, args...)
		if err != nil {
			return result{}, txRollback, err
		}
		// Nothing matched is not an error. Committing runs the fence check, so
		// a deposed leader still gets ErrFenced here.
		return result{worker: w, deleted: deleted}, txCommit, nil
	})
	return r.worker, r.deleted, err
}

// deleteEphemeralWorkerTx runs query, a DELETE of worker id returning its row,
// in tx, which holds the worker's anchor, and revokes the worker's credential
// at now when it deleted the row. deleted is false, with no error, when the
// DELETE matched nothing. [Store.FinishRetirement] shares it with the deletes
// above.
func deleteEphemeralWorkerTx(
	ctx context.Context, tx *dbTx, id string, now time.Time, query string, args ...any,
) (w store.Worker, deleted bool, err error) {
	w, err = scanWorker(tx.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return store.Worker{}, false, nil
	}
	if err != nil {
		return store.Worker{}, false, mapErr(err)
	}
	if _, err := tx.ExecContext(ctx, sqlRevokeWorkerCredential, TimeText(now.UTC()), id); err != nil {
		return store.Worker{}, false, fmt.Errorf("store: revoke credential of worker %s: %w", id, mapErr(err))
	}
	if _, err := tx.ExecContext(ctx, sqlDeleteWorkerExclusions, id); err != nil {
		return store.Worker{}, false, fmt.Errorf("store: delete exclusions of worker %s: %w", id, mapErr(err))
	}
	return w, true, nil
}
