// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// leasemarks.go keeps the tasks lease walks are leasing, so that concurrent
// walks, which read a step's ready tasks in the same order, stop spending
// lease transactions on the same few tasks. A walk claims a task before it
// builds and leases it; another walk that meets the claim passes over the
// task, or waits for the lease to resolve when it has nothing better to do.
// Marks only steer walks: [store.TaskStore.LeaseTask] stays the decision, and a
// walk that ignored every mark would behave as one did before marks existed.
//
// Only the server that schedules (the HA leader) leases, so a table in memory
// sees every walk.

import (
	"sync"
	"time"
)

const (
	// leaseMarkRetention is how long a taken mark is kept. It bounds memory
	// only: whether a taken mark still applies is decided by when the walk's
	// page was read ([leaseMarks.claim]), not by its age.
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
	markTaken                     // another walk leased the task, possibly after the caller's page was read: skip it
)

// leaseMarks is the table of marks, keyed by task ID. It is safe for
// concurrent use.
type leaseMarks struct {
	mu        sync.Mutex
	marks     map[string]*leaseMark
	retention time.Duration
	lastPrune time.Time
	// now is the clock marks are stamped and compared by. It must be the one
	// a walk reads its page times from; [time.Now] keeps its monotonic
	// reading.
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
	resolvedAt time.Time // when it was taken
}

// newLeaseMarks returns an empty table that keeps taken marks for retention.
func newLeaseMarks(retention time.Duration) *leaseMarks {
	return &leaseMarks{marks: map[string]*leaseMark{}, retention: retention, now: time.Now}
}

// claim looks up taskID's mark for a walk whose page of ready tasks was read at
// pageAt:
//
//   - no mark: the caller claims the task (markClaimed) and must resolve the
//     returned mark however its attempt ends.
//   - in flight: another walk is leasing the task (markInFlight); the returned
//     mark is that walk's, to wait on.
//   - taken after pageAt, or at the same reading: the page may predate the
//     lease, so the task may no longer be ready (markTaken). A tie counts as
//     taken because a page read after the lease committed would not hold the
//     task, so skipping costs nothing then.
//   - taken before pageAt: the page was read after the lease, so the task is
//     ready again (its attempt ended and it was requeued); the caller claims it
//     afresh (markClaimed).
func (m *leaseMarks) claim(taskID string, pageAt time.Time) (*leaseMark, markState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	if mk, ok := m.marks[taskID]; ok {
		switch {
		case !mk.resolved:
			return mk, markInFlight
		case !pageAt.After(mk.resolvedAt):
			return mk, markTaken
		}
	}
	mk := &leaseMark{owner: m, taskID: taskID, done: make(chan struct{})}
	m.marks[taskID] = mk
	return mk, markClaimed
}

// pruneLocked drops the taken marks older than the retention, at most once per
// retention. In-flight marks are never dropped: their walk resolves them.
func (m *leaseMarks) pruneLocked() {
	now := m.now()
	if now.Sub(m.lastPrune) < m.retention {
		return
	}
	m.lastPrune = now
	for id, mk := range m.marks {
		if mk.resolved && now.Sub(mk.resolvedAt) >= m.retention {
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
