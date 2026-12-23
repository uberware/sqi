// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
)

// gateLeaseStore holds one worker's LeaseTask calls until release is closed
// or the call's context ends: entered is closed when the first one arrives.
// Once released, a call returns result when it is set and goes to the store
// otherwise.
type gateLeaseStore struct {
	store.Store

	worker  string
	result  *store.LeaseResult
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGateLeaseStore(inner store.Store, worker string, result *store.LeaseResult) *gateLeaseStore {
	return &gateLeaseStore{
		Store: inner, worker: worker, result: result,
		entered: make(chan struct{}), release: make(chan struct{}),
	}
}

func (g *gateLeaseStore) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	if req.WorkerID == g.worker {
		g.once.Do(func() { close(g.entered) })
		select {
		case <-g.release:
		case <-ctx.Done():
			return store.LeaseResult{}, ctx.Err()
		}
		if g.result != nil {
			return *g.result, nil
		}
	}
	return g.Store.LeaseTask(ctx, req)
}

// assertLeaseOutcomes checks every outcome of sqi_scheduler_lease_outcomes_total
// against want (absent outcomes want 0).
func assertLeaseOutcomes(t *testing.T, s *Scheduler, want map[string]float64) {
	t.Helper()
	for _, o := range leaseOutcomeLabels {
		if got := testutil.ToFloat64(s.metrics.SchedulerLeaseOutcomes.WithLabelValues(o)); got != want[o] {
			t.Errorf("sqi_scheduler_lease_outcomes_total{outcome=%q} = %v, want %v", o, got, want[o])
		}
	}
}

// assertMarkEvents checks the events of sqi_scheduler_lease_marks_total
// named in want; events want leaves out are not checked, since whether a walk
// had to wait can depend on timing.
func assertMarkEvents(t *testing.T, s *Scheduler, want map[string]float64) {
	t.Helper()
	for event, n := range want {
		if got := testutil.ToFloat64(s.metrics.SchedulerLeaseMarks.WithLabelValues(event)); got != n {
			t.Errorf("sqi_scheduler_lease_marks_total{event=%q} = %v, want %v", event, got, n)
		}
	}
}

// waitMarkEvent waits until sqi_scheduler_lease_marks_total{event} reaches n.
// A test that must act only after a walk has checked a task's mark waits for
// the event that check counts: the walk's page read returning does not mean
// it has reached the mark.
func waitMarkEvent(t *testing.T, s *Scheduler, event string, n float64) {
	t.Helper()
	const timeout = 10 * time.Second
	counter := s.metrics.SchedulerLeaseMarks.WithLabelValues(event)
	deadline := time.Now().Add(timeout)
	for testutil.ToFloat64(counter) < n {
		if time.Now().After(deadline) {
			t.Fatalf("sqi_scheduler_lease_marks_total{event=%q} = %v after %v, want %v",
				event, testutil.ToFloat64(counter), timeout, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// assertAssignedTo checks that task id is assigned to worker.
func assertAssignedTo(t *testing.T, st store.Store, id, worker string) {
	t.Helper()
	task, err := st.GetTask(t.Context(), id)
	if err != nil {
		t.Fatalf("GetTask %s: %v", id, err)
	}
	if task.Status != store.TaskStatusAssigned || task.AssignedWorkerID != worker {
		t.Errorf("task %s: status %s, worker %q; want assigned to %q", id, task.Status, task.AssignedWorkerID, worker)
	}
}

// startWalk runs walk in a goroutine and returns its result channel.
func startWalk(ctx context.Context, walk *leaseWalk) <-chan error {
	done := make(chan error, 1)
	go func() { done <- walk.walk(ctx, "f1") }()
	return done
}

// TestLeaseWalk_ConcurrentWalksLoseNoLeases pins that walks draining one step
// together spend one lease transaction per task: each passes over the tasks
// the others are leasing instead of racing for them.
func TestLeaseWalk_ConcurrentWalksLoseNoLeases(t *testing.T) {
	const tasks = 16
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			seedWalkFarm(t, st, nil)
			one := 1
			cores := make([]*int, tasks)
			for i := range cores {
				cores[i] = &one
			}
			submitReadyWith(t, st, "q1", cores, nil, nil)
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.leaseMarkWaitBudget = 10 * time.Second

			got := leaseConcurrently(t, s, registerRoundWorkers(t, st, 0, 2, 8))
			if leased := got[0] + got[1]; leased != tasks {
				t.Errorf("leased %d tasks (%v), want %d", leased, got, tasks)
			}
			assertLeaseOutcomes(t, s, map[string]float64{"leased": tasks})
			assertMarkEvents(t, s, map[string]float64{"budget_spent": 0})
		})
	}
}

// TestLeaseWalk_DeferredTaskAfterOtherWalk pins what a walk does with a task
// another walk was leasing when it read its page: it leases the task when the
// other lease did not take it (a lost lease leaves it ready for other workers,
// whatever its cause), and makes no lease transaction for it when it did.
func TestLeaseWalk_DeferredTaskAfterOtherWalk(t *testing.T) {
	cases := []struct {
		name       string
		result     *store.LeaseResult // walk A's lease result; nil leases for real
		wantBLease int
		want       map[string]float64
		wantMarks  map[string]float64
	}{
		{
			name:       "other lease lost",
			result:     &store.LeaseResult{Outcome: store.LeaseLost},
			wantBLease: 1,
			want:       map[string]float64{"lost": 1, "leased": 1},
			wantMarks:  map[string]float64{"deferred": 1, "passed_over": 0, "budget_spent": 0},
		},
		{
			name:      "other lease took it",
			want:      map[string]float64{"leased": 1},
			wantMarks: map[string]float64{"deferred": 1, "passed_over": 1, "budget_spent": 0},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newCheckedFake(t)
			a := seedWalkFarm(t, inner, nil)
			b := registerRoundWorkers(t, inner, 0, 1, 4)[0]
			one := 1
			ids := submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
			gate := newGateLeaseStore(inner, a.ID, tc.result)
			s := newMetricsScheduler(gate, &recordBus{}, "f1")
			s.leaseMarkWaitBudget = 10 * time.Second

			aDone := startWalk(t.Context(), s.newLeaseWalk(a, a.Resources()))
			<-gate.entered
			bWalk := s.newLeaseWalk(b, b.Resources())
			bDone := startWalk(t.Context(), bWalk)
			waitMarkEvent(t, s, "deferred", 1)
			close(gate.release)
			if err := <-aDone; err != nil {
				t.Fatalf("walk A: %v", err)
			}
			if err := <-bDone; err != nil {
				t.Fatalf("walk B: %v", err)
			}

			if got := len(bWalk.batch); got != tc.wantBLease {
				t.Errorf("walk B leased %d tasks, want %d", got, tc.wantBLease)
			}
			if tc.wantBLease == 1 {
				assertAssignedTo(t, inner, ids[0], b.ID)
			}
			assertLeaseOutcomes(t, s, tc.want)
			assertMarkEvents(t, s, tc.wantMarks)
		})
	}
}

// TestLeaseWalk_DeferredTaskAfterUnbuiltLease pins that a task whose mark is
// resolved without a lease (the other walk's build failed for its worker) is
// leased by the walk that set it aside.
func TestLeaseWalk_DeferredTaskAfterUnbuiltLease(t *testing.T) {
	inner := newCheckedFake(t)
	b := seedWalkFarm(t, inner, nil)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	s.leaseMarkWaitBudget = 10 * time.Second

	other, _ := s.leaseMarks.claim(ids[0], s.leaseMarks.pageStamp())
	bWalk := s.newLeaseWalk(b, b.Resources())
	bDone := startWalk(t.Context(), bWalk)
	waitMarkEvent(t, s, "deferred", 1)
	other.resolve(false)
	if err := <-bDone; err != nil {
		t.Fatalf("walk: %v", err)
	}
	assertAssignedTo(t, inner, ids[0], b.ID)
	assertLeaseOutcomes(t, s, map[string]float64{"leased": 1})
	assertMarkEvents(t, s, map[string]float64{"deferred": 1, "passed_over": 0, "budget_spent": 0})
}

// TestLeaseWalk_ReReadiedAfterTakenMark pins that a task leased by another
// walk before this walk's page was read, and ready again since, is leased.
func TestLeaseWalk_ReReadiedAfterTakenMark(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	// The clock is frozen: the walk must order its page after the lease by
	// the marks' counter, not by a clock reading.
	clock := &fakeClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	s.leaseMarks.now = clock.now

	taken, _ := s.leaseMarks.claim(ids[0], s.leaseMarks.pageStamp())
	taken.resolve(true)

	walk := runWalk(t, s, w)
	if got := len(walk.batch); got != 1 {
		t.Fatalf("leased %d tasks, want 1", got)
	}
	assertAssignedTo(t, inner, ids[0], w.ID)
	assertMarkEvents(t, s, map[string]float64{"deferred": 0, "passed_over": 0, "waited": 0, "budget_spent": 0})
}

// TestLeaseWalk_OwnLeaseErrorResolvesMark pins that a walk whose own lease
// fails in the store leaves no mark behind for other walks to wait on.
func TestLeaseWalk_OwnLeaseErrorResolvesMark(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
	s := newMetricsScheduler(errLeaseStore{Store: inner}, &recordBus{}, "f1")

	if err := s.newLeaseWalk(w, w.Resources()).walk(t.Context(), "f1"); err == nil {
		t.Fatal("walk succeeded, want the store's error")
	}
	if got := s.leaseMarks.len(); got != 0 {
		t.Errorf("marks held after the walk = %d, want 0", got)
	}
}

// TestLeaseWalk_MarkWaitBudget pins that a walk waits for other walks' leases
// at most its budget in total, then leases the tasks it set aside anyway, and
// that the counters show it: both tasks set aside, the first waited on, both
// leased with the budget spent, and the time waited.
func TestLeaseWalk_MarkWaitBudget(t *testing.T) {
	const budget = 500 * time.Millisecond
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one, &one}, nil, nil)
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	s.leaseMarkWaitBudget = budget
	for _, id := range ids {
		s.leaseMarks.claim(id, s.leaseMarks.pageStamp()) // never resolved
	}

	start := time.Now()
	walk := runWalk(t, s, w)
	elapsed := time.Since(start)

	if got := len(walk.batch); got != 2 {
		t.Errorf("leased %d tasks, want 2", got)
	}
	if walk.markWait != 0 {
		t.Errorf("budget left = %v, want 0", walk.markWait)
	}
	if elapsed < budget || elapsed >= 2*budget {
		t.Errorf("walk took %v, want at least %v and under %v (one shared budget)", elapsed, budget, 2*budget)
	}
	assertMarkEvents(t, s, map[string]float64{"deferred": 2, "passed_over": 0, "waited": 1, "budget_spent": 2})
	if got := testutil.ToFloat64(s.metrics.SchedulerLeaseMarkWait); got < budget.Seconds() || got >= 2*budget.Seconds() {
		t.Errorf("sqi_scheduler_lease_mark_wait_seconds_total = %v, want at least %v and under %v", got, budget.Seconds(), 2*budget.Seconds())
	}
}

// TestLeaseWalk_MarkWaitEndsOnCancel pins that a walk waiting for another
// walk's lease stops waiting when its context ends.
func TestLeaseWalk_MarkWaitEndsOnCancel(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	s.leaseMarkWaitBudget = 10 * time.Second
	s.leaseMarks.claim(ids[0], s.leaseMarks.pageStamp()) // never resolved

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := time.Now()
	done := startWalk(ctx, s.newLeaseWalk(w, w.Resources()))
	waitMarkEvent(t, s, "waited", 1) // the walk is parking on the other mark
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("walk still waiting 5s after its context was canceled")
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("walk took %v after cancel, want under 1s", elapsed)
	}
	// The walk waited and gave up because its context ended, not because its
	// budget was spent.
	assertMarkEvents(t, s, map[string]float64{"deferred": 1, "waited": 1, "budget_spent": 0})
	if got := testutil.ToFloat64(s.metrics.SchedulerLeaseMarkWait); got >= 1 {
		t.Errorf("sqi_scheduler_lease_mark_wait_seconds_total = %v, want under 1", got)
	}
}

// TestLeaseWalk_MarkWaitEndsOnResolve pins what a walk counts when another
// walk's lease resolves while it waits: one task waited for, the time it
// waited, its budget charged for that time and not spent.
func TestLeaseWalk_MarkWaitEndsOnResolve(t *testing.T) {
	const (
		budget = 10 * time.Second
		hold   = 100 * time.Millisecond
	)
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	s.leaseMarkWaitBudget = budget
	other, _ := s.leaseMarks.claim(ids[0], s.leaseMarks.pageStamp())

	walk := s.newLeaseWalk(w, w.Resources())
	start := time.Now()
	done := startWalk(t.Context(), walk)
	waitMarkEvent(t, s, "waited", 1) // the walk is parking on the other mark
	time.Sleep(hold)
	other.resolve(false)
	if err := <-done; err != nil {
		t.Fatalf("walk: %v", err)
	}
	elapsed := time.Since(start)

	if got := len(walk.batch); got != 1 {
		t.Errorf("leased %d tasks, want 1", got)
	}
	assertMarkEvents(t, s, map[string]float64{"deferred": 1, "passed_over": 0, "waited": 1, "budget_spent": 0})
	// The time waited depends on when the walk starts its wait, which the test
	// cannot observe: a walk delayed after counting waited can find the mark
	// already resolved. The checks therefore hold for any timing: the budget is
	// charged exactly the time the counter recorded, and that time is no longer
	// than the walk ran.
	waited := testutil.ToFloat64(s.metrics.SchedulerLeaseMarkWait)
	if charged := (budget - walk.markWait).Seconds(); math.Abs(charged-waited) > 1e-9 {
		t.Errorf("budget charged %vs, but sqi_scheduler_lease_mark_wait_seconds_total = %v", charged, waited)
	}
	if waited > elapsed.Seconds() {
		t.Errorf("sqi_scheduler_lease_mark_wait_seconds_total = %v, more than the walk's %v", waited, elapsed)
	}
}

// TestLeaseWalk_DeferredRefusedLocationSpendsNoWait pins that a task set aside
// for another walk's lease, whose parameters name a location the walk has
// since refused, is skipped without waiting for that lease: the walk would not
// build it whatever the lease's outcome.
func TestLeaseWalk_DeferredRefusedLocationSpendsNoWait(t *testing.T) {
	const budget = time.Second
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, inStudioB)
	seedProjectsLocation(t, inner)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one, &one}, nil, tasksNameProjects)
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	s.leaseMarkWaitBudget = budget
	// The other walk holds the row's first task, so it is set aside before the
	// walk's own build of the second refuses the location, and the location is
	// refused by the time the set-aside task is revisited.
	s.leaseMarks.claim(readyOrder(t, inner, ids[0])[0], s.leaseMarks.pageStamp()) // never resolved

	walk := runWalk(t, s, w)

	if !walk.refusedLocs["projects"] {
		t.Fatalf("refused locations = %v, want projects", walk.refusedLocs)
	}
	if walk.built != 1 || len(walk.batch) != 0 {
		t.Errorf("built %d, leased %d; want 1 built (the walk's own task) and none leased", walk.built, len(walk.batch))
	}
	if walk.markWait != budget {
		t.Errorf("budget left = %v, want all %v: no wait on a task naming a refused location", walk.markWait, budget)
	}
	assertMarkEvents(t, s, map[string]float64{"deferred": 1, "waited": 0, "budget_spent": 0})
	if got := testutil.ToFloat64(s.metrics.SchedulerLeaseMarkWait); got != 0 {
		t.Errorf("sqi_scheduler_lease_mark_wait_seconds_total = %v, want 0", got)
	}
	for _, id := range ids {
		if got := mustTask(t, inner, id); got.Status != store.TaskStatusReady {
			t.Errorf("task %s = %q, want ready", id, got.Status)
		}
	}
}

// TestLeaseWalk_RefusedLocationTaskNotSetAside pins that a task naming a
// location the walk refused in an earlier row is skipped before its mark is
// looked at: it is neither claimed nor set aside, though another walk is
// leasing it.
func TestLeaseWalk_RefusedLocationTaskNotSetAside(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, inStudioB)
	seedProjectsLocation(t, inner)
	one := 1
	submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(100, tasksNameProjects))
	later := submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(0, tasksNameProjects))[0]
	s := newMetricsScheduler(inner, &recordBus{}, "f1")
	s.leaseMarks.claim(later, s.leaseMarks.pageStamp()) // never resolved

	walk := runWalk(t, s, w)

	if !walk.refusedLocs["projects"] || walk.built != 1 || len(walk.batch) != 0 {
		t.Fatalf("refused locations %v, built %d, leased %d; want projects refused by the first row's one build and nothing leased",
			walk.refusedLocs, walk.built, len(walk.batch))
	}
	assertMarkEvents(t, s, map[string]float64{"deferred": 0, "passed_over": 0, "waited": 0})
	if got := s.leaseMarks.len(); got != 1 {
		t.Errorf("marks held after the walk = %d, want 1 (the other walk's)", got)
	}
}

// TestLeaseWalk_UnbuiltTaskReleasesMark pins that a walk whose build of a task
// is refused for its worker (here, a location with no root in the worker's
// compute location) leaves no mark behind, whether the refusal is the task's
// own or its step's: another worker's walk then leases the tasks with none set
// aside or passed over.
func TestLeaseWalk_UnbuiltTaskReleasesMark(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*store.JobSubmission)
	}{
		{name: "the tasks name the location", mutate: tasksNameProjects},
		{name: "the job names the location", mutate: jobNamesProjects},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newCheckedFake(t)
			w := seedWalkFarm(t, inner, inStudioB)
			seedProjectsLocation(t, inner)
			rooted := registerWalkWorker(t, inner, "w2", func(w *store.Worker) { w.ComputeLocation = "studioA" })
			one := 1
			ids := submitReadyWith(t, inner, "q1", []*int{&one, &one}, nil, tc.mutate)
			s := newMetricsScheduler(inner, &recordBus{}, "f1")

			walk := runWalk(t, s, w)

			if walk.built != 1 || len(walk.batch) != 0 {
				t.Fatalf("built %d, leased %d; want one build refused and nothing leased", walk.built, len(walk.batch))
			}
			if got := s.leaseMarks.len(); got != 0 {
				t.Errorf("marks held after the walk = %d, want 0", got)
			}
			for _, id := range ids {
				if got := mustTask(t, inner, id); got.Status != store.TaskStatusReady || got.FailedAttempts != 0 {
					t.Errorf("task %s = %q (failed attempts %d), want ready and uncharged", id, got.Status, got.FailedAttempts)
				}
			}

			if got := len(runWalk(t, s, rooted).batch); got != len(ids) {
				t.Errorf("rooted worker leased %d tasks, want %d", got, len(ids))
			}
			assertMarkEvents(t, s, map[string]float64{"deferred": 0, "passed_over": 0})
		})
	}
}

// TestLeaseWalk_DeferredTaskThenLaterRow pins that a task set aside in a
// walk's first row holds up only that row: the walk leases the row's other
// tasks, then the set-aside one once the other walk's lease resolves (or
// passes over it when that lease took it), then the next row's tasks, in that
// order.
func TestLeaseWalk_DeferredTaskThenLaterRow(t *testing.T) {
	cases := []struct {
		name  string
		taken bool // whether the other walk's lease took the set-aside task
	}{
		{name: "other lease released it"},
		{name: "other lease took it", taken: true},
	}
	for _, tc := range cases {
		for name, st := range raceBackends(t) {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				w := seedWalkFarm(t, st, nil)
				one := 1
				first := submitReadyWith(t, st, "q1", []*int{&one, &one}, nil, atPriority(100, nil))
				later := submitReadyWith(t, st, "q1", []*int{&one, &one}, nil, atPriority(0, nil))
				firstRow := readyOrder(t, st, first[0])
				laterRow := readyOrder(t, st, later[0])
				s := newMetricsScheduler(st, &recordBus{}, "f1")
				s.leaseMarkWaitBudget = 10 * time.Second
				// The other walk holds the first row's first task.
				other, _ := s.leaseMarks.claim(firstRow[0], s.leaseMarks.pageStamp())

				walk := s.newLeaseWalk(w, w.Resources())
				done := startWalk(t.Context(), walk)
				waitMarkEvent(t, s, "waited", 1)
				other.resolve(tc.taken)
				if err := <-done; err != nil {
					t.Fatalf("walk: %v", err)
				}

				want, passedOver := []string{firstRow[1]}, 1.0
				if !tc.taken {
					want, passedOver = append(want, firstRow[0]), 0
				}
				want = append(want, laterRow...)
				if got := leasedTaskIDs(t, walk.batch); !slices.Equal(got, want) {
					t.Errorf("leased %v, want %v", got, want)
				}
				for _, id := range want {
					assertAssignedTo(t, st, id, w.ID)
				}
				assertMarkEvents(t, s, map[string]float64{
					"deferred": 1, "waited": 1, "passed_over": passedOver, "budget_spent": 0,
				})
			})
		}
	}
}

// readyOrder returns the IDs of the ready 1-core tasks in task id's step, in
// the order a walk reads them.
func readyOrder(t *testing.T, st store.Store, id string) []string {
	t.Helper()
	task, err := st.GetTask(t.Context(), id)
	if err != nil {
		t.Fatalf("GetTask %s: %v", id, err)
	}
	tasks, err := st.ListReadyTasksInStep(t.Context(), task.StepID, 1, "", time.Now().UTC(), store.TaskCursor{}, 10)
	if err != nil {
		t.Fatalf("ListReadyTasksInStep %s: %v", task.StepID, err)
	}
	ids := make([]string, 0, len(tasks))
	for _, tk := range tasks {
		ids = append(ids, tk.ID)
	}
	return ids
}
