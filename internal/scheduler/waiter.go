// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/bus"
)

// maxPendingHandoffs caps the pending hand-offs kept on one key. A hand-off
// that fits on none of its keys is dropped.
const maxPendingHandoffs = 4

// handoffOrigin is the event that started a hand-off chain.
type handoffOrigin int

const (
	// handoffTerminal is a chain started by a task's terminal report.
	handoffTerminal handoffOrigin = iota
	// handoffSweep is a chain started by the heartbeat sweep.
	handoffSweep
	// handoffNewWork is a chain started by tasks made ready (a submission, a
	// dependency promotion, a retry, a reclaim).
	handoffNewWork
)

// handoff is one chain of hand-off wakes for a queue. It wakes parked requests
// on the queue's key and the wildcard key, and remembers every request it has
// woken (by request ID) so it never wakes one twice. It never wakes, or hands
// its pending hand-off to, a request of a worker it skips
// ([handoff.skipWorker]), nor one whose walks read another farm than the
// chain's work is in ([handoff.inFarm]). Its mutable state is guarded by the
// mutex of the registry it is used with.
type handoff struct {
	queueID   string
	farmID    string // the farm the chain's work is in; "" when unknown
	from      handoffOrigin
	keys      []string
	visited   map[uint64]struct{}
	skipped   map[string]struct{} // worker IDs whose requests it never wakes
	pending   bool                // recorded as pending on at least one key
	pendingAt time.Time           // when it was last recorded as pending
	started   bool                // handOff has run for it at least once
}

// newHandoff starts a chain for queueID. Its keys are queueID and the wildcard
// key, or the wildcard key alone when queueID is the wildcard.
func newHandoff(queueID string, origin handoffOrigin) *handoff {
	keys := []string{queueID, bus.WildcardQueueToken}
	if queueID == bus.WildcardQueueToken {
		keys = keys[1:]
	}
	return &handoff{queueID: queueID, from: origin, keys: keys, visited: make(map[uint64]struct{})}
}

// queue returns the queue the chain was started for.
func (h *handoff) queue() string { return h.queueID }

// origin returns the event that started the chain.
func (h *handoff) origin() handoffOrigin { return h.from }

// inFarm records the farm the chain's work is in, so the chain passes over
// requests whose walks read only another farm ([parkSpec.farmID]). Call it
// before the chain's first wake; "" (unknown) passes over no one.
func (h *handoff) inFarm(farmID string) *handoff {
	h.farmID = farmID
	return h
}

// skipWorker has the chain never wake workerID's requests, nor hand them its
// pending hand-off: a requeued task's wake skips the worker the task avoids,
// which could not see it. Call it before the chain's first wake; "" skips no
// one.
func (h *handoff) skipWorker(workerID string) {
	if workerID == "" {
		return
	}
	if h.skipped == nil {
		h.skipped = make(map[string]struct{})
	}
	h.skipped[workerID] = struct{}{}
}

// mayWake reports whether the chain may wake request w: one it has not woken,
// of a worker it does not skip, whose walks read the chain's farm (every farm,
// or the chain's farm when both are known).
func (h *handoff) mayWake(w parkSpec) bool {
	if _, seen := h.visited[w.reqID]; seen {
		return false
	}
	if h.farmID != "" && w.farmID != "" && w.farmID != h.farmID {
		return false
	}
	_, skip := h.skipped[w.workerID]
	return !skip
}

// parkSpec describes a request to park. reqID comes from
// [waiterRegistry.newRequestID] and stays the same across a request's re-parks;
// farmID is the farm the worker's lease walks read, "" for every farm; busy
// marks a request whose worker had no free cores.
type parkSpec struct {
	reqID                 uint64
	key, workerID, farmID string
	busy                  bool
}

// parkedReq is one parked request.
type parkedReq struct {
	parkSpec

	seq        uint64        // park order
	wake       chan *handoff // buffered 1; receives the waking hand-off, nil for a broadcast
	parked     bool          // still in the registry
	prev, next *parkedReq    // neighbors in its key's list
}

// reqList is a doubly linked list of parked requests in park order.
type reqList struct {
	head, tail *parkedReq
	n          int
}

func (l *reqList) pushBack(w *parkedReq) {
	w.prev, w.next = l.tail, nil
	if l.tail != nil {
		l.tail.next = w
	} else {
		l.head = w
	}
	l.tail = w
	l.n++
}

func (l *reqList) remove(w *parkedReq) {
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		l.head = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		l.tail = w.prev
	}
	w.prev, w.next = nil, nil
	l.n--
}

// keyWaiters holds the requests parked on one key.
type keyWaiters struct {
	idle, busy reqList
}

func (k *keyWaiters) list(busy bool) *reqList {
	if busy {
		return &k.busy
	}
	return &k.idle
}

func (k *keyWaiters) len() int { return k.idle.n + k.busy.n }

// waiterRegistry parks long-poll lease requests per key (a queue ID, the
// wildcard key, or a worker ID) and wakes them in one of two ways:
//
//   - A broadcast ([waiterRegistry.notify], [waiterRegistry.notifyAll]) wakes
//     every request parked on the key, busy or not.
//   - A hand-off ([waiterRegistry.handOff]) wakes a few requests on a chain's
//     keys: the finishing worker's request first, then the longest-parked
//     requests that are not busy, never one the chain has already woken, one
//     of a worker it skips, or one whose walks read only another farm. A
//     chain for freed capacity starts with one wake, a chain for new work with
//     one per task made ready. A chain that wakes no one is kept as a pending
//     hand-off, which the next request to park on one of its keys consumes,
//     when nothing at all is parked on its keys; a new-work chain's first wake
//     is kept whatever is parked there, and only a request that is not busy
//     consumes a new-work chain. Any other chain that wakes no one ends,
//     exhausted. A pending hand-off no request takes expires after the
//     registry's pending lifetime ([waiterRegistry.setPendingTTL]).
//
// A woken request is removed from the registry before it is signaled. Safe for
// concurrent use.
//
// A request decides to park after reading the store, and a wake can land
// between that read and the park. A wake only reaches requests already parked,
// so the registry also counts the broadcasts on each key, and marks the latest
// new-work chain started on each key and the latest hand-off that named each
// worker as the one to wake first. A request takes a [waitTicket] before its
// read, and [waiterRegistry.park] returns at once if, since then, a broadcast
// has landed on its key, a hand-off has named its worker, or a new-work chain
// has started on its key and the latest such chain may wake it; it then walks
// again as one woken by that chain. A chain that wakes no one and is kept
// pending closes the gap for a request that parks later still. Marks are
// dropped once older than the mark lifetime ([waiterRegistry.setMarkTTL]), so
// workers and queues that come and go do not grow the registry.
type waiterRegistry struct {
	mu        sync.Mutex
	parked    map[string]*keyWaiters
	byWorker  map[string]map[*parkedReq]struct{}
	pending   map[string][]*handoff
	seq       uint64            // last park sequence number
	lastReqID uint64            // last request ID handed out
	wakes     map[string]uint64 // notify calls per key
	wakeAll   uint64            // notifyAll calls
	// chainSeq numbers the marks below as they are recorded. keyMarks holds
	// the latest new-work chain started on each key, and workerMarks the
	// latest hand-off that named each worker as the one to wake first.
	chainSeq    uint64
	keyMarks    map[string]chainMark
	workerMarks map[string]chainMark
	lastPrune   time.Time     // when pruneMarksLocked last swept the marks
	markTTL     time.Duration // how long a mark is kept; 0 keeps it for good

	onRecorded, onConsumed, onDropped, onExhausted func()

	now        func() time.Time // the clock pending hand-offs expire by
	pendingTTL time.Duration    // how long a hand-off stays pending; 0 keeps it until taken
}

// waitTicket is the wake counts a request saw before reading the store: the
// broadcasts on its key and on every key, and the registry's chain sequence
// number, against which the marks of chains recorded since are newer.
// workerID ("" for no worker) is the worker whose mark the ticket checks.
type waitTicket struct {
	key, all, chains uint64
	workerID         string
}

// chainMark is a chain a request that has not parked yet may have missed, with
// the registry's chain sequence number and the time when it was recorded.
type chainMark struct {
	seq uint64
	h   *handoff
	at  time.Time
}

func newWaiterRegistry() *waiterRegistry {
	return &waiterRegistry{
		parked:      make(map[string]*keyWaiters),
		byWorker:    make(map[string]map[*parkedReq]struct{}),
		pending:     make(map[string][]*handoff),
		wakes:       make(map[string]uint64),
		keyMarks:    make(map[string]chainMark),
		workerMarks: make(map[string]chainMark),
		now:         time.Now,
	}
}

// setPendingTTL sets how long a pending hand-off is kept: one recorded at
// least d ago is discarded, as dropped, the next time a request parks on or a
// hand-off is recorded on one of its keys. Zero, the default, keeps it until a
// request takes it. A chain no request may take (every request on its keys
// skipped by it, or busy under a new-work chain) would otherwise hold its
// slots for good, and a key with no free slot drops every later pending
// hand-off.
func (r *waiterRegistry) setPendingTTL(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pendingTTL = d
}

// setPendingHooks sets callbacks run when a pending hand-off is recorded,
// consumed by a park, or dropped, for want of room or because it expired
// ([waiterRegistry.setPendingTTL]). Any of them may be nil.
func (r *waiterRegistry) setPendingHooks(recorded, consumed, dropped func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onRecorded, r.onConsumed, r.onDropped = recorded, consumed, dropped
}

// setExhaustedHook sets a callback run when a hand-off wakes no one and is not
// kept pending, which ends its chain ([waiterRegistry.handOff]). It may be nil.
func (r *waiterRegistry) setExhaustedHook(exhausted func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onExhausted = exhausted
}

// setMarkTTL sets how long a chain mark is kept: one recorded at least d ago
// is dropped at the next sweep of the marks ([waiterRegistry.pruneMarks]).
// Zero, the default, keeps every mark. A request that read the store before a
// chain and parks after the chain's mark was dropped misses the chain, so d
// must outlast the longest wait between a request's ticket and its park that
// can still end in a sleep.
func (r *waiterRegistry) setMarkTTL(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markTTL = d
}

// newRequestID returns a request ID no earlier call returned.
func (r *waiterRegistry) newRequestID() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastReqID++
	return r.lastReqID
}

// ticket returns the wake counts for queueID now, for a request of no worker.
// Take it before the store read that decides whether to park.
func (r *waiterRegistry) ticket(queueID string) waitTicket {
	return r.ticketFor(queueID, "")
}

// ticketFor returns the wake counts for workerID's request on queueID now.
// Take it before the store read that decides whether to park.
func (r *waiterRegistry) ticketFor(queueID, workerID string) waitTicket {
	r.mu.Lock()
	defer r.mu.Unlock()
	return waitTicket{key: r.wakes[queueID], all: r.wakeAll, chains: r.chainSeq, workerID: workerID}
}

// wait is waitSince with a ticket taken now.
func (r *waiterRegistry) wait(ctx context.Context, queueID string, timeout time.Duration) bool {
	return r.waitSince(ctx, queueID, r.ticket(queueID), timeout)
}

// waitSince parks a new request on queueID and reports whether it was woken
// (see [waiterRegistry.park]).
func (r *waiterRegistry) waitSince(ctx context.Context, queueID string, t waitTicket, timeout time.Duration) bool {
	woken, _ := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: queueID}, t, timeout)
	return woken
}

// park blocks until the request is woken, ctx is done, or timeout elapses. It
// returns (true, nil) when woken by a broadcast, including one that landed
// since t was taken (it then returns at once); (true, h) when woken by hand-off
// h, and at once when chain h reached for the request since t was taken
// ([waiterRegistry.missedChainLocked]) or when it consumes h's pending
// hand-off on p.key; and (false, nil) on timeout or when ctx is done. A wake
// that lands before the request leaves on timeout or ctx is returned, so a
// hand-off is never lost.
func (r *waiterRegistry) park(ctx context.Context, p parkSpec, t waitTicket, timeout time.Duration) (bool, *handoff) {
	r.mu.Lock()
	if r.wakes[p.key] != t.key || r.wakeAll != t.all {
		r.mu.Unlock()
		return true, nil
	}
	consumed := r.onConsumed
	if h, wasPending := r.missedChainLocked(p, t); h != nil {
		r.mu.Unlock()
		if wasPending {
			runHook(consumed)
		}
		return true, h
	}
	h, expired := r.takePendingLocked(p)
	dropped := r.onDropped
	if h != nil {
		r.mu.Unlock()
		runHookN(dropped, expired)
		runHook(consumed)
		return true, h
	}
	w := r.addLocked(p)
	r.mu.Unlock()
	runHookN(dropped, expired)

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case h := <-w.wake:
		return true, h
	case <-ctx.Done():
	case <-timer.C:
	}
	return r.leave(w)
}

// leave removes w after its wait ended without a wake. If a wake landed first,
// w is already removed and its channel holds the wake, which is returned.
func (r *waiterRegistry) leave(w *parkedReq) (bool, *handoff) {
	r.mu.Lock()
	if w.parked {
		r.removeLocked(w)
		r.mu.Unlock()
		return false, nil
	}
	r.mu.Unlock()
	return true, <-w.wake
}

// missedChainLocked returns a chain that reached for request p since t was
// taken, which p would have been woken by had it been parked: the latest
// hand-off that named p's worker as the one to wake first, busy or not, when
// one has since; otherwise the latest new-work chain started on p's key, when
// one has since and p is not busy. A chain that may not wake p
// ([handoff.mayWake]) is not returned. The chain returned is marked as having
// woken p, and is taken off every key when it was pending (wasPending).
func (r *waiterRegistry) missedChainLocked(p parkSpec, t waitTicket) (h *handoff, wasPending bool) {
	if t.workerID != "" && t.workerID == p.workerID {
		h = markedSince(r.workerMarks, p.workerID, t)
	}
	if (h == nil || !h.mayWake(p)) && !p.busy {
		h = markedSince(r.keyMarks, p.key, t)
	}
	if h == nil || !h.mayWake(p) {
		return nil, false
	}
	wasPending = h.pending
	if wasPending {
		r.unpendLocked(h)
	}
	h.visited[p.reqID] = struct{}{}
	return h, wasPending
}

// markedSince returns the chain marked for name in marks when it was recorded
// after ticket t was taken, else nil. The caller holds the registry's lock.
func markedSince(marks map[string]chainMark, name string, t waitTicket) *handoff {
	if m, ok := marks[name]; ok && m.seq > t.chains {
		return m.h
	}
	return nil
}

// newMarkLocked returns a mark for chain h with the next chain sequence
// number.
func (r *waiterRegistry) newMarkLocked(h *handoff) chainMark {
	r.chainSeq++
	return chainMark{seq: r.chainSeq, h: h, at: r.now()}
}

// pruneMarks is pruneMarksLocked for a caller that does not hold the lock:
// the heartbeat sweep, so a farm that goes quiet does not keep its marks, and
// the chains they hold, until the next hand-off.
func (r *waiterRegistry) pruneMarks() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneMarksLocked()
}

// pruneMarksLocked drops the chain marks at least the mark lifetime old
// ([waiterRegistry.setMarkTTL]). It sweeps at most once per lifetime, so a
// mark lives one to two lifetimes. A zero lifetime keeps every mark.
func (r *waiterRegistry) pruneMarksLocked() {
	if r.markTTL <= 0 {
		return
	}
	now := r.now()
	if now.Sub(r.lastPrune) < r.markTTL {
		return
	}
	r.lastPrune = now
	for _, marks := range []map[string]chainMark{r.workerMarks, r.keyMarks} {
		for name, m := range marks {
			if now.Sub(m.at) >= r.markTTL {
				delete(marks, name)
			}
		}
	}
}

func (r *waiterRegistry) addLocked(p parkSpec) *parkedReq {
	r.seq++
	w := &parkedReq{parkSpec: p, seq: r.seq, wake: make(chan *handoff, 1), parked: true}
	kw := r.parked[p.key]
	if kw == nil {
		kw = &keyWaiters{}
		r.parked[p.key] = kw
	}
	kw.list(p.busy).pushBack(w)
	if p.workerID != "" {
		set := r.byWorker[p.workerID]
		if set == nil {
			set = make(map[*parkedReq]struct{})
			r.byWorker[p.workerID] = set
		}
		set[w] = struct{}{}
	}
	return w
}

func (r *waiterRegistry) removeLocked(w *parkedReq) {
	kw := r.parked[w.key]
	kw.list(w.busy).remove(w)
	w.parked = false
	if kw.len() == 0 {
		delete(r.parked, w.key)
	}
	if set := r.byWorker[w.workerID]; set != nil {
		delete(set, w)
		if len(set) == 0 {
			delete(r.byWorker, w.workerID)
		}
	}
}

// wakeLocked removes w and signals it with h (nil for a broadcast), marking it
// visited by h.
func (r *waiterRegistry) wakeLocked(w *parkedReq, h *handoff) {
	r.removeLocked(w)
	if h != nil {
		h.visited[w.reqID] = struct{}{}
	}
	w.wake <- h
}

// notify wakes every request parked on queueID.
func (r *waiterRegistry) notify(queueID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wakes[queueID]++
	r.broadcastLocked(queueID)
}

// notifyAll wakes every parked request on every key. Used for infrequent bulk
// events where the affected queues are not known (an offline worker's
// reclaimed tasks whose job could not be read); a broadcast is acceptable
// because a missed wake is only a leaseHoldTimeout latency issue.
func (r *waiterRegistry) notifyAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wakeAll++
	for key := range r.parked {
		r.broadcastLocked(key)
	}
}

func (r *waiterRegistry) broadcastLocked(key string) {
	kw := r.parked[key]
	if kw == nil {
		return
	}
	for _, l := range []*reqList{&kw.idle, &kw.busy} {
		for l.head != nil {
			r.wakeLocked(l.head, nil)
		}
	}
}

// handOff wakes up to n requests for chain h and returns how many it woke.
// When preferWorker has a request parked on any key that h may wake
// ([handoff.mayWake]), that request is woken first, busy or not. The rest are
// the longest-parked requests on h's keys that are not busy and that h may
// wake. When it wakes none, h is recorded as pending on each of its keys with
// room, for the next request to park there
// ([waiterRegistry.keepPendingLocked] says when); otherwise the chain ends
// there, exhausted.
//
// A request that read the store before this call and parks after it is not
// parked yet to be woken, so the call is counted for its ticket
// ([waiterRegistry.park]): against preferWorker when one is named, and against
// each of h's keys when it starts a new-work chain.
func (r *waiterRegistry) handOff(h *handoff, preferWorker string, n int) int {
	if n <= 0 {
		return 0
	}
	r.mu.Lock()
	r.pruneMarksLocked()
	if preferWorker != "" {
		r.workerMarks[preferWorker] = r.newMarkLocked(h)
	}
	if h.from == handoffNewWork && !h.started {
		m := r.newMarkLocked(h)
		for _, key := range h.keys {
			r.keyMarks[key] = m
		}
	}
	woken := 0
	if w := r.preferredLocked(h, preferWorker); w != nil {
		r.wakeLocked(w, h)
		woken++
	}
	for woken < n {
		w := r.longestIdleLocked(h)
		if w == nil {
			break
		}
		r.wakeLocked(w, h)
		woken++
	}
	var hook func()
	expired := 0
	if woken == 0 {
		if r.keepPendingLocked(h) {
			hook, expired = r.recordPendingLocked(h)
		} else {
			hook = r.onExhausted
		}
	}
	h.started = true
	dropped := r.onDropped
	r.mu.Unlock()
	runHookN(dropped, expired)
	runHook(hook)
	return woken
}

// keepPendingLocked reports whether chain h, having woken no one, is kept
// pending. Any chain is kept when nothing at all is parked on its keys. A
// new-work chain's first wake is kept whatever is parked: a request that read
// the store before the work was committed and parks after this wake would
// otherwise sleep its whole hold beside the work, while the busy requests
// parked meanwhile cannot take it. A later pass, and a capacity or sweep
// chain, is not kept while busy or visited requests are parked: on a busy farm
// every busy worker's next park would take it and pass it on again.
func (r *waiterRegistry) keepPendingLocked(h *handoff) bool {
	if h.from == handoffNewWork && !h.started {
		return true
	}
	return !r.anyParkedLocked(h.keys)
}

// preferredLocked returns workerID's longest-parked request, on any key, that
// h may wake ([handoff.mayWake]), or nil.
func (r *waiterRegistry) preferredLocked(h *handoff, workerID string) *parkedReq {
	if workerID == "" {
		return nil
	}
	var best *parkedReq
	for w := range r.byWorker[workerID] {
		if h.mayWake(w.parkSpec) && (best == nil || w.seq < best.seq) {
			best = w
		}
	}
	return best
}

// longestIdleLocked returns the longest-parked request on h's keys that is not
// busy and that h may wake ([handoff.mayWake]), or nil.
func (r *waiterRegistry) longestIdleLocked(h *handoff) *parkedReq {
	var best *parkedReq
	for _, key := range h.keys {
		kw := r.parked[key]
		if kw == nil {
			continue
		}
		if w := firstWakeable(&kw.idle, h); w != nil && (best == nil || w.seq < best.seq) {
			best = w
		}
	}
	return best
}

// firstWakeable returns the first request in l that h may wake
// ([handoff.mayWake]), or nil.
func firstWakeable(l *reqList, h *handoff) *parkedReq {
	for w := l.head; w != nil; w = w.next {
		if h.mayWake(w.parkSpec) {
			return w
		}
	}
	return nil
}

func (r *waiterRegistry) anyParkedLocked(keys []string) bool {
	for _, key := range keys {
		if r.parked[key] != nil {
			return true
		}
	}
	return false
}

// hasUnvisited reports whether some request parked on key, busy or not, is one
// h may still wake ([handoff.mayWake]).
func (r *waiterRegistry) hasUnvisited(h *handoff, key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	kw := r.parked[key]
	if kw == nil {
		return false
	}
	return firstWakeable(&kw.idle, h) != nil || firstWakeable(&kw.busy, h) != nil
}

// recordPendingLocked records h as pending on each of its keys that holds
// fewer than maxPendingHandoffs once its expired hand-offs are discarded
// ([waiterRegistry.expirePendingLocked]). It returns the hook to run,
// recorded or dropped when h fit on no key, and how many expired hand-offs it
// discarded. A chain already pending is left as it is.
func (r *waiterRegistry) recordPendingLocked(h *handoff) (hook func(), expired int) {
	if h.pending {
		return nil, 0
	}
	for _, key := range h.keys {
		expired += r.expirePendingLocked(key)
		if len(r.pending[key]) < maxPendingHandoffs {
			r.pending[key] = append(r.pending[key], h)
			h.pending = true
		}
	}
	if h.pending {
		h.pendingAt = r.now()
		return r.onRecorded, expired
	}
	return r.onDropped, expired
}

// takePendingLocked consumes, for request p parking, the oldest hand-off
// pending on p's key that may wake p ([handoff.mayWake]), passing over
// new-work chains when p is busy, since a worker with no free cores cannot
// take new work: it is removed from every key and marked as visiting p. It
// discards the key's expired hand-offs first, and returns the hand-off it
// consumed (nil for none) and how many expired ones it discarded.
func (r *waiterRegistry) takePendingLocked(p parkSpec) (taken *handoff, expired int) {
	expired = r.expirePendingLocked(p.key)
	for _, h := range r.pending[p.key] {
		if !h.mayWake(p) {
			continue
		}
		if p.busy && h.from == handoffNewWork {
			continue
		}
		r.unpendLocked(h)
		h.visited[p.reqID] = struct{}{}
		return h, expired
	}
	return nil, expired
}

// expirePendingLocked discards, from every one of its keys, each hand-off
// pending on key that has been pending for the registry's pending lifetime or
// longer ([waiterRegistry.setPendingTTL]), and returns how many it discarded.
func (r *waiterRegistry) expirePendingLocked(key string) int {
	if r.pendingTTL <= 0 || len(r.pending[key]) == 0 {
		return 0
	}
	now := r.now()
	expired := 0
	for _, h := range slices.Clone(r.pending[key]) {
		if now.Sub(h.pendingAt) >= r.pendingTTL {
			r.unpendLocked(h)
			expired++
		}
	}
	return expired
}

// unpendLocked removes pending hand-off h from every one of its keys.
func (r *waiterRegistry) unpendLocked(h *handoff) {
	for _, k := range h.keys {
		rest := slices.DeleteFunc(r.pending[k], func(q *handoff) bool { return q == h })
		if len(rest) == 0 {
			delete(r.pending, k)
		} else {
			r.pending[k] = rest
		}
	}
	h.pending = false
}

func runHook(hook func()) {
	if hook != nil {
		hook()
	}
}

// runHookN runs hook n times.
func runHookN(hook func(), n int) {
	for range n {
		runHook(hook)
	}
}
