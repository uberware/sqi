// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// walkCounter is a store that counts ListReadySteps calls, one per page of a
// lease walk, in all and by worker. Safe for concurrent use.
type walkCounter struct {
	store.Store

	n        atomic.Int64
	mu       sync.Mutex
	byWorker map[string]int
}

// newWalkCounter wraps st.
func newWalkCounter(st store.Store) *walkCounter {
	return &walkCounter{Store: st, byWorker: make(map[string]int)}
}

func (c *walkCounter) ListReadySteps(
	ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	c.n.Add(1)
	c.mu.Lock()
	c.byWorker[workerID]++
	c.mu.Unlock()
	return c.Store.ListReadySteps(ctx, farmID, queueIDs, workerID, now, after, limit)
}

// walks returns how many ListReadySteps calls the store has served.
func (c *walkCounter) walks() int {
	return int(c.n.Load())
}

// walksOfWorker returns how many ListReadySteps calls the store has served
// for workerID's walks.
func (c *walkCounter) walksOfWorker(workerID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byWorker[workerID]
}

// waitWalks polls until c has served exactly n ListReadySteps calls, and
// fails if it serves more.
func waitWalks(t *testing.T, c *walkCounter, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := c.walks()
		if got == n {
			return
		}
		if got > n || time.Now().After(deadline) {
			t.Fatalf("walks = %d, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// leaseOutcome is a lease request's reply: the leased task IDs, how long the
// request took, and any error decoding the reply.
type leaseOutcome struct {
	ids  []string
	took time.Duration
	err  error
}

// requestLease runs workerID's lease request on queueID in a goroutine and
// delivers its outcome on the returned channel.
func requestLease(s *Scheduler, workerID, queueID string) <-chan leaseOutcome {
	out := make(chan leaseOutcome, 1)
	go func() {
		req, err := json.Marshal(protocol.LeaseRequest{WorkerID: workerID})
		if err != nil {
			out <- leaseOutcome{err: err}
			return
		}
		start := time.Now()
		raw := s.handleLeaseRequest(workerID, queueID, req)
		res := leaseOutcome{took: time.Since(start)}
		res.ids, res.err = decodeLeaseReply(raw)
		out <- res
	}()
	return out
}

// decodeLeaseReply returns the task IDs a lease reply assigns.
func decodeLeaseReply(raw []byte) ([]string, error) {
	var rep protocol.LeaseReply
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, fmt.Errorf("unmarshal lease reply: %w", err)
	}
	ids := make([]string, 0, len(rep.Assignments))
	for _, a := range rep.Assignments {
		var m protocol.AssignMsg
		if err := json.Unmarshal(a, &m); err != nil {
			return nil, fmt.Errorf("unmarshal assignment: %w", err)
		}
		ids = append(ids, m.TaskID)
	}
	return ids, nil
}

// awaitLease waits for a lease outcome, failing after within.
func awaitLease(t *testing.T, ch <-chan leaseOutcome, within time.Duration) leaseOutcome {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatal(res.err)
		}
		return res
	case <-time.After(within):
		t.Fatalf("no lease reply within %v", within)
		return leaseOutcome{}
	}
}

// assertNoReply fails if ch delivers a reply now.
func assertNoReply(t *testing.T, ch <-chan leaseOutcome, what string) {
	t.Helper()
	select {
	case res := <-ch:
		t.Fatalf("%s replied with %v after %v, want it still parked", what, res.ids, res.took)
	default:
	}
}

// handoffScheduler returns a scheduler over a walk-counting fake store and the
// counter. Its context ends with the test, and every request still parked is
// then answered.
func handoffScheduler(t *testing.T) (*Scheduler, *walkCounter) {
	t.Helper()
	wc := newWalkCounter(newCheckedFake(t))
	s := newMetricsScheduler(wc, &recordBus{}, "f1")
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	t.Cleanup(cancel)
	return s, wc
}

// registerWalkWorker registers an online 4-core linux worker id in farm f1,
// with mutate (nil for none) applied first. Farm f1 and queue q1 must exist.
func registerWalkWorker(t *testing.T, st store.Store, id string, mutate func(*store.Worker)) store.Worker {
	t.Helper()
	now := time.Now().UTC()
	w := store.Worker{
		ID: id, FarmID: "f1", Hostname: "h-" + id, Status: store.WorkerStatusOnline,
		CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
	}
	if mutate != nil {
		mutate(&w)
	}
	reg, _, err := st.RegisterWorker(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// TestLease_FruitlessWakeReparksUntilItsHold pins that a woken request that
// finds nothing parks again for the rest of its hold instead of replying.
func TestLease_FruitlessWakeReparksUntilItsHold(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 400 * time.Millisecond
	seedWalkFarm(t, wc, nil)

	start := time.Now()
	ch := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	time.Sleep(time.Until(start.Add(100 * time.Millisecond)))
	if got := s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1); got != 1 {
		t.Fatalf("handOff woke %d, want 1", got)
	}
	waitWalks(t, wc, 2)
	time.Sleep(time.Until(start.Add(200 * time.Millisecond)))
	waitParked(t, s.waiters, 1)
	assertNoReply(t, ch, "the woken request")

	res := awaitLease(t, ch, 5*time.Second)
	if len(res.ids) != 0 {
		t.Fatalf("leased %v, want nothing", res.ids)
	}
	if res.took < 350*time.Millisecond {
		t.Fatalf("replied after %v, want about the %v hold", res.took, s.leaseHoldTimeout)
	}
}

// TestLease_RepakedRequestNeverExceedsItsHold pins that a request re-parked
// late in its hold replies when the original hold runs out, not a full hold
// after the wake.
func TestLease_RepakedRequestNeverExceedsItsHold(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 300 * time.Millisecond
	seedWalkFarm(t, wc, nil)

	start := time.Now()
	ch := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	time.Sleep(time.Until(start.Add(250 * time.Millisecond)))
	if got := s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1); got != 1 {
		t.Fatalf("handOff woke %d, want 1", got)
	}

	res := awaitLease(t, ch, 5*time.Second)
	if len(res.ids) != 0 {
		t.Fatalf("leased %v, want nothing", res.ids)
	}
	// A fresh hold from the wake would reply at about 550 ms.
	if res.took < s.leaseHoldTimeout || res.took > 500*time.Millisecond {
		t.Fatalf("replied after %v, want at the %v hold", res.took, s.leaseHoldTimeout)
	}
}

// TestLease_BusyWorkerParksBusy pins that a worker with no free cores parks
// busy: a hand-off passes over it unless it names that worker.
func TestLease_BusyWorkerParksBusy(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 30 * time.Second
	seedWalkFarm(t, wc, func(w *store.Worker) { w.CPUCount = 1 })
	holdOne(t, wc, "q1", nil, store.LeaseRequest{WorkerID: "w1"}, false)

	requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	h := newHandoff("q1", handoffTerminal)
	if got := s.waiters.handOff(h, "", 1); got != 0 {
		t.Fatalf("handOff woke %d, want the busy request skipped", got)
	}
	if got := s.waiters.handOff(h, "w1", 1); got != 1 {
		t.Fatalf("handOff naming w1 woke %d, want 1", got)
	}
}

// TestLease_HandoffPassedByVerdict pins how many more waiters a woken request
// passes its hand-off to, by its walk's verdict. w1, woken first, is parked
// before the other workers; the work is seeded after every request parked.
func TestLease_HandoffPassedByVerdict(t *testing.T) {
	one := 1
	cases := []struct {
		name    string
		workers map[string]func(*store.Worker) // besides w1, parked in ID order
		w1      func(*store.Worker)
		seed    func(t *testing.T, st store.Store) []string
		walks   int            // walks after the hand-off
		leased  map[string]int // tasks each worker is leased
	}{
		{
			name:    "leased and full passes to two",
			workers: map[string]func(*store.Worker){"w2": nil, "w3": nil},
			seed: func(t *testing.T, st store.Store) []string {
				t.Helper()
				return submitReadyIn(t, st, "q1", []*int{&one, &one, &one, &one}, nil)
			},
			walks:  3,
			leased: map[string]int{"w1": 4},
		},
		{
			name:    "blocked for everyone passes to none",
			workers: map[string]func(*store.Worker){"w2": nil},
			seed: func(t *testing.T, st store.Store) []string {
				t.Helper()
				fillPool(t, st, "license")
				return submitReadyIn(t, st, "q1", []*int{&one}, &store.StepHostRequirements{UsagePools: []string{"license"}})
			},
			walks: 1,
		},
		{
			name:    "worker-specific passes to one",
			w1:      func(w *store.Worker) { w.OS = "windows" },
			workers: map[string]func(*store.Worker){"w2": nil},
			seed: func(t *testing.T, st store.Store) []string {
				t.Helper()
				return submitReadyIn(t, st, "q1", []*int{&one}, onLinuxOnly)
			},
			walks:  2,
			leased: map[string]int{"w2": 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, wc := handoffScheduler(t)
			s.leaseHoldTimeout = 30 * time.Second
			seedWalkFarm(t, wc, tc.w1)
			replies := map[string]<-chan leaseOutcome{"w1": requestLease(s, "w1", "q1")}
			waitParked(t, s.waiters, 1)
			for _, id := range []string{"w2", "w3"} {
				mutate, ok := tc.workers[id]
				if !ok {
					continue
				}
				registerWalkWorker(t, wc, id, mutate)
				replies[id] = requestLease(s, id, "q1")
				waitParked(t, s.waiters, len(replies))
			}
			tc.seed(t, wc)
			base := wc.walks()

			s.waiters.handOff(newHandoff("q1", handoffTerminal), "w1", 1)
			waitWalks(t, wc, base+tc.walks)
			for id, want := range tc.leased {
				res := awaitLease(t, replies[id], 5*time.Second)
				if len(res.ids) != want {
					t.Errorf("%s leased %d tasks, want %d", id, len(res.ids), want)
				}
			}
			waitParked(t, s.waiters, len(replies)-len(tc.leased))
			time.Sleep(50 * time.Millisecond)
			if got := wc.walks() - base; got != tc.walks {
				t.Fatalf("walks after the hand-off = %d, want %d", got, tc.walks)
			}
		})
	}
}

// TestLease_AffiliatedWalkerDoesNotStopForWildcardWaiters pins that a walk
// over one queue never stops a chain that would reach a waiter on the
// wildcard key, whose worker may take work in queues the walk did not read.
func TestLease_AffiliatedWalkerDoesNotStopForWildcardWaiters(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 30 * time.Second
	one := 1
	seedWalkFarm(t, wc, func(w *store.Worker) { w.QueueIDs = []string{"q1"} })
	requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	registerWalkWorker(t, wc, "w2", nil)
	requestLease(s, "w2", bus.WildcardQueueToken)
	waitParked(t, s.waiters, 2)
	fillPool(t, wc, "license")
	submitReadyIn(t, wc, "q1", []*int{&one}, &store.StepHostRequirements{UsagePools: []string{"license"}})
	base := wc.walks()

	s.waiters.handOff(newHandoff("q1", handoffTerminal), "w1", 1)
	waitWalks(t, wc, base+2)
	waitParked(t, s.waiters, 2)
	time.Sleep(50 * time.Millisecond)
	if got := wc.walks() - base; got != 2 {
		t.Fatalf("walks after the hand-off = %d, want 2 (w1, then the wildcard waiter)", got)
	}
}

// TestLease_RefusedAfterParkPassesOne pins that a woken request refused before
// it walks replies empty and passes the hand-off to the next waiter.
func TestLease_RefusedAfterParkPassesOne(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 30 * time.Second
	seedWalkFarm(t, wc, nil)
	first := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	registerWalkWorker(t, wc, "w2", nil)
	second := requestLease(s, "w2", "q1")
	waitParked(t, s.waiters, 2)
	if _, err := wc.SetWorkerDisabled(t.Context(), "w1", true, ""); err != nil {
		t.Fatalf("SetWorkerDisabled: %v", err)
	}
	base := wc.walks()

	if got := s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1); got != 1 {
		t.Fatalf("handOff woke %d, want 1", got)
	}
	res := awaitLease(t, first, 5*time.Second)
	if len(res.ids) != 0 {
		t.Fatalf("disabled w1 leased %v, want nothing", res.ids)
	}
	waitWalks(t, wc, base+1) // w2's walk; w1 was refused before walking
	waitParked(t, s.waiters, 1)
	assertNoReply(t, second, "w2's request")
	if got := parkedOn(s.waiters, "q1"); got != 1 {
		t.Fatalf("requests parked on q1 = %d, want w2's", got)
	}
}

// TestLease_ShutdownEndsReparkedRequests pins that the scheduler's context
// ending answers every re-parked request at once.
func TestLease_ShutdownEndsReparkedRequests(t *testing.T) {
	wc := newWalkCounter(newCheckedFake(t))
	s := newMetricsScheduler(wc, &recordBus{}, "f1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.ctx = ctx
	s.leaseHoldTimeout = 30 * time.Second
	seedWalkFarm(t, wc, nil)
	var replies []<-chan leaseOutcome
	for _, id := range []string{"w1", "w2", "w3"} {
		if id != "w1" {
			registerWalkWorker(t, wc, id, nil)
		}
		replies = append(replies, requestLease(s, id, "q1"))
	}
	waitParked(t, s.waiters, 3)
	s.waiters.notifyAll()
	waitWalks(t, wc, 6)
	waitParked(t, s.waiters, 3)

	cancel()
	for i, ch := range replies {
		res := awaitLease(t, ch, 2*time.Second)
		if len(res.ids) != 0 {
			t.Errorf("request %d leased %v, want nothing", i, res.ids)
		}
		if res.took >= s.leaseHoldTimeout {
			t.Errorf("request %d replied after %v, want before its hold", i, res.took)
		}
	}
	waitParked(t, s.waiters, 0)
}

// TestLease_WalkMetrics pins the walk and hand-off counters for a request that
// walks fresh, parks, and walks again after a hand-off.
func TestLease_WalkMetrics(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 30 * time.Second
	seedWalkFarm(t, wc, nil)
	requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)

	s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1)
	waitWalks(t, wc, 2)
	waitParked(t, s.waiters, 1)

	walks := s.metrics.SchedulerLeaseWalks
	for _, c := range []struct {
		trigger, outcome string
		want             float64
	}{
		{"fresh", "blocked", 1},
		{"handoff", "blocked", 1},
		{"broadcast", "blocked", 0},
		{"sweep", "blocked", 0},
	} {
		if got := testutil.ToFloat64(walks.WithLabelValues(c.trigger, c.outcome)); got != c.want {
			t.Errorf("sqi_scheduler_lease_walks_total{trigger=%q,outcome=%q} = %v, want %v", c.trigger, c.outcome, got, c.want)
		}
	}
	handoffs := s.metrics.SchedulerLeaseHandoffs
	if got := testutil.ToFloat64(handoffs.WithLabelValues("stopped")); got != 1 {
		t.Errorf(`sqi_scheduler_lease_handoffs_total{event="stopped"} = %v, want 1`, got)
	}
	if got := testutil.ToFloat64(handoffs.WithLabelValues("passed")); got != 0 {
		t.Errorf(`sqi_scheduler_lease_handoffs_total{event="passed"} = %v, want 0`, got)
	}
}

// busyParkedOn returns how many requests are parked busy on key.
func busyParkedOn(r *waiterRegistry, key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	kw := r.parked[key]
	if kw == nil {
		return 0
	}
	return kw.busy.n
}

// TestLease_WokenRequestReparksBusy pins that a request parked idle, woken,
// whose walk then finds its worker's cores taken, parks again marked busy, so
// a chain for new work passes over it.
func TestLease_WokenRequestReparksBusy(t *testing.T) {
	s, wc := handoffScheduler(t)
	s.leaseHoldTimeout = 30 * time.Second
	seedWalkFarm(t, wc, func(w *store.Worker) { w.CPUCount = 1 })
	ch := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	if got := busyParkedOn(s.waiters, "q1"); got != 0 {
		t.Fatalf("busy requests on q1 = %d, want 0 before the core is taken", got)
	}
	holdOne(t, wc, "q1", nil, store.LeaseRequest{WorkerID: "w1"}, false)

	if got := s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1); got != 1 {
		t.Fatalf("handOff woke %d, want 1", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for busyParkedOn(s.waiters, "q1") != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("busy requests on q1 = %d, want 1 after the busy walk", busyParkedOn(s.waiters, "q1"))
		}
		time.Sleep(time.Millisecond)
	}
	if got := walksOf(s, leaseTriggerHandoff, "busy"); got != 1 {
		t.Errorf("hand-off walks that found the worker busy = %d, want 1", got)
	}
	if got := s.waiters.handOff(newHandoff("q1", handoffNewWork), "", 1); got != 0 {
		t.Errorf("new-work handOff woke %d, want the busy request passed over", got)
	}
	assertNoReply(t, ch, "w1's request")
}

// failingWalk is a walk-counting store whose ListReadySteps fails once armed.
type failingWalk struct {
	*walkCounter

	fail atomic.Bool
}

func (f *failingWalk) ListReadySteps(
	ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	if f.fail.Load() {
		return nil, errors.New("injected walk failure")
	}
	return f.walkCounter.ListReadySteps(ctx, farmID, queueIDs, workerID, now, after, limit)
}

// TestLease_FailedWalkAfterParkReplies pins that a woken request whose walk
// fails replies at once instead of parking again for the rest of its hold.
func TestLease_FailedWalkAfterParkReplies(t *testing.T) {
	f := &failingWalk{walkCounter: newWalkCounter(newCheckedFake(t))}
	s := newMetricsScheduler(f, &recordBus{}, "f1")
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	t.Cleanup(cancel)
	s.leaseHoldTimeout = 30 * time.Second
	seedWalkFarm(t, f, nil)
	ch := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)

	f.fail.Store(true)
	if got := s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1); got != 1 {
		t.Fatalf("handOff woke %d, want 1", got)
	}
	res := awaitLease(t, ch, 2*time.Second)
	if len(res.ids) != 0 {
		t.Fatalf("leased %v, want nothing", res.ids)
	}
	if got := walksOf(s, leaseTriggerHandoff, "error"); got != 1 {
		t.Errorf("hand-off walks that failed = %d, want 1", got)
	}
	waitParked(t, s.waiters, 0)
}

// TestLease_ReparkTicketIsTakenBeforeTheWalk pins the ticket a woken request
// parks again with: taken before its walk, so a broadcast that lands during
// the walk sends it straight back to walk (and lease the work the broadcast
// was for), while a broadcast that woke it does not keep waking it.
func TestLease_ReparkTicketIsTakenBeforeTheWalk(t *testing.T) {
	t.Run("broadcast during the walk", func(t *testing.T) {
		wc := newWalkCounter(newCheckedFake(t))
		g := newGatedWalk(wc, "w1", false)
		s := newMetricsScheduler(g, &recordBus{}, "f1")
		ctx, cancel := context.WithCancel(context.Background())
		s.ctx = ctx
		t.Cleanup(cancel)
		s.leaseHoldTimeout = 30 * time.Second
		seedWalkFarm(t, wc, nil)
		ch := requestLease(s, "w1", "q1")
		waitParked(t, s.waiters, 1)

		g.armed.Store(true)
		if got := s.waiters.handOff(newHandoff("q1", handoffTerminal), "", 1); got != 1 {
			t.Fatalf("handOff woke %d, want 1", got)
		}
		g.awaitRead(t)
		ids := submitReadyIn(t, wc, "q1", ones(1), nil)
		s.waiters.notify("q1")
		close(g.release)

		res := awaitLease(t, ch, 2*time.Second)
		if len(res.ids) != 1 || res.ids[0] != ids[0] {
			t.Fatalf("leased %v, want %v", res.ids, ids)
		}
	})
	t.Run("woken by a broadcast", func(t *testing.T) {
		s, wc := handoffScheduler(t)
		s.leaseHoldTimeout = 30 * time.Second
		seedWalkFarm(t, wc, nil)
		ch := requestLease(s, "w1", "q1")
		waitParked(t, s.waiters, 1)

		base := wc.walks()
		s.waiters.notify("q1")
		waitWalks(t, wc, base+1)
		waitParked(t, s.waiters, 1)
		time.Sleep(50 * time.Millisecond)
		if got := wc.walks() - base; got != 1 {
			t.Errorf("walks after the broadcast = %d, want 1", got)
		}
		assertNoReply(t, ch, "w1's request")
	})
}
