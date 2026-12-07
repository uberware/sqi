// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"time"
)

// ExclusionPolicy says when a job stops leasing to a worker that keeps failing
// it. Limit is the failure count at which the job excludes the worker, 0 for
// never; Cooldown is how long the first exclusion lasts; each failed probe
// after an exclusion ends doubles it, up to MaxCooldown (0 for no cap).
//
// FaultWindow makes worker faults that come close together one failure: a
// worker fault within FaultWindow of the row's last counted failure, when the
// row already holds a worker fault, adds to WorkerFaults but not to Failures
// and leaves UpdatedAt as it is. A worker leases a batch of a job's tasks at
// once, so one momentary fault (a full disk) fails all of them within
// milliseconds and would otherwise spend the whole Limit. The window does not
// slide: it runs from the last counted failure, so a fault that outlasts it is
// counted again and a worker that keeps faulting is still excluded. A failure
// that is not a worker fault is always counted. 0 counts every fault.
type ExclusionPolicy struct {
	Limit                              int
	Cooldown, MaxCooldown, FaultWindow time.Duration
}

// WorkerJobExclusion is one job's record of one worker's failures at it.
// Failures counts every failure the worker reported for the job's tasks and
// WorkerFaults those it blamed on itself. ExcludedUntil, when set, is when the
// current exclusion ends: until then the job's tasks are not leased to the
// worker, and after it the worker may probe the job again. Cooldown is the
// current exclusion's length, and FirstExcludedAt when the job first excluded
// the worker. FirstFailedAt is when the row's first failure was recorded: a
// success of the worker at the job deletes the row, so it is when the
// worker's current run of failures at the job began, before any exclusion.
type WorkerJobExclusion struct {
	JobID, WorkerID                string
	Failures, WorkerFaults         int
	ExcludedUntil, FirstExcludedAt *time.Time
	Cooldown                       time.Duration
	FirstFailedAt, UpdatedAt       time.Time
}

// NamedExclusion is a [WorkerJobExclusion] read with what a display names it
// by: its job's name and owner, and its worker's name, else its hostname, ""
// for a worker no longer registered.
type NamedExclusion struct {
	WorkerJobExclusion

	JobName, JobOwner, WorkerName string
}

// ExclusionUpdate is the row [ExclusionStore.RecordWorkerJobFailure] left and
// whether that call excluded the worker for the first time.
type ExclusionUpdate struct {
	Row           WorkerJobExclusion
	NewlyExcluded bool
}

// ProbingJob is a job whose exclusion of a worker has ended without a success
// since: the worker may take one of its tasks to probe it. InFlight reports
// that the worker already holds an assigned or running task of the job.
type ProbingJob struct {
	JobID    string
	InFlight bool
}

// ExclusionStore keeps the per-job, per-worker failure counts that hold a job
// away from a worker that keeps failing it.
type ExclusionStore interface {
	// RecordWorkerJobFailure counts one failure of jobID on workerID, and one
	// worker fault too when workerFault, creating the row at the first with
	// FirstFailedAt now, which later failures leave alone. Once
	// the row holds p.Limit failures (never when p.Limit is 0), the job
	// excludes the worker: the first time until now + p.Cooldown, setting
	// FirstExcludedAt; after an exclusion has ended (a failed probe) for twice
	// the last cooldown, capped at p.MaxCooldown, from now; and a failure
	// while the worker is still excluded (from a lease made before it) leaves
	// the exclusion as it is. It runs in one transaction under the job's
	// anchor row and returns [ErrNotFound] when the job does not exist.
	RecordWorkerJobFailure(ctx context.Context, jobID, workerID string, workerFault bool, p ExclusionPolicy, now time.Time) (ExclusionUpdate, error)

	// ListJobExclusions returns the rows of jobID that have excluded their
	// worker (ExcludedUntil and FirstExcludedAt set; the exclusion may have
	// ended), ordered by worker ID.
	ListJobExclusions(ctx context.Context, jobID string) ([]NamedExclusion, error)

	// ListWorkerExclusions returns the rows that have excluded workerID
	// (ExcludedUntil and FirstExcludedAt set; the exclusion may have ended)
	// of jobs that have not finished, ordered by job ID. A finished job's row
	// is kept but excludes nothing.
	ListWorkerExclusions(ctx context.Context, workerID string) ([]NamedExclusion, error)

	// ListWorkerExclusionsSince returns the exclusions of workerID that count
	// toward its quarantine: the rows whose job first excluded it at or after
	// since, leaving out each job that two or more workers reported worker
	// faults on (the job, not the worker, is then to blame). Rows are one per
	// job. Ordered by FirstExcludedAt, then job ID.
	ListWorkerExclusionsSince(ctx context.Context, workerID string, since time.Time) ([]NamedExclusion, error)

	// CountJobFaultWorkers counts the workers other than excludeWorkerID ("" =
	// none left out) that have reported a worker fault on jobID.
	CountJobFaultWorkers(ctx context.Context, jobID, excludeWorkerID string) (int, error)

	// ListProbingJobs returns the unfinished jobs whose exclusion of workerID
	// ended at or before now, ordered by job ID. A finished job's row is
	// kept but has nothing left to probe.
	ListProbingJobs(ctx context.Context, workerID string, now time.Time) ([]ProbingJob, error)
}

// NextExclusion applies p's exclusion rules to row, a row that has just
// counted a failure at now, and reports whether the exclusion fields changed.
// Both stores' RecordWorkerJobFailure share it:
//   - below p.Limit failures (or with no limit) nothing changes;
//   - a worker not yet excluded is excluded until now + p.Cooldown, and the
//     first exclusion's time is kept from then on;
//   - after an exclusion has ended (a failed probe) the cooldown doubles, up to
//     p.MaxCooldown, from now;
//   - a failure while still excluded changes nothing.
//
// Cooldowns are kept in whole seconds, as the SQL stores hold them.
func NextExclusion(row WorkerJobExclusion, p ExclusionPolicy, now time.Time) (ExclusionUpdate, bool) {
	up := ExclusionUpdate{Row: row}
	if p.Limit <= 0 || row.Failures < p.Limit {
		return up, false
	}
	switch {
	case row.ExcludedUntil == nil:
		up.Row.Cooldown = p.Cooldown.Truncate(time.Second)
		up.NewlyExcluded = true
		if up.Row.FirstExcludedAt == nil {
			first := now
			up.Row.FirstExcludedAt = &first
		}
	case !row.ExcludedUntil.After(now):
		next := 2 * row.Cooldown
		if p.MaxCooldown > 0 && next > p.MaxCooldown {
			next = p.MaxCooldown
		}
		up.Row.Cooldown = next.Truncate(time.Second)
	default:
		return up, false
	}
	until := now.Add(up.Row.Cooldown)
	up.Row.ExcludedUntil = &until
	return up, true
}
