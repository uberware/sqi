// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"time"
)

// AttemptStatus is the terminal-or-active state of a single task execution.
type AttemptStatus string

const (
	// AttemptStatusRunning means the worker is actively executing the task.
	AttemptStatusRunning AttemptStatus = "running"
	// AttemptStatusSucceeded means the task exited cleanly.
	AttemptStatusSucceeded AttemptStatus = "succeeded"
	// AttemptStatusFailed means the task exited with a non-zero code or the
	// worker reported a fatal error.
	AttemptStatusFailed AttemptStatus = "failed"
	// AttemptStatusCanceled means the attempt was interrupted before completion.
	AttemptStatusCanceled AttemptStatus = "canceled"
)

// IsTerminal reports whether s is a closed attempt state (succeeded, failed,
// canceled).
func (s AttemptStatus) IsTerminal() bool {
	switch s {
	case AttemptStatusSucceeded, AttemptStatusFailed, AttemptStatusCanceled:
		return true
	}
	return false
}

// TaskAttempt records a single execution of a [Task] on a specific worker.
// A task may have multiple attempts if it is retried after failure.
//
// SessionID is the OpenJD session identifier reported by the worker. Multiple
// task attempts that share the same session ID ran within the same OpenJD
// Session on the same worker — they shared a working directory and environment
// setup. See docs/architecture.md ("SQLite schema overview") for why sessions
// are not a first-class table.
type TaskAttempt struct {
	ID            string
	TaskID        string
	WorkerID      string
	SessionID     string // OpenJD session ID; empty until the worker reports one
	AttemptNumber int    // 1-based; incremented on each retry
	Status        AttemptStatus
	ExitCode      *int // nil while running or if the process was signaled
	// Message is the human-readable reason for a terminal attempt (worker- or
	// server-supplied); empty while running or on success.
	Message   string
	StartedAt time.Time
	EndedAt   *time.Time // nil while running
	CreatedAt time.Time
	// Progress, StatusText and ProgressAt are the latest progress snapshot the
	// worker reported for this attempt. Progress is a percent, nil when the
	// task reports none; ProgressAt is nil until a snapshot is recorded.
	Progress   *int
	StatusText string
	ProgressAt *time.Time
	// PeakMemoryBytes is the attempt's peak memory as its worker measured it,
	// nil when none was reported ([TaskStore.RecordAttemptPeakMemory]).
	PeakMemoryBytes *int64
}

// AttemptProgress is one progress snapshot a worker reports for an attempt. At
// is the worker's stamp and orders snapshots of the same attempt.
type AttemptProgress struct {
	AttemptID, TaskID string
	Progress          *int
	StatusText        string
	At                time.Time
}

// ProgressOutcome is what [TaskStore.RecordAttemptProgress] did with a snapshot.
type ProgressOutcome int

const (
	// ProgressRecorded means the snapshot replaced the attempt's previous one.
	ProgressRecorded ProgressOutcome = iota
	// ProgressOutOfOrder means a snapshot at or after At is already stored.
	ProgressOutOfOrder
	// ProgressNotLive means the attempt is closed or superseded, or the task is
	// not in flight.
	ProgressNotLive
	// ProgressTaskAssigned means the attempt is live but the task has not yet
	// been reported running.
	ProgressTaskAssigned
)

// OpenAttempt is an attempt a worker may still be executing: running, its
// task's latest, while the task is assigned or running.
type OpenAttempt struct {
	AttemptID string
	TaskID    string
	WorkerID  string
	CreatedAt time.Time
}

// TaskProgress is the latest progress snapshot of a task's latest attempt, and
// that attempt's peak memory.
type TaskProgress struct {
	Progress        *int
	StatusText      string
	ProgressAt      *time.Time
	PeakMemoryBytes *int64
}

// TaskAttemptStore is the persistence interface for [TaskAttempt] records.
type TaskAttemptStore interface {
	// GetTaskAttempt returns the attempt with the given ID, or [ErrNotFound].
	GetTaskAttempt(ctx context.Context, id string) (TaskAttempt, error)

	// LatestTaskAttempt returns the attempt with the highest AttemptNumber for
	// the given task, or [ErrNotFound] if no attempts exist yet. The REST layer
	// reads it, and the scheduler uses it to tell whether a failure report's
	// attempt is still the task's latest. Attempt numbers are assigned inside
	// [TaskStore.LeaseTask], not from this read.
	LatestTaskAttempt(ctx context.Context, taskID string) (TaskAttempt, error)

	// ListTaskAttempts returns all attempts for the given task, ordered by
	// AttemptNumber ascending.
	ListTaskAttempts(ctx context.Context, taskID string) ([]TaskAttempt, error)

	// ListOpenAttempts returns every open attempt (see [OpenAttempt]), ordered
	// by CreatedAt then AttemptID. It only reads; callers that close an attempt
	// (the restore fence, reconciliation) go through ReclaimTaskAttempt, which
	// re-checks openness under the job's anchor.
	ListOpenAttempts(ctx context.Context) ([]OpenAttempt, error)

	// LatestAttemptProgress returns, for each given task, the progress snapshot
	// of its latest attempt, for a task that is in flight or finished (not
	// pending or ready: a requeued task's earlier attempt is closed and its
	// snapshot stale). A task with no attempt, or whose latest attempt has no
	// snapshot (no ProgressAt and no status text) and no peak memory, is absent
	// from the map. No tasks returns an empty map without querying.
	LatestAttemptProgress(ctx context.Context, taskIDs []string) (map[string]TaskProgress, error)

	// RunningProgressByJob returns the sum, over the job's running tasks, of
	// their latest attempt's progress as a fraction of one (a task with no
	// reported progress counts as zero). An unknown job returns 0.
	RunningProgressByJob(ctx context.Context, jobID string) (float64, error)

	// RunningProgressByJobs is RunningProgressByJob for many jobs in one
	// statement. A job with no running tasks, or an unknown one, is absent from
	// the map (read it as zero). No jobs returns an empty map without querying.
	RunningProgressByJobs(ctx context.Context, jobIDs []string) (map[string]float64, error)

	// RunningProgressByJobSteps is RunningProgressByJob grouped by step: per
	// step ID, the sum over its running tasks of their latest attempt's
	// progress as a fraction of one. A step with no running task is absent;
	// summing the result gives RunningProgressByJob. An unknown job returns an
	// empty map.
	RunningProgressByJobSteps(ctx context.Context, jobID string) (map[string]float64, error)
}
