// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// newGaugeSpy returns a scheduler over a store that counts its ListWorkers
// calls, the query the WorkersTotal gauge is computed from.
func newGaugeSpy(t *testing.T) (*Scheduler, *spyStore) {
	t.Helper()
	spy := &spyStore{Store: newCheckedFake(t), calls: map[string]int{}}
	return newMetricsScheduler(spy, &recordBus{}, ""), spy
}

func (s *spyStore) callCount(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

func registerForGauge(t *testing.T, s *Scheduler, id string) {
	t.Helper()
	msg := &fakeJSMsg{
		subject: bus.WorkerRegisterSubject(id),
		data: workerMsgJSON(t, protocol.RegisterMsg{
			Version: protocol.ProtocolVersion, Type: protocol.TypeRegister,
			WorkerID: id, Hostname: id, OS: "linux",
		}),
	}
	s.handleWorkerMessage(msg)
	if !msg.acked {
		t.Fatalf("registration of %s was not acked", id)
	}
}

func onlineGauge(s *Scheduler) float64 {
	return testutil.ToFloat64(s.metrics.WorkersTotal.WithLabelValues(string(store.WorkerStatusOnline)))
}

// TestWorkerMessages_DoNotCountTheFleet pins that registrations and
// deregistrations leave the WorkersTotal gauge to its refresh loop. Counting
// the workers table scans it whole, and the worker consumer applies one
// message at a time, so a count per message would slow every registration as
// the fleet grows.
func TestWorkerMessages_DoNotCountTheFleet(t *testing.T) {
	s, spy := newGaugeSpy(t)
	for _, id := range []string{"w-1", "w-2", "w-3"} {
		registerForGauge(t, s, id)
	}
	dereg := &fakeJSMsg{
		subject: bus.WorkerDeregisterSubject("w-2"),
		data: workerMsgJSON(t, protocol.DeregisterMsg{
			Version: protocol.ProtocolVersion, Type: protocol.TypeDeregister, WorkerID: "w-2",
		}),
	}
	s.handleWorkerMessage(dereg)
	if !dereg.acked {
		t.Fatal("deregistration was not acked")
	}
	if n := spy.callCount("ListWorkers"); n != 0 {
		t.Errorf("ListWorkers called %d times by worker messages, want 0", n)
	}
}

// gaugeCountsPerRefresh is the ListWorkers calls one refresh makes: one per
// status the gauge reports.
const gaugeCountsPerRefresh = 3

// TestWorkerGauge_RefreshesAtMostOncePerInterval pins that marks made during
// the loop's wait are held until the interval ends and then become one
// refresh, and that the loop stops when its context is canceled.
func TestWorkerGauge_RefreshesAtMostOncePerInterval(t *testing.T) {
	s, spy := newGaugeSpy(t)
	s.workerGaugeEvery = time.Second
	registerForGauge(t, s, "w-1")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runWorkerGaugeRefresh(ctx)
	}()
	waitForGauge(t, s, 1)
	waitForCalls(t, spy, gaugeCountsPerRefresh)

	// Three registrations spread over the first part of the interval: none
	// may refresh before it ends.
	for _, id := range []string{"w-2", "w-3", "w-4"} {
		registerForGauge(t, s, id)
		time.Sleep(50 * time.Millisecond)
	}
	if n := spy.callCount("ListWorkers"); n != gaugeCountsPerRefresh {
		t.Fatalf("ListWorkers calls = %d before the interval ended, want %d", n, gaugeCountsPerRefresh)
	}

	waitForGauge(t, s, 4)
	waitForCalls(t, spy, 2*gaugeCountsPerRefresh)
	time.Sleep(2 * s.workerGaugeEvery)
	if n := spy.callCount("ListWorkers"); n != 2*gaugeCountsPerRefresh {
		t.Errorf("ListWorkers calls = %d, want %d (the marks made in one interval refresh once)", n, 2*gaugeCountsPerRefresh)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh loop did not stop when its context was canceled")
	}
}

// TestHeartbeatSweep_MarksWorkerGaugeEveryTick pins the sweep's catch-all
// mark, which picks up status changes made outside the scheduler (an
// operator's disable, enable or deletion through the API).
func TestHeartbeatSweep_MarksWorkerGaugeEveryTick(t *testing.T) {
	s, _ := newGaugeSpy(t)
	s.cfg.HeartbeatSweepInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runHeartbeatSweep(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-s.workerGaugeStale:
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat sweep did not mark the workers gauge stale")
	}
}

func waitForCalls(t *testing.T, spy *spyStore, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for spy.callCount("ListWorkers") < want {
		if time.Now().After(deadline) {
			t.Fatalf("ListWorkers calls = %d, want %d", spy.callCount("ListWorkers"), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForGauge(t *testing.T, s *Scheduler, want float64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for onlineGauge(s) != want {
		if time.Now().After(deadline) {
			t.Fatalf("online workers gauge = %v, want %v", onlineGauge(s), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
