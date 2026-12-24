// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// needs is a step's host requirements for memoryMB and gpus; 0 states none.
func needs(memoryMB, gpus int) *store.StepHostRequirements {
	r := &store.StepHostRequirements{}
	for _, a := range []struct {
		name string
		min  int
	}{{store.AmountMemory, memoryMB}, {store.AmountGPU, gpus}} {
		if a.min > 0 {
			r.Amounts = append(r.Amounts, store.StepAmountRequirement{Name: a.name, Min: new(strconv.Itoa(a.min))})
		}
	}
	return r
}

// withResources returns a worker mutator setting its cores, memory and GPUs.
func withResources(cores, memoryMB, gpus int) func(*store.Worker) {
	return func(w *store.Worker) {
		w.CPUCount, w.RAMMb, w.GPUInfo = cores, memoryMB, store.GPUInfo{Count: gpus}
	}
}

// held is what workerID's tasks hold, on a machine of one core.
func held(t *testing.T, st store.Store, workerID string) store.Resources {
	t.Helper()
	c, err := st.GetWorkerCommitment(t.Context(), workerID)
	if err != nil {
		t.Fatalf("GetWorkerCommitment: %v", err)
	}
	return c.Held(1)
}

// leaseCount runs one lease for w and returns how many tasks it took.
func leaseCount(t *testing.T, s *Scheduler, w store.Worker) int {
	t.Helper()
	batch, err := s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	return len(batch)
}

// TestLease_BoundByEachResource pins that a lease stops at whichever of cores,
// memory and GPUs runs out first, and that a second request adds nothing.
func TestLease_BoundByEachResource(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		cores, memoryMB, gpus int
		tasks, want           int
	}{
		{name: "memory", cores: 1, memoryMB: 40, tasks: 4, want: 2},
		{name: "gpus", cores: 1, gpus: 1, tasks: 4, want: 2},
		{name: "cores", cores: 8, memoryMB: 10, gpus: 1, tasks: 4, want: 2},
		{name: "memory exactly full", cores: 1, memoryMB: 50, tasks: 4, want: 2},
		{name: "nothing stated", cores: 1, tasks: 4, want: 4},
		{name: "more than the worker has", cores: 1, memoryMB: 101, tasks: 1, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			w := seedWalkFarm(t, st, withResources(16, 100, 2))
			submitReadyIn(t, st, "q1", slices.Repeat([]*int{&tc.cores}, tc.tasks), needs(tc.memoryMB, tc.gpus))
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			if got := leaseCount(t, s, w); got != tc.want {
				t.Errorf("first lease took %d tasks, want %d", got, tc.want)
			}
			if got := leaseCount(t, s, w); got != 0 {
				t.Errorf("second lease took %d tasks, want none", got)
			}
		})
	}
}

// TestLease_FractionalGPUReservesAWholeOne pins that two tasks each asking for
// half a GPU do not share one.
func TestLease_FractionalGPUReservesAWholeOne(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, withResources(16, 0, 1))
	half := &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{{Name: store.AmountGPU, Min: new("0.5")}}}
	submitReadyIn(t, st, "q1", ones(2), half)
	if got := leaseCount(t, newMetricsScheduler(st, &recordBus{}, "f1"), w); got != 1 {
		t.Errorf("leased %d tasks, want 1", got)
	}
	if got := held(t, st, w.ID).GPUs; got != 1 {
		t.Errorf("holds %d GPUs, want 1", got)
	}
}

// TestLease_NeverFitsIsLogged pins that a step needing more of a resource than
// the worker has in total is named in the debug log, and one waiting only for
// what other tasks hold is not.
func TestLease_NeverFitsIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cores    int
		req      *store.StepHostRequirements
		unusable bool
	}{
		{"cores", 17, nil, true},
		{"memory", 1, needs(101, 0), true},
		{"gpus", 1, needs(0, 3), true},
		{"memory held by another task", 1, needs(50, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			w := seedWalkFarm(t, st, withResources(16, 100, 2))
			storetest.Lease(t, st, store.LeaseRequest{
				TaskID: submitReadyIn(t, st, "q1", ones(1), needs(60, 0))[0], WorkerID: w.ID,
			})
			submitReadyIn(t, st, "q1", []*int{&tc.cores}, tc.req)
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			var logs bytes.Buffer
			s.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			if got := leaseCount(t, s, w); got != 0 {
				t.Fatalf("leased %d tasks, want none", got)
			}
			if got := strings.Contains(logs.String(), "may be unschedulable on this worker"); got != tc.unusable {
				t.Errorf("logged = %v, want %v:\n%s", got, tc.unusable, logs.String())
			}
		})
	}
}

// TestLease_ResourcesAddUpAcrossSteps pins that one walk counts what it leased
// from an earlier step against a later one.
func TestLease_ResourcesAddUpAcrossSteps(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, withResources(16, 100, 2))
	submitReadyWith(t, st, "q1", ones(1), needs(60, 0), atPriority(90, nil))
	second := submitReadyWith(t, st, "q1", ones(1), needs(60, 0), atPriority(80, nil))[0]
	small := submitReadyWith(t, st, "q1", ones(1), needs(40, 0), atPriority(70, nil))[0]
	none := submitReadyWith(t, st, "q1", ones(1), nil, atPriority(60, nil))[0]

	if got := leaseCount(t, newMetricsScheduler(st, &recordBus{}, "f1"), w); got != 3 {
		t.Errorf("leased %d tasks, want 3", got)
	}
	for id, want := range map[string]store.TaskStatus{
		second: store.TaskStatusReady,    // 60 of the 40 left
		small:  store.TaskStatusAssigned, // backfills past it
		none:   store.TaskStatusAssigned, // needs none of the memory now full
	} {
		if got := mustTask(t, st, id).Status; got != want {
			t.Errorf("task %s = %q, want %q", id, got, want)
		}
	}
}

// TestLease_OverdrawnResource pins that a worker re-registering with less
// memory than its tasks hold still takes work needing none, and none needing
// any.
func TestLease_OverdrawnResource(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, withResources(4, 100, 0))
	storetest.Lease(t, st, store.LeaseRequest{
		TaskID: submitReadyIn(t, st, "q1", ones(1), needs(80, 0))[0], WorkerID: w.ID,
	})
	w.RAMMb = 50
	needsMemory := submitReadyIn(t, st, "q1", ones(1), needs(1, 0))[0]
	needsNone := submitReadyIn(t, st, "q1", ones(1), nil)[0]

	if got := leaseCount(t, newMetricsScheduler(st, &recordBus{}, "f1"), w); got != 1 {
		t.Errorf("leased %d tasks, want 1", got)
	}
	if got := mustTask(t, st, needsMemory).Status; got != store.TaskStatusReady {
		t.Errorf("task needing memory = %q, want ready", got)
	}
	if got := mustTask(t, st, needsNone).Status; got != store.TaskStatusAssigned {
		t.Errorf("task needing none = %q, want assigned", got)
	}
}

// TestLeaseWalk_ResourceMisfitReadsNothing pins that passing over steps short
// of memory or GPUs adds no store call to the walk.
func TestLeaseWalk_ResourceMisfitReadsNothing(t *testing.T) {
	calls := func(misfits int) map[string]int {
		inner := newCheckedFake(t)
		w := seedWalkFarm(t, inner, withResources(8, 100, 1))
		storetest.Lease(t, inner, store.LeaseRequest{
			TaskID: submitReadyIn(t, inner, "q1", ones(1), needs(90, 1))[0], WorkerID: w.ID,
		})
		for i := range misfits {
			submitReadyWith(t, inner, "q1", ones(3), needs(20*(i%2), (i+1)%2), atPriority(90, nil))
		}
		submitReadyWith(t, inner, "q1", ones(1), needs(10, 0), atPriority(10, nil))
		st := newLeaseCallCounter(inner)
		if got := leaseCount(t, newMetricsScheduler(st, &recordBus{}, "f1"), w); got != 1 {
			t.Fatalf("leased %d tasks behind %d misfits, want 1", got, misfits)
		}
		return st.snapshot()
	}
	if alone, behind := calls(0), calls(6); !maps.Equal(alone, behind) {
		t.Errorf("store calls = %v, behind 6 misfit steps = %v; want equal", alone, behind)
	}
}

// TestLeaseWalk_ResourceMisfitIsWorkerSpecific pins that a worker short only of
// memory passes its wake to another worker, as one short of cores does.
func TestLeaseWalk_ResourceMisfitIsWorkerSpecific(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, withResources(8, 100, 0))
	storetest.Lease(t, st, store.LeaseRequest{
		TaskID: submitReadyIn(t, st, "q1", ones(1), needs(90, 0))[0], WorkerID: w.ID,
	})
	submitReadyIn(t, st, "q1", ones(1), needs(20, 0))
	_, verdict, err := newMetricsScheduler(st, &recordBus{}, "f1").leaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("leaseBatch: %v", err)
	}
	if want := (leaseVerdict{specific: true}); verdict != want {
		t.Errorf("verdict = %+v, want %+v", verdict, want)
	}
}

// TestHandleLeaseRequest_ConcurrentRequestsKeepWithinResources sends many
// requests at once for each of two workers, over every store, and pins that
// neither ever holds more than it has. Run with -race.
func TestHandleLeaseRequest_ConcurrentRequestsKeepWithinResources(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			w1 := seedWalkFarm(t, st, withResources(64, 100, 3))
			registerWalkWorker(t, st, "w2", withResources(64, 100, 3))
			submitReadyIn(t, st, "q1", ones(12), needs(30, 0))
			submitReadyIn(t, st, "q1", ones(12), needs(0, 1))
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.leaseHoldTimeout = 20 * time.Millisecond

			var wg sync.WaitGroup
			for i := range 16 {
				workerID := []string{w1.ID, "w2"}[i%2]
				wg.Go(func() {
					req, err := json.Marshal(protocol.LeaseRequest{WorkerID: workerID})
					if err != nil {
						t.Errorf("marshal request: %v", err)
						return
					}
					var reply protocol.LeaseReply
					if err := json.Unmarshal(s.handleLeaseRequest(workerID, "q1", req), &reply); err != nil {
						t.Errorf("reply: %v", err)
						return
					}
					c, err := st.GetWorkerCommitment(t.Context(), workerID)
					if err != nil || c.MemoryMB > 100 || c.GPUs > 3 {
						t.Errorf("%s holds %+v (%v), want at most 100 MB and 3 GPUs", workerID, c, err)
					}
				})
			}
			wg.Wait()
			for _, id := range []string{w1.ID, "w2"} {
				if got, want := held(t, st, id), (store.Resources{Cores: 6, MemoryMB: 90, GPUs: 3}); got != want {
					t.Errorf("%s holds %+v, want %+v: filled, and no further", id, got, want)
				}
			}
		})
	}
}

// TestLease_ResourcesAreReleased pins every way a task stops holding its
// worker's memory and GPU, and that a scheduler started afterwards on the same
// store sees what is held and what is not.
func TestLease_ResourcesAreReleased(t *testing.T) {
	paths := []struct {
		name    string
		release func(t *testing.T, st store.Store, a store.TaskAttempt)
	}{
		{"success", func(t *testing.T, st store.Store, a store.TaskAttempt) {
			storetest.Complete(t, st, a, store.TaskStatusSucceeded)
		}},
		{"failure", func(t *testing.T, st store.Store, a store.TaskAttempt) {
			storetest.Complete(t, st, a, store.TaskStatusFailed)
		}},
		{"failure retried", failAndRetry},
		{"task canceled", func(t *testing.T, st store.Store, a store.TaskAttempt) {
			if _, ok, err := st.CancelTaskExecution(t.Context(), a.TaskID, "stop", time.Now().UTC()); err != nil || !ok {
				t.Fatalf("CancelTaskExecution = (%v, %v)", ok, err)
			}
		}},
		{"job canceled", func(t *testing.T, st store.Store, a store.TaskAttempt) {
			if _, err := st.CancelJobExecution(t.Context(), mustTaskOf(t, st, a.TaskID).JobID, "stop", time.Now().UTC()); err != nil {
				t.Fatalf("CancelJobExecution: %v", err)
			}
		}},
		{"handed back", func(t *testing.T, st store.Store, a store.TaskAttempt) {
			if ok, err := st.ReclaimTaskAttempt(t.Context(), a.ID, a.TaskID, "shutdown", time.Now().UTC()); err != nil || !ok {
				t.Fatalf("ReclaimTaskAttempt = (%v, %v)", ok, err)
			}
		}},
		{"worker offline", func(t *testing.T, st store.Store, a store.TaskAttempt) {
			if tasks, _, err := st.OfflineWorker(t.Context(), a.WorkerID, "", time.Now().UTC()); err != nil || len(tasks) != 1 {
				t.Fatalf("OfflineWorker = (%d tasks, %v)", len(tasks), err)
			}
			registerWalkWorker(t, st, a.WorkerID, withResources(8, 100, 1))
		}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			for name, st := range raceBackends(t) {
				t.Run(name, func(t *testing.T) {
					w := seedWalkFarm(t, st, withResources(8, 100, 1))
					first := submitReadyWith(t, st, "q1", ones(1), needs(80, 1), atPriority(90, nil))[0]
					a := storetest.Running(t, st, store.LeaseRequest{TaskID: first, WorkerID: w.ID})
					next := submitReadyWith(t, st, "q1", ones(1), needs(80, 1), atPriority(95, nil))[0]

					if got := leaseCount(t, newMetricsScheduler(st, &recordBus{}, "f1"), w); got != 0 {
						t.Fatalf("a new scheduler leased %d tasks to a full worker, want 0", got)
					}
					p.release(t, st, a)
					if got := held(t, st, w.ID); got != (store.Resources{}) {
						t.Fatalf("still held = %+v, want nothing", got)
					}
					if got := leaseCount(t, newMetricsScheduler(st, &recordBus{}, "f1"), w); got != 1 {
						t.Fatalf("leased %d tasks once released, want 1", got)
					}
					if got := mustTaskOf(t, st, next).Status; got != store.TaskStatusAssigned {
						t.Errorf("waiting task = %q, want assigned", got)
					}
				})
			}
		})
	}
}

// TestLease_StaleAssignmentReleasesResources pins that a task reclaimed because
// its worker never started it holds nothing.
func TestLease_StaleAssignmentReleasesResources(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			w := seedWalkFarm(t, st, withResources(8, 100, 1))
			storetest.Lease(t, st, store.LeaseRequest{
				TaskID: submitReadyIn(t, st, "q1", ones(1), needs(80, 1))[0], WorkerID: w.ID,
			})
			if got, want := held(t, st, w.ID), (store.Resources{Cores: 1, MemoryMB: 80, GPUs: 1}); got != want {
				t.Fatalf("held = %+v, want %+v", got, want)
			}
			if tasks, err := st.ReclaimStaleAssignedTasks(t.Context(), time.Now().UTC().Add(time.Hour), nil); err != nil || len(tasks) != 1 {
				t.Fatalf("ReclaimStaleAssignedTasks = (%d tasks, %v)", len(tasks), err)
			}
			if got := held(t, st, w.ID); got != (store.Resources{}) {
				t.Errorf("still held = %+v, want nothing", got)
			}
		})
	}
}

// TestHandoffScenario_FreedMemoryReachesItsWorker pins that a parked worker
// short only of memory is leased its next task as soon as one finishes.
func TestHandoffScenario_FreedMemoryReachesItsWorker(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		w := seedWalkFarm(t, wc, withResources(8, 100, 0))
		a := storetest.Running(t, wc, store.LeaseRequest{
			TaskID: submitReadyIn(t, wc, "q1", ones(1), needs(80, 0))[0], WorkerID: w.ID,
		})
		next := submitReadyIn(t, wc, "q1", ones(1), needs(80, 0))[0]
		reply := parkAll(t, s, w.ID)[w.ID]
		assertNoReply(t, reply, "a request from a worker with no free memory")

		reportSucceeded(t, s, a)
		if got := awaitLease(t, reply, 5*time.Second); len(got.ids) != 1 || got.ids[0] != next {
			t.Errorf("leased %v, want the waiting task %s", got.ids, next)
		}
	})
}

// TestLease_AssignmentSaysHowManyGPUs pins that a task is given its GPUs only
// when it can share the worker: one declaring no core count runs alone and
// keeps them all.
func TestLease_AssignmentSaysHowManyGPUs(t *testing.T) {
	one := 1
	for _, tc := range []struct {
		name  string
		cores *int
		req   *store.StepHostRequirements
		want  int
	}{
		{"cores and GPUs", &one, needs(0, 2), 2},
		{"GPUs without cores", nil, needs(0, 1), 0},
		{"cores without GPUs", &one, needs(10, 0), 0},
		{"neither", &one, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			w := seedWalkFarm(t, st, withResources(16, 100, 4))
			submitReadyIn(t, st, "q1", []*int{tc.cores}, tc.req)
			batch, err := newMetricsScheduler(st, &recordBus{}, "f1").selectLeaseBatch(t.Context(), w)
			if err != nil || len(batch) != 1 {
				t.Fatalf("selectLeaseBatch = %d assignments, %v; want 1", len(batch), err)
			}
			var msg protocol.AssignMsg
			if err := json.Unmarshal(batch[0], &msg); err != nil {
				t.Fatal(err)
			}
			if msg.GPUs != tc.want {
				t.Errorf("gpus = %d, want %d", msg.GPUs, tc.want)
			}
		})
	}
}
