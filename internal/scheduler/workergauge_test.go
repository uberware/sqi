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
// message at a time, so a count per registration made each registration
// slower as the fleet grew: at 10,000 workers on PostgreSQL the consumer
// applied about 20 registrations a second, and a ramp of 250 a second fell
// behind until registrations aged out of SQI_WORKER.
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

// TestWorkerGauge_RefreshesOnceForABurst pins that the refresh loop turns any
// number of marks into one refresh per interval, and that a mark after a
// refresh is not lost.
func TestWorkerGauge_RefreshesOnceForABurst(t *testing.T) {
	s, spy := newGaugeSpy(t)
	s.workerGaugeEvery = 20 * time.Millisecond
	for _, id := range []string{"w-1", "w-2", "w-3"} {
		registerForGauge(t, s, id) // each marks the gauge stale
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runWorkerGaugeRefresh(ctx)
	}()
	waitForGauge(t, s, 3)
	time.Sleep(5 * s.workerGaugeEvery)
	perRefresh := spy.callCount("ListWorkers")
	if perRefresh == 0 {
		t.Fatal("the gauge changed without a ListWorkers call")
	}

	registerForGauge(t, s, "w-4")
	waitForGauge(t, s, 4)
	time.Sleep(5 * s.workerGaugeEvery)
	if n := spy.callCount("ListWorkers"); n != 2*perRefresh {
		t.Errorf("ListWorkers calls = %d after two bursts, want %d (one refresh each)", n, 2*perRefresh)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh loop did not stop when its context was canceled")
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
