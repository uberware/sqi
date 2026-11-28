// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// skipNoAccess is the reason recorded for a job the caller may not touch.
const skipNoAccess = "no access"

// skipCanceled is the reason recorded for a canceled job, which a retry would
// otherwise move back to pending.
const skipCanceled = "job is canceled"

// skipParkedElsewhere is the reason recorded for a parked job whose failures
// were mostly on other workers.
const skipParkedElsewhere = "parked: most failures were on other workers"

// workerRetryPageSize is how many failed tasks one store read returns.
var workerRetryPageSize = store.MaxLimit

// WorkerRetryOptions selects and bounds a [Scheduler.RetryWorkerFailures] call.
type WorkerRetryOptions struct {
	// Since keeps only failures that ended at or after it.
	Since time.Time
	// DryRun computes the counts and writes nothing.
	DryRun bool
	// Caller names who asked, for the summary log line.
	Caller string
	// Allow reports whether the caller may act on a job. Nil allows every job.
	Allow func(store.Job) bool
}

// SkippedJob is a job the call left alone, and why.
type SkippedJob struct{ ID, Reason string }

// WorkerRetryResult counts what a call did, or on a dry run would do.
type WorkerRetryResult struct {
	// Tasks is the number of tasks retried.
	Tasks int
	// Jobs is the number of jobs that had a task retried.
	Jobs int
	// ResumedJobs is the number of parked jobs resumed.
	ResumedJobs int
	// Skipped lists the jobs the caller may not act on, ordered by job ID.
	Skipped []SkippedJob
}

// workerRetryPlan is one job's share of a worker's failures.
type workerRetryPlan struct {
	taskIDs []string
	// resume is set when this worker holds more than half of the failures
	// that parked the job; whether the job is still parked is read fresh.
	resume bool
}

// RetryWorkerFailures retries every task workerID failed since opts.Since
// whose latest attempt is still that failure, and resumes each job the worker
// parked: one paused by the failure limit where the worker holds more than
// half of the failures since opts.Since. Each job is its own store write, and a
// job's failure is logged and returned after the rest are processed, joined,
// alongside the result of what was done. A call can be repeated: it selects
// only tasks that are still failed. An unknown worker returns
// [store.ErrNotFound].
func (s *Scheduler) RetryWorkerFailures(ctx context.Context, workerID string, opts WorkerRetryOptions) (WorkerRetryResult, error) {
	if _, err := s.store.GetWorker(ctx, workerID); err != nil {
		return WorkerRetryResult{}, fmt.Errorf("scheduler: get worker %s: %w", workerID, err)
	}
	failed, err := s.listAllFailedOnWorker(ctx, workerID, opts.Since)
	if err != nil {
		return WorkerRetryResult{}, err
	}
	shares, err := s.store.ListParkedJobsFailedOnWorker(ctx, workerID, opts.Since)
	if err != nil {
		return WorkerRetryResult{}, fmt.Errorf("scheduler: list jobs parked by worker %s: %w", workerID, err)
	}

	plans := planWorkerRetry(failed, shares)
	jobIDs := make([]string, 0, len(plans))
	for id := range plans {
		jobIDs = append(jobIDs, id)
	}
	slices.Sort(jobIDs)

	var (
		res  WorkerRetryResult
		errs []error
	)
	for _, id := range jobIDs {
		if err := s.applyWorkerRetry(ctx, id, plans[id], opts, &res); err != nil {
			s.logger.WarnContext(ctx, "scheduler: retry worker failures: job failed",
				slog.String("worker_id", workerID), slog.String("job_id", id), slog.Any("error", err))
			errs = append(errs, err)
		}
	}

	s.logger.InfoContext(
		ctx, "scheduler: retried a worker's failed tasks",
		slog.String("worker_id", workerID),
		slog.Time("since", opts.Since),
		slog.Int("tasks", res.Tasks),
		slog.Int("jobs", res.Jobs),
		slog.Int("resumed_jobs", res.ResumedJobs),
		slog.Int("skipped_jobs", len(res.Skipped)),
		slog.String("caller", opts.Caller),
		slog.Bool("dry_run", opts.DryRun),
	)
	return res, errors.Join(errs...)
}

// listAllFailedOnWorker reads every page of the worker's failed tasks, so
// nothing is written before the whole set is known.
func (s *Scheduler) listAllFailedOnWorker(ctx context.Context, workerID string, since time.Time) ([]store.FailedOnWorker, error) {
	var (
		all   []store.FailedOnWorker
		after store.FailedOnWorker
	)
	for {
		page, err := s.store.ListTasksFailedOnWorker(ctx, workerID, since, after, workerRetryPageSize)
		if err != nil {
			return nil, fmt.Errorf("scheduler: list tasks failed on worker %s: %w", workerID, err)
		}
		all = append(all, page...)
		if len(page) < workerRetryPageSize {
			return all, nil
		}
		after = page[len(page)-1]
	}
}

// planWorkerRetry groups the failed tasks by job and marks each parked job
// whose failures are more than half this worker's.
func planWorkerRetry(failed []store.FailedOnWorker, shares []store.ParkedJobFailureShare) map[string]*workerRetryPlan {
	plans := make(map[string]*workerRetryPlan)
	plan := func(id string) *workerRetryPlan {
		p, ok := plans[id]
		if !ok {
			p = &workerRetryPlan{}
			plans[id] = p
		}
		return p
	}
	for _, f := range failed {
		p := plan(f.JobID)
		p.taskIDs = append(p.taskIDs, f.TaskID)
	}
	for _, sh := range shares {
		p := plan(sh.JobID)
		p.resume = sh.WorkerFailures*2 > sh.TotalFailures
	}
	return plans
}

// applyWorkerRetry resumes and retries one job and adds what it did to res.
func (s *Scheduler) applyWorkerRetry(ctx context.Context, jobID string, p *workerRetryPlan, opts WorkerRetryOptions, res *WorkerRetryResult) error {
	job, err := s.store.GetJob(ctx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted since it was listed
	}
	if err != nil {
		return fmt.Errorf("scheduler: get job %s: %w", jobID, err)
	}
	if reason := workerRetrySkipReason(job, p, opts); reason != "" {
		res.Skipped = append(res.Skipped, SkippedJob{ID: jobID, Reason: reason})
		return nil
	}
	resume := job.Status == store.JobStatusPaused && job.ParkReason != "" && p.resume
	if opts.DryRun {
		if resume {
			res.ResumedJobs++
		}
		if len(p.taskIDs) > 0 {
			res.Tasks += len(p.taskIDs)
			res.Jobs++
		}
		return nil
	}

	if resume {
		if gone, err := s.resumeParkedJob(ctx, jobID, res); gone || err != nil {
			return err
		}
	}
	var retryErr error
	if len(p.taskIDs) > 0 {
		n, err := s.retry(ctx, jobID, p.taskIDs)
		if errors.Is(err, store.ErrNotFound) {
			return nil // deleted since it was listed
		}
		retryErr = err
		if n > 0 {
			res.Tasks += n
			res.Jobs++
		}
	}
	s.WakeQueue(job.QueueID)
	return retryErr
}

// resumeParkedJob resumes a parked job and counts it. gone reports a job
// deleted since it was listed.
func (s *Scheduler) resumeParkedJob(ctx context.Context, jobID string, res *WorkerRetryResult) (gone bool, err error) {
	err = s.store.ResumeJob(ctx, jobID, time.Now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("scheduler: resume job %s: %w", jobID, err)
	}
	res.ResumedJobs++
	if err := s.ReconcileBlockedJob(ctx, jobID); err != nil {
		s.logger.WarnContext(ctx, "scheduler: retry worker failures: reconcile after resume failed",
			slog.String("job_id", jobID), slog.Any("error", err))
	}
	return false, nil
}

// workerRetrySkipReason says why the fresh read of a job rules it out, or "".
// The checks run in order: no access, canceled, parked by other workers.
func workerRetrySkipReason(job store.Job, p *workerRetryPlan, opts WorkerRetryOptions) string {
	switch {
	case opts.Allow != nil && !opts.Allow(job):
		return skipNoAccess
	case job.Status == store.JobStatusCanceled:
		return skipCanceled
	case job.Status == store.JobStatusPaused && job.ParkReason != "" && !p.resume:
		return skipParkedElsewhere
	}
	return ""
}
