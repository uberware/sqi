// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"log/slog"
)

// reconcileExclusions releases the exclusions that a job's current retry
// policy no longer supports, after an operator raised or zeroed its
// WorkerFailureLimit on the job, its queue, its farm or the server default.
// A limit of 0 releases every exclusion of the job and clears its tasks'
// avoidance; a limit above 0 releases the rows whose failures are below it.
// Only the limit decides a release: a changed cooldown applies to a worker's
// next first exclusion from the job (a repeat exclusion doubles the cooldown
// the row already records, capped at the maximum), and a lowered limit
// excludes no one until their next failure. A
// released row keeps its counts ([store.ExclusionStore.ReleaseJobExclusions]),
// so it still counts toward its worker's quarantine. Each job whose release
// freed anything has its queue woken, so a parked lease request sees the
// work. Queues and farms are read once per pass. With no job holding an
// exclusion the pass is one query, and a job whose policy still supports
// every exclusion it holds is not written.
func (s *Scheduler) reconcileExclusions(ctx context.Context) {
	if s.deposed() {
		return
	}
	jobs, err := s.store.ListJobsWithExclusions(ctx)
	if err != nil {
		s.warnUnlessStopped(ctx, err, "scheduler: list jobs with worker exclusions failed")
		return
	}
	if len(jobs) == 0 {
		return
	}
	policies := s.newPolicyReader()
	for _, x := range jobs {
		if s.deposed() || ctx.Err() != nil {
			return
		}
		job := x.Job
		policy, err := policies.policy(ctx, job)
		if err != nil {
			s.warnUnlessStopped(ctx, err, "scheduler: resolve retry policy for exclusion release failed",
				slog.String("job_id", job.ID))
			continue
		}
		if policy.WorkerFailureLimit > 0 && x.MinFailures >= policy.WorkerFailureLimit {
			continue // the policy still supports every exclusion of the job
		}
		released, err := s.store.ReleaseJobExclusions(ctx, job.ID, policy.WorkerFailureLimit)
		if err != nil {
			s.warnUnlessStopped(ctx, err, "scheduler: release worker exclusions failed", slog.String("job_id", job.ID))
			continue
		}
		if released == 0 {
			continue
		}
		s.logger.InfoContext(ctx, "scheduler: released worker exclusions after a policy change",
			slog.String("job_id", job.ID), slog.Int("released", released),
			slog.Int("worker_failure_limit", policy.WorkerFailureLimit))
		s.wakeRequeued(job.QueueID, job.FarmID, "", "")
	}
}
