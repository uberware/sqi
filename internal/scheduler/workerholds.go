// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// workerholds.go keeps the memory behind scheduler.hold_worker_after: how long
// each row of the lease walk has been passed over for lack of room, and which
// worker, if any, is held for it. Lease walks for different workers run
// together, so every rule about more than one hold (one per row, one per
// worker, the farm's cap, takeovers) is decided here under one lock.
//
// Holds only steer walks: [store.TaskStore.LeaseTask] decides, so a wrong hold
// can leave a worker idle but never overbook it. The state is the scheduling
// server's own memory; a restart or a new leader starts every clock again.

import (
	"maps"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const (
	// maxHoldClocks bounds the clocks kept. A row past it gets one once
	// another row's is dropped.
	maxHoldClocks = 10_000

	// holdCheckRetry is how long a failed check for a hold is remembered, so
	// walks do not repeat its store reads each time they meet the row.
	holdCheckRetry = time.Minute

	// holdUnseenAfter is how long a row goes without being passed over or
	// looked up before [workerHolds.unseen] returns it.
	holdUnseenAfter = time.Hour

	// minHoldLimit is the least age at which a hold can be taken over.
	minHoldLimit = time.Hour
)

// rowKey is one row of the lease walk: a step's tasks that declare the same
// cores.
type rowKey struct {
	stepID string
	cores  int // the tasks' RequiredCores, 0 when they state none
}

// workerHold is one worker held for one row.
type workerHold struct {
	row                              rowKey
	workerID, jobID, queueID, farmID string
	place                            store.ReadyStepCursor // where the walk last met the row
	need                             store.Resources       // what one task of the row takes on this worker
	since                            time.Time             // when the hold was taken
	met                              time.Time             // when the worker's walk last met the row
}

// holdClock is what is remembered about a waiting row besides its hold.
type holdClock struct {
	since time.Time // the first pass-over
	seen  time.Time // the last pass-over or look-up

	// limit is the age at which the row's hold can be taken over. It doubles
	// each time one is, so a row whose holds keep being taken over is
	// eventually given long enough to start.
	limit time.Duration

	// retry is when the row can be checked for a hold again after a failed
	// check, by worker ID; "" is for every worker.
	retry map[string]time.Time
}

// workerHolds is the clocks and holds. It is safe for concurrent use: a caller
// gets a copy of a hold, or one already removed.
type workerHolds struct {
	wait time.Duration // how long a row is passed over before it is overdue; 0 is off

	// setGauge is given the number of holds whenever it changes, under mu, so
	// the last value given is the number now. It must not block.
	setGauge func(float64)

	mu       sync.Mutex
	clocks   map[rowKey]*holdClock
	byWorker map[string]*workerHold
	byRow    map[rowKey]*workerHold // the same holds as byWorker
	caps     map[string]int         // the most holds per farm ID; "" is for a farm not listed

	// fullUntil is, for a farm at its cap, the earliest time one of its holds
	// passes its limit, so that until then a row is refused without looking at
	// every hold. Whatever could let the farm take a hold sooner must remove
	// its entry: a hold of the farm ending, new caps, and the clock of a held
	// row being dropped, which puts a doubled limit back to the first. A new
	// hold need not, since a farm takes none before its entry's time.
	fullUntil map[string]time.Time
}

// newWorkerHolds returns an empty state in which a row is overdue once it has
// been passed over for wait. A wait of 0 turns holds off. setGauge is given the
// number of holds, 0 at once and then whenever it changes, and must not block.
func newWorkerHolds(wait time.Duration, setGauge func(float64)) *workerHolds {
	setGauge(0)
	return &workerHolds{
		wait:      wait,
		setGauge:  setGauge,
		clocks:    map[rowKey]*holdClock{},
		byWorker:  map[string]*workerHold{},
		byRow:     map[rowKey]*workerHold{},
		fullUntil: map[string]time.Time{},
	}
}

// on reports whether workers are held at all.
func (h *workerHolds) on() bool { return h.wait > 0 }

// passedOver records that a walk passed over k for lack of room, starting its
// clock at the first, and reports whether k is overdue. A new row gets no
// clock while the table is full.
func (h *workerHolds) passedOver(k rowKey, now time.Time) bool {
	if !h.on() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clocks[k]
	if !ok {
		if len(h.clocks) >= maxHoldClocks {
			return false
		}
		c = &holdClock{since: now, limit: h.firstLimit()}
		h.clocks[k] = c
	}
	c.seen = now
	return h.overdue(c, now)
}

// overdue reports whether c's row has been passed over for the wait at now.
func (h *workerHolds) overdue(c *holdClock, now time.Time) bool {
	return h.on() && now.Sub(c.since) >= h.wait
}

// mayTake reports whether [workerHolds.take] would accept c at now, so a walk
// reads the store only for a hold it could get.
func (h *workerHolds) mayTake(c workerHold, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.admitLocked(c, now)
	return ok
}

// take holds c.workerID for c.row from now, setting c's since and met. It is
// refused when the row is not overdue, when the worker is already held, and when
// a failed check of the row on this worker, or on every worker, is still
// remembered. A row that is held already, or a farm at its cap, needs a hold
// past its limit to take over: the row's own, or the farm's oldest such. It is
// refused when there is none, and when both a hold of the row in another farm
// and one of this farm would have to go. displaced is the hold it took over,
// already removed, or nil.
func (h *workerHolds) take(c workerHold, now time.Time) (displaced *workerHold, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	displaced, ok = h.admitLocked(c, now)
	if !ok {
		return nil, false
	}
	if displaced != nil {
		h.removeLocked(displaced)
		if k, ok := h.clocks[displaced.row]; ok {
			k.limit *= 2
		}
	}
	c.since, c.met = now, now
	h.byWorker[c.workerID] = &c
	h.byRow[c.row] = &c
	h.setGauge(float64(len(h.byWorker)))
	return displaced, true
}

// admitLocked decides whether c can be taken at now, and which hold must be
// removed for it, if any. The caller holds h.mu.
func (h *workerHolds) admitLocked(c workerHold, now time.Time) (displaced *workerHold, ok bool) {
	k, ok := h.clocks[c.row]
	if !ok || !h.overdue(k, now) || k.checkFailed(c.workerID, now) || h.byWorker[c.workerID] != nil {
		return nil, false
	}
	current := h.byRow[c.row]
	if current != nil {
		if !h.pastLimitLocked(current, now) {
			return nil, false
		}
		if current.farmID == c.farmID {
			return current, true // it gives up its own place
		}
	}
	free, oldest := h.farmPlaceLocked(c.farmID, now)
	if free {
		return current, true
	}
	// One take displaces one hold, so a row that already gives up a hold in
	// another farm cannot also displace one here.
	if current != nil || oldest == nil {
		return nil, false
	}
	return oldest, true
}

// farmPlaceLocked reports whether farmID is below its cap at now and, when it is
// not, returns the oldest of its holds past their limit, nil for none. The
// caller holds h.mu.
func (h *workerHolds) farmPlaceLocked(farmID string, now time.Time) (free bool, oldest *workerHold) {
	if now.Before(h.fullUntil[farmID]) {
		return false, nil
	}
	held := 0
	var firstPast time.Time // when the first of the farm's holds passes its limit
	for _, x := range h.byWorker {
		if x.farmID != farmID {
			continue
		}
		held++
		if at := h.pastLimitAtLocked(x); held == 1 || at.Before(firstPast) {
			firstPast = at
		}
		if h.pastLimitLocked(x, now) && (oldest == nil || x.since.Before(oldest.since)) {
			oldest = x
		}
	}
	if held < h.capLocked(farmID) {
		return true, nil
	}
	h.fullUntil[farmID] = firstPast
	return false, oldest
}

// checkFailed remembers that a check of k for a hold on workerID failed at
// now. An empty workerID is a failure on every worker.
func (h *workerHolds) checkFailed(k rowKey, workerID string, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clocks[k]
	if !ok {
		return
	}
	maps.DeleteFunc(c.retry, func(_ string, t time.Time) bool { return !now.Before(t) })
	if c.retry == nil {
		c.retry = map[string]time.Time{}
	}
	c.retry[workerID] = now.Add(holdCheckRetry)
}

// checkFailed reports whether a failed check of the row on workerID, or on every
// worker, is still remembered at now.
func (c *holdClock) checkFailed(workerID string, now time.Time) bool {
	return now.Before(c.retry[""]) || now.Before(c.retry[workerID])
}

// held returns the hold workerID is under, if any.
func (h *workerHolds) held(workerID string) (workerHold, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	x, ok := h.byWorker[workerID]
	if !ok {
		return workerHold{}, false
	}
	return *x, true
}

// meet records that workerID's walk met k, the row it is held for, at place, and
// that one of its tasks takes need on the worker, which changes for a row stating
// no cores when the worker registers again with another count. It returns false,
// changing nothing, when the worker is not held for k.
func (h *workerHolds) meet(
	workerID string, k rowKey, place store.ReadyStepCursor, need store.Resources, now time.Time,
) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	x, ok := h.byWorker[workerID]
	if !ok || x.row != k {
		return false
	}
	x.place, x.need, x.met = place, need, now
	return true
}

// end removes workerID's hold and returns it, or returns false when the worker
// is not held for k. The row keeps its clock, so it stays overdue.
func (h *workerHolds) end(workerID string, k rowKey) (workerHold, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	x, ok := h.byWorker[workerID]
	if !ok || x.row != k {
		return workerHold{}, false
	}
	h.removeLocked(x)
	h.setGauge(float64(len(h.byWorker)))
	return *x, true
}

// waiting reports whether k has a clock.
func (h *workerHolds) waiting(k rowKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.clocks[k]
	return ok
}

// setCaps replaces the most holds each farm may have, by farm ID. A farm not
// listed may have the number under "", or one when that is not listed either.
// Holds past a lowered cap stay until they end.
func (h *workerHolds) setCaps(perFarm map[string]int) {
	perFarm = maps.Clone(perFarm)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.caps = perFarm
	clear(h.fullUntil)
}

// list returns every hold, in no order.
func (h *workerHolds) list() []workerHold {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]workerHold, 0, len(h.byWorker))
	for _, x := range h.byWorker {
		out = append(out, *x)
	}
	return out
}

// unseen returns up to limit rows that have been neither passed over nor
// returned here for holdUnseenAfter, in no order, and counts each as looked up
// at now, so that later calls reach the others. Full workers walk nothing, so
// such a row may still be waiting: the caller looks it up and drops the clock of
// one that is not.
func (h *workerHolds) unseen(now time.Time, limit int) []rowKey {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []rowKey
	for k, c := range h.clocks {
		if len(out) >= limit {
			break
		}
		if now.Sub(c.seen) >= holdUnseenAfter {
			c.seen = now
			out = append(out, k)
		}
	}
	return out
}

// drop removes k's clock. A hold for k stays.
func (h *workerHolds) drop(k rowKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clocks, k)
	if x := h.byRow[k]; x != nil {
		delete(h.fullUntil, x.farmID)
	}
}

// removeLocked removes x from both indexes, and its farm's fullUntil entry. The
// caller holds h.mu.
func (h *workerHolds) removeLocked(x *workerHold) {
	delete(h.byWorker, x.workerID)
	delete(h.byRow, x.row)
	delete(h.fullUntil, x.farmID)
}

// pastLimitLocked reports whether x is old enough at now to be taken over. The
// caller holds h.mu.
func (h *workerHolds) pastLimitLocked(x *workerHold, now time.Time) bool {
	return !now.Before(h.pastLimitAtLocked(x))
}

// pastLimitAtLocked is when x is old enough to be taken over. The caller holds
// h.mu.
func (h *workerHolds) pastLimitAtLocked(x *workerHold) time.Time {
	limit := h.firstLimit()
	if c, ok := h.clocks[x.row]; ok {
		limit = c.limit
	}
	return x.since.Add(limit)
}

// capLocked is the most holds farmID may have. The caller holds h.mu.
func (h *workerHolds) capLocked(farmID string) int {
	if n, ok := h.caps[farmID]; ok {
		return n
	}
	return max(1, h.caps[""])
}

// firstLimit is the takeover limit of a row whose hold has not been taken
// over.
func (h *workerHolds) firstLimit() time.Duration { return max(minHoldLimit, h.wait) }
