// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// failure.go implements the auto-retry fork for worker-reported task failures.
//
// A "failed" TaskStatusMsg does not route straight to handleTaskTerminal.
// handleTaskFailed resolves the effective retry policy (job -> queue
// -> farm -> server default, via ResolveRetryPolicy/RetryDefaults) and records
// the genuine failure, then picks one of the first three outcomes below; a
// shutdown report takes the fourth and records no failure:
//
//   - RETRY: the task's failed_attempts is still below its policy ceiling and
//     the job has not hit its failure limit — the attempt is closed as failed
//     (usage-pool claims are released inside RecordTaskFailure's transaction),
//     and the task is re-queued to [store.TaskStatusReady] with a backoff
//     RetryAfter. It does not go through handleTaskTerminal /
//     checkStepCompletion, since the step is not done: the task must stay
//     eligible for re-lease.
//   - PARKED: the job's cumulative failure count reached its FailureLimit —
//     the job is parked (paused) first, then the tripping task still goes
//     terminal-failed so the step/job completion cascade runs and the job
//     settles instead of hanging half-running.
//   - EXHAUSTED: failed_attempts reached MaxAttempts with no failure limit in
//     play — the task goes terminal-failed via handleTaskTerminal.
//   - HAND-BACK: a report the worker flags as a hand-back
//     (TaskStatusMsg.HandBack: MessageWorkerShutdown or MessageWorkerUnhealthy)
//     is a reclaim, not a failure (handleTaskShutdown). The Message alone never
//     makes one, since a task can print any failure reason.
//
// A genuine failure is also counted toward the job's exclusion of the worker
// that reported it, in RecordTaskFailure's transaction, and a retry avoids
// that worker for a cooldown.
//
// A failure the worker reports as its own fault (TaskStatusMsg.Fault) forks
// off first (tryWorkerFault): it uses up no attempt and the task is ready
// again at once, until a second worker has reported one for the job, when the
// job is taken to be at fault and the failure is handled as above.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// handleTaskFailed applies retry policy to a worker-reported task failure.
// It increments the genuine-failure counters, resolves the effective policy,
// and either re-queues the task (backoff) or lets it go terminal-failed —
// parking the job first if its failure limit is reached.
func (s *Scheduler) handleTaskFailed(ctx context.Context, attempt store.TaskAttempt, m protocol.TaskStatusMsg, at time.Time) error {
	if m.IsHandBack() {
		return s.handleTaskShutdown(ctx, attempt, m)
	}
	task, job, policy, err := s.failurePolicy(ctx, m.TaskID)
	if err != nil {
		return err
	}
	workerFault, reclassified := m.Fault == protocol.FaultWorker, false
	if workerFault {
		var done bool
		if m, reclassified, done, err = s.tryWorkerFault(ctx, attempt, m, task, job, policy, at); done || err != nil {
			return err
		}
	}

	// workerFault here is a worker fault charged to the job (reclassified): a
	// free fault was handled above. The count records it as a worker fault.
	res, err := s.store.RecordTaskFailure(ctx, attempt.ID, m.TaskID, m.ExitCode, m.SessionID, m.Message,
		workerFault, exclusionPolicy(policy), at)
	if err != nil {
		// The write may have committed an exclusion that no redelivery will
		// report (a redelivery is not the first close).
		s.probeTimes.forget(attempt.WorkerID)
		return err
	}
	// RecordTaskFailure closes the attempt as failed whether or not this is
	// the message that first closed it, so it can never receive another log
	// chunk from here on — evict unconditionally, same as handleTaskTerminal.
	s.attemptCache.evict(attempt.ID)

	s.countStall(res.FirstClose, job, m)

	proceed, err := s.countFirstClose(ctx, res, job, attempt, reclassified, m)
	if err != nil {
		return err
	}
	if !proceed {
		// The attempt is closed (by this report or by whatever closed it
		// first, such as a cancel) and its cores are free, but nothing below
		// wakes the worker: its parked request may be marked busy, which no
		// other wake reaches.
		s.handOffQueue(job.QueueID, job.FarmID, attempt.WorkerID, handoffTerminal)
		return nil
	}

	parked := policy.FailureLimit > 0 && res.JobFailed >= policy.FailureLimit

	if !parked && res.TaskFailed < policy.MaxAttempts {
		return s.retryTaskAfterFailure(ctx, task, job, attempt.WorkerID, m, policy, res.TaskFailed)
	}

	if parked {
		if err := s.parkJobAtFailureLimit(ctx, task.JobID, job.QueueID, policy.FailureLimit); err != nil {
			return err
		}
	}

	// EXHAUSTED or PARKED: finish as a terminal failure (cascades to step/job).
	return s.handleTaskTerminal(ctx, attempt, m, store.TaskStatusFailed, store.AttemptStatusFailed, at)
}

// countStall counts a stalled failure in sqi_scheduler_task_stalls_total. Only
// the report that first closed the attempt counts, so a redelivery cannot. A
// failure reclassified from a worker fault still counts: the process was
// killed for stalling either way.
func (s *Scheduler) countStall(firstClose bool, job store.Job, m protocol.TaskStatusMsg) {
	if firstClose && m.Stalled {
		s.metrics.SchedulerTasksStalledTotal.WithLabelValues(job.QueueID).Inc()
	}
}

// countFirstClose does what follows RecordTaskFailure. The report that closed
// the attempt counted the failure toward the job's exclusion of the worker in
// the same transaction, so a redelivery cannot count twice and a crash cannot
// lose the count; it reports what the count did (see noteExclusion). Any other
// report arrived for an attempt already terminal: either a crash-recovery
// redelivery (the counters committed but the requeue/park action was lost) or
// a stale report — the attempt was closed by a user cancel or superseded by a
// newer attempt (worker reclaim and re-lease). Acting on a stale report would
// resurrect a canceled/succeeded task or take a re-leased assignment from its
// worker, so it proceeds only when the attempt was closed as failed and is
// still the task's latest.
func (s *Scheduler) countFirstClose(
	ctx context.Context, res store.TaskFailureResult, job store.Job, attempt store.TaskAttempt,
	reclassified bool, m protocol.TaskStatusMsg,
) (proceed bool, err error) {
	if res.FirstClose {
		s.noteExclusion(ctx, job, attempt.WorkerID, res.Exclusion, reclassified, m.Message)
		return true, nil
	}
	proceed, err = s.failureReportStillCurrent(ctx, m.TaskID, attempt.ID)
	if err != nil {
		return false, err
	}
	if !proceed {
		s.logger.InfoContext(ctx, "scheduler: stale failure report — discarding",
			slog.String("task_id", m.TaskID),
			slog.String("attempt_id", attempt.ID))
	}
	return proceed, nil
}

// tryWorkerFault handles a failure the worker reported as its own fault. When
// the job has already drawn worker faults from another worker, this one makes
// two or more: the job, not the machines, is at fault, so reclassified is
// true and the returned message names the count; the caller then charges the
// failure like any other (the exclusion still records it as a worker fault,
// but it is not counted toward quarantine). Otherwise the fault is free: the
// attempt closes failed with no attempt charged, the task returns to ready at
// once, and the failure counts toward the worker's exclusion from the job
// (done is true, nothing else to do). RecordWorkerFault counts the exclusion in
// the transaction that returns the task to ready, so the worker cannot lease
// it again before the exclusion it earned exists.
//
// With exclusion on, the task also avoids the faulting worker for faultHold
// (the retry delay, capped at the exclusion cooldown): any other worker may
// take it at once, and the faulting worker gets it back after the hold. The
// worker's further faults at the job within the hold count as one failure
// toward its exclusion, so a momentary fault (a full disk) on a whole leased
// batch cannot spend both of its strikes within milliseconds.
func (s *Scheduler) tryWorkerFault(
	ctx context.Context, attempt store.TaskAttempt, m protocol.TaskStatusMsg, task store.Task, job store.Job, policy RetryPolicy, at time.Time,
) (_ protocol.TaskStatusMsg, reclassified, done bool, err error) {
	// This count is read outside the job anchor RecordWorkerFault takes, so a
	// worker fault from another worker could commit between the read and the
	// write. That is safe only because task-status ingest is serial (the
	// consumer handles one message at a time; see receiveTracked): no other
	// report is handled until this one is done. Ingesting reports concurrently
	// would need the count read under the anchor.
	others, err := s.store.CountJobFaultWorkers(ctx, job.ID, attempt.WorkerID)
	if err != nil {
		return m, false, false, err
	}
	if others >= 1 {
		m.Message = fmt.Sprintf("%s (reported by %d workers, counted against the job)", m.Message, others+1)
		return m, true, false, nil
	}

	var avoid retryAvoidance
	hold := faultHold(policy)
	if hold > 0 {
		avoid = retryAvoidance{workerID: attempt.WorkerID, until: time.Now().UTC().Add(hold)}
	}
	requeued, firstClose, ex, err := s.store.RecordWorkerFault(ctx, attempt.ID, m.TaskID, m.ExitCode, m.SessionID, m.Message, exclusionPolicy(policy), avoid.until, at)
	if err != nil {
		// As for RecordTaskFailure: the exclusion may have committed.
		s.probeTimes.forget(attempt.WorkerID)
		return m, false, false, err
	}
	s.attemptCache.evict(attempt.ID)
	if firstClose {
		s.noteExclusion(ctx, job, attempt.WorkerID, ex, false, m.Message)
	}
	if !requeued {
		s.logger.InfoContext(ctx, "scheduler: worker fault requeue skipped — task no longer in flight or attempt superseded",
			slog.String("task_id", m.TaskID), slog.String("attempt_id", attempt.ID))
		// The attempt is closed and its cores free; wake the worker's request,
		// which may be parked busy.
		s.handOffQueue(job.QueueID, job.FarmID, attempt.WorkerID, handoffTerminal)
		return m, false, true, nil
	}
	s.logger.InfoContext(ctx, "scheduler: worker fault — task returned to ready, no attempt used",
		slog.String("task_id", m.TaskID), slog.String("worker_id", attempt.WorkerID))
	s.notifyTaskReady(task, time.Now().UTC())
	s.wakeRequeued(job.QueueID, job.FarmID, attempt.WorkerID, attempt.WorkerID)
	if !avoid.until.IsZero() && (ex.Row.ExcludedUntil == nil || !ex.Row.ExcludedUntil.After(avoid.until)) {
		// The faulting worker may be the only one that can take the task: wake
		// a request when its avoidance ends rather than leave it to the sweep.
		// A worker excluded from the job past then stays off it anyway.
		s.scheduleRetryWake(job.QueueID, job.FarmID, avoid, hold)
	}
	return m, false, true, nil
}

// failurePolicy reads the failed task taskID and its job, and resolves the
// job's effective retry policy from the job, its queue and farm, and the
// server defaults.
func (s *Scheduler) failurePolicy(ctx context.Context, taskID string) (store.Task, store.Job, RetryPolicy, error) {
	task, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return store.Task{}, store.Job{}, RetryPolicy{}, err
	}
	job, err := s.store.GetJob(ctx, task.JobID)
	if err != nil {
		return store.Task{}, store.Job{}, RetryPolicy{}, err
	}
	policy, err := s.newPolicyReader().policy(ctx, job)
	if err != nil {
		return store.Task{}, store.Job{}, RetryPolicy{}, err
	}
	return task, job, policy, nil
}

// policyReader resolves jobs' effective retry policies, reading each queue and
// farm once.
type policyReader struct {
	s      *Scheduler
	queues map[string]store.Queue
	farms  map[string]store.Farm
	def    RetryPolicy
}

// newPolicyReader returns a policyReader with empty memos and the server
// defaults as they stand.
func (s *Scheduler) newPolicyReader() *policyReader {
	return &policyReader{s: s, queues: map[string]store.Queue{}, farms: map[string]store.Farm{}, def: s.RetryDefaults()}
}

// policy resolves job's retry policy from the job, its queue and farm, and the
// server defaults.
func (r *policyReader) policy(ctx context.Context, job store.Job) (RetryPolicy, error) {
	queue, ok := r.queues[job.QueueID]
	if !ok {
		var err error
		if queue, err = r.s.store.GetQueue(ctx, job.QueueID); err != nil {
			return RetryPolicy{}, err
		}
		r.queues[job.QueueID] = queue
	}
	farm, ok := r.farms[job.FarmID]
	if !ok {
		var err error
		if farm, err = r.s.store.GetFarm(ctx, job.FarmID); err != nil {
			return RetryPolicy{}, err
		}
		r.farms[job.FarmID] = farm
	}
	return ResolveRetryPolicy(job, queue, farm, r.def), nil
}

// exclusionPolicy is the store policy of job's resolved retry policy.
func exclusionPolicy(policy RetryPolicy) store.ExclusionPolicy {
	return store.ExclusionPolicy{
		Limit:       policy.WorkerFailureLimit,
		Cooldown:    policy.WorkerFailureCooldown,
		MaxCooldown: policy.WorkerFailureMaxCooldown,
		FaultWindow: faultHold(policy),
	}
}

// faultHold is how long a worker fault keeps its task off the faulting worker,
// and the window in which that worker's further faults at the job count as one
// failure toward excluding it: the retry delay, but no longer than an
// exclusion's cooldown, so one fault never keeps a worker off work for longer
// than excluding it would. It is 0, and a fault holds nothing, while exclusion
// is off.
func faultHold(policy RetryPolicy) time.Duration {
	if policy.WorkerFailureLimit <= 0 {
		return 0
	}
	return max(0, min(policy.RetryDelay, policy.WorkerFailureCooldown))
}

// noteExclusion reports what a recorded failure did to the job's exclusion of
// workerID: a new exclusion is logged, counted in
// sqi_scheduler_worker_exclusions_total and, unless reclassified, passed to
// onNewExclusion; a failed probe excluding the worker again is not new.
// reclassified marks a worker fault charged to the job (two workers have
// reported one): the job and not the machine is at fault. Any exclusion it
// holds, new or not, lowers the worker's probe time ([probeTimes]).
func (s *Scheduler) noteExclusion(
	ctx context.Context, job store.Job, workerID string, up store.ExclusionUpdate, reclassified bool, last string,
) {
	// Every exclusion the scheduler writes comes through here, a failed
	// probe's longer one too (not newly excluded), so a lease of the worker
	// cannot skip its probe query past the exclusion's end.
	if up.Row.ExcludedUntil != nil {
		s.probeTimes.lower(workerID, *up.Row.ExcludedUntil)
	}
	if !up.NewlyExcluded {
		return
	}
	attrs := []any{
		slog.String("job_id", job.ID), slog.String("worker_id", workerID),
		slog.Int("failures", up.Row.Failures),
	}
	if up.Row.ExcludedUntil != nil {
		attrs = append(attrs, slog.Time("until", *up.Row.ExcludedUntil))
	}
	s.logger.InfoContext(ctx, "scheduler: worker excluded from job", attrs...)
	s.metrics.WorkerExclusionsTotal.WithLabelValues(job.QueueID).Inc()
	if !reclassified {
		s.onNewExclusion(ctx, job, workerID, last)
	}
}

// handleTaskShutdown applies a hand-back report ("failed" with HandBack
// "worker_shutdown" or "worker_unhealthy") as a reclaim: the task did nothing
// wrong, so it goes back to ready with no retry consumed and no job failure
// counted, exactly as the offline reclaim behind a deregister treats it. The
// attempt records which hand-back it was ([handBackReason]). Whichever of the
// reclaims the server applies first does the work; the other finds the attempt
// closed and does nothing, so both orders end in the same state.
func (s *Scheduler) handleTaskShutdown(ctx context.Context, attempt store.TaskAttempt, m protocol.TaskStatusMsg) error {
	reason := handBackReason(m.HandBack)
	reclaimed, err := s.reclaimAttempt(ctx, attempt.ID, attempt.WorkerID, m.TaskID, reason, time.Now().UTC())
	if err != nil {
		return err
	}
	if !reclaimed {
		s.logger.InfoContext(ctx, "scheduler: hand-back report for an attempt already closed — discarding",
			slog.String("task_id", m.TaskID), slog.String("attempt_id", attempt.ID), slog.String("reason", reason))
		return nil
	}
	s.logger.InfoContext(ctx, "scheduler: task reclaimed from a worker that handed it back",
		slog.String("task_id", m.TaskID), slog.String("worker_id", attempt.WorkerID), slog.String("reason", reason))
	return nil
}

// handBackReason is the attempt message recorded for a hand-back report's
// [protocol.TaskStatusMsg.HandBack]: [store.FailureReasonWorkerUnhealthy] for
// [protocol.MessageWorkerUnhealthy], [store.FailureReasonWorkerShutdown]
// otherwise.
func handBackReason(handBack string) string {
	if handBack == protocol.MessageWorkerUnhealthy {
		return store.FailureReasonWorkerUnhealthy
	}
	return store.FailureReasonWorkerShutdown
}

// reclaimAttempt closes attemptID, workerID's, as failed with reason (a
// [store.FailureReasonWorkerShutdown] or [store.FailureReasonWorkerUnhealthy])
// and hands its task back to ready, then does what every reclaim needs after
// it: evicts the attempt's cached owner (closed either way, by this reclaim or
// meanwhile by a report, a cancel or the offline sweep, so it can receive no
// further log chunk) and notifies the task's return, waking workerID's parked
// request first. reclaimed is false when the attempt was already closed; it stays true
// when only the follow-up read fails.
func (s *Scheduler) reclaimAttempt(
	ctx context.Context, attemptID, workerID, taskID, reason string, now time.Time,
) (reclaimed bool, err error) {
	reclaimed, err = s.store.ReclaimTaskAttempt(ctx, attemptID, taskID, reason, now)
	if err != nil {
		return false, err
	}
	s.attemptCache.evict(attemptID)
	if !reclaimed {
		return false, nil
	}
	task, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return true, fmt.Errorf("read reclaimed task: %w", err)
	}
	s.notifyTaskReclaimed(ctx, task, workerID, now)
	return true, nil
}

// retryTaskAfterFailure re-queues the task with backoff for handleTaskFailed.
// workerID is the worker whose attempt failed.
func (s *Scheduler) retryTaskAfterFailure(
	ctx context.Context,
	task store.Task,
	job store.Job,
	workerID string,
	m protocol.TaskStatusMsg,
	policy RetryPolicy,
	taskFailed int,
) error {
	// RETRY: the attempt was already closed as failed, and its usage claims
	// released, inside RecordTaskFailure's transaction; here we only re-queue
	// with backoff. The row, its event and the backoff use server time, the
	// clock the lease filter and scheduleRetryWake run on, not the time the
	// worker reported.
	//
	// With exclusion on, the task avoids the worker that just failed it until
	// a cooldown after the backoff, so that worker cannot take the retry too.
	now := time.Now().UTC()
	retryAfter := now.Add(policy.RetryDelay)
	var avoidUntil time.Time
	if policy.WorkerFailureLimit > 0 {
		avoidUntil = retryAfter.Add(policy.WorkerFailureCooldown)
	}
	requeued, err := s.store.RequeueTaskForRetry(ctx, m.TaskID, m.AttemptID, retryAfter, avoidUntil, now)
	if err != nil {
		return err
	}
	if !requeued {
		// The task left assigned/running, or a newer lease superseded this
		// attempt (canceled, reclaimed and re-leased, or a redelivery whose
		// first delivery already requeued it) — the store guard declined the
		// transition, so skip the retry side effects too.
		s.logger.InfoContext(ctx, "scheduler: retry requeue skipped — task no longer in flight or attempt superseded",
			slog.String("task_id", m.TaskID),
			slog.String("attempt_id", m.AttemptID))
		// The failed attempt is closed and its cores free; wake the worker's
		// request, which may be parked busy.
		s.handOffQueue(job.QueueID, job.FarmID, workerID, handoffTerminal)
		return nil
	}
	s.metrics.TaskRetriesTotal.WithLabelValues(job.QueueID).Inc()
	s.logger.InfoContext(ctx, "scheduler: task auto-retry scheduled",
		slog.String("task_id", m.TaskID),
		slog.Int("failed_attempts", taskFailed),
		slog.Int("max_attempts", policy.MaxAttempts),
		slog.Duration("retry_delay", policy.RetryDelay))
	s.notifyTaskReady(task, now)
	avoid := retryAvoidance{workerID: workerID, until: avoidUntil}
	if policy.RetryDelay <= 0 {
		s.wakeRequeued(job.QueueID, job.FarmID, workerID, avoid.at(now))
		return nil
	}
	// The task's own wake waits for its backoff; the hand-off for the failing
	// worker's freed cores goes out at once.
	s.handOffQueue(job.QueueID, job.FarmID, workerID, handoffTerminal)
	s.scheduleRetryWake(job.QueueID, job.FarmID, avoid, policy.RetryDelay)
	return nil
}

// retryAvoidance is the worker a requeued task avoids, as
// [store.TaskStore.RequeueTaskForRetry] wrote it, and until when. The zero
// value avoids no one.
type retryAvoidance struct {
	workerID string
	until    time.Time
}

// at returns the worker the task avoids at t, or "" when it avoids no one then
// (the lease walk's filter: avoided while t is before until).
func (a retryAvoidance) at(t time.Time) string {
	if a.workerID == "" || !t.Before(a.until) {
		return ""
	}
	return a.workerID
}

// wakeRequeued sends the two wakes a task requeued by a failure report calls
// for, when it is leasable at once. A retried failure or a worker fault does
// not go through the terminal report's hand-off ([Scheduler.handleTaskTerminal]),
// so both are sent here:
//
//   - a new-work wake for the task, which never wakes skipWorker, the worker
//     the task avoids or that faulted on it ("" for none): that worker could
//     not, or should not, take it, and a walk that cannot see the task would
//     stop the chain;
//   - a hand-off for the cores the failed attempt freed, failingWorker's
//     request first, busy or not: its lease request may be parked busy, which
//     a new-work wake passes over.
//
// The task's wake goes first, so it picks its worker before the freed-cores
// chain, which the failing worker's walk may pass on, can reach that worker.
// That orders only which request each chain wakes, not the walks: the two
// woken requests walk concurrently, and either may lease the task.
func (s *Scheduler) wakeRequeued(queueID, farmID, failingWorker, skipWorker string) {
	s.wakeQueueForTasks(queueID, farmID, "", skipWorker, 1)
	s.handOffQueue(queueID, farmID, failingWorker, handoffTerminal)
}

// parkJobAtFailureLimit transitions job to paused because its cumulative
// failure count reached its resolved FailureLimit. The row and its event use
// server time, not the failing worker's reported time.
func (s *Scheduler) parkJobAtFailureLimit(ctx context.Context, jobID, queueID string, failureLimit int) error {
	reason := fmt.Sprintf("failure limit reached (%d)", failureLimit)
	now := time.Now().UTC()
	if err := s.store.ParkJob(ctx, jobID, reason, now); err != nil {
		return err
	}
	s.metrics.JobsAutoParkedTotal.WithLabelValues(queueID).Inc()
	s.logger.WarnContext(ctx, "scheduler: job auto-parked at failure limit",
		slog.String("job_id", jobID), slog.Int("failure_limit", failureLimit))
	s.announceJob(ctx, jobID, "")
	return nil
}

// failureReportStillCurrent reports whether a "failed" message whose attempt
// was already terminal may still drive retry/park actions: true only when the
// attempt is closed as failed (RecordTaskFailure or the offline-worker sweep
// closed it — not a cancel) and is still the task's latest attempt (no newer
// lease has superseded it). This is the crash-recovery case; everything else
// is a stale report that must be discarded.
func (s *Scheduler) failureReportStillCurrent(ctx context.Context, taskID, attemptID string) (bool, error) {
	cur, err := s.store.GetTaskAttempt(ctx, attemptID)
	if err != nil {
		return false, err
	}
	if cur.Status != store.AttemptStatusFailed {
		return false, nil
	}
	latest, err := s.store.LatestTaskAttempt(ctx, taskID)
	if err != nil {
		return false, err
	}
	return latest.ID == attemptID, nil
}

// scheduleRetryWake wakes one lease request on the task's queue, queueID in
// farmID ([Scheduler.WakeQueueForTasks]), once its backoff delay elapses so a
// parked worker re-leases promptly, never a request of the worker the task
// still avoids then. The heartbeat sweep is the authoritative (restart-safe)
// wake; this AfterFunc is a latency optimization. Timers are tracked in
// retryWakeTimers (each removes itself on fire) so shutdown can stop the
// stragglers instead of leaving them alive past [Run].
func (s *Scheduler) scheduleRetryWake(queueID, farmID string, avoid retryAvoidance, delay time.Duration) {
	if delay <= 0 {
		s.wakeQueueForTasks(queueID, farmID, "", avoid.at(time.Now().UTC()), 1)
		return
	}
	if s.ctx.Err() != nil {
		return // shutting down — the wake would land in a void
	}

	s.retryWakeMu.Lock()
	defer s.retryWakeMu.Unlock()
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		s.retryWakeMu.Lock()
		delete(s.retryWakeTimers, t)
		s.retryWakeMu.Unlock()
		s.wakeQueueForTasks(queueID, farmID, "", avoid.at(time.Now().UTC()), 1)
	})
	s.retryWakeTimers[t] = struct{}{}
}

// stopRetryWakeTimers stops and drops every pending backoff-wake timer.
// Called once during [Run] shutdown, after the worker goroutines drain.
func (s *Scheduler) stopRetryWakeTimers() {
	s.retryWakeMu.Lock()
	defer s.retryWakeMu.Unlock()
	for t := range s.retryWakeTimers {
		t.Stop()
	}
	clear(s.retryWakeTimers)
}
