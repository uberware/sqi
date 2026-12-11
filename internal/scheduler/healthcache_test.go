// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestHealthCache(t *testing.T) {
	type op struct {
		kind      string // "swap", "set" or "drop"
		reason    string
		wantPrev  string
		wantKnown bool
	}
	tests := []struct {
		name string
		ops  []op
	}{
		{"an unknown worker swaps unknown", []op{
			{kind: "swap", reason: "x", wantPrev: "", wantKnown: false},
		}},
		{"a swap stores the reason it was given", []op{
			{kind: "swap", reason: "x"},
			{kind: "swap", reason: "y", wantPrev: "x", wantKnown: true},
			{kind: "swap", reason: "", wantPrev: "y", wantKnown: true},
		}},
		{"set replaces the reason", []op{
			{kind: "swap", reason: "x"},
			{kind: "set", reason: ""},
			{kind: "swap", reason: "y", wantPrev: "", wantKnown: true},
		}},
		{"set makes an unknown worker known", []op{
			{kind: "set", reason: ""},
			{kind: "swap", reason: "", wantPrev: "", wantKnown: true},
		}},
		{"drop forgets the worker", []op{
			{kind: "set", reason: "x"},
			{kind: "drop"},
			{kind: "swap", reason: "y", wantPrev: "", wantKnown: false},
		}},
		{"drop of an unknown worker is a no-op", []op{
			{kind: "drop"},
			{kind: "swap", reason: "", wantPrev: "", wantKnown: false},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var c healthCache
			for i, o := range tc.ops {
				switch o.kind {
				case "swap":
					prev, known := c.swap("w1", o.reason)
					if prev != o.wantPrev || known != o.wantKnown {
						t.Fatalf("op %d swap(%q) = (%q, %v), want (%q, %v)", i, o.reason, prev, known, o.wantPrev, o.wantKnown)
					}
				case "set":
					c.set("w1", o.reason)
				case "drop":
					c.drop("w1")
				}
			}
			// Another worker is never affected.
			if prev, known := c.swap("w2", "z"); known || prev != "" {
				t.Fatalf("swap of an untouched worker = (%q, %v), want unknown", prev, known)
			}
		})
	}
}

// workerReadCountingStore counts GetWorker calls.
type workerReadCountingStore struct {
	store.Store

	reads atomic.Int64
}

func (s *workerReadCountingStore) GetWorker(ctx context.Context, id string) (store.Worker, error) {
	s.reads.Add(1)
	return s.Store.GetWorker(ctx, id)
}

// stampedHealthBeat delivers one heartbeat from workerID reporting unhealthy,
// stamped by the broker at stamp, to s, and returns the message.
func stampedHealthBeat(t *testing.T, s *Scheduler, workerID, unhealthy string, stamp time.Time) *fakeJSMsg {
	t.Helper()
	msg := &fakeJSMsg{
		subject: bus.WorkerHeartbeatSubject(workerID), stamp: stamp,
		data: workerMsgJSON(t, protocol.HeartbeatMsg{
			Version: protocol.ProtocolVersion, WorkerID: workerID, At: time.Now().UTC(), Unhealthy: unhealthy,
		}),
	}
	s.handleWorkerMessage(msg)
	return msg
}

// registerThrough registers workerID through s's worker consumer.
func registerThrough(t *testing.T, s *Scheduler, workerID string) {
	t.Helper()
	msg := registerMsg(t, workerID, "")
	s.handleWorkerMessage(msg)
	if !msg.acked {
		t.Fatalf("registration of %s not acked", workerID)
	}
}

// TestHeartbeat_HealthChangeWithoutStoreRead pins that, once the scheduler has
// seen a worker register, its heartbeats decide whether the health reason
// changed without reading the worker back from the store.
func TestHeartbeat_HealthChangeWithoutStoreRead(t *testing.T) {
	st := &workerReadCountingStore{Store: newCheckedFake(t)}
	s := newMetricsScheduler(st, &recordBus{}, "")
	registerThrough(t, s, "w-1")
	rec := &workerRecordingNotifier{}
	s.notifier = rec

	st.reads.Store(0)
	for range 10 {
		healthBeat(t, s, "w-1", "")
	}
	if n := st.reads.Load(); n != 0 {
		t.Fatalf("ten healthy heartbeats read the worker %d times, want 0", n)
	}
	if len(rec.workers) != 0 {
		t.Fatalf("ten healthy heartbeats pushed %d worker events, want 0", len(rec.workers))
	}

	healthBeat(t, s, "w-1", "required path /mnt/x is missing")
	if len(rec.workers) != 1 {
		t.Fatalf("events after an unhealthy heartbeat = %d, want 1", len(rec.workers))
	}
	st.reads.Store(0)
	healthBeat(t, s, "w-1", "required path /mnt/x is missing")
	if len(rec.workers) != 1 {
		t.Fatalf("events after a repeated reason = %d, want still 1", len(rec.workers))
	}
	if n := st.reads.Load(); n != 0 {
		t.Fatalf("a repeated reason read the worker %d times, want 0", n)
	}
	healthBeat(t, s, "w-1", "")
	if len(rec.workers) != 2 {
		t.Fatalf("events after recovery = %d, want 2", len(rec.workers))
	}
}

// TestHeartbeat_ColdCacheReadsOnce pins that a scheduler that did not see a
// worker register (a restart, a new leader) reads the stored reason once, on
// the worker's first heartbeat, and compares against it: a reason the store
// already holds is no change.
func TestHeartbeat_ColdCacheReadsOnce(t *testing.T) {
	st := &workerReadCountingStore{Store: newCheckedFake(t)}
	first := newMetricsScheduler(st, &recordBus{}, "")
	registerThrough(t, first, "w-1")
	healthBeat(t, first, "w-1", "required path /mnt/x is missing")

	s := newMetricsScheduler(st, &recordBus{}, "")
	rec := &workerRecordingNotifier{}
	s.notifier = rec
	st.reads.Store(0)
	healthBeat(t, s, "w-1", "required path /mnt/x is missing")
	if n := st.reads.Load(); n != 1 {
		t.Fatalf("the first heartbeat on a cold cache read the worker %d times, want 1", n)
	}
	if len(rec.workers) != 0 {
		t.Fatalf("a reason the store already held pushed %d worker events, want 0", len(rec.workers))
	}
	for range 5 {
		healthBeat(t, s, "w-1", "required path /mnt/x is missing")
	}
	if n := st.reads.Load(); n != 1 {
		t.Fatalf("later heartbeats read the worker; reads = %d, want 1", n)
	}
	healthBeat(t, s, "w-1", "")
	if len(rec.workers) != 1 {
		t.Fatalf("events after recovery = %d, want 1", len(rec.workers))
	}
}

// TestHeartbeat_LateRedeliveryRestoresCache pins that a heartbeat the store
// ignores as late leaves the cache as it found it. Were it kept, the cache
// would hold the late reason while the store holds the current one, and the
// next real change back to the late reason would go unannounced.
func TestHeartbeat_LateRedeliveryRestoresCache(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	registerThrough(t, s, "w-1")
	rec := &workerRecordingNotifier{}
	s.notifier = rec

	t0 := time.Now().UTC()
	stampedHealthBeat(t, s, "w-1", "faults", t0)
	stampedHealthBeat(t, s, "w-1", "", t0.Add(2*time.Second))
	if len(rec.workers) != 2 {
		t.Fatalf("events after unhealthy then healthy = %d, want 2", len(rec.workers))
	}

	// A redelivery of a heartbeat stamped between the two: ignored.
	late := stampedHealthBeat(t, s, "w-1", "faults", t0.Add(time.Second))
	if !late.acked {
		t.Fatal("the late heartbeat was not acked")
	}
	if len(rec.workers) != 2 {
		t.Fatalf("a late heartbeat pushed an event; events = %d, want 2", len(rec.workers))
	}
	if got, err := st.GetWorker(t.Context(), "w-1"); err != nil || got.HealthReason != "" {
		t.Fatalf("stored reason = (%q, %v), want the late heartbeat ignored", got.HealthReason, err)
	}

	stampedHealthBeat(t, s, "w-1", "faults", t0.Add(3*time.Second))
	if len(rec.workers) != 3 {
		t.Fatalf("events after the worker turned unhealthy again = %d, want 3", len(rec.workers))
	}
}

// TestHeartbeat_UnknownWorkerLeavesNoCacheEntry pins that heartbeats from a
// worker the store does not hold leave nothing in the cache.
func TestHeartbeat_UnknownWorkerLeavesNoCacheEntry(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	msg := stampedHealthBeat(t, s, "w-ghost", "faults", time.Time{})
	if !msg.nacked {
		t.Fatal("a heartbeat from an unknown worker was not nacked")
	}
	if _, known := s.health.swap("w-ghost", ""); known {
		t.Fatal("an unknown worker's heartbeat left a cache entry")
	}
}

// TestAnnounceRemovedWorker_DropsCacheEntry pins that a worker the scheduler
// deletes loses its cache entry.
func TestAnnounceRemovedWorker_DropsCacheEntry(t *testing.T) {
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "")
	s.health.set("w-1", "faults")
	s.announceRemovedWorker(store.Worker{ID: "w-1"})
	if _, known := s.health.swap("w-1", ""); known {
		t.Fatal("a removed worker kept its cache entry")
	}
}

// TestAnnounceRemovedWorker_DropsProbeTime pins that a worker the scheduler
// deletes loses its probe time, so worker churn does not grow the map.
func TestAnnounceRemovedWorker_DropsProbeTime(t *testing.T) {
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "")
	s.probeTimes.set("w-1", farFuture, s.probeTimes.generation())
	s.announceRemovedWorker(store.Worker{ID: "w-1"})
	s.probeTimes.mu.Lock()
	_, kept := s.probeTimes.next["w-1"]
	s.probeTimes.mu.Unlock()
	if kept {
		t.Fatal("a removed worker kept its probe time")
	}
}
