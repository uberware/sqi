// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// These scenarios drive the wake sites end to end against lease requests
// parked through [Scheduler.handleLeaseRequest]: the two capacity-freed ones,
// a worker's terminal report ([Scheduler.handleTaskTerminal]) and the
// heartbeat sweep's depth gauge ([Scheduler.refreshQueueDepthGauge]), the
// bounded new-work wake ([Scheduler.WakeQueueForTasks]) and the broadcast
// ([Scheduler.WakeQueue]).

// eachHandoffBackend runs scenario once per store backend (the fake, SQLite,
// and PostgreSQL when configured), as a subtest named for the backend, with a
// scheduler over a walk-counting wrapper of a fresh store and a 30 s hold. The
// scheduler's context ends with the subtest, answering every parked request.
func eachHandoffBackend(t *testing.T, scenario func(t *testing.T, s *Scheduler, wc *walkCounter)) {
	t.Helper()
	eachHandoffBackendWith(t, "f1", nil, scenario)
}

// eachHandoffBackendWith is [eachHandoffBackend] with the scheduler bound to
// farmID ("" for none, as a production scheduler is) and, when wrap is not
// nil, reading the store through wrap(wc).
func eachHandoffBackendWith(
	t *testing.T, farmID string, wrap func(*walkCounter) store.Store,
	scenario func(t *testing.T, s *Scheduler, wc *walkCounter),
) {
	t.Helper()
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			wc := newWalkCounter(st)
			var read store.Store = wc
			if wrap != nil {
				read = wrap(wc)
			}
			s := newMetricsScheduler(read, &recordBus{}, farmID)
			ctx, cancel := context.WithCancel(context.Background())
			s.ctx = ctx
			t.Cleanup(func() {
				cancel()
				waitParked(t, s.waiters, 0)
			})
			s.leaseHoldTimeout = 30 * time.Second
			scenario(t, s, wc)
		})
	}
}

// walkOutcomes are the outcome labels of the lease walk counter.
var walkOutcomes = []string{"leased", "blocked", "worker_specific", "busy", "error"}

// walksBy returns how many lease walks s has counted with trigger, over every
// outcome.
func walksBy(s *Scheduler, trigger string) int {
	n := 0.0
	for _, o := range walkOutcomes {
		n += testutil.ToFloat64(s.metrics.SchedulerLeaseWalks.WithLabelValues(trigger, o))
	}
	return int(n)
}

// walksOf returns how many lease walks s has counted with trigger and outcome.
func walksOf(s *Scheduler, trigger, outcome string) int {
	return int(testutil.ToFloat64(s.metrics.SchedulerLeaseWalks.WithLabelValues(trigger, outcome)))
}

// walksByOutcome lists how many lease walks s has counted with trigger, by
// outcome, for a failure message. A walk with any outcome but "leased" or
// "error" re-parked its request, which tells a stalled chain from a slow one.
func walksByOutcome(s *Scheduler, trigger string) string {
	parts := make([]string, 0, len(walkOutcomes))
	for _, o := range walkOutcomes {
		parts = append(parts, fmt.Sprintf("%s=%d", o, walksOf(s, trigger, o)))
	}
	return strings.Join(parts, " ")
}

// handoffEvents returns the hand-off counter for event.
func handoffEvents(s *Scheduler, event string) int {
	return int(testutil.ToFloat64(s.metrics.SchedulerLeaseHandoffs.WithLabelValues(event)))
}

// runOn submits a one-task, 1-core job into q1 and starts its task on
// workerID, holding a slot of pool when pool is not nil. It returns the
// attempt.
func runOn(t *testing.T, st store.Store, workerID string, pool *store.UsagePool) store.TaskAttempt {
	t.Helper()
	one := 1
	req := store.LeaseRequest{TaskID: submitReadyIn(t, st, "q1", []*int{&one}, nil)[0], WorkerID: workerID}
	if pool != nil {
		req.Claims = []store.UsagePoolClaim{{ClaimID: uuid.NewString(), PoolID: pool.ID, PoolName: pool.Name}}
	}
	return storetest.Running(t, st, req)
}

// reportSucceeded hands s the succeeded report attempt a's worker publishes,
// and fails unless it is acked.
func reportSucceeded(t *testing.T, s *Scheduler, a store.TaskAttempt) {
	t.Helper()
	exit := 0
	msg := &fakeJSMsg{
		subject: bus.TaskStatusSubject(a.WorkerID, "job"),
		data: taskStatusMsgJSON(t, protocol.TaskStatusMsg{
			Version: protocol.ProtocolVersion, TaskID: a.TaskID, AttemptID: a.ID,
			Status: "succeeded", ExitCode: &exit, At: time.Now().UTC(),
		}),
	}
	s.handleTaskStatusMessage(msg)
	if !msg.acked || msg.nacked {
		t.Fatalf("report of %s: acked=%v nacked=%v, want acked", a.TaskID, msg.acked, msg.nacked)
	}
}

// parkAll sends one lease request on q1 for each worker in order, waiting for
// each to park before sending the next, so they park in that order. It returns
// each request's reply channel by worker ID.
func parkAll(t *testing.T, s *Scheduler, workerIDs ...string) map[string]<-chan leaseOutcome {
	t.Helper()
	replies := make(map[string]<-chan leaseOutcome, len(workerIDs))
	for _, id := range workerIDs {
		replies[id] = requestLease(s, id, "q1")
		waitParked(t, s.waiters, len(replies))
	}
	return replies
}

// registerWalkWorkers registers each of ids as [registerWalkWorker] does, with
// mutate applied to each.
func registerWalkWorkers(t *testing.T, st store.Store, mutate func(*store.Worker), ids ...string) {
	t.Helper()
	for _, id := range ids {
		registerWalkWorker(t, st, id, mutate)
	}
}

// ones returns n 1-core task sizes.
func ones(n int) []*int {
	one := 1
	out := make([]*int, n)
	for i := range out {
		out[i] = &one
	}
	return out
}

// settleWalks waits a little and fails if the walk count has moved from want.
func settleWalks(t *testing.T, wc *walkCounter, want int) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	if got := wc.walks(); got != want {
		t.Fatalf("walks = %d, want %d", got, want)
	}
}

// TestHandoffScenario_PoolFullOneWalk: with the only pool full, a finished
// task that needs no pool wakes just its own worker, whose walk finds the pool
// still full and stops the chain. The other parked workers do not walk.
func TestHandoffScenario_PoolFullOneWalk(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, nil)
		registerWalkWorkers(t, wc, nil, "w2", "w3", "w4", "w5", "w6")
		pool := createPool(t, wc, "license", 1)
		runOn(t, wc, "w-x", &pool)
		submitReadyIn(t, wc, "q1", ones(10), &store.StepHostRequirements{UsagePools: []string{"license"}})
		finishing := runOn(t, wc, "w6", nil)
		replies := parkAll(t, s, "w1", "w2", "w3", "w4", "w5", "w6")
		base := wc.walks()

		w6Before := wc.walksOfWorker("w6")

		reportSucceeded(t, s, finishing)
		waitWalks(t, wc, base+1)
		waitParked(t, s.waiters, 6)
		settleWalks(t, wc, base+1)

		if got := wc.walksOfWorker("w6") - w6Before; got != 1 {
			t.Errorf("w6's walks after its report = %d, want 1 (the finisher's)", got)
		}
		if got := walksOf(s, leaseTriggerHandoff, "blocked"); got != 1 {
			t.Errorf("hand-off walks finding the pool full = %d, want 1 (w6's)", got)
		}
		if got := walksBy(s, leaseTriggerBroadcast); got != 0 {
			t.Errorf("broadcast walks = %d, want 0", got)
		}
		if got := handoffEvents(s, "started"); got != 1 {
			t.Errorf(`hand-offs{event="started"} = %d, want 1`, got)
		}
		if got := handoffEvents(s, "stopped"); got != 1 {
			t.Errorf(`hand-offs{event="stopped"} = %d, want 1`, got)
		}
		for id, ch := range replies {
			assertNoReply(t, ch, id+"'s request")
		}
	})
}

// TestHandoffScenario_LoneIneligibleWorkerWalksOnce: a lone parked worker that
// cannot take the ready work walks once for a finished task and is not woken
// again by the same chain.
func TestHandoffScenario_LoneIneligibleWorkerWalksOnce(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, func(w *store.Worker) { w.OS = "windows" })
		registerWalkWorker(t, wc, "w2", nil)
		finishing := runOn(t, wc, "w2", nil)
		submitReadyIn(t, wc, "q1", ones(1), onLinuxOnly)
		replies := parkAll(t, s, "w1")
		base := wc.walks()

		reportSucceeded(t, s, finishing)
		waitWalks(t, wc, base+1)
		time.Sleep(300 * time.Millisecond)
		if got := wc.walks(); got != base+1 {
			t.Fatalf("walks after the report = %d, want 1", got-base)
		}
		if got := walksOf(s, leaseTriggerHandoff, "worker_specific"); got != 1 {
			t.Errorf("hand-off walks skipping work for w1's sake = %d, want 1", got)
		}
		waitParked(t, s.waiters, 1)
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// TestHandoffScenario_BusyFarmWakesFinisherFirst: on a farm where every worker
// is busy, a finished task wakes its own worker, which leases the next task;
// no other busy worker's request walks.
func TestHandoffScenario_BusyFarmWakesFinisherFirst(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		oneCore := func(w *store.Worker) { w.CPUCount = 1 }
		seedWalkFarm(t, wc, oneCore)
		registerWalkWorkers(t, wc, oneCore, "w2", "w3", "w4")
		running := map[string]store.TaskAttempt{}
		for _, id := range []string{"w1", "w2", "w3", "w4"} {
			running[id] = runOn(t, wc, id, nil)
		}
		submitReadyIn(t, wc, "q1", ones(20), nil)
		replies := parkAll(t, s, "w1", "w2", "w3", "w4")
		before := walksBy(s, leaseTriggerHandoff) + walksBy(s, leaseTriggerBroadcast)

		reportSucceeded(t, s, running["w3"])
		res := awaitLease(t, replies["w3"], time.Second)
		if len(res.ids) != 1 {
			t.Fatalf("w3 leased %v, want one task", res.ids)
		}
		waitParked(t, s.waiters, 3)
		time.Sleep(50 * time.Millisecond)
		if got := walksBy(s, leaseTriggerHandoff) + walksBy(s, leaseTriggerBroadcast) - before; got != 1 {
			t.Errorf("woken walks = %d, want 1 (w3's)", got)
		}
		if got := walksOf(s, leaseTriggerHandoff, "leased"); got != 1 {
			t.Errorf("hand-off walks that leased = %d, want 1", got)
		}
		for _, id := range []string{"w1", "w2", "w4"} {
			assertNoReply(t, replies[id], id+"'s request")
		}
	})
}

// TestHandoffScenario_ExcludedWorkerPassesOn: the longest-parked worker is
// excluded from the only job with work the finished task freed; its walk
// passes the hand-off on and the next worker leases the task in the same
// chain.
func TestHandoffScenario_ExcludedWorkerPassesOn(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, nil)
		registerWalkWorkers(t, wc, nil, "w2", "w3")
		pool := createPool(t, wc, "license", 1)
		finishing := runOn(t, wc, "w3", &pool)
		ids := submitReadyIn(t, wc, "q1", ones(1), &store.StepHostRequirements{UsagePools: []string{"license"}})
		excludeW1(t, wc.Store, jobOf(t, wc, ids[0]), time.Hour, time.Now().UTC())
		replies := parkAll(t, s, "w1", "w2")
		base := wc.walks()

		start := time.Now()
		reportSucceeded(t, s, finishing)
		res := awaitLease(t, replies["w2"], time.Second)
		if len(res.ids) != 1 || res.ids[0] != ids[0] {
			t.Fatalf("w2 leased %v, want %v", res.ids, ids)
		}
		if took := time.Since(start); took >= time.Second {
			t.Fatalf("leased %v after the report, want within a second", took)
		}
		waitWalks(t, wc, base+2)
		waitParked(t, s.waiters, 1)
		if got := walksOf(s, leaseTriggerHandoff, "worker_specific"); got != 1 {
			t.Errorf("hand-off walks skipping work for the walker's sake = %d, want 1 (w1's)", got)
		}
		if got := walksOf(s, leaseTriggerHandoff, "leased"); got != 1 {
			t.Errorf("hand-off walks that leased = %d, want 1 (w2's)", got)
		}
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// TestHandoffScenario_MixedFarmReachesEligibleWorker: the longest-parked
// worker cannot run the freed work (wrong OS); the chain reaches the next
// worker, which leases it in the same chain.
func TestHandoffScenario_MixedFarmReachesEligibleWorker(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, func(w *store.Worker) { w.OS = "windows" })
		registerWalkWorkers(t, wc, nil, "w2", "w3")
		pool := createPool(t, wc, "license", 1)
		finishing := runOn(t, wc, "w3", &pool)
		reqs := *onLinuxOnly
		reqs.UsagePools = []string{"license"}
		ids := submitReadyIn(t, wc, "q1", ones(1), &reqs)
		replies := parkAll(t, s, "w1", "w2")

		start := time.Now()
		reportSucceeded(t, s, finishing)
		res := awaitLease(t, replies["w2"], time.Second)
		if len(res.ids) != 1 || res.ids[0] != ids[0] {
			t.Fatalf("w2 leased %v, want %v", res.ids, ids)
		}
		if took := time.Since(start); took >= time.Second {
			t.Fatalf("leased %v after the report, want within a second", took)
		}
		if got := walksOf(s, leaseTriggerHandoff, "leased"); got != 1 {
			t.Errorf("hand-off walks that leased = %d, want 1 (w2's)", got)
		}
		waitParked(t, s.waiters, 1)
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// TestHandoffScenario_FanOutOnPromotion: a finished task that promotes a
// dependent step of six tasks wakes six parked workers at once through a
// new-work chain, and every task is leased well inside the 30 s hold that
// would answer a request the chain missed.
//
// The bound sits well below the hold, not near a typical run. The six woken
// walks all reach for the step's first ready tasks, so most lose a lease or two
// before one lands, and on SQLite every attempt waits for the single writer,
// which can take seconds on a loaded machine. A stalled chain leaves a request
// parked for the whole hold.
func TestHandoffScenario_FanOutOnPromotion(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		oneCore := func(w *store.Worker) { w.CPUCount = 1 }
		seedWalkFarm(t, wc, oneCore)
		workers := []string{"w1", "w2", "w3", "w4", "w5", "w6"}
		registerWalkWorkers(t, wc, oneCore, workers[1:]...)

		one := 1
		sub := store.JobSubmission{Job: store.Job{
			ID: uuid.NewString(), FarmID: "f1", QueueID: "q1", Name: "j",
			Status: store.JobStatusRunning, TemplateFormat: store.TemplateFormatJSON, RawTemplate: twoStepJSON,
		}}
		first := store.Step{ID: uuid.NewString(), JobID: sub.Job.ID, Name: "first", Status: store.StepStatusRunning}
		second := store.Step{
			ID: uuid.NewString(), JobID: sub.Job.ID, Name: "later", Status: store.StepStatusPending,
			StepOrder: 1, DependsOn: []string{"first"},
		}
		sub.Steps = []store.Step{first, second}
		sub.Tasks = append(sub.Tasks, store.Task{
			ID: uuid.NewString(), JobID: sub.Job.ID, StepID: first.ID, Name: "t",
			Status: store.TaskStatusRunning, Parameters: map[string]string{}, RequiredCores: &one,
		})
		for range workers {
			sub.Tasks = append(sub.Tasks, store.Task{
				ID: uuid.NewString(), JobID: sub.Job.ID, StepID: second.ID, Name: "t",
				Status: store.TaskStatusPending, Parameters: map[string]string{}, RequiredCores: &one,
			})
		}
		_, attempts := storetest.SubmitLeasing(t, wc, sub, storetest.LeaseTo("w7"))
		replies := parkAll(t, s, workers...)

		reportSucceeded(t, s, attempts[sub.Tasks[0].ID])
		const within = 5 * time.Second
		deadline := time.After(within)
		for _, id := range workers {
			select {
			case res := <-replies[id]:
				if res.err != nil {
					t.Fatal(res.err)
				}
				if len(res.ids) != 1 {
					t.Errorf("%s leased %d tasks, want 1", id, len(res.ids))
				}
			case <-deadline:
				t.Fatalf("%s got no work within %v of the promotion; new-work walks so far: %s",
					id, within, walksByOutcome(s, leaseTriggerNewWork))
			}
		}
		if got := walksOf(s, leaseTriggerNewWork, "leased"); got != len(workers) {
			t.Errorf("new-work walks that leased = %d, want %d", got, len(workers))
		}
		if got := walksBy(s, leaseTriggerBroadcast); got != 0 {
			t.Errorf("broadcast walks = %d, want 0", got)
		}
	})
}

// failAndRetry records attempt a as failed and requeues its task ready now,
// avoiding a's worker for an hour: the store writes of a failure that is
// retried, without the in-process retry wake the scheduler sends with them.
func failAndRetry(t *testing.T, st store.Store, a store.TaskAttempt) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := st.RecordTaskFailure(t.Context(), a.ID, a.TaskID, nil, "", "boom", false, store.ExclusionPolicy{}, now); err != nil {
		t.Fatalf("RecordTaskFailure: %v", err)
	}
	if ok, err := st.RequeueTaskForRetry(t.Context(), a.TaskID, a.ID, now, now.Add(time.Hour), now); err != nil || !ok {
		t.Fatalf("RequeueTaskForRetry = (%v, %v), want requeued", ok, err)
	}
}

// TestHandoffScenario_SweepRestartsAStoppedChain: a chain stops at a worker
// whose avoided task is the only ready work, leaving an eligible worker
// parked; the sweep's depth gauge starts a chain that reaches it.
func TestHandoffScenario_SweepRestartsAStoppedChain(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, nil)
		registerWalkWorker(t, wc, "w2", nil)
		avoided := runOn(t, wc, "w1", nil)
		finishing := runOn(t, wc, "w1", nil)
		replies := parkAll(t, s, "w2", "w1")
		failAndRetry(t, wc, avoided)
		if task := mustTaskOf(t, wc, avoided.TaskID); task.AvoidWorkerID != "w1" {
			t.Fatalf("task avoids %q, want w1", task.AvoidWorkerID)
		}
		base := wc.walks()

		reportSucceeded(t, s, finishing)
		waitWalks(t, wc, base+1)
		waitParked(t, s.waiters, 2)
		settleWalks(t, wc, base+1)
		if got := handoffEvents(s, "stopped"); got != 1 {
			t.Fatalf(`hand-offs{event="stopped"} = %d, want 1 (w1's walk saw no work)`, got)
		}
		assertNoReply(t, replies["w2"], "w2's request")

		s.refreshQueueDepthGauge(s.ctx)
		res := awaitLease(t, replies["w2"], time.Second)
		if len(res.ids) != 1 || res.ids[0] != avoided.TaskID {
			t.Fatalf("w2 leased %v, want [%s]", res.ids, avoided.TaskID)
		}
		if got := walksOf(s, leaseTriggerSweep, "leased"); got != 1 {
			t.Errorf("sweep walks that leased = %d, want 1", got)
		}
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// TestHandoffScenario_BroadcastReachesEveryWorker: a broadcast, the wake
// left for sites that know no task count (a job resumed, a queue unpaused),
// reaches every parked worker.
func TestHandoffScenario_BroadcastReachesEveryWorker(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, nil)
		workers := []string{"w1", "w2", "w3", "w4", "w5"}
		registerWalkWorkers(t, wc, nil, workers[1:]...)
		replies := parkAll(t, s, workers...)
		submitReadyIn(t, wc, "q1", ones(1), &store.StepHostRequirements{Attributes: []store.StepAttributeRequirement{
			{Name: "attr.worker.tag.gpu", AnyOf: []string{"yes"}},
		}})
		base := wc.walks()

		s.WakeQueue("q1")
		waitWalks(t, wc, base+5)
		waitParked(t, s.waiters, 5)
		settleWalks(t, wc, base+5)
		if got := walksBy(s, leaseTriggerBroadcast); got != 5 {
			t.Errorf("broadcast walks = %d, want 5", got)
		}
		for id, ch := range replies {
			assertNoReply(t, ch, id+"'s request")
		}
	})
}

// numberedWorkers returns "w1" through "w<n>".
func numberedWorkers(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("w%d", i+1)
	}
	return ids
}

// TestHandoffScenario_SubmissionWakesOnePerReadyTask: a submission of three
// ready tasks wakes three of ten idle parked workers, not all ten, and the
// three tasks are leased within a second. Each woken one-core worker that
// leases ends full and passes the chain to two more, so the chain walks nine
// times: three walks that lease and six that find nothing.
func TestHandoffScenario_SubmissionWakesOnePerReadyTask(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		oneCore := func(w *store.Worker) { w.CPUCount = 1 }
		seedWalkFarm(t, wc, oneCore)
		workers := numberedWorkers(10)
		registerWalkWorkers(t, wc, oneCore, workers[1:]...)
		replies := parkAll(t, s, workers...)
		ids := submitReadyIn(t, wc, "q1", ones(3), nil)
		base := wc.walks()

		s.WakeQueueForTasks("q1", "f1", len(ids))
		awaitLeased(t, replies, len(ids), time.Second)
		waitWalks(t, wc, base+9)
		settleWalks(t, wc, base+9)
		waitParked(t, s.waiters, len(workers)-len(ids))
		if got := walksOf(s, leaseTriggerNewWork, "leased"); got != 3 {
			t.Errorf("new-work walks that leased = %d, want 3", got)
		}
		if got := walksBy(s, leaseTriggerNewWork); got < 3 || got > 3+2*3 {
			t.Errorf("new-work walks = %d, want 3 to 9", got)
		}
		if got := walksBy(s, leaseTriggerBroadcast); got != 0 {
			t.Errorf("broadcast walks = %d, want 0", got)
		}
	})
}

// TestHandoffScenario_NewWorkFindsTheOneWorkerThatFits: the five
// longest-parked workers run the wrong OS for a one-task submission; its
// one-task wake passes from each to the next until the one matching worker,
// parked last, leases the task within a second.
func TestHandoffScenario_NewWorkFindsTheOneWorkerThatFits(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		windows := func(w *store.Worker) { w.OS = "windows" }
		seedWalkFarm(t, wc, windows)
		workers := numberedWorkers(6)
		registerWalkWorkers(t, wc, windows, workers[1:5]...)
		registerWalkWorker(t, wc, workers[5], nil)
		replies := parkAll(t, s, workers...)
		ids := submitReadyIn(t, wc, "q1", ones(1), onLinuxOnly)

		s.WakeQueueForTasks("q1", "f1", len(ids))
		res := awaitLease(t, replies["w6"], time.Second)
		if len(res.ids) != 1 || res.ids[0] != ids[0] {
			t.Fatalf("w6 leased %v, want %v", res.ids, ids)
		}
		waitParked(t, s.waiters, 5)
		if got := walksOf(s, leaseTriggerNewWork, "worker_specific"); got != 5 {
			t.Errorf("new-work walks passing over the task for the walker's OS = %d, want 5", got)
		}
		for _, id := range workers[:5] {
			assertNoReply(t, replies[id], id+"'s request")
		}
	})
}

// TestHandoffScenario_NewWorkFansOutToEveryIdleWorker: fifty ready tasks wake
// all ten idle parked workers in the first round, before any woken walk could
// pass the chain on.
func TestHandoffScenario_NewWorkFansOutToEveryIdleWorker(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, nil)
		workers := numberedWorkers(10)
		registerWalkWorkers(t, wc, nil, workers[1:]...)
		replies := parkAll(t, s, workers...)
		submitReadyIn(t, wc, "q1", ones(50), nil)

		s.WakeQueueForTasks("q1", "f1", 50)
		if got := parkedOn(s.waiters, "q1"); got != 0 {
			t.Fatalf("requests still parked right after the wake = %d, want 0", got)
		}
		awaitLeased(t, replies, 40, 5*time.Second)
		if got := walksOf(s, leaseTriggerNewWork, "leased"); got != len(workers) {
			t.Errorf("new-work walks that leased = %d, want %d", got, len(workers))
		}
		if got := handoffEvents(s, "started"); got != 1 {
			t.Errorf(`hand-offs{event="started"} = %d, want 1`, got)
		}
	})
}

// awaitLeased waits until the replies that arrive within the given time
// lease want tasks in all, and fails if they do not. A request that replies is
// removed from replies.
func awaitLeased(t *testing.T, replies map[string]<-chan leaseOutcome, want int, within time.Duration) {
	t.Helper()
	leased := 0
	deadline := time.Now().Add(within)
	for leased < want {
		for id, ch := range replies {
			select {
			case res := <-ch:
				if res.err != nil {
					t.Fatal(res.err)
				}
				delete(replies, id)
				leased += len(res.ids)
			default:
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d tasks leased within %v", leased, want, within)
		}
		time.Sleep(time.Millisecond)
	}
}

// reportFailed hands s the failed report attempt a's worker publishes, as the
// worker's own fault when fault is set, and fails unless it is acked.
func reportFailed(t *testing.T, s *Scheduler, a store.TaskAttempt, fault bool) {
	t.Helper()
	exit := 1
	m := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, TaskID: a.TaskID, AttemptID: a.ID,
		Status: "failed", ExitCode: &exit, Message: "boom", At: time.Now().UTC(),
	}
	if fault {
		m.Fault = protocol.FaultWorker
	}
	msg := &fakeJSMsg{subject: bus.TaskStatusSubject(a.WorkerID, "job"), data: taskStatusMsgJSON(t, m)}
	s.handleTaskStatusMessage(msg)
	if !msg.acked || msg.nacked {
		t.Fatalf("report of %s: acked=%v nacked=%v, want acked", a.TaskID, msg.acked, msg.nacked)
	}
}

// TestHandoffScenario_RequeuedTaskReachesItsBusyWorker: a one-core worker's
// lease request parked busy while its task ran. The task fails and is
// requeued, by a retry (now or after a backoff) or as the worker's own fault,
// which frees the worker's core without going through a terminal report's
// hand-off. The requeue's wake must reach that worker, the only one on the
// farm, which leases the task again within a second rather than after the
// sweep or its hold.
func TestHandoffScenario_RequeuedTaskReachesItsBusyWorker(t *testing.T) {
	cases := []struct {
		name  string
		delay time.Duration
		fault bool
	}{
		{"retry now", 0, false},
		{"retry after a backoff", time.Second, false}, // the policy keeps whole seconds
		{"worker fault", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
				s.cfg.DefaultMaxAttempts = 3
				s.cfg.RetryDelay = tc.delay
				s.cfg.DefaultWorkerFailureLimit = 0
				seedWalkFarm(t, wc, func(w *store.Worker) { w.CPUCount = 1 })
				a := runOn(t, wc, "w1", nil)
				reply := requestLease(s, "w1", "q1")
				waitParked(t, s.waiters, 1)

				start := time.Now()
				reportFailed(t, s, a, tc.fault)
				res := awaitLease(t, reply, 5*time.Second)
				if len(res.ids) != 1 || res.ids[0] != a.TaskID {
					t.Fatalf("w1 leased %v, want [%s]", res.ids, a.TaskID)
				}
				if took := time.Since(start); took >= tc.delay+time.Second {
					t.Errorf("w1 leased the requeued task %v after the report, want within a second of the %v backoff", took, tc.delay)
				}
			})
		})
	}
}

// TestHandoffScenario_WorkerFaultWakesTheLoneWorkerAfterItsAvoidance: a worker
// fault keeps the task off the faulting worker for the retry delay. On a farm
// with no other worker, that worker's parked request is woken when the
// avoidance ends and leases the task within a second of it, not at the sweep.
func TestHandoffScenario_WorkerFaultWakesTheLoneWorkerAfterItsAvoidance(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		const delay = time.Second // the policy keeps whole seconds
		s.cfg.DefaultMaxAttempts = 3
		s.cfg.RetryDelay = delay
		s.cfg.DefaultWorkerFailureLimit = 2
		seedWalkFarm(t, wc, func(w *store.Worker) { w.CPUCount = 1 })
		a := runOn(t, wc, "w1", nil)
		reply := requestLease(s, "w1", "q1")
		waitParked(t, s.waiters, 1)

		start := time.Now()
		reportFailed(t, s, a, true)
		res := awaitLease(t, reply, 5*time.Second)
		if len(res.ids) != 1 || res.ids[0] != a.TaskID {
			t.Fatalf("w1 leased %v, want [%s]", res.ids, a.TaskID)
		}
		took := time.Since(start)
		if took < delay {
			t.Errorf("w1 leased the task %v after its fault, want not before the %v avoidance", took, delay)
		}
		if took >= delay+time.Second {
			t.Errorf("w1 leased the task %v after its fault, want within a second of the %v avoidance", took, delay)
		}
	})
}

// TestHandoffScenario_RetryNeverSpendsItsWakeOnTheAvoidedWorker: with worker
// avoidance on (the default worker-failure limit), an immediate retry avoids
// the one-core worker that failed it. That worker is woken for its freed core
// but cannot see the task; the task's own wake goes to the idle worker, which
// leases it within a second.
func TestHandoffScenario_RetryNeverSpendsItsWakeOnTheAvoidedWorker(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		s.cfg.DefaultMaxAttempts = 3
		s.cfg.RetryDelay = 0
		s.cfg.DefaultWorkerFailureLimit = 2
		seedWalkFarm(t, wc, func(w *store.Worker) { w.CPUCount = 1 })
		registerWalkWorker(t, wc, "w2", nil)
		a := runOn(t, wc, "w1", nil)
		replies := parkAll(t, s, "w1", "w2")

		start := time.Now()
		reportFailed(t, s, a, false)
		res := awaitLease(t, replies["w2"], 5*time.Second)
		if len(res.ids) != 1 || res.ids[0] != a.TaskID {
			t.Fatalf("w2 leased %v, want [%s]", res.ids, a.TaskID)
		}
		if took := time.Since(start); took >= time.Second {
			t.Errorf("w2 leased the retried task %v after the report, want within a second", took)
		}
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// TestHandoffScenario_DelayedRetryWakeSkipsTheAvoidedWorker: the worker that
// failed a task still had free cores, so its request is parked idle, and it
// is the longest-parked one when the backoff elapses. The task avoids it, so
// the backoff's wake goes to the other idle worker, which leases the task
// within a second of the backoff.
func TestHandoffScenario_DelayedRetryWakeSkipsTheAvoidedWorker(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		const backoff = time.Second // the policy keeps whole seconds
		s.cfg.DefaultMaxAttempts = 3
		s.cfg.RetryDelay = backoff
		s.cfg.DefaultWorkerFailureLimit = 2
		seedWalkFarm(t, wc, nil)
		registerWalkWorker(t, wc, "w2", nil)
		a := runOn(t, wc, "w1", nil)
		replies := parkAll(t, s, "w1", "w2")
		base := wc.walks()

		start := time.Now()
		reportFailed(t, s, a, false)
		waitWalks(t, wc, base+1) // w1, woken for its freed core: the task is still in its backoff
		waitParked(t, s.waiters, 2)
		// Another worker's finished task wakes w2, which also finds nothing,
		// leaving w1 the longest-parked request when the backoff elapses.
		s.handOffQueue("q1", "f1", "w2", handoffTerminal)
		waitWalks(t, wc, base+2)
		waitParked(t, s.waiters, 2)

		res := awaitLease(t, replies["w2"], 5*time.Second)
		if len(res.ids) != 1 || res.ids[0] != a.TaskID {
			t.Fatalf("w2 leased %v, want [%s]", res.ids, a.TaskID)
		}
		if took := time.Since(start); took >= backoff+time.Second {
			t.Errorf("w2 leased the retried task %v after the report, want within a second of the %v backoff", took, backoff)
		}
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// TestHandoffScenario_WorkerFaultWakesTheFaultingWorkerForItsCoresOnly: a
// worker fault requeues the task with the faulting worker excluded from the
// job at once (a worker-failure limit of 1). The faulting worker is woken by a
// hand-off for its freed cores, and the task's own wake goes to the other idle
// worker, which leases it.
func TestHandoffScenario_WorkerFaultWakesTheFaultingWorkerForItsCoresOnly(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		s.cfg.DefaultWorkerFailureLimit = 1
		seedWalkFarm(t, wc, nil)
		registerWalkWorker(t, wc, "w2", nil)
		a := runOn(t, wc, "w1", nil)
		replies := parkAll(t, s, "w1", "w2")

		reportFailed(t, s, a, true)
		res := awaitLease(t, replies["w2"], time.Second)
		if len(res.ids) != 1 || res.ids[0] != a.TaskID {
			t.Fatalf("w2 leased %v, want [%s]", res.ids, a.TaskID)
		}
		waitParked(t, s.waiters, 1)
		if got := walksOf(s, leaseTriggerNewWork, "leased"); got != 1 {
			t.Errorf("new-work walks that leased = %d, want 1 (w2's)", got)
		}
		if got := walksBy(s, leaseTriggerHandoff); got != 1 {
			t.Errorf("hand-off walks = %d, want 1 (w1's, for its freed cores)", got)
		}
		assertNoReply(t, replies["w1"], "w1's request")
	})
}

// gatedWalk is a walk-counting store that, once armed, holds one read by
// worker's walk: its next GetWorkerCommitment call when cores is set, otherwise its
// next ListReadySteps call. The held read has completed; it closes read and
// returns once release is closed.
type gatedWalk struct {
	*walkCounter

	worker  string
	cores   bool
	armed   atomic.Bool
	read    chan struct{}
	release chan struct{}
}

// newGatedWalk wraps wc, holding worker's read of its cores, when cores is
// set, or of its ready steps.
func newGatedWalk(wc *walkCounter, worker string, cores bool) *gatedWalk {
	return &gatedWalk{walkCounter: wc, worker: worker, cores: cores, read: make(chan struct{}), release: make(chan struct{})}
}

// hold blocks a read by workerID's walk of the gated kind, once armed.
func (g *gatedWalk) hold(workerID string, cores bool) {
	if workerID == g.worker && cores == g.cores && g.armed.CompareAndSwap(true, false) {
		close(g.read)
		<-g.release
	}
}

func (g *gatedWalk) GetWorkerCommitment(ctx context.Context, workerID string) (store.WorkerCommitment, error) {
	c, err := g.walkCounter.GetWorkerCommitment(ctx, workerID)
	g.hold(workerID, true)
	return c, err
}

func (g *gatedWalk) ListReadySteps(
	ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	rows, err := g.walkCounter.ListReadySteps(ctx, farmID, queueIDs, workerID, now, after, limit)
	g.hold(workerID, false)
	return rows, err
}

// awaitRead waits until the gated read has happened.
func (g *gatedWalk) awaitRead(t *testing.T) {
	t.Helper()
	select {
	case <-g.read:
	case <-time.After(5 * time.Second):
		t.Fatal("the gated read did not happen")
	}
}

// TestHandoffScenario_OtherFarmWorkerDoesNotStopTheChain: on a scheduler bound
// to no farm, as in production, each walk reads only its worker's farm. A
// queue-less worker of farm f2, parked on the wildcard key ahead of farm f1's,
// could take none of f1's work, so f1's new task wakes f1's worker and never
// f2's.
func TestHandoffScenario_OtherFarmWorkerDoesNotStopTheChain(t *testing.T) {
	eachHandoffBackendWith(t, "", nil, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, func(w *store.Worker) { w.ID = "wA" })
		if _, err := wc.CreateFarm(t.Context(), store.Farm{ID: "f2", Name: "F2"}); err != nil {
			t.Fatal(err)
		}
		registerWalkWorker(t, wc, "wB", func(w *store.Worker) { w.FarmID = "f2" })
		rB := requestLease(s, "wB", bus.WildcardQueueToken)
		waitParked(t, s.waiters, 1)
		rA := requestLease(s, "wA", bus.WildcardQueueToken)
		waitParked(t, s.waiters, 2)
		bBefore := wc.walksOfWorker("wB")

		ids := submitReadyIn(t, wc, "q1", ones(1), nil)
		s.WakeQueueForTasks("q1", "f1", len(ids))

		res := awaitLease(t, rA, 2*time.Second)
		if len(res.ids) != 1 || res.ids[0] != ids[0] {
			t.Fatalf("wA leased %v, want %v", res.ids, ids)
		}
		if got := wc.walksOfWorker("wB") - bBefore; got != 0 {
			t.Errorf("wB walked %d times for f1's task, want 0", got)
		}
		// wA's walk leases the only task and ends the chain; no new-work walk
		// finds the farm blocked.
		if got := walksOf(s, leaseTriggerNewWork, "blocked"); got != 0 {
			t.Errorf("new-work walks blocked = %d, want 0", got)
		}
		assertNoReply(t, rB, "wB's request")
	})
}

// TestHandoffScenario_SweepChainSkipsOtherFarmWorkers: on a scheduler bound to
// no farm, the heartbeat sweep's chain for farm f1's queue passes over a
// parked worker of farm f2 and wakes f1's.
func TestHandoffScenario_SweepChainSkipsOtherFarmWorkers(t *testing.T) {
	eachHandoffBackendWith(t, "", nil, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		seedWalkFarm(t, wc, func(w *store.Worker) { w.ID = "wA" })
		if _, err := wc.CreateFarm(t.Context(), store.Farm{ID: "f2", Name: "F2"}); err != nil {
			t.Fatal(err)
		}
		registerWalkWorker(t, wc, "wB", func(w *store.Worker) { w.FarmID = "f2" })
		rB := requestLease(s, "wB", bus.WildcardQueueToken)
		waitParked(t, s.waiters, 1)
		rA := requestLease(s, "wA", bus.WildcardQueueToken)
		waitParked(t, s.waiters, 2)
		ids := submitReadyIn(t, wc, "q1", ones(1), nil)

		s.refreshQueueDepthGauge(s.ctx)

		res := awaitLease(t, rA, 2*time.Second)
		if len(res.ids) != 1 || res.ids[0] != ids[0] {
			t.Fatalf("wA leased %v, want %v", res.ids, ids)
		}
		if got := walksOf(s, leaseTriggerSweep, "leased"); got != 1 {
			t.Errorf("sweep walks that leased = %d, want 1", got)
		}
		assertNoReply(t, rB, "wB's request")
	})
}

// TestHandoffScenario_ChainCoversTheJobsFarmNotTheQueues: a job of farm f2
// submitted into queue q1 of farm f1 is visible only to walks that read f2, so
// on a scheduler bound to no farm both the submission's wake and the sweep's
// chain must cover f2: they wake f2's worker, and f1's worker, whose walk
// cannot see the job, does not stop the chain first.
func TestHandoffScenario_ChainCoversTheJobsFarmNotTheQueues(t *testing.T) {
	for _, tt := range []struct {
		name string
		wake func(s *Scheduler)
	}{
		{"submission wake", func(s *Scheduler) { s.WakeQueueForTasks("q1", "f2", 1) }},
		{"sweep", func(s *Scheduler) { s.refreshQueueDepthGauge(s.ctx) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachHandoffBackendWith(t, "", nil, func(t *testing.T, s *Scheduler, wc *walkCounter) {
				seedWalkFarm(t, wc, func(w *store.Worker) { w.ID = "wA" })
				if _, err := wc.CreateFarm(t.Context(), store.Farm{ID: "f2", Name: "F2"}); err != nil {
					t.Fatal(err)
				}
				registerWalkWorker(t, wc, "wB", func(w *store.Worker) { w.FarmID = "f2" })
				rA := requestLease(s, "wA", bus.WildcardQueueToken)
				waitParked(t, s.waiters, 1)
				rB := requestLease(s, "wB", bus.WildcardQueueToken)
				waitParked(t, s.waiters, 2)
				ids := submitReadyWith(t, wc, "q1", ones(1), nil, func(sub *store.JobSubmission) { sub.Job.FarmID = "f2" })

				tt.wake(s)

				res := awaitLease(t, rB, 2*time.Second)
				if len(res.ids) != 1 || res.ids[0] != ids[0] {
					t.Fatalf("wB leased %v, want %v", res.ids, ids)
				}
				assertNoReply(t, rA, "wA's request")
			})
		})
	}
}

// TestHandoffScenario_FinisherParkedAfterItsHandoffWalksAgain: a one-core
// worker's request reads its cores as busy, and before it parks its task
// finishes. The terminal report's hand-off names the worker but finds it not
// parked yet, and the only other parked request is busy, so the chain wakes no
// one. The request must still walk again as it parks, and lease the next task,
// rather than sleep its hold beside it.
func TestHandoffScenario_FinisherParkedAfterItsHandoffWalksAgain(t *testing.T) {
	var g *gatedWalk
	wrap := func(wc *walkCounter) store.Store {
		g = newGatedWalk(wc, "w1", true)
		return g
	}
	eachHandoffBackendWith(t, "f1", wrap, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		oneCore := func(w *store.Worker) { w.CPUCount = 1 }
		seedWalkFarm(t, wc, oneCore)
		registerWalkWorker(t, wc, "w2", oneCore)
		a1 := runOn(t, wc, "w1", nil)
		runOn(t, wc, "w2", nil)
		submitReadyIn(t, wc, "q1", ones(5), nil)
		r2 := requestLease(s, "w2", "q1")
		waitParked(t, s.waiters, 1)

		g.armed.Store(true)
		r1 := requestLease(s, "w1", "q1")
		g.awaitRead(t) // w1's walk has read its cores: busy
		reportSucceeded(t, s, a1)
		close(g.release)

		res := awaitLease(t, r1, 2*time.Second)
		if len(res.ids) != 1 {
			t.Fatalf("w1 leased %v, want one task", res.ids)
		}
		if got := walksOf(s, leaseTriggerHandoff, "leased"); got != 1 {
			t.Errorf("hand-off walks that leased = %d, want 1 (w1's, for its own finished task)", got)
		}
		if got := handoffEvents(s, "exhausted"); got < 1 {
			t.Errorf(`hand-offs{event="exhausted"} = %d, want at least 1 (the report's chain found only w2, busy)`, got)
		}
		assertNoReply(t, r2, "w2's request")
	})
}

// TestHandoffScenario_RequestMidWalkDuringANewWorkWakeWalksAgain: a request
// reads the ready steps before a submission commits and parks after the
// submission's wake has woken another idle request. That woken request leases
// one task and passes the chain on, finding only a busy request parked, so the
// chain ends. The late request must walk again as it parks, and lease the
// other task.
func TestHandoffScenario_RequestMidWalkDuringANewWorkWakeWalksAgain(t *testing.T) {
	var g *gatedWalk
	wrap := func(wc *walkCounter) store.Store {
		g = newGatedWalk(wc, "w1", false)
		return g
	}
	eachHandoffBackendWith(t, "f1", wrap, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		oneCore := func(w *store.Worker) { w.CPUCount = 1 }
		seedWalkFarm(t, wc, oneCore)
		registerWalkWorkers(t, wc, oneCore, "w2", "w3")
		runOn(t, wc, "w3", nil)
		replies := parkAll(t, s, "w3", "w2")

		g.armed.Store(true)
		r1 := requestLease(s, "w1", "q1")
		g.awaitRead(t) // w1's walk has read no ready steps
		ids := submitReadyIn(t, wc, "q1", ones(2), nil)
		s.WakeQueueForTasks("q1", "f1", len(ids))
		if res := awaitLease(t, replies["w2"], 2*time.Second); len(res.ids) != 1 {
			t.Fatalf("w2 leased %v, want one task", res.ids)
		}
		close(g.release)

		res := awaitLease(t, r1, 2*time.Second)
		if len(res.ids) != 1 {
			t.Fatalf("w1 leased %v, want one task", res.ids)
		}
		if got := walksOf(s, leaseTriggerNewWork, "leased"); got != 2 {
			t.Errorf("new-work walks that leased = %d, want 2 (w2's and w1's)", got)
		}
		assertNoReply(t, replies["w3"], "w3's request")
	})
}

// TestHandoffScenario_FreedCoresWithoutARequeueWakeTheWorker: a one-core
// worker's failure report finds its attempt already closed by a cancel, so the
// task is not requeued. The cancel freed the worker's core, and its request,
// parked busy, must be woken for it and lease the next task rather than sleep
// its hold.
func TestHandoffScenario_FreedCoresWithoutARequeueWakeTheWorker(t *testing.T) {
	for _, fault := range []bool{false, true} {
		t.Run(fmt.Sprintf("worker fault %v", fault), func(t *testing.T) {
			eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
				s.cfg.DefaultMaxAttempts = 3
				s.cfg.RetryDelay = 0
				oneCore := func(w *store.Worker) { w.CPUCount = 1 }
				seedWalkFarm(t, wc, oneCore)
				registerWalkWorker(t, wc, "w2", oneCore)
				a := runOn(t, wc, "w1", nil)
				runOn(t, wc, "w2", nil)
				submitReadyIn(t, wc, "q1", ones(3), nil)
				replies := parkAll(t, s, "w2", "w1")

				if _, canceled, err := wc.CancelTaskExecution(t.Context(), a.TaskID, store.FailureReasonCanceledByUser, time.Now().UTC()); err != nil || !canceled {
					t.Fatalf("CancelTaskExecution = (%v, %v), want canceled", canceled, err)
				}
				reportFailed(t, s, a, fault)

				res := awaitLease(t, replies["w1"], 2*time.Second)
				if len(res.ids) != 1 {
					t.Fatalf("w1 leased %v, want one task", res.ids)
				}
				assertNoReply(t, replies["w2"], "w2's request")
			})
		})
	}
}
