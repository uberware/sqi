// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

func TestWaiterRegistry_WakeOnNotify(t *testing.T) {
	r := newWaiterRegistry()
	woke := make(chan bool, 1)
	go func() { woke <- r.wait(context.Background(), "q1", time.Second) }()

	time.Sleep(20 * time.Millisecond) // let the goroutine park
	r.notify("q1")

	select {
	case got := <-woke:
		if !got {
			t.Error("wait returned false, want true (woken by notify)")
		}
	case <-time.After(time.Second):
		t.Fatal("wait did not return after notify")
	}
}

func TestWaiterRegistry_Timeout(t *testing.T) {
	r := newWaiterRegistry()
	if r.wait(context.Background(), "q1", 30*time.Millisecond) {
		t.Error("wait returned true, want false (timeout)")
	}
}

func TestWaiterRegistry_NotifyOtherQueueDoesNotWake(t *testing.T) {
	r := newWaiterRegistry()
	woke := make(chan bool, 1)
	go func() { woke <- r.wait(context.Background(), "q1", 60*time.Millisecond) }()

	time.Sleep(20 * time.Millisecond) // let the goroutine park on q1
	r.notify("q2")                    // wake a DIFFERENT queue — q1 must stay parked

	select {
	case got := <-woke:
		if got {
			t.Error("q1 waiter woke on notify(q2); want false (cross-queue isolation)")
		}
		// got == false means it returned via timeout, which is correct.
	case <-time.After(time.Second):
		t.Fatal("wait did not return")
	}
}

// TestWaiterRegistry_WaitSinceSeesAWakeBeforeThePark covers a wake that lands
// after a request took its ticket but before it parked.
func TestWaiterRegistry_WaitSinceSeesAWakeBeforeThePark(t *testing.T) {
	tests := []struct {
		name string
		wake func(r *waiterRegistry)
		want bool
	}{
		{"notify on the same queue", func(r *waiterRegistry) { r.notify("q1") }, true},
		{"notifyAll", func(r *waiterRegistry) { r.notifyAll() }, true},
		{"notify on another queue", func(r *waiterRegistry) { r.notify("q2") }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newWaiterRegistry()
			ticket := r.ticket("q1")
			tt.wake(r)
			start := time.Now()
			got := r.waitSince(context.Background(), "q1", ticket, 100*time.Millisecond)
			if got != tt.want {
				t.Fatalf("waitSince = %v, want %v", got, tt.want)
			}
			if tt.want && time.Since(start) > 50*time.Millisecond {
				t.Errorf("waitSince took %v, want an immediate return", time.Since(start))
			}
		})
	}
}

func TestWaiterRegistry_NotifyAllWakesEveryQueue(t *testing.T) {
	r := newWaiterRegistry()
	q1 := make(chan bool, 1)
	q2 := make(chan bool, 1)
	go func() { q1 <- r.wait(context.Background(), "q1", time.Second) }()
	go func() { q2 <- r.wait(context.Background(), "q2", time.Second) }()

	time.Sleep(20 * time.Millisecond) // let both goroutines park
	r.notifyAll()

	for name, ch := range map[string]chan bool{"q1": q1, "q2": q2} {
		select {
		case got := <-ch:
			if !got {
				t.Errorf("%s waiter returned false, want true (woken by notifyAll)", name)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s waiter did not return after notifyAll", name)
		}
	}
}

// parkedOn returns how many requests are parked on key.
func parkedOn(r *waiterRegistry, key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	kw := r.parked[key]
	if kw == nil {
		return 0
	}
	return kw.len()
}

// waitParked polls until exactly n requests are parked in r.
func waitParked(t *testing.T, r *waiterRegistry, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		got := 0
		for _, kw := range r.parked {
			got += kw.len()
		}
		r.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("parked requests = %d, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

type parkResult struct {
	woken bool
	by    *handoff
}

// startPark parks p in a goroutine with a ticket taken now and waits until the
// registry holds want parked requests, so the order of startPark calls is the
// FIFO order.
func startPark(ctx context.Context, t *testing.T, r *waiterRegistry, p parkSpec, want int) <-chan parkResult {
	t.Helper()
	out := make(chan parkResult, 1)
	ticket := r.ticket(p.key)
	go func() {
		woken, by := r.park(ctx, p, ticket, time.Minute)
		out <- parkResult{woken, by}
	}()
	waitParked(t, r, want)
	return out
}

// expectWoken fails unless ch reports a wake by want (nil for a broadcast).
func expectWoken(t *testing.T, name string, ch <-chan parkResult, want *handoff) {
	t.Helper()
	select {
	case got := <-ch:
		if !got.woken || got.by != want {
			t.Fatalf("%s: park = (%v, %p), want (true, %p)", name, got.woken, got.by, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: park did not return", name)
	}
}

// expectStillParked fails if ch reports anything within 50 ms.
func expectStillParked(t *testing.T, name string, ch <-chan parkResult) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%s: park returned (%v, %p), want it still parked", name, got.woken, got.by)
	case <-time.After(50 * time.Millisecond):
	}
}

// hookCounts counts the pending hand-off hooks of a registry.
type hookCounts struct {
	mu                          sync.Mutex
	recorded, consumed, dropped int
}

func countHooks(r *waiterRegistry) *hookCounts {
	c := &hookCounts{}
	bump := func(n *int) func() {
		return func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			*n++
		}
	}
	r.setPendingHooks(bump(&c.recorded), bump(&c.consumed), bump(&c.dropped))
	return c
}

func (c *hookCounts) get() (recorded, consumed, dropped int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recorded, c.consumed, c.dropped
}

func TestHandoff_Keys(t *testing.T) {
	tests := []struct {
		queue string
		want  []string
	}{
		{"q", []string{"q", bus.WildcardQueueToken}},
		{bus.WildcardQueueToken, []string{bus.WildcardQueueToken}},
	}
	for _, tt := range tests {
		t.Run(tt.queue, func(t *testing.T) {
			h := newHandoff(tt.queue, handoffSweep)
			if !slices.Equal(h.keys, tt.want) {
				t.Errorf("keys = %v, want %v", h.keys, tt.want)
			}
			if h.queue() != tt.queue || h.origin() != handoffSweep {
				t.Errorf("queue, origin = %q, %v; want %q, %v", h.queue(), h.origin(), tt.queue, handoffSweep)
			}
		})
	}
}

func TestHandoff_WakesLongestParkedFirstAcrossKeys(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	a := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, 1)
	b := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "B"}, 2)
	c := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "C"}, 3)

	h := newHandoff("q", handoffTerminal)
	if got := r.handOff(h, "", 1); got != 1 {
		t.Fatalf("first handOff = %d, want 1", got)
	}
	expectWoken(t, "A", a, h)
	waitParked(t, r, 2)

	if got := r.handOff(h, "", 1); got != 1 {
		t.Fatalf("second handOff = %d, want 1", got)
	}
	expectWoken(t, "B", b, h)
	expectStillParked(t, "C", c)
}

func TestHandoff_SkipsBusyAndVisited(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	hooks := countHooks(r)
	a := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A", busy: true}, 1)
	bID := r.newRequestID()
	b := startPark(ctx, t, r, parkSpec{reqID: bID, key: "q", workerID: "B"}, 2)

	h := newHandoff("q", handoffTerminal)
	if got := r.handOff(h, "", 1); got != 1 {
		t.Fatalf("handOff = %d, want 1", got)
	}
	expectWoken(t, "B", b, h)

	b = startPark(ctx, t, r, parkSpec{reqID: bID, key: "q", workerID: "B"}, 2)
	if got := r.handOff(h, "", 1); got != 0 {
		t.Fatalf("handOff with only busy and visited parked = %d, want 0", got)
	}
	if recorded, _, _ := hooks.get(); recorded != 0 {
		t.Fatalf("pending recorded = %d, want 0 while requests are parked", recorded)
	}

	c := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "C"}, 3)
	expectStillParked(t, "C before the hand-off", c)
	if got := r.handOff(h, "", 1); got != 1 {
		t.Fatalf("handOff after C parked = %d, want 1", got)
	}
	expectWoken(t, "C", c, h)
	expectStillParked(t, "A", a)
	expectStillParked(t, "B", b)
}

func TestHandoff_PrefersFinishingWorkerOnAnyKey(t *testing.T) {
	tests := []struct {
		name string
		// visitW wakes W with the chain first, so W re-parks visited.
		visitW bool
		prefer string
		want   string
	}{
		{"preferred busy on another key", false, "W", "W"},
		{"preferred not parked falls back to the longest-parked", false, "Z", "X"},
		{"preferred already visited falls back to the longest-parked", true, "W", "X"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			r := newWaiterRegistry()
			h := newHandoff("q", handoffTerminal)
			wID := r.newRequestID()
			if tt.visitW {
				w := startPark(ctx, t, r, parkSpec{reqID: wID, key: "r", workerID: "W"}, 1)
				if got := r.handOff(h, "W", 1); got != 1 {
					t.Fatalf("visiting handOff = %d, want 1", got)
				}
				expectWoken(t, "W visited", w, h)
			}
			parked := map[string]<-chan parkResult{
				"X": startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "X"}, 1),
			}
			parked["W"] = startPark(ctx, t, r, parkSpec{reqID: wID, key: "r", workerID: "W", busy: true}, 2)

			if got := r.handOff(h, tt.prefer, 1); got != 1 {
				t.Fatalf("handOff = %d, want 1", got)
			}
			for name, ch := range parked {
				if name == tt.want {
					expectWoken(t, name, ch, h)
				} else {
					expectStillParked(t, name, ch)
				}
			}
		})
	}
}

func TestHandoff_PendingConsumedOnceAtPark(t *testing.T) {
	tests := []struct {
		name          string
		first, second string
	}{
		{"queue key then wildcard", "q", bus.WildcardQueueToken},
		{"wildcard then queue key", bus.WildcardQueueToken, "q"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newWaiterRegistry()
			hooks := countHooks(r)
			h := newHandoff("q", handoffTerminal)
			if got := r.handOff(h, "", 1); got != 0 {
				t.Fatalf("handOff with nobody parked = %d, want 0", got)
			}

			start := time.Now()
			woken, by := r.park(context.Background(), parkSpec{reqID: r.newRequestID(), key: tt.first}, r.ticket(tt.first), 5*time.Second)
			if !woken || by != h {
				t.Fatalf("first park = (%v, %p), want (true, %p)", woken, by, h)
			}
			if took := time.Since(start); took > time.Second {
				t.Fatalf("first park took %v, want an immediate return", took)
			}

			woken, by = r.park(context.Background(), parkSpec{reqID: r.newRequestID(), key: tt.second}, r.ticket(tt.second), 50*time.Millisecond)
			if woken || by != nil {
				t.Fatalf("second park = (%v, %p), want (false, nil)", woken, by)
			}
			if recorded, consumed, dropped := hooks.get(); recorded != 1 || consumed != 1 || dropped != 0 {
				t.Errorf("hooks recorded, consumed, dropped = %d, %d, %d; want 1, 1, 0", recorded, consumed, dropped)
			}
		})
	}
}

func TestHandoff_PendingNotConsumedByVisitedRequest(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	h := newHandoff("q", handoffTerminal)
	reqID := r.newRequestID()
	rch := startPark(ctx, t, r, parkSpec{reqID: reqID, key: "q"}, 1)
	if got := r.handOff(h, "", 1); got != 1 {
		t.Fatalf("handOff = %d, want 1", got)
	}
	expectWoken(t, "R", rch, h)

	if got := r.handOff(h, "", 1); got != 0 {
		t.Fatalf("handOff with nobody parked = %d, want 0", got)
	}
	woken, by := r.park(context.Background(), parkSpec{reqID: reqID, key: "q"}, r.ticket("q"), 50*time.Millisecond)
	if woken || by != nil {
		t.Fatalf("visited re-park = (%v, %p), want (false, nil)", woken, by)
	}
	woken, by = r.park(context.Background(), parkSpec{reqID: r.newRequestID(), key: "q"}, r.ticket("q"), 5*time.Second)
	if !woken || by != h {
		t.Fatalf("fresh park = (%v, %p), want (true, %p)", woken, by, h)
	}
}

func TestHandoff_PendingCap(t *testing.T) {
	r := newWaiterRegistry()
	hooks := countHooks(r)
	const chains = 6
	hs := make([]*handoff, chains)
	for i := range hs {
		hs[i] = newHandoff("q", handoffSweep)
		if got := r.handOff(hs[i], "", 1); got != 0 {
			t.Fatalf("handOff %d = %d, want 0", i, got)
		}
	}
	for i := range chains {
		woken, by := r.park(context.Background(), parkSpec{reqID: r.newRequestID(), key: "q"}, r.ticket("q"), 50*time.Millisecond)
		if i < maxPendingHandoffs {
			if !woken || by != hs[i] {
				t.Fatalf("park %d = (%v, %p), want (true, %p)", i, woken, by, hs[i])
			}
			continue
		}
		if woken || by != nil {
			t.Fatalf("park %d = (%v, %p), want (false, nil) past the cap", i, woken, by)
		}
	}
	recorded, consumed, dropped := hooks.get()
	if recorded != maxPendingHandoffs || consumed != maxPendingHandoffs || dropped != chains-maxPendingHandoffs {
		t.Errorf("hooks recorded, consumed, dropped = %d, %d, %d; want %d, %d, %d",
			recorded, consumed, dropped, maxPendingHandoffs, maxPendingHandoffs, chains-maxPendingHandoffs)
	}
}

func TestHandoff_BroadcastStillWakesEveryoneAndClosesTheRace(t *testing.T) {
	tests := []struct {
		name string
		wake func(r *waiterRegistry)
	}{
		{"notify", func(r *waiterRegistry) { r.notify("q") }},
		{"notifyAll", func(r *waiterRegistry) { r.notifyAll() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			r := newWaiterRegistry()
			idle := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, 1)
			busy := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "B", busy: true}, 2)
			plain := make(chan bool, 1)
			go func() { plain <- r.wait(ctx, "q", time.Minute) }()
			waitParked(t, r, 3)

			ticket := r.ticket("q")
			tt.wake(r)
			expectWoken(t, "idle", idle, nil)
			expectWoken(t, "busy", busy, nil)
			select {
			case got := <-plain:
				if !got {
					t.Fatal("plain wait returned false, want true")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("plain wait did not return")
			}
			waitParked(t, r, 0)

			start := time.Now()
			woken, by := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q"}, ticket, 5*time.Second)
			if !woken || by != nil {
				t.Fatalf("park with a stale ticket = (%v, %p), want (true, nil)", woken, by)
			}
			if took := time.Since(start); took > time.Second {
				t.Fatalf("park with a stale ticket took %v, want an immediate return", took)
			}
		})
	}
}

func TestHandoff_CtxCancelRemovesTheWaiter(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		cancel  bool
	}{
		{"ctx canceled", time.Minute, true},
		{"timeout", 50 * time.Millisecond, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newWaiterRegistry()
			h := newHandoff("q", handoffTerminal)
			out := make(chan parkResult, 1)
			ticket := r.ticket("q")
			go func() {
				woken, by := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, ticket, tt.timeout)
				out <- parkResult{woken, by}
			}()
			if tt.cancel {
				waitParked(t, r, 1)
				if !r.hasUnvisited(h, "q") {
					t.Fatal("hasUnvisited before the cancel = false, want true")
				}
				cancel()
			}
			select {
			case got := <-out:
				if got.woken || got.by != nil {
					t.Fatalf("park = (%v, %p), want (false, nil)", got.woken, got.by)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("park did not return")
			}
			if r.hasUnvisited(h, "q") {
				t.Error("hasUnvisited after the park ended = true, want false")
			}
			waitParked(t, r, 0)
		})
	}
}

// TestHandoff_NewWorkKeptPendingPastBusyRequests pins the pending rule for a
// new-work chain: its first wake is kept pending when it wakes no one, even
// with busy requests parked; a busy request parking does not take it, an idle
// one does; and a later pass of the same chain that wakes no one keeps nothing,
// as for every other chain.
func TestHandoff_NewWorkKeptPendingPastBusyRequests(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	hooks := countHooks(r)
	busy := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A", busy: true}, 1)

	h := newHandoff("q", handoffNewWork)
	if got := r.handOff(h, "", 1); got != 0 {
		t.Fatalf("handOff with only a busy request parked = %d, want 0", got)
	}
	if recorded, _, _ := hooks.get(); recorded != 1 {
		t.Fatalf("pending recorded = %d, want 1", recorded)
	}

	woken, by := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "B", busy: true}, r.ticket("q"), 50*time.Millisecond)
	if woken || by != nil {
		t.Fatalf("busy park = (%v, %p), want (false, nil): a busy request does not take new work's wake", woken, by)
	}
	woken, by = r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "C"}, r.ticket("q"), 5*time.Second)
	if !woken || by != h {
		t.Fatalf("idle park = (%v, %p), want (true, %p)", woken, by, h)
	}

	if got := r.handOff(h, "", 1); got != 0 {
		t.Fatalf("pass with only a busy request parked = %d, want 0", got)
	}
	if recorded, consumed, _ := hooks.get(); recorded != 1 || consumed != 1 {
		t.Errorf("hooks recorded, consumed = %d, %d; want 1, 1", recorded, consumed)
	}
	expectStillParked(t, "A", busy)
}

// TestHandoff_SkippedWorkerIsNeverWokenOrHandedTheChain pins a chain's skipped
// worker: it is never woken, preferred or not, does not count toward the
// wakes, and never takes the chain's pending hand-off.
func TestHandoff_SkippedWorkerIsNeverWokenOrHandedTheChain(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	a := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, 1)
	b := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "B"}, 2)
	c := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "C"}, 3)

	h := newHandoff("q", handoffNewWork)
	h.skipWorker("A")
	if got := r.handOff(h, "A", 2); got != 2 {
		t.Fatalf("handOff = %d, want 2 (B and C, not the skipped A)", got)
	}
	expectWoken(t, "B", b, h)
	expectWoken(t, "C", c, h)
	expectStillParked(t, "A", a)

	pending := newHandoff("q", handoffNewWork)
	pending.skipWorker("A")
	h2 := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, 2)
	if got := r.handOff(pending, "", 1); got != 0 {
		t.Fatalf("handOff with only A parked = %d, want 0", got)
	}
	expectStillParked(t, "A's second request", h2)
	woken, by := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, r.ticket("q"), 50*time.Millisecond)
	if woken || by != nil {
		t.Fatalf("A's park = (%v, %p), want (false, nil): A never takes the chain", woken, by)
	}
	woken, by = r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "D"}, r.ticket("q"), 5*time.Second)
	if !woken || by != pending {
		t.Fatalf("D's park = (%v, %p), want (true, %p)", woken, by, pending)
	}
}

// TestHandoff_SkippedWildcardRequestIsNotReachable pins that a request of a
// worker the chain skips does not count as one the chain could still reach,
// so a queue-affiliated walk's verdict may stop the chain past it.
func TestHandoff_SkippedWildcardRequestIsNotReachable(t *testing.T) {
	ctx := t.Context()
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "f1")
	r := s.waiters
	h := newHandoff("q1", handoffNewWork)
	h.skipWorker("B")
	walker := store.Worker{ID: "A", QueueIDs: []string{"q1"}}
	startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "B"}, 1)
	if r.hasUnvisited(h, bus.WildcardQueueToken) {
		t.Error("hasUnvisited = true with only the skipped worker's request on the wildcard key")
	}
	if !s.verdictCoversChain(walker, h) {
		t.Error("verdictCoversChain = false, want true: the only wildcard request is one the chain skips")
	}
	startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "C"}, 2)
	if !r.hasUnvisited(h, bus.WildcardQueueToken) {
		t.Error("hasUnvisited = false with C's request on the wildcard key")
	}
	if s.verdictCoversChain(walker, h) {
		t.Error("verdictCoversChain = true, want false: C's wildcard request is reachable")
	}
}

// TestHandoff_BusyParkerUnderASkip pins a chain's skip on a busy request: a
// skipped busy request is not woken even when preferred, and does not take
// the chain's pending hand-off, which a busy request of another worker takes
// (only a new-work chain's pending hand-off is withheld from busy requests).
func TestHandoff_BusyParkerUnderASkip(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	a := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A", busy: true}, 1)
	h := newHandoff("q", handoffTerminal)
	h.skipWorker("A")
	if got := r.handOff(h, "A", 1); got != 0 {
		t.Fatalf("handOff preferring the skipped busy A = %d, want 0", got)
	}
	expectStillParked(t, "A", a)

	pending := newHandoff("q2", handoffTerminal)
	pending.skipWorker("A")
	if got := r.handOff(pending, "", 1); got != 0 {
		t.Fatalf("handOff with nothing parked on q2 = %d, want 0", got)
	}
	woken, by := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q2", workerID: "A", busy: true}, r.ticket("q2"), 50*time.Millisecond)
	if woken || by != nil {
		t.Fatalf("A's busy park = (%v, %p), want (false, nil)", woken, by)
	}
	woken, by = r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q2", workerID: "B", busy: true}, r.ticket("q2"), 5*time.Second)
	if !woken || by != pending {
		t.Fatalf("B's busy park = (%v, %p), want (true, %p)", woken, by, pending)
	}
}

// fakeClock is a settable time source for a waiter registry.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// clockedScheduler returns a scheduler whose lease waiter registry reads clk.
func clockedScheduler(t *testing.T) (*Scheduler, *fakeClock) {
	t.Helper()
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "f1")
	clk := &fakeClock{t: time.Now()}
	s.waiters.now = clk.now
	return s, clk
}

// TestHandoff_ExpiredPendingIsNotTaken pins a pending hand-off's expiry: one
// heartbeat-sweep interval after it was recorded, a request that parks does
// not take it, and it counts as dropped.
func TestHandoff_ExpiredPendingIsNotTaken(t *testing.T) {
	s, clk := clockedScheduler(t)
	s.WakeQueueForTasks("q1", "f1", 1)
	if got := handoffEvents(s, "pending_recorded"); got != 1 {
		t.Fatalf(`hand-offs{event="pending_recorded"} = %d, want 1`, got)
	}

	clk.advance(s.cfg.HeartbeatSweepInterval)
	woken, by := s.waiters.park(t.Context(), parkSpec{reqID: s.waiters.newRequestID(), key: "q1", workerID: "w1"},
		s.waiters.ticket("q1"), 50*time.Millisecond)
	if woken || by != nil {
		t.Fatalf("park after the expiry = (%v, %p), want (false, nil)", woken, by)
	}
	if got := handoffEvents(s, "pending_consumed"); got != 0 {
		t.Errorf(`hand-offs{event="pending_consumed"} = %d, want 0`, got)
	}
	if got := handoffEvents(s, "pending_dropped"); got != 1 {
		t.Errorf(`hand-offs{event="pending_dropped"} = %d, want 1 (the expired hand-off)`, got)
	}
}

// pendingOn returns how many hand-offs are pending on key.
func pendingOn(r *waiterRegistry, key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending[key])
}

// TestHandoff_SkippedPendingExpiresOnASingleWorkerQueue covers a queue whose
// only worker is skipped by every requeue wake (the task avoids it): each wake
// is kept pending, and none is ever taken. The pending hand-offs fill the
// queue's key up to the cap and then expire, so after a sweep interval the key
// takes a new pending hand-off again and never holds more than the cap.
func TestHandoff_SkippedPendingExpiresOnASingleWorkerQueue(t *testing.T) {
	s, clk := clockedScheduler(t)
	startPark(t.Context(), t, s.waiters, parkSpec{reqID: s.waiters.newRequestID(), key: "q1", workerID: "w1"}, 1)
	requeue := func() { s.wakeQueueForTasks("q1", "f1", "", "w1", 1) }

	for range maxPendingHandoffs + 2 {
		requeue()
		if got := pendingOn(s.waiters, "q1"); got > maxPendingHandoffs {
			t.Fatalf("pending on q1 = %d, want at most %d", got, maxPendingHandoffs)
		}
	}
	if got := handoffEvents(s, "pending_recorded"); got != maxPendingHandoffs {
		t.Fatalf(`hand-offs{event="pending_recorded"} = %d, want %d`, got, maxPendingHandoffs)
	}

	clk.advance(s.cfg.HeartbeatSweepInterval)
	requeue()
	if got := handoffEvents(s, "pending_recorded"); got != maxPendingHandoffs+1 {
		t.Errorf(`hand-offs{event="pending_recorded"} after the expiry = %d, want %d`, got, maxPendingHandoffs+1)
	}
	if got := pendingOn(s.waiters, "q1"); got != 1 {
		t.Errorf("pending on q1 after the expiry = %d, want 1 (the new hand-off)", got)
	}
	if got := handoffEvents(s, "pending_dropped"); got != 2+maxPendingHandoffs {
		t.Errorf(`hand-offs{event="pending_dropped"} = %d, want %d (2 past the cap, %d expired)`,
			got, 2+maxPendingHandoffs, maxPendingHandoffs)
	}
}

// TestHandoff_PendingRecordedOnTheKeysWithRoom pins that a chain that wakes no
// one is recorded as pending on each of its keys that has room, and not
// dropped while at least one key took it: with the wildcard key full, a chain
// for q is pending on q alone, a request parking on the wildcard key does not
// take it, and one parking on q does.
func TestHandoff_PendingRecordedOnTheKeysWithRoom(t *testing.T) {
	r := newWaiterRegistry()
	hooks := countHooks(r)
	for i := range maxPendingHandoffs {
		if got := r.handOff(newHandoff("r", handoffSweep), "", 1); got != 0 {
			t.Fatalf("handOff %d on r = %d, want 0", i, got)
		}
	}
	h := newHandoff("q", handoffSweep)
	if got := r.handOff(h, "", 1); got != 0 {
		t.Fatalf("handOff on q = %d, want 0", got)
	}
	if got := pendingOn(r, "q"); got != 1 {
		t.Fatalf("pending on q = %d, want 1", got)
	}
	if got := pendingOn(r, bus.WildcardQueueToken); got != maxPendingHandoffs {
		t.Fatalf("pending on the wildcard key = %d, want %d", got, maxPendingHandoffs)
	}
	if recorded, _, dropped := hooks.get(); recorded != maxPendingHandoffs+1 || dropped != 0 {
		t.Fatalf("hooks recorded, dropped = %d, %d; want %d, 0", recorded, dropped, maxPendingHandoffs+1)
	}

	woken, by := r.park(context.Background(), parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken},
		r.ticket(bus.WildcardQueueToken), time.Second)
	if !woken || by == nil || by == h || by.queue() != "r" {
		t.Fatalf("wildcard park = (%v, %p), want an r chain", woken, by)
	}
	woken, by = r.park(context.Background(), parkSpec{reqID: r.newRequestID(), key: "q"}, r.ticket("q"), time.Second)
	if !woken || by != h {
		t.Fatalf("q park = (%v, %p), want (true, %p)", woken, by, h)
	}
	if got := pendingOn(r, "q"); got != 0 {
		t.Errorf("pending on q after the take = %d, want 0", got)
	}
}

// TestHandoff_PreferredWorkerCountsTowardN pins handOff with n > 1 and a
// preferred worker: the preferred worker's request is woken first, busy or
// not, and counts as one of the n; the rest are the longest-parked idle
// requests.
func TestHandoff_PreferredWorkerCountsTowardN(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	x := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "X"}, 1)
	y := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "Y"}, 2)
	z := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "Z"}, 3)
	w := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "other", workerID: "W", busy: true}, 4)

	h := newHandoff("q", handoffTerminal)
	if got := r.handOff(h, "W", 3); got != 3 {
		t.Fatalf("handOff = %d, want 3", got)
	}
	expectWoken(t, "W", w, h)
	expectWoken(t, "X", x, h)
	expectWoken(t, "Y", y, h)
	expectStillParked(t, "Z", z)
}

// TestHandoff_WorkerTicketSeesAHandOffNamingIt covers a request that read the
// store before a hand-off named its worker and parks after it: the hand-off
// woke no one (the only request parked was busy) and was not kept pending, yet
// the late request walks again as woken by it, busy or not. A request of
// another worker, or one whose ticket was taken after the hand-off, parks.
func TestHandoff_WorkerTicketSeesAHandOffNamingIt(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%v", busy), func(t *testing.T) {
			ctx := t.Context()
			r := newWaiterRegistry()
			hooks := countHooks(r)
			exhausted := 0
			r.setExhaustedHook(func() { exhausted++ })
			startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "B", busy: true}, 1)
			before := r.ticketFor("q", "W")
			other := r.ticketFor("q", "V")

			h := newHandoff("q", handoffTerminal)
			if got := r.handOff(h, "W", 1); got != 0 {
				t.Fatalf("handOff = %d, want 0", got)
			}
			if recorded, _, _ := hooks.get(); recorded != 0 || exhausted != 1 {
				t.Fatalf("pending recorded, exhausted = %d, %d; want 0, 1", recorded, exhausted)
			}

			woken, by := r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "W", busy: busy}, before, time.Second)
			if !woken || by != h {
				t.Fatalf("W's park = (%v, %p), want (true, %p)", woken, by, h)
			}
			woken, by = r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "V"}, other, 50*time.Millisecond)
			if woken || by != nil {
				t.Errorf("V's park = (%v, %p), want (false, nil)", woken, by)
			}
			woken, by = r.park(ctx, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "W", busy: busy},
				r.ticketFor("q", "W"), 50*time.Millisecond)
			if woken || by != nil {
				t.Errorf("W's park with a ticket taken after = (%v, %p), want (false, nil)", woken, by)
			}
		})
	}
}

// TestHandoff_KeyTicketSeesANewWorkChain covers a request that read the store
// before a new-work chain started on its key and parks after the chain woke
// someone else: an idle request walks again as woken by the chain; a busy one,
// one the chain skips, and one whose ticket names another key park.
func TestHandoff_KeyTicketSeesANewWorkChain(t *testing.T) {
	tests := []struct {
		name  string
		spec  parkSpec
		key   string
		woken bool
	}{
		{"idle on the chain's key", parkSpec{key: "q", workerID: "V"}, "q", true},
		{"idle on the wildcard key", parkSpec{key: bus.WildcardQueueToken, workerID: "V"}, bus.WildcardQueueToken, true},
		{"busy", parkSpec{key: "q", workerID: "V", busy: true}, "q", false},
		{"skipped by the chain", parkSpec{key: "q", workerID: "S"}, "q", false},
		{"another key", parkSpec{key: "r", workerID: "V"}, "r", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			r := newWaiterRegistry()
			a := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "A"}, 1)
			ticket := r.ticketFor(tt.key, tt.spec.workerID)

			h := newHandoff("q", handoffNewWork)
			h.skipWorker("S")
			if got := r.handOff(h, "", 1); got != 1 {
				t.Fatalf("handOff = %d, want 1", got)
			}
			expectWoken(t, "A", a, h)

			p := tt.spec
			p.reqID = r.newRequestID()
			woken, by := r.park(ctx, p, ticket, 50*time.Millisecond)
			if tt.woken && (!woken || by != h) {
				t.Fatalf("park = (%v, %p), want (true, %p)", woken, by, h)
			}
			if !tt.woken && (woken || by != nil) {
				t.Fatalf("park = (%v, %p), want (false, nil)", woken, by)
			}
		})
	}
}

// TestHandoff_PassesOverOtherFarms pins a chain whose farm is known: it never
// wakes a request whose walks read only another farm, preferred or not, and
// wakes requests of its own farm and of every farm.
func TestHandoff_PassesOverOtherFarms(t *testing.T) {
	ctx := t.Context()
	r := newWaiterRegistry()
	b := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "B", farmID: "f2"}, 1)
	a := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: bus.WildcardQueueToken, workerID: "A", farmID: "f1"}, 2)
	u := startPark(ctx, t, r, parkSpec{reqID: r.newRequestID(), key: "q", workerID: "U"}, 3)

	h := newHandoff("q", handoffTerminal).inFarm("f1")
	if got := r.handOff(h, "B", 3); got != 2 {
		t.Fatalf("handOff = %d, want 2", got)
	}
	expectWoken(t, "A", a, h)
	expectWoken(t, "U", u, h)
	expectStillParked(t, "B", b)
	if r.hasUnvisited(h, bus.WildcardQueueToken) {
		t.Error("hasUnvisited(wildcard) = true with only f2's request parked there, want false")
	}

	unknown := newHandoff("q", handoffTerminal)
	if got := r.handOff(unknown, "", 1); got != 1 {
		t.Fatalf("handOff of a chain of no known farm = %d, want 1", got)
	}
	expectWoken(t, "B by a chain of no known farm", b, unknown)
}

// TestHandoff_PendingLivesOneSweepInterval pins the pending hand-off's
// lifetime to the scheduler's heartbeat-sweep interval (the default when the
// configured one is 0): a request parking just before the interval has passed
// takes the pending hand-off, and one parking once it has passed does not.
func TestHandoff_PendingLivesOneSweepInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, 7 * time.Second} {
		for _, tt := range []struct {
			name  string
			age   func(ttl time.Duration) time.Duration
			taken bool
		}{
			{"just before", func(ttl time.Duration) time.Duration { return ttl - time.Nanosecond }, true},
			{"at", func(ttl time.Duration) time.Duration { return ttl }, false},
		} {
			t.Run(fmt.Sprintf("interval=%v/%s", interval, tt.name), func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.FarmID = "f1"
				cfg.HeartbeatSweepInterval = interval
				s := New(cfg, newCheckedFake(t), &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), ws.NoopNotifier{}, nil)
				s.ctx = t.Context()
				clk := &fakeClock{t: time.Now()}
				s.waiters.now = clk.now
				ttl := 7 * time.Second
				if interval == 0 {
					ttl = DefaultConfig().HeartbeatSweepInterval
				}

				s.WakeQueueForTasks("q1", "f1", 1)
				clk.advance(tt.age(ttl))
				woken, by := s.waiters.park(t.Context(),
					parkSpec{reqID: s.waiters.newRequestID(), key: "q1", workerID: "w1"},
					s.waiters.ticketFor("q1", "w1"), 50*time.Millisecond)
				if woken != tt.taken || (by != nil) != tt.taken {
					t.Fatalf("park after %v = (%v, %p), want taken=%v", tt.age(ttl), woken, by, tt.taken)
				}
				wantDropped := 0
				if !tt.taken {
					wantDropped = 1
				}
				if got := handoffEvents(s, "pending_dropped"); got != wantDropped {
					t.Errorf(`hand-offs{event="pending_dropped"} = %d, want %d`, got, wantDropped)
				}
			})
		}
	}
}

// chainMarks returns how many workers and keys hold a chain mark.
func chainMarks(r *waiterRegistry) (workers, keys int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.workerMarks), len(r.keyMarks)
}

// TestHandoff_ChainMarksExpireWithTheirLifetime: the registry remembers the
// latest chain that named each worker and the latest new-work chain on each
// key, for a request that read the store before the chain and parks after it.
// Those marks are dropped once at least the mark lifetime old, so workers and
// queues that come and go do not grow the registry; a mark younger than that
// still wakes the request that missed it.
func TestHandoff_ChainMarksExpireWithTheirLifetime(t *testing.T) {
	const ttl = 10 * time.Second
	for _, tt := range []struct {
		name  string
		age   time.Duration
		woken bool
	}{
		{"just before", ttl - time.Nanosecond, true},
		{"at", ttl, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newWaiterRegistry()
			clk := &fakeClock{t: time.Now()}
			r.now = clk.now
			r.setMarkTTL(ttl)

			ticket := r.ticketFor("q", "w1")
			// The chain naming w1 is on another key, so only w1's mark, not a
			// pending hand-off on "q", can wake w1's request below.
			named := newHandoff("other", handoffTerminal)
			r.handOff(named, "w1", 1)
			r.handOff(newHandoff("gone", handoffNewWork), "", 1)
			w0, k0 := chainMarks(r)
			if w0 != 1 || k0 == 0 {
				t.Fatalf("marks = %d workers, %d keys, want 1 worker and some keys", w0, k0)
			}

			clk.advance(tt.age)
			r.handOff(newHandoff("q2", handoffTerminal), "w2", 1)
			wantWorkers, wantKeys := 2, k0
			if !tt.woken {
				wantWorkers, wantKeys = 1, 0
			}
			if w, k := chainMarks(r); w != wantWorkers || k != wantKeys {
				t.Fatalf("marks after %v = %d workers, %d keys, want %d, %d", tt.age, w, k, wantWorkers, wantKeys)
			}

			woken, by := r.park(t.Context(), parkSpec{reqID: r.newRequestID(), key: "q", workerID: "w1"}, ticket, 50*time.Millisecond)
			if tt.woken && (!woken || by != named) {
				t.Fatalf("park = (%v, %p), want (true, %p)", woken, by, named)
			}
			if !tt.woken && (woken || by != nil) {
				t.Fatalf("park = (%v, %p), want (false, nil)", woken, by)
			}
		})
	}
}

// TestHandoff_ChainMarksLiveUpToTwoLifetimes: marks are swept at most once per
// lifetime, so one recorded just after a sweep survives the next sweep and is
// dropped by the one after: it lives between one and two lifetimes.
func TestHandoff_ChainMarksLiveUpToTwoLifetimes(t *testing.T) {
	const ttl = 10 * time.Second
	r := newWaiterRegistry()
	clk := &fakeClock{t: time.Now()}
	r.now = clk.now
	r.setMarkTTL(ttl)

	r.handOff(newHandoff("q", handoffTerminal), "early", 1) // sweeps (nothing) at t0
	clk.advance(ttl / 2)
	r.handOff(newHandoff("q", handoffTerminal), "late", 1) // no sweep: one at t0
	clk.advance(ttl / 2)
	r.pruneMarks() // t0+ttl: early is ttl old, late ttl/2
	if got := markedWorkers(r); !slices.Equal(got, []string{"late"}) {
		t.Fatalf("after the sweep at t0+ttl, marked = %v, want [late]", got)
	}
	clk.advance(ttl / 2)
	r.pruneMarks() // t0+1.5ttl: late is ttl old, but the last sweep was ttl/2 ago
	if got := markedWorkers(r); !slices.Equal(got, []string{"late"}) {
		t.Fatalf("at t0+1.5ttl, marked = %v, want [late] (no sweep yet)", got)
	}
	clk.advance(ttl / 2)
	r.pruneMarks() // t0+2ttl
	if got := markedWorkers(r); len(got) != 0 {
		t.Fatalf("after the sweep at t0+2ttl, marked = %v, want none", got)
	}
}

// markedWorkers returns the workers holding a chain mark, sorted.
func markedWorkers(r *waiterRegistry) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.workerMarks))
}

// TestNew_ChainMarksOutliveTheLeaseHold pins the lifetime New gives chain
// marks: at least the sweep interval and at least the lease hold. A request
// takes its ticket after its hold's deadline is set, so one whose mark was
// dropped before it parked has passed that deadline, parks for no time, and
// asks again at once.
func TestNew_ChainMarksOutliveTheLeaseHold(t *testing.T) {
	for _, interval := range []time.Duration{time.Second, DefaultConfig().HeartbeatSweepInterval, 5 * time.Minute} {
		t.Run(interval.String(), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.HeartbeatSweepInterval = interval
			s := New(cfg, newCheckedFake(t), &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), ws.NoopNotifier{}, nil)
			s.waiters.mu.Lock()
			got := s.waiters.markTTL
			s.waiters.mu.Unlock()
			if got < s.leaseHoldTimeout || got < interval {
				t.Fatalf("mark lifetime = %v, want at least the lease hold %v and the sweep interval %v",
					got, s.leaseHoldTimeout, interval)
			}
		})
	}
}

// TestSweep_PrunesChainMarks: a farm that goes quiet starts no chain, so the
// heartbeat sweep drops expired chain marks itself rather than leaving them,
// and the chains they hold, until the next hand-off.
func TestSweep_PrunesChainMarks(t *testing.T) {
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "f1")
	clk := &fakeClock{t: time.Now()}
	s.waiters.now = clk.now
	s.waiters.handOff(newHandoff("q1", handoffTerminal), "w1", 1)
	if w, _ := chainMarks(s.waiters); w != 1 {
		t.Fatalf("marked workers = %d, want 1", w)
	}
	s.waiters.mu.Lock()
	ttl := s.waiters.markTTL
	s.waiters.mu.Unlock()
	clk.advance(ttl)
	s.sweepOnce(t.Context())
	if w, k := chainMarks(s.waiters); w != 0 || k != 0 {
		t.Fatalf("marks after a sweep past their lifetime = %d workers, %d keys, want none", w, k)
	}
}
