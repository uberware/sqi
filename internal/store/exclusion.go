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

// ExclusionUpdate is the exclusion row a counted failure left and whether the
// count excluded the worker for the first time.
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

// ExclusionStore reads the per-job, per-worker failure counts that hold a job
// away from a worker that keeps failing it. The counts are written by
// [TaskStore.RecordTaskFailure] and [TaskStore.RecordWorkerFault], in the
// transaction that closes the failed attempt.
type ExclusionStore interface {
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
	// ended at or before now, ordered by job ID, and nextEnd, the earliest
	// ExcludedUntil after now among the worker's rows of unfinished jobs (nil
	// when there is none): until then no exclusion of the worker can end, so
	// no further job can start probing it. A finished job's row is kept but
	// has nothing left to probe.
	ListProbingJobs(ctx context.Context, workerID string, now time.Time) (probes []ProbingJob, nextEnd *time.Time, err error)

	// ListJobsWithExclusions returns the unfinished jobs holding at least one
	// row whose ExcludedUntil is set (the exclusion may have ended), ordered
	// by ID: the jobs whose exclusions a change of retry policy may release.
	ListJobsWithExclusions(ctx context.Context) ([]ExcludingJob, error)

	// ReleaseJobExclusions releases the exclusions of jobID that a policy
	// whose worker-failure limit is limit no longer supports, and returns how
	// many rows it released. Releasing clears a row's ExcludedUntil and keeps
	// every other field (Failures, WorkerFaults, FirstExcludedAt,
	// FirstFailedAt, Cooldown), so the row still counts toward its worker's
	// quarantine but excludes nothing and has nothing to probe. A limit above
	// 0 releases the rows below it; a limit of 0 or less (protection off)
	// releases every row and also clears the avoidance of every task of the
	// job, which only a limit above 0 sets. One transaction, under the job's
	// anchor. A job that does not exist releases nothing.
	ReleaseJobExclusions(ctx context.Context, jobID string, limit int) (released int, err error)
}

// NextExclusion applies p's exclusion rules to row, a row that has just
// counted a failure at now, and reports whether the exclusion fields changed.
// Both stores' failure counts share it:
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

// ExcludingJob is an unfinished job holding at least one exclusion row whose
// ExcludedUntil is set, as [ExclusionStore.ListJobsWithExclusions] returns it.
type ExcludingJob struct {
	// Job holds the job's ID, QueueID and FarmID and its five retry overrides
	// (MaxAttempts, RetryDelaySeconds, FailureLimit, WorkerFailureLimit,
	// WorkerFailureCooldownSeconds), what its retry policy is resolved from.
	// Every other field is zero.
	Job Job
	// MinFailures is the fewest Failures among those rows: a worker-failure
	// limit above 0 and at most MinFailures releases none of them.
	MinFailures int
}
