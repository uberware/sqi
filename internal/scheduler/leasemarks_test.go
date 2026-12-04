// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"sync"
	"testing"
	"time"
)

// manualClock is a clock a test advances by hand.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func newManualClock() *manualClock {
	return &manualClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
}

func (c *manualClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newClockedMarks returns a mark table on a manual clock.
func newClockedMarks(retention time.Duration) (*leaseMarks, *manualClock) {
	m := newLeaseMarks(retention)
	c := newManualClock()
	m.now = c.now
	return m, c
}

// isClosed reports whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestLeaseMarks_Claim(t *testing.T) {
	cases := []struct {
		name string
		// run claims and resolves marks on m, then returns the state of the
		// last claim and whether that claim returned first's mark.
		run       func(m *leaseMarks, c *manualClock) (state markState, sameAsFirst bool)
		wantState markState
		wantSame  bool
		wantLen   int
	}{
		{
			name: "unmarked",
			run: func(m *leaseMarks, _ *manualClock) (markState, bool) {
				_, st := m.claim("t1", m.pageStamp())
				return st, false
			},
			wantState: markClaimed, wantLen: 1,
		},
		{
			name: "in flight",
			run: func(m *leaseMarks, _ *manualClock) (markState, bool) {
				first, _ := m.claim("t1", m.pageStamp())
				mk, st := m.claim("t1", m.pageStamp())
				return st, mk == first
			},
			wantState: markInFlight, wantSame: true, wantLen: 1,
		},
		{
			name: "taken after the page was read",
			run: func(m *leaseMarks, _ *manualClock) (markState, bool) {
				page := m.pageStamp()
				first, _ := m.claim("t1", page)
				first.resolve(true)
				mk, st := m.claim("t1", page)
				return st, mk == first
			},
			wantState: markTaken, wantSame: true, wantLen: 1,
		},
		{
			// The clock never moves: the order comes from the counter, so a
			// lease and a later page within one clock reading do not tie.
			name: "taken before the page was read, same clock reading",
			run: func(m *leaseMarks, _ *manualClock) (markState, bool) {
				first, _ := m.claim("t1", m.pageStamp())
				first.resolve(true)
				mk, st := m.claim("t1", m.pageStamp())
				return st, mk == first
			},
			wantState: markClaimed, wantSame: false, wantLen: 1,
		},
		{
			name: "taken by another task's lease after the page was read",
			run: func(m *leaseMarks, _ *manualClock) (markState, bool) {
				first, _ := m.claim("t1", m.pageStamp())
				first.resolve(true)
				page := m.pageStamp()
				other, _ := m.claim("t2", page)
				other.resolve(true)
				mk, st := m.claim("t1", page)
				return st, mk == first
			},
			wantState: markClaimed, wantSame: false, wantLen: 2,
		},
		{
			name: "not leased",
			run: func(m *leaseMarks, _ *manualClock) (markState, bool) {
				first, _ := m.claim("t1", m.pageStamp())
				first.resolve(false)
				if m.len() != 0 {
					return markInFlight, true // reported as a mismatch below
				}
				mk, st := m.claim("t1", m.pageStamp())
				return st, mk == first
			},
			wantState: markClaimed, wantSame: false, wantLen: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, c := newClockedMarks(leaseMarkRetention)
			st, same := tc.run(m, c)
			if st != tc.wantState || same != tc.wantSame {
				t.Errorf("claim = state %d, same mark %v; want state %d, same mark %v", st, same, tc.wantState, tc.wantSame)
			}
			if got := m.len(); got != tc.wantLen {
				t.Errorf("len = %d, want %d", got, tc.wantLen)
			}
		})
	}
}

func TestLeaseMarks_ResolveOnce(t *testing.T) {
	m := newLeaseMarks(leaseMarkRetention)
	page := m.pageStamp()
	mk, _ := m.claim("t1", page)
	if isClosed(mk.Done()) {
		t.Fatal("Done closed before resolve")
	}
	mk.resolve(true)
	if !isClosed(mk.Done()) {
		t.Fatal("Done not closed after resolve")
	}
	mk.resolve(false) // must neither panic nor undo the first resolution
	if _, st := m.claim("t1", page); st != markTaken {
		t.Errorf("after resolve(true) then resolve(false): state %d, want markTaken", st)
	}
	var nilMark *leaseMark
	nilMark.resolve(true)
}

func TestLeaseMarks_ResolveRemovesOnlyItsOwnEntry(t *testing.T) {
	t.Run("replaced after taken", func(t *testing.T) {
		m, c := newClockedMarks(leaseMarkRetention)
		a, _ := m.claim("t1", m.pageStamp())
		a.resolve(true)
		c.advance(time.Second)
		b, st := m.claim("t1", m.pageStamp())
		if st != markClaimed || b == a {
			t.Fatalf("re-claim = state %d, same mark %v; want markClaimed, a new mark", st, b == a)
		}
		a.resolve(false)
		if got, st := m.claim("t1", m.pageStamp()); st != markInFlight || got != b {
			t.Errorf("after a stale resolve: state %d, mark is b %v; want markInFlight, b", st, got == b)
		}
	})
	t.Run("replaced after removed", func(t *testing.T) {
		m := newLeaseMarks(leaseMarkRetention)
		a, _ := m.claim("t1", m.pageStamp())
		a.resolve(false)
		b, _ := m.claim("t1", m.pageStamp())
		a.resolve(false)
		if got, st := m.claim("t1", m.pageStamp()); st != markInFlight || got != b {
			t.Errorf("after a stale resolve: state %d, mark is b %v; want markInFlight, b", st, got == b)
		}
	})
}

func TestLeaseMarks_Prune(t *testing.T) {
	m, c := newClockedMarks(30 * time.Second)
	taken, _ := m.claim("taken", m.pageStamp())
	taken.resolve(true)
	m.claim("inflight", m.pageStamp())

	c.advance(29 * time.Second)
	m.claim("other-1", m.pageStamp())
	if got := m.len(); got != 3 {
		t.Fatalf("at +29s: len = %d, want 3 (taken, in flight, other-1)", got)
	}
	c.advance(time.Second)
	m.claim("other-2", m.pageStamp())
	if _, st := m.claim("taken", m.pageStamp()); st != markClaimed {
		t.Errorf("at +30s: the taken mark was not pruned (claim state %d)", st)
	}
	c.advance(5 * time.Minute)
	m.claim("other-3", m.pageStamp())
	if _, st := m.claim("inflight", m.pageStamp()); st != markInFlight {
		t.Errorf("at +5m30s: the in-flight mark was pruned (claim state %d)", st)
	}
}

func TestLeaseMarks_ConcurrentClaims(t *testing.T) {
	const n = 64
	m := newLeaseMarks(leaseMarkRetention)
	marks := make([]*leaseMark, n)
	states := make([]markState, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			marks[i], states[i] = m.claim("t1", m.pageStamp())
		})
	}
	close(start)
	wg.Wait()

	var owner *leaseMark
	for i, st := range states {
		if st == markClaimed {
			if owner != nil {
				t.Fatal("more than one claim got markClaimed")
			}
			owner = marks[i]
		}
	}
	if owner == nil {
		t.Fatal("no claim got markClaimed")
	}
	for i, st := range states {
		if st != markClaimed && (st != markInFlight || marks[i] != owner) {
			t.Errorf("claim %d: state %d, owner's mark %v; want markInFlight with the owner's mark", i, st, marks[i] == owner)
		}
	}
}
