// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"sync"
	"time"
)

// farFuture is the time probeTimes holds for a worker that has no exclusion
// left to end: no lease of it can find a probe until something lowers or
// resets the time.
var farFuture = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// probeTimes holds, per worker, the earliest time a lease of the worker could
// find a job probing it, so the lease walk reads the worker's probes
// ([store.ExclusionStore.ListProbingJobs]) only once one of its exclusions can
// have ended. A worker with no entry is unknown and is queried. It is the
// scheduler's own memory, so a new leader starts with every worker unknown.
//
// The time must never be later than the truth, or a probe is missed; an
// earlier one costs one query. So every write that can add a probe acts on it:
// a new exclusion lowers it ([probeTimes.lower]); a failure write that
// returned an error, and so may have committed one unseen, forgets the worker
// ([probeTimes.forget]); and a retry that reopens a finished job, whose ended
// exclusions become probes again, forgets every worker ([probeTimes.reset]).
// Writes that only remove probes (a release, a delete, a success) leave it
// early, which is safe.
//
// A lease's query can race a lower or a reset: the query reads the store
// before an exclusion commits, and its set lands after that exclusion's
// lower. Every lower, forget and reset therefore advances a generation, and a
// set carries the generation read before its query: it takes no more than any
// lower or forget after that generation wrote, and after a later reset it is
// dropped.
type probeTimes struct {
	mu   sync.Mutex
	next map[string]probeEntry
	// gen counts lowers, forgets and resets; resetGen is gen at the last
	// reset.
	gen, resetGen uint64
}

// probeEntry is one worker's time. A zero at means unknown: the next lease
// queries. lowered is the generation of the last lower or forget of the
// worker.
type probeEntry struct {
	at      time.Time
	lowered uint64
}

// skip reports whether a lease of workerID at now can skip the probe query:
// its time is known and later than now.
func (p *probeTimes) skip(workerID string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.next[workerID]
	return ok && now.Before(e.at)
}

// generation is the generation a lease reads before its probe query and
// passes to set.
func (p *probeTimes) generation() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gen
}

// set records t, what a probe query begun at generation since found, as
// workerID's time. A lower of the worker since then caps it, so a query that
// missed a new exclusion cannot raise the time past it; a reset since then
// drops it.
func (p *probeTimes) set(workerID string, t time.Time, since uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resetGen > since {
		return
	}
	e := p.next[workerID]
	if e.lowered > since && e.at.Before(t) {
		t = e.at
	}
	e.at = t
	p.init()
	p.next[workerID] = e
}

// lower brings workerID's time down to t, the end of an exclusion just
// written, when t is earlier. An unknown worker stays unknown.
func (p *probeTimes) lower(workerID string, t time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	e, ok := p.next[workerID]
	if ok && t.Before(e.at) {
		e.at = t
	}
	e.lowered = p.gen
	p.init()
	p.next[workerID] = e
}

// forget makes workerID unknown, so its next lease queries, after a write
// that may have committed an exclusion the scheduler cannot see (one that
// returned an error). Like a lower, it caps a set already in flight.
func (p *probeTimes) forget(workerID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	p.init()
	p.next[workerID] = probeEntry{lowered: p.gen}
}

// reset forgets every worker's time, so each one's next lease queries.
func (p *probeTimes) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen++
	p.resetGen = p.gen
	clear(p.next)
}

// drop removes workerID's entry after the scheduler deleted the worker, whose
// exclusion rows went with it, so worker churn does not grow the map. A lease
// of the worker still in flight may set an entry again; the worker has no
// rows left, so any time it holds is safe.
func (p *probeTimes) drop(workerID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.next, workerID)
}

// init makes next on first use, so a zero probeTimes is ready. The caller
// holds p.mu.
func (p *probeTimes) init() {
	if p.next == nil {
		p.next = make(map[string]probeEntry)
	}
}
