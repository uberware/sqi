// SPDX-License-Identifier: AGPL-3.0-or-later

// Package store defines the storage interface for sqi-server and the domain
// model types shared across all components.
//
// # Design
//
// [Store] is a composite interface that embeds one sub-interface per aggregate
// (Farm, Queue, Worker, Job, Step, Task, etc.). Callers declare the narrowest
// interface they need rather than depending on the full Store:
//
//	// Scheduler only needs tasks and workers.
//	func NewScheduler(tasks store.TaskStore, workers store.WorkerStore) *Scheduler
//
//	// REST handler only needs jobs and queues.
//	func NewJobHandler(jobs store.JobStore, queues store.QueueStore) *JobHandler
//
// The SQLite and PostgreSQL implementations implement Store in full. The
// in-memory fake also implements Store in full, for unit tests that must not
// touch the filesystem.
//
// # JSON columns
//
// Fields that are stored as JSON text (e.g. Worker.Tags, Task.Parameters) are
// typed as Go maps or slices. The shared SQL implementation
// (internal/store/sqlstore) marshals and unmarshals them; callers work with
// native Go types throughout.
//
// # Errors
//
// Methods return [ErrNotFound] when the requested row does not exist, and
// [ErrConflict] when a uniqueness constraint would be violated. All other
// errors are driver-level and should be treated as opaque.
package store

import (
	"errors"
	"fmt"
	"io"
)

// Store is the top-level storage interface for sqi-server. It is composed of
// one sub-interface per aggregate so callers can depend on the narrowest slice
// they need.
//
// Store embeds [io.Closer]; implementations must release any open database
// connections or file handles when Close is called.
type Store interface {
	FarmStore
	QueueStore
	StorageLocationStore
	ComputeLocationStore
	ProductStore
	LabelStore
	UsagePoolStore
	CapacityGroupStore
	CapacityPowerStore
	UsageClaimStore
	WorkerStore
	JobStore
	StepStore
	TaskStore
	TaskAttemptStore
	TaskLogStore
	AuditStore
	UserStore
	SessionStore
	APIKeyStore
	WorkerCredentialStore
	BrokerStateStore
	LeadershipStore
	TimingStore
	ExclusionStore
	io.Closer
}

// ── Sentinel errors ───────────────────────────────────────────────────────────

// ErrNotFound is returned by Get* methods when the requested row does not
// exist. Use errors.Is to check:
//
//	job, err := store.GetJob(ctx, id)
//	if errors.Is(err, store.ErrNotFound) { ... }
var ErrNotFound = errors.New("store: not found")

// ErrConflict is returned when an insert or update would violate a uniqueness
// constraint (e.g. creating a farm with a name that already exists).
var ErrConflict = errors.New("store: conflict")

// ErrJobCanceled is returned by [TaskStore.RetryTasksAndDependents] when the
// job is canceled, read under the job's anchor: nothing is revived, so a
// cancel that lands after the caller read the job is not undone.
var ErrJobCanceled = errors.New("store: job is canceled")

// ErrStaleRegistration is returned by [WorkerStore.RegisterWorker] when the
// registration was stamped by the broker earlier than the one already
// recorded: a late redelivery. Nothing is written; the returned worker is the
// stored row. Redelivery cannot make it current, so a caller acknowledges it
// rather than retrying.
var ErrStaleRegistration = errors.New("store: registration is older than the one recorded")

// ErrLastAdmin is returned when a write would leave the farm with no enabled
// admin account. The guard is evaluated inside the write itself
// (invariant I4), so two concurrent demotions cannot both pass it.
var ErrLastAdmin = errors.New("store: would remove the last admin")

// ErrDependencyUnsatisfiable is returned by [JobStore.CreateJobSubmission]
// when, inside its own transaction, a depends-on upstream job is missing or has
// already failed or been canceled.
var ErrDependencyUnsatisfiable = errors.New("store: job dependency can never be satisfied")

// DependencyUnsatisfiableError names the upstream that made a submission's
// dependency unsatisfiable inside [JobStore.CreateJobSubmission]. Status is
// the upstream's status (failed or canceled), or empty when it was deleted.
// It matches [ErrDependencyUnsatisfiable] under errors.Is.
type DependencyUnsatisfiableError struct {
	UpstreamID string
	Status     JobStatus
}

func (e *DependencyUnsatisfiableError) Error() string {
	return fmt.Sprintf("%s: upstream %s", ErrDependencyUnsatisfiable, e.UpstreamID)
}

// Unwrap makes errors.Is(err, ErrDependencyUnsatisfiable) hold.
func (*DependencyUnsatisfiableError) Unwrap() error { return ErrDependencyUnsatisfiable }
