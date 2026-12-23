// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"cmp"
	"context"
	"time"
)

// TaskStatus is the lifecycle state of an individual task.
type TaskStatus string

const (
	// TaskStatusPending means the task exists but its step's dependencies have
	// not yet been satisfied.
	TaskStatusPending TaskStatus = "pending"
	// TaskStatusReady means the task is eligible for assignment; its step's
	// dependencies have completed.
	TaskStatusReady TaskStatus = "ready"
	// TaskStatusAssigned means the task has been assigned to a worker but the
	// worker has not yet confirmed it is running.
	TaskStatusAssigned TaskStatus = "assigned"
	// TaskStatusRunning means the worker has confirmed the task is executing.
	TaskStatusRunning TaskStatus = "running"
	// TaskStatusSucceeded means the task completed successfully.
	TaskStatusSucceeded TaskStatus = "succeeded"
	// TaskStatusFailed means the task exited with a non-zero code or the
	// worker reported a fatal error.
	TaskStatusFailed TaskStatus = "failed"
	// TaskStatusCanceled means the task was explicitly canceled before it could
	// complete.
	TaskStatusCanceled TaskStatus = "canceled"
)

// IsTerminal reports whether s is a terminal task state (succeeded, failed,
// canceled).
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case TaskStatusSucceeded, TaskStatusFailed, TaskStatusCanceled:
		return true
	}
	return false
}

// Server-originated failure/termination reasons. [TaskStore.FailureReasonSummary]
// groups by exact string, so every producer of these annotations (scheduler,
// SQL stores, fake store) must share these values; differing wording would
// split the per-job dominant-reason counts.
const (
	// FailureReasonCanceledByUser annotates tasks canceled by an explicit
	// user/API cancel of the task or its job.
	FailureReasonCanceledByUser = "canceled by user"
	// FailureReasonUpstreamFailed annotates tasks cascade-canceled because an
	// upstream step dependency failed or was canceled.
	FailureReasonUpstreamFailed = "canceled: upstream step failed"
	// FailureReasonWorkerOffline is the attempt message recorded when the
	// heartbeat sweep terminates attempts of a worker that went offline.
	FailureReasonWorkerOffline = "worker went offline"
	// FailureReasonWorkerShutdown is the attempt message recorded when a
	// worker's forced shutdown abandons a task and it is reclaimed.
	FailureReasonWorkerShutdown = "worker shut down"
	// FailureReasonWorkerUnhealthy is the attempt message recorded when a
	// worker hands a leased task back, unstarted, because it is unhealthy, and
	// the task is reclaimed.
	FailureReasonWorkerUnhealthy = "worker unhealthy"
	// FailureReasonWorkerRestarted is the attempt message recorded when a
	// worker re-registers from a new process and its previous process's tasks
	// are reclaimed.
	FailureReasonWorkerRestarted = "worker restarted"
)

// Task is the atomic unit of work — one process on one worker. Tasks are
// derived from an OpenJD step's parameter space expansion.
type Task struct {
	ID               string
	JobID            string // denormalized from Step for query efficiency
	StepID           string
	Name             string
	Parameters       map[string]string // resolved parameter values for this task
	Status           TaskStatus
	AssignedWorkerID string     // empty when unassigned
	AssignedAt       *time.Time // nil when unassigned
	CreatedAt        time.Time
	UpdatedAt        time.Time

	// RequiredCores is the task's declared CPU reservation (OpenJD
	// amount.worker.vcpu min). Nil means undeclared — the scheduler treats the
	// cost as the running worker's full CPUCount (one such task per worker).
	RequiredCores *int

	// UnschedulableReason is set when a ready task cannot be satisfied by any
	// online worker, or, with scheduler.hold_worker_after set, waits for room on
	// one (empty = schedulable). An annotation on the task, not a status.
	UnschedulableReason string

	// FailureReason is the human-readable reason the task reached a terminal
	// non-success (failed or canceled). Empty for non-terminal tasks; cleared
	// on retry. A denormalized copy of the latest terminal attempt's reason.
	FailureReason string

	// FailedAttempts counts attempts that ran and failed (worker-reported
	// "failed"). Lost or reclaimed attempts do not increment it.
	FailedAttempts int

	// RetryAfter, when non-nil and in the future, holds the task in the ready
	// queue until the backoff delay elapses. Nil means immediately eligible.
	RetryAfter *time.Time

	// AvoidWorkerID and AvoidWorkerUntil keep a retried task off the worker
	// whose fault failed it until the instant passes. Empty and nil when the
	// task avoids no worker.
	AvoidWorkerID    string
	AvoidWorkerUntil *time.Time
}

// FailureSummary aggregates a job's failed tasks by [Task.FailureReason],
// for the job-detail failure banner. The zero value ({0 "" 0}) means the job
// has no failed tasks with a recorded reason.
type FailureSummary struct {
	// FailedCount is the total number of failed tasks with a non-empty
	// FailureReason.
	FailedCount int
	// DominantReason is the most frequent FailureReason among failed tasks;
	// ties are broken by reason string ascending for determinism.
	DominantReason string
	// DistinctReasons is the number of distinct FailureReason values.
	DistinctReasons int
}

// QueueFarm names a queue and the farm of jobs in it, the key of
// [TaskStore.CountReadyTasksByQueue]. A job names its farm and its queue
// separately, so one queue may hold jobs of more than one farm.
type QueueFarm struct {
	QueueID string
	FarmID  string
}

// ReadyByQueue sums counts keyed by [QueueFarm] per queue.
func ReadyByQueue(counts map[QueueFarm]int) map[string]int {
	out := make(map[string]int, len(counts))
	for k, n := range counts {
		out[k.QueueID] += n
	}
	return out
}

// ReadyStep is one step's leasable ready work at one declared core
// reservation, as [TaskStore.ListReadySteps] pages it.
type ReadyStep struct {
	// QueueID and FarmID are the step's job's; Step.JobID is the job.
	QueueID, FarmID string
	// JobPriority and JobCreatedAt are the job's, the first two keys of the
	// lease's order.
	JobPriority  int
	JobCreatedAt time.Time
	// DeclaredExtensions and ExtensionsRecorded are the job's, as on [Job].
	DeclaredExtensions []string
	ExtensionsRecorded bool
	Step               Step
	// RequiredCores is the tasks' declared reservation; 0 means undeclared,
	// which costs a whole machine ([ReadyStep.TaskCost]).
	RequiredCores int
}

// Cursor returns the position in [TaskStore.ListReadySteps]'s order just
// after r's step, so a page that ends with r continues at the next step.
func (r ReadyStep) Cursor() ReadyStepCursor {
	return ReadyStepCursor{
		JobPriority: r.JobPriority, JobCreatedAt: r.JobCreatedAt, JobID: r.Step.JobID,
		StepOrder: r.Step.StepOrder, StepID: r.Step.ID,
	}
}

// ReadyStepCursor is a position in [TaskStore.ListReadySteps]'s order: the
// steps after the one it names. The zero value (no JobID) is the start.
type ReadyStepCursor struct {
	JobPriority  int
	JobCreatedAt time.Time
	JobID        string
	StepOrder    int
	StepID       string
}

// Compare orders positions as [TaskStore.ListReadySteps] does: job priority
// descending, then job CreatedAt, job ID, step order and step ID ascending. It
// is negative when c comes before o, positive when it comes after, and 0 when
// they are the same position.
func (c ReadyStepCursor) Compare(o ReadyStepCursor) int {
	return cmp.Or(
		cmp.Compare(o.JobPriority, c.JobPriority),
		c.JobCreatedAt.Compare(o.JobCreatedAt),
		cmp.Compare(c.JobID, o.JobID),
		cmp.Compare(c.StepOrder, o.StepOrder),
		cmp.Compare(c.StepID, o.StepID),
	)
}

// StepDemand is a [ReadyStep] with the number of its leasable ready tasks, as
// [TaskStore.ListReadyStepDemand] reports it.
type StepDemand struct {
	ReadyStep

	// Ready is the number of leasable ready tasks with this RequiredCores.
	Ready int
}

// TaskCursor is a position in one step's ready tasks, as
// [TaskStore.ListReadyTasksInStep] pages them: the tasks after (CreatedAt, ID).
// The zero value is the start.
type TaskCursor struct {
	CreatedAt time.Time
	ID        string
}

// WorkerCommitment is what a worker holds across its assigned and running
// tasks. Cores are the declared reservations summed, and the tasks that declared
// none, each of which costs the whole machine. Memory and GPUs are what each
// task's step reserves (see [StepHostRequirements.Reserves]); a task whose step
// states neither holds none.
type WorkerCommitment struct {
	DeclaredCores   int
	UndeclaredTasks int
	MemoryMB        int
	GPUs            int
}

// Held returns the commitment on a machine with the given number of cores,
// which each undeclared task takes all of. A worker reporting no cores counts
// as having one.
func (c WorkerCommitment) Held(machineCores int) Resources {
	return Resources{
		Cores:    c.DeclaredCores + c.UndeclaredTasks*max(machineCores, 1),
		MemoryMB: c.MemoryMB,
		GPUs:     c.GPUs,
	}
}

// AddStep returns c with tasks of one step added: declaredCores is the sum over the ones
// that declared cores, and undeclared counts the ones that did not.
func (c WorkerCommitment) AddStep(req *StepHostRequirements, tasks, declaredCores, undeclared int) WorkerCommitment {
	held := req.Reserves().Times(tasks)
	c.DeclaredCores += declaredCores
	c.UndeclaredTasks += undeclared
	c.MemoryMB += held.MemoryMB
	c.GPUs += held.GPUs
	return c
}

// TaskSortField is a column by which [TaskStore.ListTasks] results can be ordered.
type TaskSortField string

const (
	// TaskSortByCreatedAt orders tasks by creation time (default).
	TaskSortByCreatedAt TaskSortField = "created_at"
	// TaskSortByStatus orders tasks alphabetically by status string.
	TaskSortByStatus TaskSortField = "status"
	// TaskSortByUpdatedAt orders tasks by the time of the most recent change.
	TaskSortByUpdatedAt TaskSortField = "updated_at"
	// TaskSortByName orders tasks alphabetically by name.
	TaskSortByName TaskSortField = "name"
)

// AttemptCompletion is a worker's terminal report for one attempt.
type AttemptCompletion struct {
	// AttemptID is the attempt the worker is reporting on.
	AttemptID string
	// TaskID is the task the attempt belongs to.
	TaskID string
	// TaskStatus is the status the task should end up in: succeeded, failed or
	// canceled.
	TaskStatus TaskStatus
	// AttemptStatus is the attempt's terminal status.
	AttemptStatus AttemptStatus
	// ExitCode is the process exit code, or nil when there is none.
	ExitCode *int
	// SessionID is the OpenJD session ID; "" leaves the stored value unchanged.
	SessionID string
	// Message is the attempt's human-readable outcome; "" leaves the stored
	// value unchanged.
	Message string
	// FailureReason, when non-empty, is stamped on the task if the task ends up
	// holding TaskStatus. It is never stamped by a Rejected report, including
	// one from a superseded attempt. Callers pass "" for a success.
	FailureReason string
	// EndedAt is when the attempt ended, as the worker reports it. It feeds only
	// the attempt's ended_at: the task row's updated_at and the released claims'
	// released_at are stamped with server time.
	EndedAt time.Time
}

// CompletionResult reports what [TaskStore.CompleteTaskAttempt] did to the
// task. The attempt is closed and its claims released in every non-error case.
type CompletionResult struct {
	// Applied is true when the task now holds the requested status (it moved
	// there, or was already there on a redelivery).
	Applied bool
	// Rejected is true when the task was not moved, for one of two reasons.
	// Either the report's attempt is not the task's latest (the highest
	// attempt_number): the reaper or an offline sweep closed it and a new lease
	// replaced it, so the old worker's late report must not end the new lease.
	// Or the state machine refused the transition: the task no longer holds a
	// status the report can move it from, because it reached a different
	// terminal status (a cancel, say) or went back to ready or pending (a reap,
	// an offline reclaim, an auto-retry requeue or a manual retry). Either way
	// the failure reason is not stamped, and the caller acks the report.
	Rejected bool
}

// TaskFailureResult reports what [TaskStore.RecordTaskFailure] did.
type TaskFailureResult struct {
	// TaskFailed and JobFailed are the task's and its job's FailedAttempts
	// after the call, whether or not it counted this failure.
	TaskFailed, JobFailed int
	// FirstClose is true iff this call closed the attempt as failed: the first
	// delivery of the report, which counted the failure and authorizes the
	// retry or park that follows it. A redelivery must first check that the
	// attempt is still relevant before re-driving them.
	FirstClose bool
	// Exclusion is the job's exclusion row for the attempt's worker after the
	// count, and whether the count excluded the worker for the first time. It
	// is the zero value when FirstClose is false.
	Exclusion ExclusionUpdate
}

// LeaseOutcome says what [TaskStore.LeaseTask] did. Every outcome other than
// [LeaseLeased] wrote nothing.
type LeaseOutcome string

const (
	// LeaseLeased means the task is now assigned to the worker, with a running
	// attempt and every requested usage claim.
	LeaseLeased LeaseOutcome = "leased"
	// LeaseLost means the task is no longer leasable: it is unknown, another
	// lease took it, it is still backing off, or its job or queue is paused or
	// its job is terminal.
	LeaseLost LeaseOutcome = "lost"
	// LeaseQueueFull means the task's queue is at its MaxConcurrentTasks.
	LeaseQueueFull LeaseOutcome = "queue_full"
	// LeaseFarmFull means the task's farm is at its MaxConcurrentTasks.
	LeaseFarmFull LeaseOutcome = "farm_full"
	// LeasePoolFull means a requested usage pool is at its max_concurrent, or
	// no longer exists. [LeaseResult.FullPool] names it.
	LeasePoolFull LeaseOutcome = "pool_full"
)

// LeaseRequest asks [TaskStore.LeaseTask] to lease one task to one worker.
type LeaseRequest struct {
	// TaskID is the task to lease.
	TaskID string
	// WorkerID is the worker the task is assigned to and the attempt runs on.
	WorkerID string
	// AttemptID is the caller-generated ID of the attempt the lease creates.
	AttemptID string
	// Now stamps the assignment, the attempt's start and the claims, and is
	// the instant a retry backoff is compared against.
	Now time.Time
	// Claims are the usage-pool slots the attempt must hold. ClaimID, PoolID
	// and PoolName are used; MaxConcurrent is ignored, because the pool's cap
	// is read in the lease's own transaction.
	Claims []UsagePoolClaim
	// RequireOnline refuses the lease, as [LeaseLost], unless the worker's row
	// exists and is online when the lease commits. A caller sets it when it
	// chose to lease because it read the worker online, so a worker taken
	// offline (a deregister, the heartbeat sweep) or deleted between that read
	// and this write is not handed a task it will never receive. Left false,
	// an offline worker and one with no row are not refused.
	RequireOnline bool
}

// LeaseResult is what [TaskStore.LeaseTask] did.
type LeaseResult struct {
	// Outcome is the lease's outcome.
	Outcome LeaseOutcome
	// Attempt is the attempt the lease created. It is set only when Outcome is
	// [LeaseLeased].
	Attempt TaskAttempt
	// FullPool is the name of the full or missing pool when Outcome is
	// [LeasePoolFull].
	FullPool string
}

// TaskStore is the persistence interface for [Task] records.
type TaskStore interface {
	// GetTask returns the task with the given ID, or [ErrNotFound].
	GetTask(ctx context.Context, id string) (Task, error)

	// ListTasks returns a paginated, filtered, and sorted page of tasks
	// matching opts. Call [Pagination.Validate] on opts.Pagination before
	// passing it to ensure sensible defaults are applied.
	ListTasks(ctx context.Context, opts ListTasksOptions) (Page[Task], error)

	// CompleteTaskAttempt applies a worker's terminal report in one
	// transaction (invariant I3):
	//  1. close the attempt if it is still running;
	//  2. release every active claim the attempt holds;
	//  3. if c.AttemptID is not the task's latest attempt (the highest
	//     attempt_number; an unknown attempt or another task's is not), stop:
	//     the result is Rejected and the task is not touched;
	//  4. move the task to c.TaskStatus by compare-and-set, and only while it is
	//     assigned or running: a task already holding the status is a no-op
	//     (Applied), anything else (ready, pending, or another terminal status)
	//     is Rejected;
	//  5. stamp c.FailureReason when the task ends up holding c.TaskStatus;
	//  6. for an applied success, delete the attempt's worker's exclusion row
	//     for the task's job ([ExclusionStore]): the worker can run the job.
	// Steps 1 and 2 commit even when step 3 or 4 rejects the report, so a
	// canceled task's late report never leaks a usage slot. Step 3 is what
	// stops a superseded attempt's late report (its attempt reaped or its
	// worker taken offline, the task leased again) from ending the task by a
	// legal arrow while the new attempt is open and holds its claims. Returns
	// ErrNotFound for an unknown task. A redelivery is safe: the attempt is
	// already closed, so it is not rewritten, and a task already holding
	// c.TaskStatus is a no-op, provided the attempt is still the latest.
	CompleteTaskAttempt(ctx context.Context, c AttemptCompletion) (CompletionResult, error)

	// StartTaskAttempt applies a worker's "running" report in one transaction,
	// behind the task's job-row anchor: it acts only while attemptID is still
	// running (not closed) and is the task's latest attempt and the task is
	// assigned or running. It then moves the task assigned -> running (a
	// running task is left as is, so a redelivery is harmless) and records
	// sessionID on the attempt when non-empty. started is false, with a nil
	// error, when the report is stale: the attempt was closed by a reap, an
	// offline reclaim or a cancel, or a newer lease superseded it. An unknown
	// task is [ErrNotFound]. No task-row lock is needed for the latest-attempt
	// check: a lease holds the job row FOR SHARE, so none commits between the
	// check and the write.
	StartTaskAttempt(ctx context.Context, attemptID, taskID, sessionID string, now time.Time) (started bool, err error)

	// RecordAttemptProgress overwrites the progress snapshot of a live attempt
	// (a nil Progress stores NULL). An attempt that is not live (see
	// StartTaskAttempt) is [ProgressNotLive]; a live attempt whose task is still
	// assigned is [ProgressTaskAssigned]; a snapshot not strictly newer than the
	// stored one is [ProgressOutOfOrder]. None of those write. An unknown task
	// is [ErrNotFound]. No job-row anchor is taken: the write is one guarded
	// statement on the attempt row. jobID is the job that owns the task, read
	// from the task row, so a caller routes by it rather than by anything the
	// reporting worker asserted; it is empty only with an error.
	RecordAttemptProgress(ctx context.Context, p AttemptProgress) (outcome ProgressOutcome, jobID string, err error)

	// RecordAttemptPeakMemory stores peakBytes as the peak memory of attempt
	// attemptID of task taskID, whatever the attempt's status, if it has none
	// yet, and raises its job's peak to it when it is strictly higher, naming
	// taskID as the job's peak task. recorded is false, with no write, when the
	// attempt already has a peak or is not taskID's. An unknown task is
	// [ErrNotFound]; a negative peakBytes is an error. The job-row anchor is
	// taken, as for the attempt's close.
	RecordAttemptPeakMemory(ctx context.Context, attemptID, taskID string, peakBytes int64) (recorded bool, err error)

	// ReclaimTaskAttempt hands one task back as the offline reclaim does: it
	// returns the task to ready with no worker, closes attemptID as failed with
	// reason as its message ([FailureReasonWorkerShutdown] or
	// [FailureReasonWorkerUnhealthy]) and releases its claims, without touching
	// failed_attempts or the job's failure count. It acts only while attemptID
	// is running and is the task's latest and the task is assigned or running;
	// otherwise reclaimed is false and nothing changes. Anchor and statement
	// order are the offline reclaim's: the job row, then the task, then the
	// attempt and claims. Unknown task: [ErrNotFound].
	ReclaimTaskAttempt(ctx context.Context, attemptID, taskID, reason string, now time.Time) (reclaimed bool, err error)

	// ListReadyTasks returns up to limit tasks in [TaskStatusReady] that
	// belong to non-paused queues within the given farm ("" = every farm) and,
	// when queueIDs is non-empty, to one of those queues (an empty list is every
	// queue, as for [Worker.ServesQueue]), excluding:
	//   - tasks whose RetryAfter is set and after now (still backing off), and
	//   - tasks whose job is paused or in a terminal status (completed,
	//     failed, canceled),
	// ordered by:
	//   1. job priority descending (higher values first),
	//   2. job submission time ascending (earlier jobs win ties),
	//   3. step order ascending (earlier steps in a job run before later ones),
	//   4. task creation time ascending (stable tiebreaker within a step).
	//
	// The farm and queue filters apply before limit. It applies no per-worker
	// filter: neither a job's exclusion of a worker nor a task's avoidance of one.
	ListReadyTasks(ctx context.Context, farmID string, queueIDs []string, now time.Time, limit int) ([]Task, error)

	// ListTasksFailedOnWorker returns up to limit tasks in [TaskStatusFailed]
	// whose latest attempt failed on workerID at or after since, ordered by job
	// ID then task ID, strictly after the cursor after (a zero after starts at
	// the beginning; pass the last row of a page to fetch the next). limit is
	// clamped to [MaxLimit]; one below 1 is [DefaultLimit].
	ListTasksFailedOnWorker(ctx context.Context, workerID string, since time.Time, after FailedOnWorker, limit int) ([]FailedOnWorker, error)

	// ListParkedJobsFailedOnWorker returns each auto-parked job (paused with a
	// non-empty ParkReason) on which workerID has at least one failed attempt
	// ended at or after since, with that worker's share of the job's failed
	// attempts ended in the same window. Ordered by job ID.
	ListParkedJobsFailedOnWorker(ctx context.Context, workerID string, since time.Time) ([]ParkedJobFailureShare, error)

	// ReclaimStaleAssignedTasks returns tasks stuck in [TaskStatusAssigned] whose
	// assigned_at is older than cutoff to [TaskStatusReady], clearing
	// assigned_worker_id and assigned_at so the scheduler can reassign them.
	// Tasks in [TaskStatusRunning] are left untouched: only assignments the
	// worker never reported running are reclaimed.
	//
	// Inside the same transaction it closes each reclaimed task's running
	// attempts as [AttemptStatusFailed] and releases the claims of the task's
	// closed attempts (invariant I3), so the caller never looks an attempt up
	// afterwards: a task leased again after this call keeps its new attempt and
	// claims. Returns exactly the tasks this call reclaimed (invariant I2), as
	// they are after the reset: [TaskStatusReady] with an empty
	// assigned_worker_id. An implementation may commit in batches; on error,
	// the result lists the tasks already reclaimed.
	//
	// Statement order: the tasks are reset first, then their attempts are
	// closed, then their claims released. The anchors (each candidate task's
	// job row, sorted by id) are taken before the UPDATE and without locking a
	// task row first: the candidates are read unlocked, their job rows locked,
	// then the UPDATE runs re-guarded on the candidate IDs, status assigned and
	// the cutoff. Locking the task rows first, or anchoring after the UPDATE
	// ... RETURNING, would take a task row before its job row, the reverse of
	// every job-level operation's order.
	//
	// skip holds task IDs that are left as they are even when stale; nil skips
	// nothing. The scheduler passes the tasks a queued status report may still
	// move.
	ReclaimStaleAssignedTasks(ctx context.Context, cutoff time.Time, skip map[string]bool) ([]Task, error)

	// CountActiveTasksInQueue returns the number of tasks for the given queue
	// that are currently in [TaskStatusAssigned] or [TaskStatusRunning] state.
	// Used by the scheduler's per-queue policy gate.
	CountActiveTasksInQueue(ctx context.Context, queueID string) (int, error)

	// CountActiveTasksInFarm returns the number of tasks across all queues in
	// the given farm that are currently in [TaskStatusAssigned] or
	// [TaskStatusRunning] state. Used by the scheduler's per-farm policy gate.
	CountActiveTasksInFarm(ctx context.Context, farmID string) (int, error)

	// CountReadyTasksByQueue returns the number of leasable ready tasks of
	// the given farm's jobs ("" = every farm), keyed by queue and job farm
	// ([QueueFarm]); a lease walk filters on the job's farm, which need not be
	// the queue's. It counts tasks in [TaskStatusReady] whose backoff has
	// elapsed (RetryAfter unset or <= now) on an unpaused queue under a
	// schedulable (not paused/terminal) job: the same eligibility predicate as
	// [ListReadyTasks]. Queues with no such tasks are omitted from the map.
	// Used by the scheduler to update the
	// [SchedulerQueueDepth] Prometheus gauge and to wake lease waiters; the
	// filters keep it from waking workers for work nothing can lease (tasks
	// still backing off, or under an auto-parked job).
	CountReadyTasksByQueue(ctx context.Context, farmID string, now time.Time) (map[QueueFarm]int, error)

	// ListReadySteps pages the steps of a farm ("" = every farm) and, when
	// queueIDs is non-empty, of those queues, that hold a leasable ready task
	// under exactly [ListReadyTasks]'s eligibility (backoff elapsed, queue
	// unpaused, job neither paused nor terminal). It returns one row per step
	// and declared core reservation among the step's leasable ready tasks, with
	// the step and its job's identifiers, order keys and extensions, for up to
	// limit steps after the cursor (the zero [ReadyStepCursor] starts at the
	// first); a step's rows are never split across pages, so a page holding
	// fewer than limit steps is the last. The rows are in the lease's selection
	// order: job priority descending, job submission time ascending, job ID,
	// step order ascending, step ID, then RequiredCores ascending. The read
	// walks the jobs in that order and stops at the page's end, so its cost
	// follows the steps it returns and the jobs ahead of them, not the farm's
	// ready tasks; no task row is loaded.
	//
	// A non-empty workerID lists only the work that worker may lease: a job
	// that excludes it until after now ([ExclusionStore]) is left out, and so
	// is a ready task whose AvoidWorkerID is workerID while AvoidWorkerUntil is
	// after now, so a step (or a reservation of one) whose leasable ready tasks
	// all avoid the worker is not listed. Both filters apply before limit. ""
	// applies neither.
	ListReadySteps(ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after ReadyStepCursor, limit int) ([]ReadyStep, error)

	// ListReadyStepDemand counts the leasable ready tasks of a farm ("" = every
	// farm), under [ListReadySteps]'s eligibility, by step and declared core
	// reservation, in [ListReadySteps]'s order: one row per group, the whole
	// farm at once. Summing Ready per QueueID reproduces [ReadyByQueue] of
	// [CountReadyTasksByQueue]. The grouping runs in the database; no task row
	// is loaded, but every leasable ready task is counted, so its cost follows
	// the farm's ready tasks.
	ListReadyStepDemand(ctx context.Context, farmID string, now time.Time) ([]StepDemand, error)

	// ListReadyTasksInStep returns up to limit leasable ready tasks of one step
	// at one declared reservation (0 = undeclared), under [ListReadyTasks]'s
	// eligibility, ordered by creation time then ID, starting after the cursor
	// (the zero [TaskCursor] starts at the first task). A non-empty workerID
	// leaves out, before limit, the tasks that avoid that worker until after
	// now (see [ListReadySteps]); "" leaves out none.
	ListReadyTasksInStep(ctx context.Context, stepID string, requiredCores int, workerID string, now time.Time, after TaskCursor, limit int) ([]Task, error)

	// CancelJobExecution cancels a job's work in one transaction (invariant I3),
	// in this statement order:
	//  1. move every non-terminal task of the job (pending, ready, assigned or
	//     running) to [TaskStatusCanceled], clearing AssignedWorkerID and
	//     AssignedAt, and stamp reason as FailureReason on each task that has
	//     none yet, so a more specific cause recorded earlier (e.g. a
	//     cascade-cancel) is never clobbered;
	//  2. close every running attempt of the job's tasks as
	//     [AttemptStatusCanceled], ended at now;
	//  3. release every active claim held by an attempt of the job's tasks that
	//     is no longer running;
	//  4. finalize every open step of the job (a pending step, or one with no
	//     tasks, becomes canceled; any other gets FinalizeStep's outcome), so
	//     after a job cancel every step is terminal;
	//  5. move the job itself to [JobStatusCanceled], writing its CompletedAt
	//     and UpdatedAt as now, under the same guard as
	//     [JobStore.CancelJobStatus]: a completed, failed or already canceled
	//     job is left exactly as it is. A job cancel is therefore one write, and
	//     no second write can fail and leave the job live with all of its work
	//     canceled.
	// It returns the tasks that were in [TaskStatusAssigned] or
	// [TaskStatusRunning] when step 1 ran, each as it was before the cancel (its
	// AssignedWorkerID intact), so the caller can signal the workers. Tasks
	// already terminal are not modified, and a job with nothing left to cancel
	// returns no tasks and no error. now stamps the tasks, the attempts, the
	// claims, the steps and the job. A later [JobStore.CancelJobStatus] is an
	// idempotent confirmation: nil for the job this call canceled, [ErrConflict]
	// for a job that was already completed or failed.
	//
	// Statement order is part of the contract on Postgres: tasks are canceled
	// first, then attempts closed and claims released, so a concurrent LeaseTask
	// holding a task row is waited for and its attempt and claims are seen. The
	// returned set is read before step 1 under the job-row anchor, which
	// LeaseTask also takes (shared), so no lease commits between that read and
	// step 1: a lease in flight is waited for and its task is returned as
	// assigned, and a later lease waits for the cancel and finds the job
	// canceled. Every task step 1 takes out of flight is therefore returned,
	// and its worker can be signaled.
	CancelJobExecution(ctx context.Context, jobID, reason string, now time.Time) ([]Task, error)

	// CancelTaskExecution cancels one task in one transaction (invariant I3),
	// in the same statement order as [TaskStore.CancelJobExecution]: move the
	// task to [TaskStatusCanceled] (stamping reason only if it has none), close
	// its running attempt as [AttemptStatusCanceled], then release the claims
	// of its closed attempts. Unlike the job-wide cancel it leaves
	// AssignedWorkerID and AssignedAt in place, so a canceled task still shows
	// the worker that held it.
	//
	// It returns the task as it was before the cancel, and whether it was
	// canceled. A task that is already terminal, whether it was when the call
	// started or it completed first, is returned unchanged with false and a
	// nil error: that is the "lost the race to completion" outcome, not a
	// failure. An unknown task is [ErrNotFound]. The same statement-order
	// contract applies on Postgres, and the returned prior task is exact for
	// the same reason: it is read under the job-row anchor, which LeaseTask
	// also takes (shared), so no lease commits between that read and the
	// cancel's write.
	CancelTaskExecution(ctx context.Context, taskID, reason string, now time.Time) (Task, bool, error)

	// RetryTasks revives failed/canceled tasks so they can run again. It
	// revives every task of jobID in [TaskStatusFailed] or
	// [TaskStatusCanceled] — or, when taskIDs is non-nil, only those of the
	// given IDs that are failed/canceled — clearing each revived task's
	// genuine-failure state (FailedAttempts reset to zero, RetryAfter
	// cleared) and its avoidance of the worker that last failed it
	// ([Task.AvoidWorkerID], [Task.AvoidWorkerUntil]). Each revived task
	// becomes [TaskStatusReady] when its step is ready (a sibling still in
	// flight; a step holding the reserved running status counts as ready too)
	// and [TaskStatusPending] otherwise; the
	// returned tasks carry that status. Any of their enclosing steps that are
	// currently in a terminal status are reset to [StepStatusPending], and the
	// job itself is reset to [JobStatusPending] when it is currently terminal
	// (failed/canceled) — likewise clearing the job's FailedAttempts and
	// ParkReason; a non-terminal job is left unchanged. All updates run in a
	// single transaction.
	//
	// A task revived pending lets the caller re-run
	// [openjd.ResolveDependencies] to re-gate it in dependency order; a task
	// in a ready step is revived ready because nothing would release it from
	// pending there. Tasks not in a terminal-retryable state are not modified.
	// Returns the revived task rows, or an empty slice when nothing matched.
	// The returned set is exactly the set of rows the call changed: it takes
	// the job's anchor lock first, so a concurrent cancel cannot add a
	// failed/canceled task between the read and the write.
	RetryTasks(ctx context.Context, jobID string, taskIDs []string, now time.Time) ([]Task, error)

	// RetryTasksAndDependents is [TaskStore.RetryTasks] for the given task
	// IDs that, when at least one of them was revived, also revives in the
	// same transaction every task of jobID that is [TaskStatusCanceled] with
	// [FailureReasonUpstreamFailed]: the tasks a failed upstream step
	// cascade-canceled, which RetryTasks leaves canceled unless they are
	// named. Their steps are reset like the named tasks' steps. The returned
	// tasks are both sets; a caller counting only the named tasks matches the
	// returned IDs against taskIDs. A nil or empty taskIDs revives nothing.
	// Unlike RetryTasks it keeps each revived task's avoidance, so a task
	// still keeps off the worker that failed it, and it reads the job under
	// its anchor first and, when the job is [JobStatusCanceled], revives
	// nothing and returns [ErrJobCanceled].
	RetryTasksAndDependents(ctx context.Context, jobID string, taskIDs []string, now time.Time) ([]Task, error)

	// CountTasksByJob returns the number of tasks for the given job keyed by
	// status. Statuses with zero tasks are omitted from the returned map.
	// Used by the REST layer to include aggregate task counts in job responses.
	CountTasksByJob(ctx context.Context, jobID string) (map[TaskStatus]int, error)

	// CountTasksByJobSteps is CountTasksByJob grouped by step: the counts
	// keyed by step ID, then status. A step with no tasks is absent, and
	// statuses with zero tasks are omitted. Summing the result over steps
	// gives CountTasksByJob. An unknown job returns an empty map.
	CountTasksByJobSteps(ctx context.Context, jobID string) (map[string]map[TaskStatus]int, error)

	// GetWorkerCommitment returns what the worker's assigned and running tasks
	// hold, all read at one moment. A worker holding nothing, or an unknown
	// one, gives the zero value.
	GetWorkerCommitment(ctx context.Context, workerID string) (WorkerCommitment, error)

	// ListWorkerCommitments is GetWorkerCommitment for every worker holding any
	// assigned or running task of the farm ("" = every farm), counting only that
	// farm's tasks. A worker holding nothing has no entry.
	ListWorkerCommitments(ctx context.Context, farmID string) (map[string]WorkerCommitment, error)

	// LeaseTask leases one ready task to a worker in a single transaction
	// (invariants I3 and I5):
	//  1. move the task ready → assigned, guarded on the same eligibility
	//     predicate as ListReadyTasks (queue not paused, job not paused or
	//     terminal, backoff elapsed);
	//  2. re-check the queue's and farm's MaxConcurrentTasks against values read
	//     in the transaction;
	//  3. insert the attempt, numbered MAX(attempt_number)+1;
	//  4. for each claim, in pool-ID order, re-check the pool's max_concurrent
	//     as read in the transaction (a deleted pool counts as full) and insert
	//     the claim.
	// Any outcome other than LeaseLeased writes nothing at all, so there is no
	// rollback path for the caller. An unknown task is LeaseLost, not an error.
	LeaseTask(ctx context.Context, req LeaseRequest) (LeaseResult, error)

	// SetTaskUnschedulableReason sets (or, with an empty string, clears) the
	// reason a ready task cannot be scheduled. It writes only while the task is
	// [TaskStatusReady], evaluated inside the write: the scheduler's sweep reads
	// its candidates before it writes, and a task a lease took in between is left
	// alone rather than stamped with a reason that no longer applies. A task that
	// is not ready is therefore a no-op, not an error: written reports whether
	// the reason was stored, and is false (with a nil error) when the task is no
	// longer ready, so a caller can skip any follow-up (an event) for a write
	// that did not land. Returns ErrNotFound if id is unknown.
	SetTaskUnschedulableReason(ctx context.Context, id, reason string) (written bool, err error)

	// CountUnschedulableTasksByJob returns the number of tasks for the given
	// job that are currently in [TaskStatusReady] with a non-empty
	// UnschedulableReason. Used by the REST layer to surface an
	// "unschedulable" count alongside the per-status task counts in job
	// responses.
	CountUnschedulableTasksByJob(ctx context.Context, jobID string) (int, error)

	// FailureReasonSummary counts the job's [TaskStatusFailed] tasks that
	// carry a non-empty FailureReason, grouped by reason. DominantReason is
	// the most frequent reason; ties are broken by reason string ascending
	// for determinism. A job with no such tasks returns the zero value and a
	// nil error. Used by the REST layer to power the job-detail failure
	// banner.
	FailureReasonSummary(ctx context.Context, jobID string) (FailureSummary, error)

	// RecordTaskFailure records a worker-reported failure of a single task
	// attempt exactly once, tying the counter increment to the attempt's
	// running→failed transition so an at-least-once redelivery of the same
	// status message cannot double-count.
	//
	// In one transaction it closes the attempt as failed (setting ended_at,
	// exit_code, session_id, and message) only when the attempt is still
	// running; on that first close it increments both the task's and its
	// enclosing job's FailedAttempts counters and counts the failure toward
	// the job's exclusion of the attempt's worker (see [TaskFailureResult]).
	// When the attempt is already terminal (a redelivery), it counts nothing
	// and returns the current counters so the caller's retry/park decision is
	// stable across redeliveries. exitCode nil leaves the attempt's exit_code
	// unchanged; sessionID "" leaves the session_id unchanged; message ""
	// leaves the attempt's message unchanged. The same transaction releases
	// every active usage claim the attempt holds (invariant I3), on a
	// redelivery too.
	//
	// The exclusion count is one failure of the job on the attempt's worker,
	// and one worker fault too when workerFault (a worker fault charged to the
	// job), under p and at server time. The first failure creates the row
	// with FirstFailedAt then, which later failures leave alone. A worker
	// fault within p.FaultWindow of the row's last counted failure, when the
	// row already holds a worker fault, adds to WorkerFaults only. Once the
	// row holds p.Limit failures (never when p.Limit is 0) the job excludes
	// the worker: the first time for p.Cooldown, setting FirstExcludedAt;
	// after an exclusion has ended (a failed probe) for twice the last
	// cooldown, capped at p.MaxCooldown; and a failure while the worker is
	// still excluded (from a lease made before it) leaves the exclusion as it
	// is. The count runs even when p.Limit is 0, since worker faults are read
	// across jobs.
	//
	// now stamps only the attempt's ended_at. The task's and job's
	// updated_at, the released claims' released_at and the exclusion row take
	// server time, never now, because now is the worker's reported time: a
	// skewed worker clock could otherwise put a release before its claim, or
	// date the rows after the server-stamped writes and WebSocket events that
	// follow them. The task's job-row anchor is taken first. Returns
	// [ErrNotFound] if the task does not exist.
	RecordTaskFailure(ctx context.Context, attemptID, taskID string, exitCode *int, sessionID, message string, workerFault bool, p ExclusionPolicy, now time.Time) (TaskFailureResult, error)

	// RequeueTaskForRetry transitions a task back to [TaskStatusReady],
	// clearing AssignedWorkerID and AssignedAt, and stamps RetryAfter so the
	// task is excluded from [ListReadyTasks] until the backoff elapses.
	//
	// The transition is guarded: only a task currently in [TaskStatusAssigned]
	// or [TaskStatusRunning] is requeued, so a stale or redelivered failure
	// report can never resurrect a task that has since been canceled,
	// succeeded, or already returned to ready. It reports whether the task was
	// actually requeued; false (task missing, not assigned/running, or
	// attemptID not the task's latest) is a legitimate no-op, not an error.
	//
	// It acts only while attemptID is the task's latest attempt, so a reclaim
	// and a new lease landing between RecordTaskFailure and this call leave the
	// new lease alone. The task's job-row anchor is taken first.
	//
	// It also sets the task's avoidance: AvoidWorkerID becomes the worker of
	// attemptID and AvoidWorkerUntil avoidUntil, so the walk does not offer
	// the task back to that worker before then. A zero avoidUntil clears any
	// avoidance the task held.
	RequeueTaskForRetry(ctx context.Context, taskID, attemptID string, retryAfter, avoidUntil, now time.Time) (bool, error)

	// RecordWorkerFault closes attemptID as failed with message, releases its
	// claims and returns taskID to [TaskStatusReady] with no RetryAfter, all in
	// one transaction. A failure the worker blames on itself is not the
	// task's: neither the task's nor the job's FailedAttempts is incremented.
	//
	// A non-zero avoidUntil makes the task avoid the attempt's worker until
	// then, so that worker cannot lease it straight back and fault on it
	// again, unless the task already avoids a worker until later than
	// avoidUntil, which it keeps: a worker fault never shortens the avoidance
	// a job failure set. A zero avoidUntil leaves the task's avoidance as it
	// is.
	//
	// firstClose reports that this call closed the attempt, so a redelivery
	// reports false. requeued reports that the task was returned to ready,
	// guarded as [RequeueTaskForRetry] is: the task must be assigned or
	// running and attemptID its latest attempt, else the call is a no-op
	// (false, false) that leaves a newer lease alone; a redelivery whose first
	// delivery closed the attempt but did not requeue still requeues. The
	// task's job-row anchor is taken first. Returns [ErrNotFound] when the
	// task does not exist.
	//
	// When this call closes the attempt, the same transaction also counts the
	// failure, as a worker fault, toward the job's exclusion of the attempt's
	// worker, as [TaskStore.RecordTaskFailure] does under p, so the
	// task is never ready again before the exclusion it earns is recorded.
	// ex is that call's result, and the zero value when firstClose is false.
	RecordWorkerFault(ctx context.Context, attemptID, taskID string, exitCode *int, sessionID, message string, p ExclusionPolicy, avoidUntil, now time.Time) (requeued, firstClose bool, ex ExclusionUpdate, err error)
}

// ListTasksOptions filters and orders [TaskStore.ListTasks] results.
// Zero values mean "no filter / use defaults".
type ListTasksOptions struct {
	// Filters
	JobID    string
	StepID   string
	Status   TaskStatus   // empty = all statuses (mutually exclusive with Statuses)
	Statuses []TaskStatus // IN-filter; takes precedence over Status when non-empty
	WorkerID string       // filter by assigned worker

	// Ordering — zero values use TaskSortByCreatedAt / SortAsc.
	SortBy  TaskSortField
	SortDir SortDir

	// Pagination — call Pagination.Validate() before use.
	Pagination Pagination
}

// FailedOnWorker is a task whose latest attempt failed on a worker.
type FailedOnWorker struct{ TaskID, JobID string }

// ParkedJobFailureShare is an auto-parked job with one worker's share of its failures.
type ParkedJobFailureShare struct {
	JobID          string
	WorkerFailures int // failed attempts on the worker, ended at or after since
	TotalFailures  int // all failed attempts of the job, ended at or after since
}
