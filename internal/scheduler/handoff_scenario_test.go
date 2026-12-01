// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// These scenarios drive the two capacity-freed wake sites end to end: a
// worker's terminal report ([Scheduler.handleTaskTerminal]) and the heartbeat
// sweep's depth gauge ([Scheduler.refreshQueueDepthGauge]), each against lease
// requests parked through [Scheduler.handleLeaseRequest].

// eachHandoffBackend runs scenario once per store backend (the fake, SQLite,
// and PostgreSQL when configured), as a subtest named for the backend, with a
// scheduler over a walk-counting wrapper of a fresh store and a 30 s hold. The
// scheduler's context ends with the subtest, answering every parked request.
func eachHandoffBackend(t *testing.T, scenario func(t *testing.T, s *Scheduler, wc *walkCounter)) {
	t.Helper()
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			wc := newWalkCounter(st)
			s := newMetricsScheduler(wc, &recordBus{}, "f1")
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
// each to park before sending the next, so they park in that order. It returns each request's reply channel by worker ID.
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

		reportSucceeded(t, s, finishing)
		waitWalks(t, wc, base+1)
		waitParked(t, s.waiters, 6)
		settleWalks(t, wc, base+1)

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
		excludeW1(t, wc, jobOf(t, wc, ids[0]), time.Hour, time.Now().UTC())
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

// TestHandoffScenario_FanOutOnPromotion: a finished task that promotes a wide
// dependent step reaches every parked worker at once, since a promotion is
// new work and wakes every waiter.
func TestHandoffScenario_FanOutOnPromotion(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		twoCores := func(w *store.Worker) { w.CPUCount = 2 }
		seedWalkFarm(t, wc, twoCores)
		workers := []string{"w1", "w2", "w3", "w4", "w5", "w6"}
		registerWalkWorkers(t, wc, twoCores, workers[1:]...)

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
		for range 12 {
			sub.Tasks = append(sub.Tasks, store.Task{
				ID: uuid.NewString(), JobID: sub.Job.ID, StepID: second.ID, Name: "t",
				Status: store.TaskStatusPending, Parameters: map[string]string{}, RequiredCores: &one,
			})
		}
		_, attempts := storetest.SubmitLeasing(t, wc, sub, storetest.LeaseTo("w7"))
		replies := parkAll(t, s, workers...)

		reportSucceeded(t, s, attempts[sub.Tasks[0].ID])
		deadline := time.After(time.Second)
		for _, id := range workers {
			select {
			case res := <-replies[id]:
				if res.err != nil {
					t.Fatal(res.err)
				}
				if len(res.ids) != 2 {
					t.Errorf("%s leased %d tasks, want 2", id, len(res.ids))
				}
			case <-deadline:
				t.Fatalf("%s got no work within a second of the promotion", id)
			}
		}
	})
}

// failAndRetry records attempt a as failed and requeues its task ready now,
// avoiding a's worker for an hour: the store writes of a failure that is
// retried, without the in-process retry wake the scheduler sends with them.
func failAndRetry(t *testing.T, st store.Store, a store.TaskAttempt) {
	t.Helper()
	now := time.Now().UTC()
	if _, _, _, err := st.RecordTaskFailure(t.Context(), a.ID, a.TaskID, nil, "", "boom", now); err != nil {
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

// TestHandoffScenario_NewWorkStillBroadcasts: a submission's wake reaches
// every parked worker.
func TestHandoffScenario_NewWorkStillBroadcasts(t *testing.T) {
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
