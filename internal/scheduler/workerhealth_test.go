// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// healthBeat delivers one heartbeat from workerID reporting unhealthy ("" is
// healthy) to s.
func healthBeat(t *testing.T, s *Scheduler, workerID, unhealthy string) {
	t.Helper()
	msg := &fakeJSMsg{
		subject: bus.WorkerHeartbeatSubject(workerID),
		data: workerMsgJSON(t, protocol.HeartbeatMsg{
			Version: protocol.ProtocolVersion, WorkerID: workerID, At: time.Now().UTC(), Unhealthy: unhealthy,
		}),
	}
	s.handleWorkerMessage(msg)
	if !msg.acked {
		t.Fatalf("heartbeat (unhealthy %q) not acked", unhealthy)
	}
}

// TestLease_HoldsAnUnhealthyWorker pins that a worker reporting itself
// unhealthy is held like a disabled one, leased nothing, and that its held
// request is answered with work as soon as a healthy heartbeat arrives.
func TestLease_HoldsAnUnhealthyWorker(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.leaseHoldTimeout = 30 * time.Second
	one := 1
	w, _ := seedLeaseFixture(t, st, []*int{&one})

	healthBeat(t, s, w.ID, "required path /mnt/x is missing")
	got, err := st.GetWorker(t.Context(), w.ID)
	if err != nil || got.HealthReason != "required path /mnt/x is missing" {
		t.Fatalf("GetWorker = (%q, %v), want the reported reason stored", got.HealthReason, err)
	}

	req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	done := make(chan []byte, 1)
	go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
	waitParkedDisabled(t, s, w.ID)

	healthBeat(t, s, w.ID, "")
	select {
	case raw := <-done:
		var rep protocol.LeaseReply
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(rep.Assignments) != 1 {
			t.Fatalf("a recovered worker was leased %d tasks, want 1", len(rep.Assignments))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held request was not answered after the worker reported healthy")
	}
}

// TestHandleWorkerHeartbeat_NotifiesOnlyWhenHealthChanges pins that a
// heartbeat pushes a worker event when the stored health reason changes and
// not on a heartbeat that repeats it.
func TestHandleWorkerHeartbeat_NotifiesOnlyWhenHealthChanges(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	rec := &workerRecordingNotifier{}
	s.notifier = rec
	one := 1
	w, _ := seedLeaseFixture(t, st, []*int{&one})

	healthBeat(t, s, w.ID, "")
	healthBeat(t, s, w.ID, "faults")
	healthBeat(t, s, w.ID, "faults")
	if len(rec.workers) != 1 || rec.workers[0].WorkerID != w.ID {
		t.Fatalf("events after healthy, unhealthy, unhealthy = %+v, want exactly one for %s", rec.workers, w.ID)
	}
	healthBeat(t, s, w.ID, "")
	if len(rec.workers) != 2 {
		t.Fatalf("events after recovery = %d, want 2", len(rec.workers))
	}
}

// TestSweepUnschedulable_NamesAnUnhealthyWorker pins that a worker reporting
// itself unhealthy is not eligible for the sweep, and the task's reason says
// why.
func TestSweepUnschedulable_NamesAnUnhealthyWorker(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	_, _, task := seedReadyTaskRequiringTag(t, st, "maya")
	w := seedOnlineWorker(t, st, map[string]string{"maya": "true"})
	backdateTaskReady(t, st, task.ID, -time.Minute)

	s.sweepUnschedulable(t.Context())
	if got, err := st.GetTask(t.Context(), task.ID); err != nil || got.UnschedulableReason != "" {
		t.Fatalf("a healthy matching worker left (%q, %v)", got.UnschedulableReason, err)
	}

	healthBeat(t, s, w.ID, "required path /mnt/x is missing")
	s.sweepUnschedulable(t.Context())
	got, err := st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	want := "no eligible online worker: worker unhealthy: required path /mnt/x is missing"
	if got.UnschedulableReason != want {
		t.Fatalf("reason = %q, want %q", got.UnschedulableReason, want)
	}

	healthBeat(t, s, w.ID, "")
	s.sweepUnschedulable(t.Context())
	if got, err := st.GetTask(t.Context(), task.ID); err != nil || got.UnschedulableReason != "" {
		t.Errorf("a recovered worker left (%q, %v)", got.UnschedulableReason, err)
	}
}

// TestHandleWorkerHeartbeat_TruncatesHealthReason pins that a worker cannot
// store an unbounded health reason: it is cut to store.MaxReasonBytes.
func TestHandleWorkerHeartbeat_TruncatesHealthReason(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	one := 1
	w, _ := seedLeaseFixture(t, st, []*int{&one})

	long := "/mnt/" + strings.Repeat("é", 4000) + ": no such file or directory"
	healthBeat(t, s, w.ID, long)
	got, err := st.GetWorker(t.Context(), w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.HealthReason != store.TruncateReason(long) || len(got.HealthReason) > store.MaxReasonBytes {
		t.Fatalf("stored health_reason is %d bytes, want it cut to %d", len(got.HealthReason), store.MaxReasonBytes)
	}

	// The same long reason again is no change.
	rec := &workerRecordingNotifier{}
	s.notifier = rec
	healthBeat(t, s, w.ID, long)
	if len(rec.workers) != 0 {
		t.Fatalf("a repeated long reason pushed %d worker events, want none", len(rec.workers))
	}
}
