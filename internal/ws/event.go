// SPDX-License-Identifier: AGPL-3.0-or-later

package ws

import "time"

// TaskEvent is published by the scheduler when a task transitions to a new
// status.  The Hub fans this out to:
//   - clients subscribed to [SubjectJobs] (job-summary updates)
//   - clients subscribed to "jobs/{jobID}/tasks" (per-job task updates)
type TaskEvent struct {
	JobID               string
	TaskID              string
	Name                string
	Status              string // store.TaskStatus value
	WorkerID            string // empty when unassigned
	UnschedulableReason string // empty when schedulable
	// Progress is the percent complete of a progress snapshot, nil when the
	// event carries none; StatusText is the snapshot's text, empty when none.
	Progress   *int
	StatusText string
	UpdatedAt  time.Time
	// Kind is TaskKindStatus or TaskKindProgress; empty is sent as
	// TaskKindStatus.
	Kind string
}

// TaskKindStatus is the [TaskEvent.Kind] of an event that reports a task's
// status, whether or not it changed.
const TaskKindStatus = "status"

// TaskKindProgress is the [TaskEvent.Kind] of an event that only carries a
// progress snapshot of a task already running.
const TaskKindProgress = "progress"

// WorkerStatusRemoved is a synthetic WorkerEvent.Status value (not a persisted
// [store.WorkerStatus]) signaling that a worker row was hard-deleted — by a
// manual remove or the offline-retention sweep — so subscribers should drop it
// from their views rather than update it in place.
const WorkerStatusRemoved = "removed"

// JobStatusRemoved is a synthetic JobEvent.Status value (not a persisted
// [store.JobStatus]) signaling that a job row was hard-deleted — by a manual
// delete or the job-retention sweep — so subscribers should drop it from their
// views rather than update it in place.
const JobStatusRemoved = "removed"

// WorkerEvent is published when a worker registers, sends a heartbeat,
// deregisters, has its status changed by the heartbeat sweep, or is removed.
// The Hub fans this out to clients subscribed to [SubjectWorkers] as a
// [WorkerStatusPush], copying each field by name in [Hub.NotifyWorker]: a new
// field reaches the wire only once it is added there too.
type WorkerEvent struct {
	WorkerID string
	Name     string
	Hostname string
	FarmID   string
	Status   string // store.WorkerStatus value
}

// WorkerKindStatus is the kind of a [SubjectWorkers] push that reports a
// worker's status.
const WorkerKindStatus = "status"

// WorkerKindFarmAlert is the kind of a [SubjectWorkers] push that reports a
// farm's failure alert being raised, changed or cleared.
const WorkerKindFarmAlert = "farm_alert"

// FarmAlertEvent is published when a farm's failure alert is raised, when its
// reason is rewritten (at most once a refresh interval while trips continue,
// whether or not the reason changed), and when it is cleared. The Hub fans this
// out to clients subscribed to [SubjectWorkers], as a push of kind
// [WorkerKindFarmAlert].
type FarmAlertEvent struct {
	FarmID string
	// Reason is the alert's reason as written, empty when the alert was
	// cleared.
	Reason string
}

// LogEvent is published when a log chunk is persisted by the log-ingestion
// consumer.  The Hub fans this out to clients subscribed to
// "tasks/{taskID}/logs".
type LogEvent struct {
	TaskID    string
	AttemptID string
	SeqNum    int64
	Stream    string // "stdout" or "stderr"
	Data      string
	At        time.Time
}

// JobEvent is published when a job transitions to a new aggregate status
// (running, completed, failed, canceled).
// The Hub fans this out to clients subscribed to [SubjectJobs].
type JobEvent struct {
	JobID     string
	Name      string
	Owner     string
	QueueID   string
	Status    string // store.JobStatus value
	UpdatedAt time.Time
	// Change is empty for a status change. JobChangeEstimate, JobChangeNote
	// and JobChangeLabels mark an event sent because the job's estimate, note
	// or labels changed. Status and UpdatedAt come from one committed job
	// row, so Status is the job's status as of UpdatedAt.
	Change string
}

// JobChangeEstimate is the [JobEvent.Change] of an estimate-only event.
const JobChangeEstimate = "estimate"

// JobChangeNote is the [JobEvent.Change] of an event sent because only the
// job's note changed.
const JobChangeNote = "note"

// JobChangeLabels is the [JobEvent.Change] of an event sent because only the
// labels the job carries changed.
const JobChangeLabels = "labels"

// JobKindLabels is the kind of a [SubjectJobs] push that reports a label
// created, updated or deleted, or a product's default labels set. It names no
// job: clients re-read the labels and whatever shows them.
const JobKindLabels = "labels"

// DiagEvent is published when a diagnostic log record is ingested (from the
// server's own logger or a worker's worker.diag stream).  The Hub fans this out
// to clients subscribed to [SubjectDiagnostics].
type DiagEvent struct {
	Component string // "server" or "worker:<id>"
	Level     string // DEBUG|INFO|WARN|ERROR
	Msg       string
	Attrs     map[string]string
	At        time.Time
}

// Notifier is implemented by [Hub].  Packages outside the ws package —
// primarily the scheduler — call these methods after persisting state changes
// to push live events to subscribed WebSocket clients.
//
// All methods must be safe for concurrent use and must not block the caller.
type Notifier interface {
	NotifyTask(e TaskEvent)
	NotifyWorker(e WorkerEvent)
	// NotifyFarmAlert reports a farm's failure alert raised, its reason
	// rewritten, or cleared.
	NotifyFarmAlert(e FarmAlertEvent)
	NotifyLog(e LogEvent)
	NotifyJob(e JobEvent)
	// NotifyJobMissed reports a write to job jobID whose event could not be
	// built: every subscriber of the job's subject and of [SubjectJobs] gets
	// an overflow for that subject and re-reads.
	NotifyJobMissed(jobID string)
	NotifyDiag(e DiagEvent)
	// NotifyLabels reports that a label was created, updated or deleted, or a
	// product's default labels were set.
	NotifyLabels()
}

// NoopNotifier is a [Notifier] that discards all events.  Use it in tests that
// exercise the scheduler without a running WebSocket hub.
type NoopNotifier struct{}

// NotifyTask discards the event.
func (NoopNotifier) NotifyTask(TaskEvent) {}

// NotifyWorker discards the event.
func (NoopNotifier) NotifyWorker(WorkerEvent) {}

// NotifyFarmAlert discards the event.
func (NoopNotifier) NotifyFarmAlert(FarmAlertEvent) {}

// NotifyLog discards the event.
func (NoopNotifier) NotifyLog(LogEvent) {}

// NotifyJob discards the event.
func (NoopNotifier) NotifyJob(JobEvent) {}

// NotifyJobMissed does nothing.
func (NoopNotifier) NotifyJobMissed(string) {}

// NotifyDiag discards the event.
func (NoopNotifier) NotifyDiag(DiagEvent) {}

// NotifyLabels does nothing.
func (NoopNotifier) NotifyLabels() {}
