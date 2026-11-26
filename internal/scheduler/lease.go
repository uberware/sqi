// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// lease.go implements worker-requested task leasing: a worker asks for work,
// the scheduler selects a priority-ordered batch of ready tasks the worker is
// eligible for that fits its free CPU cores, atomically leases them, and returns
// the assignment payloads.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
)

// leaseRequest is the worker's work-lease request payload.
type leaseRequest struct {
	WorkerID string `json:"worker_id"`
	// InstanceID is the requesting worker process's instance ID, the one it
	// sends in its registration. Empty from a worker that sends
	// none. See [Scheduler.leaseFromUnregisteredInstance].
	InstanceID string `json:"instance_id,omitempty"`
}

// leaseReply is the server's batch response. Assignments holds marshaled
// protocol.AssignMsg payloads (json.RawMessage) so the worker can decode each.
type leaseReply struct {
	Assignments []json.RawMessage `json:"assignments"`
}

// handleLeaseRequest decodes a lease request, leases a fitting batch, and on an
// empty result parks the request in the waiter registry until new work appears
// or leaseHoldTimeout elapses, then replies once more.
//
// A lease fenced part way through a batch (see fence.go) stops the batch: the
// reply carries the tasks leased before it, which are committed and must reach
// the worker, and the request does not park. A scheduler already fenced leases
// nothing and answers after leaseRefusalDelay, so the worker's lease loop does
// not spin against it.
//
// workerID is the identity carried by the request's subject; queueID is the
// queue the worker asked about.
func (s *Scheduler) handleLeaseRequest(workerID, queueID string, data []byte) []byte {
	ctx := s.ctx
	if s.deposed() {
		return s.refuseLeaseAfterDelay(ctx)
	}
	var req leaseRequest
	if err := json.Unmarshal(data, &req); err != nil || req.WorkerID == "" {
		// Two cases, both refused the same way: a body this server cannot
		// decode, and one that decodes but carries no identity to check
		// against the subject. Neither has anything to authorize, so the
		// subject ID is all there is to log. The level is Debug because an
		// unauthenticated broker lets anything publish here, and a warn would
		// let it flood the log.
		s.logger.DebugContext(
			ctx, "scheduler: malformed lease request",
			slog.String("subject_worker_id", workerID),
		)
		return marshalLeaseReply(nil)
	}

	// The subject is authoritative. A payload that names a different worker
	// is either a stale client or an attempt to have tasks assigned to
	// another worker while this connection receives the job code. An empty
	// req.WorkerID has already returned above.
	if req.WorkerID != workerID {
		s.logger.WarnContext(
			ctx, "scheduler: lease request whose payload identity differs from its subject — refusing",
			slog.String("subject_worker_id", workerID),
			slog.String("payload_worker_id", req.WorkerID),
		)
		return marshalLeaseReply(nil)
	}

	// Taken before the worker read that decides whether to hold the request,
	// so an enable that lands between the read and the hold still ends it.
	enabled := s.disabledWaiters.ticket(workerID)
	worker, err := s.store.GetWorker(ctx, workerID)
	if err != nil {
		return marshalLeaseReply(nil)
	}
	// A disabled worker drains: it finishes the tasks it holds and is leased
	// nothing new (docs/api.md). A disable that lands between this check and
	// the lease can still let one batch through, which is the documented drain.
	// A capacity-group member that is retiring or asleep is held the same way:
	// it keeps asking until its machine suspends, and LeaseTask, the
	// authoritative check, would refuse it anyway. Neither refusal is answered
	// at once: see holdDisabledLease and refuseLeaseAfterDelay. A worker that
	// may not take new work is refused without the instance-mismatch check or
	// its Debug log. A worker whose credential was revoked is held the same
	// way ([Scheduler.NoteWorkerRevoked]).
	if !worker.MayTakeNewWork() || s.workerRevoked(workerID) {
		return marshalLeaseReply(s.holdDisabledLease(ctx, workerID, req.InstanceID, enabled))
	}
	if s.leaseFromUnregisteredInstance(ctx, worker, req.InstanceID) {
		return s.refuseLeaseAfterDelay(ctx)
	}
	s.instanceRefusals.Delete(instanceRefusalKey{workerID, req.InstanceID})

	// Taken before selection reads the ready tasks, so a submission that
	// commits after that read and wakes the queue before the park below is not
	// slept through for the whole hold.
	woken := s.waiters.ticket(queueID)
	batch, err := s.selectLeaseBatchLocked(ctx, worker)
	if err != nil {
		// A store error part way through a batch still delivers what was leased
		// before it: those tasks are committed as assigned, and dropping them
		// would strand them until the assigned-task timeout.
		if !s.stopIfFenced(ctx, err) {
			s.logLeaseSelectionFailure(ctx, workerID, len(batch), err)
		}
		return marshalLeaseReply(batch)
	}
	if len(batch) > 0 {
		return marshalLeaseReply(batch)
	}

	// Park until work appears or the hold elapses, then try once more. The park
	// happens outside the per-worker lock; only the selection is serialized, so
	// a re-woken request reads the up-to-date committed cores.
	s.logger.DebugContext(ctx, "scheduler: no work for the lease request; parking it",
		slog.String("worker_id", workerID), slog.String("queue_id", queueID),
		slog.Duration("hold", s.leaseHoldTimeout))
	if s.waiters.waitSince(ctx, queueID, woken, s.leaseHoldTimeout) {
		return marshalLeaseReply(s.leaseAfterPark(ctx, workerID, req.InstanceID))
	}
	return marshalLeaseReply(nil)
}

// holdDisabledLease answers the lease request of a worker that may not take
// new work ([store.Worker.MayTakeNewWork]): one disabled, or a capacity-group
// member that is retiring or asleep. A worker re-requests as soon as a reply
// arrives and can stay that way for days, so the request is parked for
// leaseHoldTimeout, as an idle worker's is, rather than refused at once (which
// would spin its lease loop) or after a short delay (which would still have it
// ask about once a second per queue for as long as it stays so).
// [Scheduler.WakeWorker], called when the worker is enabled or registers awake
// again, ends the park early, and the request then makes the one retry a
// parked request makes, which leases work only if the worker may take it by
// then. It holds no lock while parked. enabled is the wake ticket taken before
// the worker read that found it unable to take work.
func (s *Scheduler) holdDisabledLease(ctx context.Context, workerID, instanceID string, enabled waitTicket) [][]byte {
	if s.disabledWaiters.waitSince(ctx, workerID, enabled, s.leaseHoldTimeout) {
		return s.leaseAfterPark(ctx, workerID, instanceID)
	}
	return nil
}

// refuseLeaseAfterDelay answers a lease request from a worker process whose
// registration has not landed: an empty batch, held for leaseRefusalDelay (or
// until ctx ends). The worker re-requests as soon as a reply arrives, so an
// immediate answer would spin its lease loop for as long as the registration
// takes. It holds no lock and touches nothing; each request runs on its own
// goroutine and a worker keeps one request outstanding per queue, so a process
// holds at most one of these per queue.
func (s *Scheduler) refuseLeaseAfterDelay(ctx context.Context) []byte {
	t := time.NewTimer(s.leaseRefusalDelay)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
	return marshalLeaseReply(nil)
}

// leaseAfterPark is the one retry a parked lease request makes once woken: it
// re-reads the worker and, unless the worker may no longer take new work
// ([store.Worker.MayTakeNewWork]), was taken offline, had its credential
// revoked ([Scheduler.NoteWorkerRevoked]), or re-registered from another
// process while the request was parked, selects a batch. A failure to
// read the worker is an empty batch; a failure part way through selection
// returns the tasks already leased, which must reach the worker (see
// [Scheduler.selectLeaseBatch]).
//
// The offline check is here and not at the front of the handler. A worker
// that went offline while its request was parked (a graceful deregister, or
// the heartbeat sweep) has usually gone, and a task leased to it would wait in
// a dead inbox until the stale-assignment reaper took it back. At the front, a
// live worker the sweep took offline would be refused until its re-registration
// lands, and for good if the reregister request never reached it; here it is
// refused once and its next request is served (the offline-worker known gap in
// docs/architecture.md).
func (s *Scheduler) leaseAfterPark(ctx context.Context, workerID, instanceID string) [][]byte {
	if s.deposed() {
		return nil // fenced while parked: lease nothing
	}
	w, err := s.store.GetWorker(ctx, workerID)
	if err != nil || !w.MayTakeNewWork() || w.Status == store.WorkerStatusOffline ||
		s.workerRevoked(workerID) || s.leaseFromUnregisteredInstance(ctx, w, instanceID) {
		return nil
	}
	batch, err := s.selectLeaseBatchLocked(ctx, w)
	if err != nil && !s.stopIfFenced(ctx, err) {
		s.logLeaseSelectionFailure(ctx, workerID, len(batch), err)
	}
	return batch
}

// logLeaseSelectionFailure records a store error during lease selection and how
// many tasks leased before it are still delivered.
func (s *Scheduler) logLeaseSelectionFailure(ctx context.Context, workerID string, delivered int, err error) {
	s.logger.WarnContext(
		ctx, "scheduler: lease selection failed",
		slog.String("worker_id", workerID),
		slog.Int("delivered", delivered),
		slog.Any("error", err),
	)
}

// leaseFromUnregisteredInstance reports whether a lease request comes from a
// worker process other than the one whose registration the store last applied:
// both instance IDs are known and they differ. Such a request gets an empty
// batch, without parking and without touching a task. The common case is a
// restarted worker that asks for work before the server has consumed its new
// registration (the register message goes through JetStream asynchronously,
// the lease is core-NATS request/reply); a task leased to it then would match
// the registration's restart reclaim, which goes by worker ID, and be handed
// back to ready while this process runs it. Its next request, after the
// registration lands, is served. The refusal at the front of the handler is
// held for leaseRefusalDelay (see [Scheduler.refuseLeaseAfterDelay]); the one
// after a park is not, since the park already waited. An empty ID on either
// side (a worker that sends none, or a row no ID-sending process has
// registered yet) proves nothing, and the request is served.
func (s *Scheduler) leaseFromUnregisteredInstance(ctx context.Context, w store.Worker, instanceID string) bool {
	if w.InstanceID == "" || instanceID == "" || w.InstanceID == instanceID {
		return false
	}
	// Debug: a restarted worker asks once per queue until its registration
	// lands, and an unauthenticated broker lets anything publish here.
	s.logger.DebugContext(
		ctx, "scheduler: lease request from a worker process whose registration has not landed — no work",
		slog.String("worker_id", w.ID),
		slog.String("registered_instance_id", w.InstanceID),
		slog.String("request_instance_id", instanceID),
	)
	s.noteInstanceRefusal(ctx, w, instanceID)
	return true
}

// instanceRefusalKey names one worker process: a worker ID and the instance ID
// its lease requests carry.
type instanceRefusalKey struct{ workerID, instanceID string }

// instanceRefusal is one worker process's run of refused lease requests.
type instanceRefusal struct {
	mu       sync.Mutex
	count    int
	lastWarn time.Time
}

// noteInstanceRefusal counts one more refusal of a lease request from the
// worker process instanceID and, once that process has been refused
// instanceRefusalWarnAfter times in a row, logs a Warn, at most once per
// instanceRefusalWarnEvery while it goes on. A restarted process is refused
// only until its registration lands, which the Debug line in
// [Scheduler.leaseFromUnregisteredInstance] covers. Refusals that go on mean
// the worker gets no work until something changes: its registration was lost
// (a store error on every redelivery, or the message aged out of the stream),
// or a second live process registered under the same worker ID. Counting per
// process rather than per worker keeps the second case visible while the other
// process is served. The warning is rate-limited, and only a worker the store
// knows reaches it, so an unauthenticated broker cannot flood the log.
func (s *Scheduler) noteInstanceRefusal(ctx context.Context, w store.Worker, instanceID string) {
	v, _ := s.instanceRefusals.LoadOrStore(instanceRefusalKey{w.ID, instanceID}, &instanceRefusal{})
	r := v.(*instanceRefusal) //nolint:errcheck,forcetypeassert // value type is always *instanceRefusal
	r.mu.Lock()
	r.count++
	refused := r.count
	warn := refused >= s.instanceRefusalWarnAfter && time.Since(r.lastWarn) >= s.instanceRefusalWarnEvery
	if warn {
		r.lastWarn = time.Now()
	}
	r.mu.Unlock()
	if !warn {
		return
	}
	s.logger.WarnContext(
		ctx, "scheduler: a worker process keeps asking for work before its registration has landed — no work until it does; "+
			"its registration may have been lost (restart the worker) or another live process may share this worker ID",
		slog.String("worker_id", w.ID),
		slog.String("registered_instance_id", w.InstanceID),
		slog.String("request_instance_id", instanceID),
		slog.Int("refused_in_a_row", refused),
	)
}

// selectLeaseBatchLocked runs selectLeaseBatch while holding the per-worker
// lease lock so concurrent requests for the same worker select one-at-a-time
// (the loser then reads the committed cores the winner already claimed).
// Requests for different workers proceed in parallel.
func (s *Scheduler) selectLeaseBatchLocked(ctx context.Context, worker store.Worker) ([][]byte, error) {
	mu := s.workerLeaseLock(worker.ID)
	mu.Lock()
	defer mu.Unlock()
	return s.selectLeaseBatch(ctx, worker)
}

// workerLeaseLock returns the per-worker mutex for lease selection, creating it
// on first use.
func (s *Scheduler) workerLeaseLock(workerID string) *sync.Mutex {
	mu, _ := s.leaseLocks.LoadOrStore(workerID, &sync.Mutex{})
	return mu.(*sync.Mutex) //nolint:errcheck,forcetypeassert // value type is always *sync.Mutex
}

func marshalLeaseReply(batch [][]byte) []byte {
	reply := leaseReply{Assignments: make([]json.RawMessage, 0, len(batch))}
	for _, b := range batch {
		reply.Assignments = append(reply.Assignments, json.RawMessage(b))
	}
	out, _ := json.Marshal(reply) //nolint:errcheck // leaseReply always marshals
	return out
}

// leaseGateData holds the records fetched by leaseGatesPass for use by the
// caller after all gates have passed.
type leaseGateData struct {
	job          store.Job
	step         store.Step
	queue        store.Queue
	pools        map[string]store.UsagePool
	activeCounts map[string]int
}

// selectLeaseBatch leases as many ready tasks to worker as fit its free cores,
// in the store's priority order (first-fit, skip-and-continue). Each leased task
// is transitioned ready->assigned, given an open attempt, and has its usage-pool
// claims held; the returned slice holds the marshaled AssignMsg payloads.
//
// On a store error it returns the assignments already leased together with the
// error: those tasks are committed as assigned, so they must reach the worker.
// A task whose assignment cannot be built is skipped for this worker when the
// failure is the worker's (no root for its compute location), is leased and
// settled as a failed attempt by [Scheduler.handleUndeliverableLease] when it
// is the job's, and in both cases the walk continues past it; a store read
// failure stops the walk with nothing leased.
func (s *Scheduler) selectLeaseBatch(ctx context.Context, worker store.Worker) ([][]byte, error) {
	full := worker.CPUCount
	if full <= 0 {
		full = 1 // a worker advertising no cores can still run one undeclared task
	}
	committed, err := s.store.CommittedCores(ctx, worker.ID, full)
	if err != nil {
		return nil, fmt.Errorf("lease: committed cores for %s: %w", worker.ID, err)
	}
	free := full - committed
	if free <= 0 {
		return nil, nil
	}

	// Scope the list to the worker's queues and farm before the batch size
	// cuts it, or higher-priority work it cannot take fills the batch. A
	// scheduler bound to one farm keeps that farm; the matcher refuses a worker
	// bound to another.
	farmID := s.cfg.FarmID
	if farmID == "" {
		farmID = worker.FarmID
	}
	candidates, err := s.store.ListReadyTasks(ctx, farmID, worker.QueueIDs, time.Now().UTC(), s.cfg.AssignBatchSize)
	if err != nil {
		return nil, fmt.Errorf("lease: list ready tasks: %w", err)
	}

	// This worker's EXPR shortfall depends only on the worker and this
	// server's configuration, so it is computed once for the whole batch.
	exprShortfall := s.workerExprShortfall(worker)

	locs := newStorageLocations(s.store)
	var batch [][]byte
	for _, task := range candidates {
		if free <= 0 {
			break
		}
		payload, cost, ok, err := s.tryLeaseTask(ctx, task, worker, free, exprShortfall, locs)
		if err != nil {
			return batch, err
		}
		if !ok {
			continue // ineligible, didn't fit, lost the race, or policy/usage blocked
		}
		batch = append(batch, payload)
		free -= cost
	}
	return batch, nil
}

// leaseGatesPass performs capability, policy, and usage-pool gate checks for
// a candidate task/worker pair. Returns (data, true, nil) when all gates pass;
// (data, false, nil) when any gate blocks (skip silently); (data, false, err)
// on unexpected store failure.
func (s *Scheduler) leaseGatesPass(
	ctx context.Context,
	task store.Task,
	worker store.Worker,
	exprShortfall string,
) (leaseGateData, bool, error) {
	var d leaseGateData

	job, err := s.store.GetJob(ctx, task.JobID)
	if err != nil {
		return d, false, fmt.Errorf("lease: get job %s: %w", task.JobID, err)
	}
	d.job = job

	if job.Status == store.JobStatusPaused || job.Status.IsTerminal() {
		return d, false, nil // paused/terminal job: skip (defends the ready-list→lease window)
	}

	// Cross-binary EXPR limits: an EXPR job is never handed to a worker whose
	// advertised caps are tighter than the ones this template was accepted
	// under. Skipping leaves the task ready for a capable worker; if none
	// exists, the unschedulable sweep writes the same reason onto the task, but
	// only while that sweep is enabled (Config.UnschedulableGrace > 0; with it
	// off, such a task waits with nothing written on it). See exprcaps.go for
	// why this is a skip and not a submit-time rejection. Worker-enforced
	// extensions (SQI_LOG_CHECKS) are gated the same way: a job declaring one
	// never goes to a worker that did not advertise enforcing it (extcaps.go).
	if workerCompatBlock(exprShortfall, worker, job) != "" {
		return d, false, nil
	}

	step, err := s.store.GetStep(ctx, task.StepID)
	if err != nil {
		return d, false, fmt.Errorf("lease: get step %s: %w", task.StepID, err)
	}
	d.step = step

	queue, err := s.store.GetQueue(ctx, job.QueueID)
	if err != nil {
		return d, false, fmt.Errorf("lease: get queue %s: %w", job.QueueID, err)
	}
	d.queue = queue

	farm, err := s.store.GetFarm(ctx, job.FarmID)
	if err != nil {
		return d, false, fmt.Errorf("lease: get farm %s: %w", job.FarmID, err)
	}

	policyErr := policyGate(ctx, s.store, job, queue, farm)
	if policyErr != nil {
		if errors.Is(policyErr, errPolicyBlocked) {
			return d, false, nil // errPolicyBlocked is a skip signal, not a caller error
		}
		return d, false, policyErr // genuine store error → propagate
	}

	pools, activeCounts, err := s.buildUsageContext(ctx, step)
	if err != nil {
		return d, false, fmt.Errorf("lease: usage context: %w", err)
	}
	d.pools = pools
	d.activeCounts = activeCounts

	if !WorkerEligible(worker, job, step, pools, activeCounts) {
		return d, false, nil
	}
	return d, true, nil
}

// tryLeaseTask attempts to lease one task to worker if it is eligible and fits
// free cores. Returns (payload, coreCost, true, nil) on success; (nil, 0, false,
// nil) when skipped, including when the lease transaction refuses it because a
// parallel lease changed the picture after the gates passed; a non-nil error only
// on an unexpected store failure.
func (s *Scheduler) tryLeaseTask(
	ctx context.Context,
	task store.Task,
	worker store.Worker,
	free int,
	exprShortfall string,
	locs *storageLocations,
) (payload []byte, cost int, ok bool, err error) {
	// Log when a task's declared core requirement exceeds the worker's total
	// capacity: it can never run here regardless of current load. This does
	// not change scheduling.
	if task.RequiredCores != nil && *task.RequiredCores > worker.CPUCount {
		s.logger.InfoContext(ctx, "scheduler: task may be unschedulable on this worker",
			slog.String("task_id", task.ID),
			slog.Int("required_cores", *task.RequiredCores),
			slog.Int("worker_cores", worker.CPUCount))
	}
	cost = fullMachineCost(task, worker)
	if cost > free {
		return nil, 0, false, nil
	}

	gd, pass, err := s.leaseGatesPass(ctx, task, worker, exprShortfall)
	if err != nil {
		return nil, 0, false, err
	}
	if !pass {
		return nil, 0, false, nil
	}

	// The assignment is built before the lease, so a failure commits nothing
	// unless it is one the task should be charged for (see
	// classifyAssignFailure).
	msg, buildErr := buildAssignMsg(ctx, task, worker, gd.job, gd.step, gd.queue, locs)
	if buildErr != nil {
		switch classifyAssignFailure(buildErr) {
		case assignSkipWorker:
			s.logger.DebugContext(ctx, "scheduler: task's assignment cannot be built for this worker — leaving it for another",
				slog.String("task_id", task.ID), slog.String("worker_id", worker.ID), slog.Any("error", buildErr))
			return nil, 0, false, nil
		case assignStoreFailure:
			return nil, 0, false, fmt.Errorf("lease: build payload for %s: %w", task.ID, buildErr)
		case assignFailsTask:
			// Leased below, then failed through handleUndeliverableLease.
		}
	}

	// The gates above are cheap early filters over values read a moment ago.
	// This call is the decision: one transaction leases the task, re-checks the
	// queue, farm and pool caps against their current values, and writes the
	// attempt and its claims (invariants I3 and I5). Every outcome other than
	// Leased writes nothing, so there is nothing to revert and the task simply
	// stays ready (or is no longer ours) for the next lease request.
	//
	// A worker read online must still be online, and still exist, when the
	// lease commits. A deregister or a deletion can land between that read and
	// this write: a preempted worker's own shutdown reports return its tasks
	// to ready and wake its parked request just before its deregister arrives,
	// and the task would otherwise be assigned to a worker that has left. A
	// worker read offline is still served (see "Known gaps" in
	// docs/architecture.md), so a live worker the sweep wrongly took offline is
	// refused at most once.
	now := time.Now().UTC()
	res, err := s.store.LeaseTask(ctx, store.LeaseRequest{
		TaskID:        task.ID,
		WorkerID:      worker.ID,
		AttemptID:     uuid.NewString(),
		Now:           now,
		Claims:        buildUsageClaims(gd.step, gd.pools),
		RequireOnline: worker.Status == store.WorkerStatusOnline,
	})
	if err != nil {
		return nil, 0, false, fmt.Errorf("lease: lease task %s: %w", task.ID, err)
	}
	if res.Outcome != store.LeaseLeased {
		s.logLeaseRefused(ctx, task.ID, res)
		return nil, 0, false, nil // skip, do not propagate: a lost race is not an error
	}
	attempt := res.Attempt
	// The scheduler already knows both fields the log-ingest path needs, so
	// the cache is filled here and the first log chunk needs no store read.
	s.attemptCache.put(attempt.ID, attempt.WorkerID, attempt.TaskID)

	if buildErr != nil {
		// The lease committed only so the failure has an attempt to be
		// charged to: settle it as a failed attempt and go on to the next task.
		if err := s.handleUndeliverableLease(ctx, attempt, task, buildErr); err != nil {
			return nil, 0, false, fmt.Errorf("lease: fail undeliverable task %s: %w", task.ID, err)
		}
		return nil, 0, false, nil
	}
	payload, err = marshalAssignMsg(msg, attempt.ID, now)
	if err != nil {
		return nil, 0, false, fmt.Errorf("lease: marshal payload for %s: %w", task.ID, err)
	}
	return payload, cost, true, nil
}

// logLeaseRefused records why [store.TaskStore.LeaseTask] did not lease a task.
// Every refusal is a skip, never an error: another lease took the task or it
// stopped being leasable (LeaseLost), or a cap filled between the gates and the
// lease (LeaseQueueFull, LeaseFarmFull, LeasePoolFull). Only a full usage pool is
// logged, because a pool name is the one thing an operator can act on; the
// policy gate and a lost race are silent.
func (s *Scheduler) logLeaseRefused(ctx context.Context, taskID string, res store.LeaseResult) {
	if res.Outcome != store.LeasePoolFull {
		return
	}
	s.logger.DebugContext(
		ctx, "scheduler: usage pool at capacity — deferring assignment",
		slog.String("task_id", taskID),
		slog.String("pool", res.FullPool),
	)
}

// fullMachineCost returns a task's effective CPU cost for worker: its declared
// required_cores, or the worker's full CPUCount when undeclared.
func fullMachineCost(task store.Task, worker store.Worker) int {
	if task.RequiredCores != nil {
		return max(*task.RequiredCores, 1)
	}
	return coresCost(0, worker)
}

// coresCost is fullMachineCost for a declared reservation: requiredCores, or
// the worker's full CPUCount when it is 0 (undeclared). A reservation below 1,
// or an undeclared one on a worker reporting no cores, costs 1.
func coresCost(requiredCores int, worker store.Worker) int {
	if requiredCores == 0 && worker.CPUCount > 0 {
		return worker.CPUCount
	}
	return max(requiredCores, 1)
}

// NoteWorkerRevoked records that workerID's broker credential was revoked, so
// the worker is leased nothing from now on: neither a request it parked before
// the revoke, which would otherwise be served once work arrived although the
// revoke disconnected the worker, nor a new one from a connection the broker
// cannot close (an external broker with no system credential keeps it until
// its user JWT expires). The record lives in this process; it ends when the
// worker registers with an active credential, which only a worker enrolled
// again can do. With broker authentication off it records nothing: there is
// no connection to revoke and no credential a registration could confirm.
func (s *Scheduler) NoteWorkerRevoked(workerID string) {
	if !s.cfg.NATSAuthEnabled {
		return
	}
	s.revokedWorkers.Store(workerID, struct{}{})
	s.logger.InfoContext(s.ctx, "scheduler: worker credential revoked; it is leased no work until it enrolls again",
		slog.String("worker_id", workerID))
}

// workerRevoked reports whether workerID's credential was revoked through this
// server and the worker has not registered with an active credential since.
func (s *Scheduler) workerRevoked(workerID string) bool {
	_, ok := s.revokedWorkers.Load(workerID)
	return ok
}
