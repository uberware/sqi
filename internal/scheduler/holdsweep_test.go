// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"bytes"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// holdOn has w1 of f held for the one task, stating no cores, of a job of
// priority 50, with five of its cores in use, and returns the task.
func (f *holdFixture) holdOn(t *testing.T) string {
	t.Helper()
	big, _ := f.holdFor(t, 5, 50, 0)
	return big
}

// wantWaiting checks whether row k has a clock.
func (f *holdFixture) wantWaiting(t *testing.T, k rowKey, want bool) {
	t.Helper()
	if got := f.s.holds.waiting(k); got != want {
		t.Errorf("row %+v has a clock = %v, want %v", k, got, want)
	}
}

func (f *holdFixture) disable(t *testing.T, id string) {
	t.Helper()
	if _, err := f.st.SetWorkerDisabled(t.Context(), id, true, ""); err != nil {
		t.Fatalf("SetWorkerDisabled %s: %v", id, err)
	}
}

func (f *holdFixture) takeOffline(t *testing.T, id string) {
	t.Helper()
	if _, ok, err := f.st.OfflineWorker(t.Context(), id, "", time.Now().UTC()); err != nil || !ok {
		t.Fatalf("OfflineWorker %s = %v, %v", id, ok, err)
	}
}

func TestHoldSweep_Caps(t *testing.T) {
	tests := []struct {
		name     string
		workers  map[string]int // how many register, by farm
		disabled map[string]int // how many of them are disabled
		want     map[string]int // the cap, by farm
	}{
		{"one", map[string]int{"f1": 1}, nil, map[string]int{"f1": 1}},
		{"nine", map[string]int{"f1": 9}, nil, map[string]int{"f1": 1}},
		{"ten", map[string]int{"f1": 10}, nil, map[string]int{"f1": 1}},
		{"twenty five", map[string]int{"f1": 25}, nil, map[string]int{"f1": 2}},
		{"disabled", map[string]int{"f1": 20}, map[string]int{"f1": 1}, map[string]int{"f1": 1}},
		{
			"farms count apart",
			map[string]int{"f1": 20, "f2": 10},
			nil,
			map[string]int{"f1": 2, "f2": 1, "f3": 1},
		},
		{
			"a worker in no farm counts for each",
			map[string]int{"f1": 15, "f2": 14, "": 5},
			nil,
			map[string]int{"f1": 2, "f2": 1, "f3": 1},
		},
		{"only workers in no farm", map[string]int{"": 25}, nil, map[string]int{"f1": 2, "f2": 2}},
		{
			"every worker of the farm is disabled",
			map[string]int{"f1": 3, "": 25},
			map[string]int{"f1": 3},
			map[string]int{"f1": 2},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			f.takeOffline(t, f.w.ID) // only the case's workers count
			for farm, n := range tc.workers {
				for i := range n {
					id := fmt.Sprintf("%s-%d", farm, i)
					registerWalkWorker(t, f.st, id, func(w *store.Worker) { w.FarmID = farm })
					if i < tc.disabled[farm] {
						f.disable(t, id)
					}
				}
			}

			f.s.sweepWorkerHolds(t.Context())

			for farm, want := range tc.want {
				got := 0
				for {
					c := holdOf(fmt.Sprint(farm, got), fmt.Sprint(farm, "-w", got), farm)
					makeOverdue(f.s.holds, c.row, f.s.now())
					if _, ok := f.s.holds.take(c, f.s.now()); !ok {
						break
					}
					got++
				}
				if got != want {
					t.Errorf("farm %s takes %d holds, want %d", farm, got, want)
				}
			}
		})
	}
}

func TestHoldSweep_WorkerGone(t *testing.T) {
	power := func(state store.PowerState) func(*testing.T, *holdFixture) {
		return func(t *testing.T, f *holdFixture) { storetest.InjectWorkerPower(t, f.st, f.w.ID, state, "") }
	}
	tests := []struct {
		name string
		lose func(t *testing.T, f *holdFixture)
	}{
		{"offline", func(t *testing.T, f *holdFixture) { f.takeOffline(t, f.w.ID) }},
		{"deleted", func(t *testing.T, f *holdFixture) {
			f.takeOffline(t, f.w.ID)
			if err := f.st.DeleteWorkerIfRemovable(t.Context(), f.w.ID); err != nil {
				t.Fatalf("DeleteWorkerIfRemovable: %v", err)
			}
		}},
		{"disabled", func(t *testing.T, f *holdFixture) { f.disable(t, f.w.ID) }},
		{"retiring", power(store.PowerRetiring)},
		{"asleep", power(store.PowerAsleep)},
		{"unhealthy", func(t *testing.T, f *holdFixture) {
			now := time.Now().UTC()
			if _, err := f.st.UpdateWorkerHeartbeat(t.Context(), f.w.ID, "", now, &now, nil, "disk full"); err != nil {
				t.Fatalf("UpdateWorkerHeartbeat: %v", err)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			big := f.holdOn(t)
			f.s.sweepWorkerHolds(t.Context())
			f.wantHolds(t, f.w.ID, big)

			tc.lose(t, f)
			f.s.sweepWorkerHolds(t.Context())

			f.wantHolds(t, f.w.ID, "")
			f.wantWaiting(t, f.rowOf(t, big), true)
			f.wantEnded(t, map[string]float64{"worker": 1})
			if got := testutil.ToFloat64(f.s.metrics.SchedulerLeaseHandoffs.WithLabelValues("started")); got != 1 {
				t.Errorf("wakes started = %v, want 1", got)
			}
		})
	}
}

// TestHoldSweep_Expired checks that a hold whose row the worker has not met for
// 5 minutes ends, and that the worker's parked request then walks again at once:
// the held job is paused while the request is parked, so its walk leases the
// small task the hold kept it from.
func TestHoldSweep_Expired(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.s.ctx = t.Context()
	f.s.leaseHoldTimeout = 30 * time.Second // only a wake answers within the test
	big := f.holdOn(t)
	small := f.submit(t, 10, nil, 1)
	out := requestLease(f.s, f.w.ID, "q1")
	waitParked(t, f.s.waiters, 1)
	f.pauseJobOf(t, big)

	f.advance(5*time.Minute - time.Second)
	f.s.sweepWorkerHolds(t.Context())
	f.wantHolds(t, f.w.ID, big)

	f.advance(time.Second)
	f.s.sweepWorkerHolds(t.Context())
	f.wantHolds(t, f.w.ID, "")
	f.wantWaiting(t, f.rowOf(t, big), true)
	f.wantEnded(t, map[string]float64{"expired": 1})
	wantLeased(t, awaitLease(t, out, 10*time.Second).ids, small...)
}

// TestHoldSweep_WakesTheHeldWorkerFirst checks that ending a hold wakes the held
// worker's own request, not one parked longer whose worker cannot run the work
// the hold kept waiting.
func TestHoldSweep_WakesTheHeldWorkerFirst(t *testing.T) {
	f := newHoldFixture(t, holdWait, func(w *store.Worker) { w.Tags = map[string]string{"houdini": "20.5"} })
	f.s.ctx = t.Context()
	f.s.leaseHoldTimeout = 30 * time.Second // only a wake answers within the test
	registerWalkWorker(t, f.st, "w2", nil)
	tagged := houdiniStep().HostRequirements
	f.busy(t, f.w.ID, 5)
	big := f.submit(t, 50, tagged, 0)[0]
	f.mustHold(t, f.w, big)
	small := f.submit(t, 10, tagged, 1)
	requestLease(f.s, "w2", "q1")
	waitParked(t, f.s.waiters, 1)
	out := requestLease(f.s, f.w.ID, "q1")
	waitParked(t, f.s.waiters, 2)
	f.pauseJobOf(t, big)
	f.walked.mu.Lock()
	f.walked.walkers = nil
	f.walked.mu.Unlock()

	f.advance(5 * time.Minute)
	f.s.sweepWorkerHolds(t.Context())

	wantLeased(t, awaitLease(t, out, 10*time.Second).ids, small...)
	f.wantEnded(t, map[string]float64{"expired": 1})
	f.walked.mu.Lock()
	defer f.walked.mu.Unlock()
	if got := f.walked.walkers[0]; got != f.w.ID {
		t.Errorf("the sweep woke %s first, want %s", got, f.w.ID)
	}
}

// TestHoldSweep_ChangedDuringTheSweep checks that the sweep judges a hold by
// what is true once it has read the workers, not by what it saw before.
func TestHoldSweep_ChangedDuringTheSweep(t *testing.T) {
	t.Run("the row is met", func(t *testing.T) {
		f := newHoldFixture(t, holdWait, nil)
		big := f.holdOn(t)
		f.advance(5 * time.Minute)
		f.walked.afterWorkers = func() { f.lease(t, f.w) }
		f.s.sweepWorkerHolds(t.Context())
		f.wantHolds(t, f.w.ID, big)
		f.wantEnded(t, nil)
	})
	t.Run("the hold is for another row", func(t *testing.T) {
		f := newHoldFixture(t, holdWait, nil)
		big := f.holdOn(t)
		next := f.submit(t, 40, nil, 0)[0]
		f.advance(5 * time.Minute)
		f.walked.afterWorkers = func() {
			f.s.holds.end(f.w.ID, f.rowOf(t, big))
			mustTake(t, f.s.holds, workerHold{row: f.rowOf(t, next), workerID: f.w.ID, farmID: "f1"}, f.s.now())
		}
		f.s.sweepWorkerHolds(t.Context())
		f.wantHolds(t, f.w.ID, next)
	})
	t.Run("a new worker is held", func(t *testing.T) {
		f := newHoldFixture(t, holdWait, nil)
		big := f.submit(t, 50, nil, 0)[0]
		f.walked.afterWorkers = func() {
			registerWalkWorker(t, f.st, "w2", nil)
			mustTake(t, f.s.holds, workerHold{row: f.rowOf(t, big), workerID: "w2", farmID: "f1"}, f.s.now())
		}
		f.s.sweepWorkerHolds(t.Context())
		f.wantHolds(t, "w2", big)
	})
}

// TestHoldSweep_ClockSurvivesQuietWorkers checks that a row nobody passes over
// for 90 minutes, as when every worker is full, keeps its clock while its task
// waits.
func TestHoldSweep_ClockSurvivesQuietWorkers(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.busy(t, f.w.ID, 5)
	big := f.submit(t, 50, nil, 0)[0]
	f.lease(t, f.w)
	f.wantWaiting(t, f.rowOf(t, big), true)

	for range 9 {
		f.advance(10 * time.Minute)
		f.s.sweepWorkerHolds(t.Context())
	}
	f.wantWaiting(t, f.rowOf(t, big), true)
	f.wantHolds(t, f.w.ID, "")

	f.lease(t, f.w)
	f.wantHolds(t, f.w.ID, big)
}

func TestHoldSweep_ClockDropped(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, f *holdFixture, big string)
		want   bool // the clock is kept
	}{
		{"finished", func(t *testing.T, f *holdFixture, big string) {
			a := storetest.Running(t, f.st, store.LeaseRequest{TaskID: big, WorkerID: "w2"})
			storetest.Complete(t, f.st, a, store.TaskStatusSucceeded)
		}, false},
		{"backing off", func(t *testing.T, f *holdFixture, big string) {
			storetest.FailAndRequeue(t, f.st, store.LeaseRequest{TaskID: big, WorkerID: "w2"}, holdT0.Add(24*time.Hour))
		}, false},
		{"job paused", func(t *testing.T, f *holdFixture, big string) { f.pauseJobOf(t, big) }, false},
		{"backed off", func(t *testing.T, f *holdFixture, big string) {
			storetest.FailAndRequeue(t, f.st, store.LeaseRequest{TaskID: big, WorkerID: "w2"}, holdT0.Add(time.Minute))
		}, true},
		{"avoiding the last worker to fail it", func(t *testing.T, f *holdFixture, big string) {
			storetest.AvoidAt(t, f.st, big, "w2", holdT0.Add(24*time.Hour), holdT0)
		}, true},
		{"unreadable", func(_ *testing.T, f *holdFixture, _ string) { f.walked.fail = "ListReadyTasksInStep" }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			registerWalkWorker(t, f.st, "w2", func(w *store.Worker) { w.CPUCount = 8 })
			f.busy(t, f.w.ID, 5)
			big := f.submit(t, 50, nil, 0)[0]
			f.lease(t, f.w)
			k := f.rowOf(t, big)
			tc.change(t, f, big)

			f.advance(time.Hour - time.Second)
			f.s.sweepWorkerHolds(t.Context())
			f.wantWaiting(t, k, true)

			f.advance(time.Second)
			f.s.sweepWorkerHolds(t.Context())
			f.wantWaiting(t, k, tc.want)
		})
	}
}

// TestHoldSweep_LookupKeepsHeldRow checks that a held row nobody has passed over
// for an hour is looked up like any other and stays held while its task waits.
func TestHoldSweep_LookupKeepsHeldRow(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	big := f.holdOn(t)
	k := f.rowOf(t, big)
	before := f.walked.snapshot()["ListReadyTasksInStep"]
	for range 15 {
		f.advance(4 * time.Minute)
		f.s.holds.meet(f.w.ID, k, store.ReadyStepCursor{}, store.Resources{}, f.s.now())
		f.s.sweepWorkerHolds(t.Context())
	}
	if n := f.walked.snapshot()["ListReadyTasksInStep"] - before; n != 1 {
		t.Fatalf("%d rows were looked up, want 1", n)
	}
	f.wantHolds(t, f.w.ID, big)
	f.wantWaiting(t, k, true)
}

// TestHoldSweep_RowsAreSeparate checks that a step's rows are looked up apart: a
// task of other cores does not keep the clock of a row with none ready.
func TestHoldSweep_RowsAreSeparate(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	registerWalkWorker(t, f.st, "w2", func(w *store.Worker) { w.CPUCount = 8 })
	f.busy(t, f.w.ID, 5)
	ids := f.submit(t, 50, nil, 6, 7)
	f.lease(t, f.w)
	six, seven := f.rowOf(t, ids[0]), f.rowOf(t, ids[1])
	storetest.Running(t, f.st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w2"})

	f.advance(time.Hour)
	f.s.sweepWorkerHolds(t.Context())
	f.wantWaiting(t, six, false)
	f.wantWaiting(t, seven, true)
}

func TestHoldSweep_LooksUpAHundredAtMost(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	for i := range 101 {
		f.s.holds.passedOver(holdRow(strconv.Itoa(i)), f.s.now())
	}
	f.advance(time.Hour)
	for _, want := range []int{100, 101, 101} {
		f.s.sweepWorkerHolds(t.Context())
		if got := f.walked.snapshot()["ListReadyTasksInStep"]; got != want {
			t.Fatalf("rows looked up so far = %d, want %d", got, want)
		}
	}
}

// TestHoldSweep_LookupsStopAtAnError checks that a store that is down costs a
// sweep one look-up and one warning, and no row its clock.
func TestHoldSweep_LookupsStopAtAnError(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	var logs bytes.Buffer
	f.s.logger = slog.New(slog.NewTextHandler(&logs, nil))
	for i := range 3 {
		f.s.holds.passedOver(holdRow(strconv.Itoa(i)), f.s.now())
	}
	f.walked.fail = "ListReadyTasksInStep"
	f.advance(time.Hour)

	f.s.sweepWorkerHolds(t.Context())

	if n := strings.Count(logs.String(), "list ready tasks failed"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, logs.String())
	}
	for i := range 3 {
		f.wantWaiting(t, holdRow(strconv.Itoa(i)), true)
	}
}

// TestHoldSweep_WorkersUnreadable checks that a sweep that cannot read the
// workers changes nothing.
func TestHoldSweep_WorkersUnreadable(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	big := f.holdOn(t)
	f.s.holds.setCaps(map[string]int{"f1": 3})
	f.advance(2 * time.Hour)
	f.walked.fail = "ListWorkers"
	before := f.walked.snapshot()["ListReadyTasksInStep"]

	f.s.sweepWorkerHolds(t.Context())

	f.wantHolds(t, f.w.ID, big)
	if got := f.walked.snapshot()["ListReadyTasksInStep"]; got != before {
		t.Errorf("%d rows were looked up, want none", got-before)
	}
	// Both fit only under the cap set before the sweep.
	mustTake(t, f.s.holds, holdOf("a", "w2", "f1"), f.s.now())
	mustTake(t, f.s.holds, holdOf("b", "w3", "f1"), f.s.now())
}

func TestHoldSweep_InTheHeartbeatSweep(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.holdOn(t)
	f.disable(t, f.w.ID)
	f.s.sweepOnce(t.Context())
	f.wantHolds(t, f.w.ID, "")
	f.wantEnded(t, map[string]float64{"worker": 1})
}

// TestHoldSweep_CanceledJob checks that one heartbeat sweep puts a held worker's
// cores back to use once the held job is canceled, before its parked request
// times out: the sweep's wake for the waiting small task has the worker walk
// again, and that walk ends the hold.
func TestHoldSweep_CanceledJob(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.s.ctx = t.Context()
	f.s.leaseHoldTimeout = 30 * time.Second // only a wake answers within the test
	big := f.holdOn(t)
	small := f.submit(t, 10, nil, 1)
	out := requestLease(f.s, f.w.ID, "q1")
	waitParked(t, f.s.waiters, 1)
	if _, err := f.st.CancelJobExecution(t.Context(), jobOf(t, f.st, big), "canceled", time.Now().UTC()); err != nil {
		t.Fatalf("CancelJobExecution: %v", err)
	}

	f.s.sweepOnce(t.Context())

	wantLeased(t, awaitLease(t, out, 10*time.Second).ids, small...)
	f.wantHolds(t, f.w.ID, "")
	f.wantEnded(t, map[string]float64{"gone": 1})
}

// TestHoldSweep_Off runs the sweep over a store on which every call panics.
func TestHoldSweep_Off(t *testing.T) {
	f := newHoldFixture(t, 0, nil)
	f.s.store = struct{ store.Store }{}
	f.s.sweepWorkerHolds(t.Context())
}
