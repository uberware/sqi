// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// leasemarks.go keeps the tasks lease walks are leasing, so that concurrent
// walks, which read a step's ready tasks in the same order, stop spending
// lease transactions on the same few tasks. A walk claims a task before it
// builds and leases it; another walk that meets the claim passes over the
// task, or sets it aside and waits for the lease to resolve once the rest of
// the step is read. Marks only steer walks: [store.TaskStore.LeaseTask] decides,
// so a walk that ignored every mark would still lease correctly, only losing
// more leases.
//
// Only the server that schedules (the HA leader) leases, so a table in memory
// sees every walk.

import (
	"sync"
	"time"
)

const (
	// leaseMarkRetention is the least time a taken mark is kept, and the
	// interval between prunes ([leaseMarks.pruneLocked]). It bounds memory
	// only: whether a taken mark still applies is decided by whether the
	// walk's page was read before the lease ([leaseMarks.claim]), not by its
	// age.
	leaseMarkRetention = 30 * time.Second

	// leaseMarkWaitBudget is the most one lease walk waits, in total, for
	// other walks' leases of tasks it set aside. A lease transaction takes
	// milliseconds, so this is rarely spent; it bounds a slow store (a large
	// SQLite submission holding the only writer), where waiting longer would
	// hold the worker's lease lock and the tasks already leased, and could push
	// the reply past the worker's request timeout.
	leaseMarkWaitBudget = 250 * time.Millisecond
)

// markState is what [leaseMarks.claim] found.
type markState int

const (
	markClaimed  markState = iota // the caller now holds the returned mark and leases the task
	markInFlight                  // another walk holds the returned mark and is leasing the task
	markTaken                     // another walk leased the task after the caller's page was read: skip it
)

// leaseMarks is the table of marks, keyed by task ID. It is safe for
// concurrent use.
//
// Whether a page of ready tasks was read before or after a lease is decided by
// a counter, not a clock: seq counts the leases that took a task, a page is
// stamped with its value when it is read ([leaseMarks.pageStamp]), and a taken
// mark with the value it gave. A clock would tie when a lease, the task's
// requeue and the next page all fall within one reading (Windows advances its
// clock in steps of up to 15.6 ms), and a tie would hide a ready task.
type leaseMarks struct {
	mu        sync.Mutex
	marks     map[string]*leaseMark
	seq       uint64
	lastPrune time.Time
	// now is the clock taken marks are aged by, for pruning only.
	now func() time.Time
}

// leaseMark is one task's mark. While unresolved it is in flight; once
// resolved it is either taken, and kept in the table, or removed from it, so a
// resolved mark in the table is a taken one.
type leaseMark struct {
	owner      *leaseMarks
	taskID     string
	done       chan struct{}
	resolved   bool
	takenSeq   uint64    // the lease counter's value when it was taken
	resolvedAt time.Time // when it was taken, for pruning
}

// newLeaseMarks returns an empty table that keeps taken marks for
// leaseMarkRetention.
func newLeaseMarks() *leaseMarks {
	return &leaseMarks{marks: map[string]*leaseMark{}, now: time.Now}
}

// pageStamp returns the stamp for a page of ready tasks about to be read: the
// number of leases that have taken a task so far.
func (m *leaseMarks) pageStamp() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seq
}

// claim looks up taskID's mark for a walk whose page of ready tasks was
// stamped page before it was read ([leaseMarks.pageStamp]):
//
//   - no mark: the caller claims the task (markClaimed) and must resolve the
//     returned mark however its attempt ends.
//   - in flight: another walk is leasing the task (markInFlight); the returned
//     mark is that walk's, to wait on.
//   - taken after the stamp: the page may have been read before the lease
//     committed, so the task may no longer be ready (markTaken).
//   - taken before the stamp: the lease had returned, so had committed, before
//     the page was read, and the page still holds the task, so it is ready
//     again (its attempt ended and it was requeued); the caller claims it
//     afresh (markClaimed).
func (m *leaseMarks) claim(taskID string, page uint64) (*leaseMark, markState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	if mk, ok := m.marks[taskID]; ok {
		switch {
		case !mk.resolved:
			return mk, markInFlight
		case page < mk.takenSeq:
			return mk, markTaken
		}
	}
	mk := &leaseMark{owner: m, taskID: taskID, done: make(chan struct{})}
	m.marks[taskID] = mk
	return mk, markClaimed
}

// pruneLocked drops the taken marks older than leaseMarkRetention, at most
// once per leaseMarkRetention. In-flight marks are never dropped: their walk
// resolves them.
func (m *leaseMarks) pruneLocked() {
	now := m.now()
	if now.Sub(m.lastPrune) < leaseMarkRetention {
		return
	}
	m.lastPrune = now
	for id, mk := range m.marks {
		if mk.resolved && now.Sub(mk.resolvedAt) >= leaseMarkRetention {
			delete(m.marks, id)
		}
	}
}

// len returns the number of marks held.
func (m *leaseMarks) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.marks)
}

// resolve ends the mark's flight: taken when the task was leased, otherwise
// removed, so the next walk tries the task as it would with no mark. A lease
// lost for the leasing worker's own reasons (it went offline, the job moved)
// leaves the task ready for others, which is why only a lease that took the
// task is kept. The first call wins; later calls, and calls on a nil mark, do
// nothing.
func (mk *leaseMark) resolve(leased bool) {
	if mk == nil {
		return
	}
	m := mk.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	if mk.resolved {
		return
	}
	mk.resolved = true
	if leased {
		m.seq++
		mk.takenSeq = m.seq
		mk.resolvedAt = m.now()
	} else if m.marks[mk.taskID] == mk {
		delete(m.marks, mk.taskID)
	}
	close(mk.done)
}

// Done is closed once the mark is resolved.
func (mk *leaseMark) Done() <-chan struct{} {
	return mk.done
}
