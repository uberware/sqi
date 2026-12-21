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
	"slices"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// defaultLeaseHoldTimeout is how long a lease request that finds nothing
// parks before replying empty, so the worker asks again.
const defaultLeaseHoldTimeout = 30 * time.Second

// handleLeaseRequest decodes a lease request and leases a fitting batch. A
// request that finds nothing to lease parks in the waiter registry for up to
// leaseHoldTimeout, and each time it is woken walks again:
//
//   - A walk that leases tasks replies with them.
//   - A walk that finds nothing parks the request again, at the tail, for what
//     is left of its hold, marked busy when the worker had no free cores. A
//     request whose hold has run out replies empty.
//   - A request woken by a hand-off passes it on to as many more waiters as its
//     walk's verdict calls for ([Scheduler.passHandoff]).
//
// A lease fenced part way through a batch (see fence.go) stops the batch: the
// reply carries the tasks leased before it, which are committed and must reach
// the worker, and the request does not park. A walk that fails replies with
// what it leased, which may be nothing. A scheduler already fenced leases
// nothing and answers after leaseRefusalDelay, so the worker's lease loop does
// not spin against it. A request from a worker the store does not hold or
// cannot read is answered the same way.
//
// Some of those refusals say why, in [protocol.LeaseReply.Refusal], so the
// worker can act on it:
//
//   - [protocol.LeaseRefusalProtocolMismatch]: the request carries a protocol
//     version other than this server's. The worker logs both.
//   - [protocol.LeaseRefusalNotRegistered]: the store does not hold the
//     worker, or holds another process's registration whose row the heartbeat
//     sweep has taken offline. The worker registers again: nothing else sends
//     a dropped registration a second time.
//   - [protocol.LeaseRefusalWorkerIDInUse]: another live process holds the
//     worker ID's registration ([Scheduler.instanceRefusalReason]). The
//     worker logs an Error and does not register again.
//
// The others carry no reason. A fenced scheduler is not the one that
// serves the worker, and a store read error says nothing about the worker, so
// re-registering would only add load. A process refused for another
// process's registration before the row shows which case it is in (a restart
// whose registration is still landing looks like that) is told nothing yet.
// Only a process whose registered predecessor has gone offline is told to
// register again, so the lease path never moves a worker ID between two live
// processes (each registration hands the other's running tasks back to
// ready).
//
// workerID is the identity carried by the request's subject; queueID is the
// queue the worker asked about.
func (s *Scheduler) handleLeaseRequest(workerID, queueID string, data []byte) []byte {
	ctx := s.ctx
	if s.deposed() {
		return s.refuseLeaseAfterDelay(ctx, nil)
	}
	var req protocol.LeaseRequest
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
		return marshalLeaseReply(nil, nil)
	}

	if req.ProtocolVersion != "" && req.ProtocolVersion != protocol.ProtocolVersion {
		// Debug: the registration discard already warns once per connect, and
		// this repeats once a second per queue for as long as the worker runs.
		s.logger.DebugContext(
			ctx, "scheduler: lease request on another wire protocol version — refusing",
			slog.String("worker_id", workerID),
			slog.String("request_version", req.ProtocolVersion),
			slog.String("server_version", protocol.ProtocolVersion),
		)
		return s.refuseLeaseAfterDelay(ctx, leaseRefusal(protocol.LeaseRefusalProtocolMismatch))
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
		return marshalLeaseReply(nil, nil)
	}

	// Taken before the worker read that decides whether to hold the request,
	// so an enable that lands between the read and the hold still ends it.
	enabled := s.disabledWaiters.ticket(workerID)
	worker, err := s.store.GetWorker(ctx, workerID)
	if err != nil {
		// A worker whose registration has not reached the store yet, or a
		// store that cannot be read. Either way the worker's lease loop asks
		// again as soon as it is answered, and every ask is another store
		// read, so an immediate answer would spin it. Many workers waiting to
		// register then take the store's connections from the registrations
		// they are waiting for, and those registrations stop landing. Only a
		// worker the store does not hold is told to register again: a read
		// error says nothing about the worker.
		if errors.Is(err, store.ErrNotFound) {
			return s.refuseLeaseAfterDelay(ctx, leaseRefusal(protocol.LeaseRefusalNotRegistered))
		}
		return s.refuseLeaseAfterDelay(ctx, nil)
	}
	if reply, held := s.gateLeaseRequest(ctx, worker, workerID, req.InstanceID, enabled); held {
		return reply
	}

	reqID := s.waiters.newRequestID()
	deadline := time.Now().Add(s.leaseHoldTimeout)
	// Taken before selection reads the worker's cores and the ready tasks, so
	// a submission that commits after that read and wakes the queue, or a
	// finished task whose hand-off names this worker, before the park below is
	// not slept through for the whole hold.
	woken := s.waiters.ticketFor(queueID, workerID)
	batch, v, err := s.selectLeaseBatchVerdict(ctx, worker)
	s.countLeaseWalk(leaseTriggerFresh, v)
	if err != nil {
		// A store error part way through a batch still delivers what was leased
		// before it: those tasks are committed as assigned, and dropping them
		// would strand them until the assigned-task timeout.
		if !s.stopIfFenced(ctx, err) {
			s.logLeaseSelectionFailure(ctx, workerID, len(batch), err)
		}
		return marshalLeaseReply(batch, nil)
	}
	if len(batch) > 0 {
		return marshalLeaseReply(batch, nil)
	}

	// The park happens outside the per-worker lock; only the selection is
	// serialized, so a woken request reads the up-to-date committed cores.
	s.logger.DebugContext(ctx, "scheduler: no work for the lease request; parking it",
		slog.String("worker_id", workerID), slog.String("queue_id", queueID),
		slog.Duration("hold", s.leaseHoldTimeout))
	p := parkSpec{reqID: reqID, key: queueID, workerID: workerID, farmID: s.leaseFarm(worker), busy: v.busy}
	return marshalLeaseReply(s.parkLeaseRequest(ctx, p, woken, deadline, req.InstanceID), nil)
}

// gateLeaseRequest answers a lease request the worker's row says may not be
// served now, and reports whether it did; it returns false for a request to
// serve.
//
// A disabled worker drains: it finishes the tasks it holds and is leased
// nothing new (docs/api.md). A disable that lands between this check and
// the lease can still let one batch through, which is the documented drain.
// A capacity-group member that is retiring or asleep is held the same way:
// it keeps asking until its machine suspends, and LeaseTask, the
// authoritative check, would refuse it anyway. Neither refusal is answered
// at once: see holdDisabledLease and refuseLeaseAfterDelay. A worker that
// may not take new work is refused without the instance-mismatch check,
// unless [Scheduler.offlinePredecessorBlocks] reports its row. A worker
// whose credential was revoked is held the same way
// ([Scheduler.NoteWorkerRevoked]).
func (s *Scheduler) gateLeaseRequest(
	ctx context.Context, worker store.Worker, workerID, instanceID string, enabled waitTicket,
) ([]byte, bool) {
	held := !worker.MayTakeNewWork() || s.workerRevoked(workerID)
	// A process refused for another process's registration on a row the sweep
	// has taken offline is told to register again even if that row may not
	// take new work: its health reason (or sleep) is the dead process's, and
	// only a registration clears it.
	if !held || s.offlinePredecessorBlocks(worker, workerID) {
		if refused, reason := s.leaseFromUnregisteredInstance(ctx, worker, instanceID); refused {
			return s.refuseLeaseAfterDelay(ctx, reason), true
		}
	}
	if held {
		return marshalLeaseReply(s.holdDisabledLease(ctx, workerID, instanceID, enabled), nil), true
	}
	s.instanceRefusals.Delete(instanceRefusalKey{workerID, instanceID})
	return nil, false
}

// Lease walk triggers, the trigger label of [metrics.Metrics.SchedulerLeaseWalks].
const (
	leaseTriggerFresh     = "fresh"
	leaseTriggerBroadcast = "broadcast"
	leaseTriggerHandoff   = "handoff"
	leaseTriggerSweep     = "sweep"
	leaseTriggerNewWork   = "new_work"
)

// parkLeaseRequest parks request p until deadline, walking again each time it
// is woken (see [Scheduler.handleLeaseRequest]), and returns the batch to
// reply with. woken is the ticket taken before the walk that found nothing.
func (s *Scheduler) parkLeaseRequest(
	ctx context.Context, p parkSpec, woken waitTicket, deadline time.Time, instanceID string,
) [][]byte {
	for {
		ok, h := s.waiters.park(ctx, p, woken, time.Until(deadline))
		if !ok {
			return nil
		}
		woken = s.waiters.ticketFor(p.key, p.workerID)
		batch, v, w, walked := s.leaseAfterPark(ctx, p.workerID, instanceID)
		if !walked {
			// Refused before walking: this request learned nothing about the
			// work, so the wake goes to the next waiter.
			if h != nil {
				s.passHandoffOn(h, 1)
			}
			return nil
		}
		if h != nil {
			v = s.chainVerdict(ctx, w, v)
		}
		s.countLeaseWalk(wakeTrigger(h), v)
		if h != nil {
			s.passHandoff(h, w, v)
		}
		if len(batch) > 0 || v.failed || !time.Now().Before(deadline) {
			return batch
		}
		p.busy, p.farmID = v.busy, s.leaseFarm(w)
	}
}

// wakeTrigger is the walk trigger for a request woken by h: a broadcast when
// h is nil, otherwise the event that started h's chain.
func wakeTrigger(h *handoff) string {
	if h == nil {
		return leaseTriggerBroadcast
	}
	switch h.origin() {
	case handoffSweep:
		return leaseTriggerSweep
	case handoffNewWork:
		return leaseTriggerNewWork
	default:
		return leaseTriggerHandoff
	}
}

// passHandoff passes chain h on after worker's walk ended with verdict v: to
// v.handoffs() more waiters, or to one when the verdict would stop the chain
// but does not cover every waiter it could reach
// ([Scheduler.verdictCoversChain]).
func (s *Scheduler) passHandoff(h *handoff, worker store.Worker, v leaseVerdict) {
	n := v.handoffs()
	if n == 0 && !s.verdictCoversChain(worker, h) {
		n = 1
	}
	if n == 0 {
		s.countHandoffs("stopped", 1)
		return
	}
	s.passHandoffOn(h, n)
}

// passHandoffOn wakes up to n more waiters for chain h and counts them.
func (s *Scheduler) passHandoffOn(h *handoff, n int) {
	s.countHandoffs("passed", s.waiters.handOff(h, "", n))
}

// chainVerdict is v, the verdict of worker's walk, made ready to steer chain
// h: a walk that would pass no hand-off on (it did not end full, fail, or skip
// anything for this worker's sake) reads the worker's exclusions, since the
// steps it walked leave out the jobs excluding the worker, so a current
// exclusion means work this worker did not see may be another's. A walk that
// steers no chain skips that read.
func (s *Scheduler) chainVerdict(ctx context.Context, worker store.Worker, v leaseVerdict) leaseVerdict {
	if v.full || v.specific || v.failed || v.busy {
		return v
	}
	v.specific, v.failed = s.workerExcluded(ctx, worker.ID)
	return v
}

// workerExcluded reports whether a job currently excludes workerID, and failed
// when that could not be read.
func (s *Scheduler) workerExcluded(ctx context.Context, workerID string) (excluded, failed bool) {
	rows, err := s.store.ListWorkerExclusions(ctx, workerID)
	if err != nil {
		// Not the walk's error: the batch stands, and a failed verdict still
		// passes a hand-off on.
		s.logger.DebugContext(ctx, "scheduler: lease verdict: list worker exclusions",
			slog.String("worker_id", workerID), slog.Any("error", err))
		return false, true
	}
	now := time.Now()
	for _, r := range rows {
		if r.ExcludedUntil != nil && r.ExcludedUntil.After(now) {
			return true, false
		}
	}
	return false, false
}

// verdictCoversChain reports whether worker's walk read every queue a waiter
// that chain h could still wake may lease from. On a scheduler bound to no
// farm, a walk by a worker of one farm reads only that farm, so it covers the
// chain only when the chain's work is known to be in that farm. A walk by a
// worker with no queues reads every queue of the farm it reads. A walk by a
// queue-affiliated worker covers the chain's own queue key when that queue is
// one of its own, and the wildcard key only when no request h has not woken is
// parked there, since a wildcard request may lease from queues the walk did
// not read.
func (s *Scheduler) verdictCoversChain(worker store.Worker, h *handoff) bool {
	if s.cfg.FarmID == "" && worker.FarmID != "" && worker.FarmID != h.farmID {
		return false
	}
	if len(worker.QueueIDs) == 0 {
		return true
	}
	if !slices.Contains(worker.QueueIDs, h.queue()) {
		return false
	}
	return !s.waiters.hasUnvisited(h, bus.WildcardQueueToken)
}

// countLeaseWalk counts one lease walk by trigger and v's outcome.
func (s *Scheduler) countLeaseWalk(trigger string, v leaseVerdict) {
	s.metrics.SchedulerLeaseWalks.WithLabelValues(trigger, v.outcome()).Inc()
}

// countLeaseOutcome counts one LeaseTask call: by its outcome, or as error
// when it failed. An outcome the scheduler does not know is counted under its
// own value.
func (s *Scheduler) countLeaseOutcome(outcome store.LeaseOutcome, err error) {
	label := string(outcome)
	if err != nil {
		label = "error"
	}
	s.metrics.SchedulerLeaseOutcomes.WithLabelValues(label).Inc()
}

// countLeaseMark counts one lease-mark event (see
// [metrics.Metrics.SchedulerLeaseMarks]).
func (s *Scheduler) countLeaseMark(event string) {
	s.metrics.SchedulerLeaseMarks.WithLabelValues(event).Inc()
}

// countHandoffs adds n to the hand-off counter for event.
func (s *Scheduler) countHandoffs(event string, n int) {
	if n > 0 {
		s.metrics.SchedulerLeaseHandoffs.WithLabelValues(event).Add(float64(n))
	}
}

// holdDisabledLease answers the lease request of a worker that may not take
// new work ([store.Worker.MayTakeNewWork]): one disabled, or a capacity-group
// member that is retiring or asleep. A worker re-requests as soon as a reply
// arrives and can stay that way for days, so the request is parked for
// leaseHoldTimeout, as an idle worker's is, rather than refused at once (which
// would spin its lease loop) or after a short delay (which would still have it
// ask about once a second per queue for as long as it stays so).
// [Scheduler.WakeWorker], called when the worker is enabled or registers awake
// again, ends the park early, and the request then walks once
// ([Scheduler.leaseAfterPark]), which leases work only if the worker may take
// it by then, and replies with what that walk leased. It holds no lock while
// parked. enabled is the wake ticket taken before the worker read that found
// it unable to take work.
func (s *Scheduler) holdDisabledLease(ctx context.Context, workerID, instanceID string, enabled waitTicket) [][]byte {
	if !s.disabledWaiters.waitSince(ctx, workerID, enabled, s.leaseHoldTimeout) {
		return nil
	}
	batch, v, _, walked := s.leaseAfterPark(ctx, workerID, instanceID)
	if walked {
		s.countLeaseWalk(leaseTriggerBroadcast, v)
	}
	return batch
}

// refuseLeaseAfterDelay answers a lease request this scheduler will not serve
// now: an empty batch carrying refusal (nil for none), held for
// leaseRefusalDelay (or until ctx ends). It covers a fenced scheduler, a
// worker the store does not hold or cannot read, a worker process whose
// registration has not landed, and a worker on another protocol version. The worker
// re-requests as soon as a reply arrives, so an immediate answer would spin
// its lease loop for as long as the condition lasts. It holds no lock and
// touches nothing; each request runs on its own goroutine, and a worker keeps
// one request outstanding per queue, so a well-behaved process holds at most
// one of these per queue.
func (s *Scheduler) refuseLeaseAfterDelay(ctx context.Context, refusal *protocol.LeaseRefusal) []byte {
	t := time.NewTimer(s.leaseRefusalDelay)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
	return marshalLeaseReply(nil, refusal)
}

// leaseRefusal is the refusal with code, naming this server's protocol
// version.
func leaseRefusal(code string) *protocol.LeaseRefusal {
	return &protocol.LeaseRefusal{Code: code, ServerProtocolVersion: protocol.ProtocolVersion}
}

// leaseAfterPark is the walk a parked lease request makes each time it is
// woken: it re-reads the worker and, unless the worker may no longer take new
// work ([store.Worker.MayTakeNewWork]), was taken offline, had its credential
// revoked ([Scheduler.NoteWorkerRevoked]), or re-registered from another
// process while the request was parked, selects a batch. It returns the batch,
// the walk's verdict, the worker as read, and whether it walked: false when
// the request was refused before walking (including a failure to read the
// worker or a fenced scheduler), with an empty batch. A failure part way
// through selection returns the tasks already leased, which must reach the
// worker (see [Scheduler.selectLeaseBatch]), with a failed verdict.
//
// The offline check is here and not at the front of the handler. A worker
// that went offline while its request was parked (a graceful deregister, or
// the heartbeat sweep) has usually gone, and a task leased to it would wait in
// a dead inbox until the stale-assignment reaper took it back. At the front, a
// live worker the sweep took offline would be refused until its re-registration
// lands, and for good if the reregister request never reached it; here it is
// refused once and its next request is served (the offline-worker known gap in
// docs/architecture.md).
func (s *Scheduler) leaseAfterPark(
	ctx context.Context, workerID, instanceID string,
) ([][]byte, leaseVerdict, store.Worker, bool) {
	if s.deposed() {
		return nil, leaseVerdict{}, store.Worker{}, false // fenced while parked: lease nothing
	}
	w, err := s.store.GetWorker(ctx, workerID)
	if err != nil || !w.MayTakeNewWork() || w.Status == store.WorkerStatusOffline || s.workerRevoked(workerID) {
		return nil, leaseVerdict{}, w, false
	}
	if refused, _ := s.leaseFromUnregisteredInstance(ctx, w, instanceID); refused {
		return nil, leaseVerdict{}, w, false
	}
	batch, v, err := s.selectLeaseBatchVerdict(ctx, w)
	if err != nil && !s.stopIfFenced(ctx, err) {
		s.logLeaseSelectionFailure(ctx, workerID, len(batch), err)
	}
	return batch, v, w, true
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
// worker process other than the one whose registration the store last applied
// ([store.OtherInstance]): it returns that process's run of refusals, counted
// with this one, or nil when the request may be served. Such a request gets
// an empty batch, without parking and without touching a task. The common
// case is a restarted worker that asks for work before the server has
// consumed its new registration (the register message goes through JetStream
// asynchronously, the lease is core-NATS request/reply); a task leased to it
// then would match the registration's restart reclaim, which goes by worker
// ID, and be handed back to ready while this process runs it. Its next
// request, after the registration lands, is served. The refusal at the front
// of the handler is held for leaseRefusalDelay (see
// [Scheduler.refuseLeaseAfterDelay]) and says why when the row shows it
// ([Scheduler.instanceRefusalReason]); the one after a park is not held,
// since the park already waited, and gives no reason: a request that parked
// passed the front check, so another registration landed meanwhile. An empty
// ID on either side (a worker that sends none, or a row no ID-sending process
// has registered yet) proves nothing, and the request is served.
func (s *Scheduler) leaseFromUnregisteredInstance(
	ctx context.Context, w store.Worker, instanceID string,
) (refused bool, reason *protocol.LeaseRefusal) {
	if !store.OtherInstance(w.InstanceID, instanceID) {
		return false, nil
	}
	// Debug: a restarted worker asks once per queue until its registration
	// lands, and an unauthenticated broker lets anything publish here.
	s.logger.DebugContext(
		ctx, "scheduler: lease request from a worker process whose registration has not landed — no work",
		slog.String("worker_id", w.ID),
		slog.String("registered_instance_id", w.InstanceID),
		slog.String("request_instance_id", instanceID),
	)
	return true, s.noteInstanceRefusal(ctx, w, instanceID)
}

// offlinePredecessorBlocks reports whether w is an offline row that may not
// take new work only for a reason a registration clears: a health reason the
// registered process reported, or a capacity sleep (a registration wakes it).
// A request from another process on such a row goes through the instance
// check before the hold for a worker that may not take new work, so a
// successor whose registration was lost is not held there forever. An
// operator's disable, a revoked credential and a retiring row are not lifted
// by registering, so they stay held.
func (s *Scheduler) offlinePredecessorBlocks(w store.Worker, workerID string) bool {
	return w.Status == store.WorkerStatusOffline && !w.MayTakeNewWork() &&
		!w.Disabled && w.PowerState != store.PowerRetiring && !s.workerRevoked(workerID)
}

// instanceRefusalReason is the reason a process refused for another
// process's registration ([Scheduler.leaseFromUnregisteredInstance]) is
// given, judged by the stored row w at now. Heartbeats from other processes
// do not refresh the row ([store.HeartbeatOutcome.OtherInstance]), so its
// liveness is the registered process's own:
//
//   - The row is offline: the heartbeat sweep found the registered process
//     silent for heartbeat_timeout, with all its safeguards (ingest lag, bus
//     outages, a promoted leader's grace). The requester is most likely its
//     successor whose own registration was lost, and is told
//     [protocol.LeaseRefusalNotRegistered].
//   - The registered process heartbeated after the requester's first refusal,
//     and the requester has been refused for at least heartbeat_timeout: two
//     live processes share the worker ID, and the requester is told
//     [protocol.LeaseRefusalWorkerIDInUse]. A heartbeat's LastHeartbeatAt is
//     the broker's stamp of when it was sent, so a dead process's heartbeats
//     are never later than its successor's first refusal however late they
//     are applied, and a slow sweep cannot produce this. The run's length
//     keeps a skew between the broker's stamp and this server's clock from
//     producing one right after a restart. Two rarer writes can, until the
//     sweep takes the dead row offline: the dead process's registration
//     applied late (a registration stamps LastHeartbeatAt with the server's
//     receipt time), and a successor that sends no instance ID, whose
//     heartbeats then match the dead row and are recorded on it.
//   - Otherwise nil: a restart whose registration is still landing.
//
// The start of the run is in memory, so a new leader starts it again: it can
// delay the in-use reason by up to heartbeat_timeout, never send it wrongly.
func (s *Scheduler) instanceRefusalReason(w store.Worker, first, now time.Time) *protocol.LeaseRefusal {
	if w.Status == store.WorkerStatusOffline {
		return leaseRefusal(protocol.LeaseRefusalNotRegistered)
	}
	if w.LastHeartbeatAt != nil && w.LastHeartbeatAt.After(first) && now.Sub(first) >= s.cfg.WorkerTimeout {
		return leaseRefusal(protocol.LeaseRefusalWorkerIDInUse)
	}
	return nil
}

// instanceRefusalKey names one worker process: a worker ID and the instance ID
// its lease requests carry.
type instanceRefusalKey struct{ workerID, instanceID string }

// instanceRefusal is one worker process's run of refused lease requests.
type instanceRefusal struct {
	mu       sync.Mutex
	count    int
	lastWarn time.Time
	// firstAt is when the run started, and lastAt the latest refusal in it.
	firstAt, lastAt time.Time
}

// noteInstanceRefusal counts one more refusal of a lease request from the
// worker process instanceID, returning the refusal's reason
// ([Scheduler.instanceRefusalReason]), and once that process has
// been refused instanceRefusalWarnAfter times in a row, logs a Warn, at most
// once per instanceRefusalWarnEvery while it goes on. A restarted process is
// refused only until its registration lands, which the Debug line in
// [Scheduler.leaseFromUnregisteredInstance] covers. Refusals that go on mean
// the process gets no work until something changes: another live process
// holds the worker ID, or its own registration was lost and the registered
// process's row has yet to go offline. Counting per process rather than per
// worker keeps the first case visible while the other process is served. The
// warning is rate-limited, and only a worker the store knows reaches it, so
// an unauthenticated broker cannot flood the log. A run ends when the process
// is served (the handler deletes it) or stops asking
// ([Scheduler.pruneInstanceRefusals]).
func (s *Scheduler) noteInstanceRefusal(ctx context.Context, w store.Worker, instanceID string) *protocol.LeaseRefusal {
	key := instanceRefusalKey{w.ID, instanceID}
	v, ok := s.instanceRefusals.Load(key)
	if !ok {
		v, _ = s.instanceRefusals.LoadOrStore(key, &instanceRefusal{})
	}
	r := v.(*instanceRefusal) //nolint:errcheck,forcetypeassert // value type is always *instanceRefusal
	now := s.now()
	r.mu.Lock()
	r.count++
	if r.firstAt.IsZero() {
		r.firstAt = now
	}
	r.lastAt = now
	first := r.firstAt
	refused := r.count
	warn := refused >= s.instanceRefusalWarnAfter && now.Sub(r.lastWarn) >= s.instanceRefusalWarnEvery
	if warn {
		r.lastWarn = now
	}
	r.mu.Unlock()
	reason := s.instanceRefusalReason(w, first, now)
	if !warn {
		return reason
	}
	msg := "scheduler: a worker process keeps asking for work before its registration has landed — no work until it " +
		"does, or until the registered process's row goes offline and this one is told to register again"
	if reason != nil && reason.Code == protocol.LeaseRefusalWorkerIDInUse {
		msg = "scheduler: another live worker process holds this worker ID's registration — the requesting process " +
			"gets no work; give each machine its own worker.data_dir"
	}
	s.logger.WarnContext(
		ctx, msg,
		slog.String("worker_id", w.ID),
		slog.String("registered_instance_id", w.InstanceID),
		slog.String("request_instance_id", instanceID),
		slog.Int("refused_in_a_row", refused),
	)
	return reason
}

// pruneInstanceRefusals drops the run of every worker process that has not
// been refused for heartbeat_timeout: it has stopped, or was served by
// another server. A process that asks again later starts a new run, so a
// stale start cannot count toward the in-use reason.
func (s *Scheduler) pruneInstanceRefusals(context.Context) {
	cutoff := s.now().Add(-s.cfg.WorkerTimeout)
	s.instanceRefusals.Range(func(k, v any) bool {
		r := v.(*instanceRefusal) //nolint:errcheck,forcetypeassert // value type is always *instanceRefusal
		r.mu.Lock()
		idle := r.lastAt.Before(cutoff)
		r.mu.Unlock()
		if idle {
			s.instanceRefusals.Delete(k)
		}
		return true
	})
}

// selectLeaseBatchVerdict runs [Scheduler.leaseBatch] while holding the
// per-worker lease lock so concurrent requests for the same worker select
// one-at-a-time (the loser then reads the committed cores the winner already
// claimed). Requests for different workers proceed in parallel. It returns the
// batch, why the walk ended ([leaseVerdict]) and any error.
func (s *Scheduler) selectLeaseBatchVerdict(ctx context.Context, worker store.Worker) ([][]byte, leaseVerdict, error) {
	mu := s.workerLeaseLock(worker.ID)
	mu.Lock()
	defer mu.Unlock()
	return s.leaseBatch(ctx, worker)
}

// workerLeaseLock returns the per-worker mutex for lease selection, creating it
// on first use.
func (s *Scheduler) workerLeaseLock(workerID string) *sync.Mutex {
	mu, _ := s.leaseLocks.LoadOrStore(workerID, &sync.Mutex{})
	return mu.(*sync.Mutex) //nolint:errcheck,forcetypeassert // value type is always *sync.Mutex
}

// marshalLeaseReply is the lease reply carrying batch's assignments, and
// refusal when the request was refused; every lease reply is built here.
func marshalLeaseReply(batch [][]byte, refusal *protocol.LeaseRefusal) []byte {
	reply := protocol.LeaseReply{Assignments: make([]json.RawMessage, 0, len(batch)), Refusal: refusal}
	for _, b := range batch {
		reply.Assignments = append(reply.Assignments, json.RawMessage(b))
	}
	out, _ := json.Marshal(reply) //nolint:errcheck // protocol.LeaseReply always marshals
	return out
}

// selectLeaseBatch leases as many ready tasks to worker as fit its free cores,
// at most [Config.AssignBatchSize], in the store's priority order. It walks the
// ready steps of the worker's farm and queues ([leaseWalk]): a step the worker
// cannot take is passed over whole, whatever its number of tasks, so work
// behind it is still reached. Each leased task is transitioned ready->assigned,
// given an open attempt, and has its usage-pool claims held; the returned slice
// holds the marshaled AssignMsg payloads.
//
// On a store error it returns the assignments already leased together with the
// error: those tasks are committed as assigned, so they must reach the worker.
// A task whose assignment cannot be built is skipped for this worker when the
// failure is the worker's (no root for its compute location), is leased and
// settled as a failed attempt by [Scheduler.handleUndeliverableLease] when it
// is the job's, and in both cases the walk continues past it; a store read
// failure stops the walk.
func (s *Scheduler) selectLeaseBatch(ctx context.Context, worker store.Worker) ([][]byte, error) {
	batch, _, err := s.leaseBatch(ctx, worker)
	return batch, err
}

// leaseBatch is selectLeaseBatch that also returns why the walk ended
// ([leaseVerdict]): busy when the worker has no free cores, failed with any
// error.
func (s *Scheduler) leaseBatch(ctx context.Context, worker store.Worker) ([][]byte, leaseVerdict, error) {
	full := worker.CPUCount
	if full <= 0 {
		full = 1 // a worker advertising no cores can still run one undeclared task
	}
	committed, err := s.store.CommittedCores(ctx, worker.ID, full)
	if err != nil {
		return nil, leaseVerdict{failed: true}, fmt.Errorf("lease: committed cores for %s: %w", worker.ID, err)
	}
	free := full - committed
	if free <= 0 {
		return nil, leaseVerdict{busy: true}, nil
	}

	walk := s.newLeaseWalk(worker, free)

	// Scope the steps to the worker's queues and farm. A scheduler bound to one
	// farm keeps that farm; the matcher refuses a worker bound to another.
	err = walk.walk(ctx, s.leaseFarm(worker))
	return walk.batch, walk.verdict(err), err
}

// logLeaseRefused records why [store.TaskStore.LeaseTask] did not lease a task.
// No refusal is an error: another lease took the task or it stopped being
// leasable (LeaseLost), or a cap filled between the walk's checks and the lease
// (LeaseQueueFull, LeaseFarmFull, LeasePoolFull). Only a full usage pool is
// logged, because a pool name is the one thing an operator can act on; a full
// queue or farm and a lost race are silent.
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

// coresCost returns the CPU cores one task costs on worker: its declared
// reservation requiredCores, or the worker's full CPUCount when it is 0
// (undeclared). A reservation below 1, or an undeclared one on a worker
// reporting no cores, costs 1.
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
