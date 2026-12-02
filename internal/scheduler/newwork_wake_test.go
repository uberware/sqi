// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// parkRaw parks a request on key that walks nothing when woken, and waits
// until the registry holds want parked requests, so the order of parkRaw calls
// is the park order.
func parkRaw(t *testing.T, s *Scheduler, key string, busy bool, want int) <-chan parkResult {
	t.Helper()
	return startPark(t.Context(), t, s.waiters, parkSpec{reqID: s.waiters.newRequestID(), key: key, busy: busy}, want)
}

// expectNewWorkWake fails unless ch reports a wake by a new-work chain.
func expectNewWorkWake(t *testing.T, name string, ch <-chan parkResult) {
	t.Helper()
	select {
	case got := <-ch:
		if !got.woken || got.by == nil || got.by.origin() != handoffNewWork {
			t.Fatalf("%s: park = (%v, %p), want woken by a new-work chain", name, got.woken, got.by)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: park did not return", name)
	}
}

// TestWakeQueueForTasks_WakesAtMostNIdle pins the bounded new-work wake: it
// wakes as many idle requests as tasks were made ready, longest-parked first,
// never a busy one, nothing for zero tasks, and with nothing parked it keeps
// one pending hand-off.
func TestWakeQueueForTasks_WakesAtMostNIdle(t *testing.T) {
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "f1")
	key := bus.WildcardQueueToken
	busy := parkRaw(t, s, key, true, 1)
	idle := make([]<-chan parkResult, 5)
	for i := range idle {
		idle[i] = parkRaw(t, s, key, false, i+2)
	}

	s.WakeQueueForTasks("q1", "f1", 3)
	for i, ch := range idle[:3] {
		expectNewWorkWake(t, []string{"idle 1", "idle 2", "idle 3"}[i], ch)
	}
	waitParked(t, s.waiters, 3)
	expectStillParked(t, "idle 4", idle[3])
	expectStillParked(t, "idle 5", idle[4])
	expectStillParked(t, "busy", busy)
	if got := handoffEvents(s, "started"); got != 1 {
		t.Errorf(`hand-offs{event="started"} = %d, want 1`, got)
	}

	s.WakeQueueForTasks("q1", "f1", 0)
	expectStillParked(t, "idle 4 after a zero-task wake", idle[3])
	if got := parkedOn(s.waiters, key); got != 3 {
		t.Errorf("parked after a zero-task wake = %d, want 3", got)
	}
	if got := handoffEvents(s, "started"); got != 1 {
		t.Errorf(`hand-offs{event="started"} after a zero-task wake = %d, want 1`, got)
	}
	if got := handoffEvents(s, "pending_recorded"); got != 0 {
		t.Errorf(`hand-offs{event="pending_recorded"} = %d, want 0`, got)
	}

	empty := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "f1")
	empty.WakeQueueForTasks("q1", "f1", 0)
	if got := handoffEvents(empty, "pending_recorded") + handoffEvents(empty, "started"); got != 0 {
		t.Errorf(`hand-offs{event="pending_recorded"} + {event="started"} after a zero-task wake with nothing parked = %d, want 0`, got)
	}
	empty.WakeQueueForTasks("q1", "f1", 2)
	if got := handoffEvents(empty, "pending_recorded"); got != 1 {
		t.Errorf(`hand-offs{event="pending_recorded"} with nothing parked = %d, want 1`, got)
	}
}

// holdTasksOnTwoQueues leases two tasks of a job in q1 and one of a job in q2
// to worker w9.
func holdTasksOnTwoQueues(t *testing.T, st store.Store) {
	t.Helper()
	seedWalkFarm(t, st, nil)
	if _, err := st.CreateQueue(t.Context(), store.Queue{ID: "q2", FarmID: "f1", Name: "Q2"}); err != nil {
		t.Fatal(err)
	}
	registerWalkWorker(t, st, "w9", nil)
	held := append(submitReadyIn(t, st, "q1", ones(2), nil), submitReadyIn(t, st, "q2", ones(1), nil)...)
	for _, id := range held {
		storetest.Running(t, st, store.LeaseRequest{TaskID: id, WorkerID: "w9"})
	}
}

// offlineW9 takes worker w9 offline and returns the three tasks the store
// reclaimed from it.
func offlineW9(t *testing.T, st store.Store) []store.Task {
	t.Helper()
	now := time.Now().UTC()
	reclaimed, marked, err := st.OfflineStaleWorker(t.Context(), "w9", now.Add(time.Hour), now)
	if err != nil || !marked || len(reclaimed) != 3 {
		t.Fatalf("OfflineStaleWorker = (%d tasks, %v, %v), want w9's 3 tasks", len(reclaimed), marked, err)
	}
	return reclaimed
}

// TestReclaimOfflineWorkerTasks_WakesEachQueueForItsTasks: the tasks an
// offline worker held go back to ready in two queues, and each queue gets one
// bounded wake for its own tasks.
func TestReclaimOfflineWorkerTasks_WakesEachQueueForItsTasks(t *testing.T) {
	eachHandoffBackend(t, func(t *testing.T, s *Scheduler, wc *walkCounter) {
		holdTasksOnTwoQueues(t, wc)
		reclaimed := offlineW9(t, wc)
		var q1, q2 []<-chan parkResult
		for range 3 {
			q1 = append(q1, parkRaw(t, s, "q1", false, len(q1)+len(q2)+1))
		}
		for range 3 {
			q2 = append(q2, parkRaw(t, s, "q2", false, len(q1)+len(q2)+1))
		}

		s.reclaimOfflineWorkerTasks(t.Context(), "w9", "h-w9", reclaimOffline, reclaimed)
		expectNewWorkWake(t, "q1 first", q1[0])
		expectNewWorkWake(t, "q1 second", q1[1])
		expectNewWorkWake(t, "q2 first", q2[0])
		waitParked(t, s.waiters, 3)
		if got, want := [2]int{parkedOn(s.waiters, "q1"), parkedOn(s.waiters, "q2")}, [2]int{1, 2}; got != want {
			t.Errorf("parked on q1, q2 = %v, want %v", got, want)
		}
		if got := handoffEvents(s, "started"); got != 2 {
			t.Errorf(`hand-offs{event="started"} = %d, want 2 (one per queue)`, got)
		}
	})
}

// failingGetJobStore fails as many GetJob calls as failNext says.
type failingGetJobStore struct {
	store.Store

	failNext atomic.Int32
}

func (s *failingGetJobStore) GetJob(ctx context.Context, id string) (store.Job, error) {
	if s.failNext.Add(-1) >= 0 {
		return store.Job{}, errors.New("get job: boom")
	}
	return s.Store.GetJob(ctx, id)
}

// TestReclaimOfflineWorkerTasks_BroadcastsWhenAJobCannotBeRead: without a
// job's queue there is no queue to bound a wake to, so every parked request is
// woken.
func TestReclaimOfflineWorkerTasks_BroadcastsWhenAJobCannotBeRead(t *testing.T) {
	st := &failingGetJobStore{Store: newCheckedFake(t)}
	wc := newWalkCounter(st)
	s := newMetricsScheduler(wc, &recordBus{}, "f1")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.ctx = ctx
	s.leaseHoldTimeout = 30 * time.Second
	holdTasksOnTwoQueues(t, wc)
	reply := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	other := parkRaw(t, s, "q2", false, 2)
	reclaimed := offlineW9(t, wc)

	st.failNext.Store(1)
	s.reclaimOfflineWorkerTasks(t.Context(), "w9", "h-w9", reclaimOffline, reclaimed)
	res := awaitLease(t, reply, 5*time.Second)
	if len(res.ids) == 0 {
		t.Errorf("w1 leased nothing, want the reclaimed q1 tasks")
	}
	expectWoken(t, "q2 request", other, nil)
	if got := walksBy(s, leaseTriggerBroadcast); got != 1 {
		t.Errorf("broadcast walks = %d, want 1 (w1's)", got)
	}
	if got := handoffEvents(s, "started"); got != 0 {
		t.Errorf(`hand-offs{event="started"} = %d, want 0`, got)
	}
}

// TestWakeQueueForTasks_WakeBetweenReadAndParkWithOnlyBusyParked covers a
// lease request whose walk read the store before a submission committed and
// that parks after the submission's wake, while only a busy request was
// parked: the wake is kept pending, and the request takes it as it parks and
// leases the task at once rather than after its hold.
func TestWakeQueueForTasks_WakeBetweenReadAndParkWithOnlyBusyParked(t *testing.T) {
	inner := newCheckedFake(t)
	st := &readBeforeCommitStore{Store: inner}
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.ctx = ctx
	s.leaseHoldTimeout = 5 * time.Second
	seedWalkFarm(t, inner, func(w *store.Worker) { w.CPUCount = 1 })
	holdOne(t, inner, "q1", nil, store.LeaseRequest{WorkerID: "w1"}, true)
	registerWalkWorker(t, inner, "w2", nil)
	busy := requestLease(s, "w1", "q1")
	waitParked(t, s.waiters, 1)
	ids := submitReadyIn(t, inner, "q1", ones(1), nil)
	st.afterRead = func() { s.WakeQueueForTasks("q1", "f1", len(ids)) }

	res := awaitLease(t, requestLease(s, "w2", "q1"), 5*time.Second)
	if len(res.ids) != 1 || res.ids[0] != ids[0] {
		t.Fatalf("w2 leased %v after %v, want %v", res.ids, res.took, ids)
	}
	if res.took >= time.Second {
		t.Errorf("w2 replied after %v, want well under its %v hold", res.took, s.leaseHoldTimeout)
	}
	if got := handoffEvents(s, "pending_recorded"); got != 1 {
		t.Errorf(`hand-offs{event="pending_recorded"} = %d, want 1`, got)
	}
	if got := handoffEvents(s, "pending_consumed"); got != 1 {
		t.Errorf(`hand-offs{event="pending_consumed"} = %d, want 1`, got)
	}
	assertNoReply(t, busy, "w1's busy request")
}

// TestReapedTask_WakesTheWorkerItWasLeasedTo pins that a reclaimed task's wake
// goes first to the worker it was taken from, although that worker parked
// busy: the task's cores were counted against it, and it may be the only
// worker that can take the task.
func TestReapedTask_WakesTheWorkerItWasLeasedTo(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			job, task, _ := seedStaleAssignment(t, st, statusTestWorkerID, nil)
			s := newStatusTestScheduler(st)
			s.ctx = t.Context()
			s.cfg.AssignedTaskTimeout = time.Minute
			idle := parkRaw(t, s, job.QueueID, false, 1)
			holder := startPark(t.Context(), t, s.waiters, parkSpec{
				reqID: s.waiters.newRequestID(), key: job.QueueID, workerID: statusTestWorkerID, busy: true,
			}, 2)

			s.reapStaleAssignedTasks(t.Context())
			if got := mustTaskOf(t, st, task.ID).Status; got != store.TaskStatusReady {
				t.Fatalf("task = %q, want ready after the reap", got)
			}
			expectNewWorkWake(t, "the holding worker's request", holder)
			expectStillParked(t, "the idle request", idle)
		})
	}
}
