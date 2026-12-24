// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestHeartbeat_TaskMemory(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	now := time.Now().UTC()
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: reconcileWorker, FarmID: "f1", Status: store.WorkerStatusOnline, LastHeartbeatAt: &now, InstanceID: "a",
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	beat := func(instance string, mem map[string]int64) {
		s.handleWorkerMessage(heartbeatMsg(t, protocol.HeartbeatMsg{
			InstanceID: instance, At: time.Now().UTC(), TaskMemoryBytes: mem,
		}))
	}
	want := func(task string, bytes int64, ok bool) {
		t.Helper()
		if got, gotOK := s.TaskMemory(reconcileWorker, task); got != bytes || gotOK != ok {
			t.Errorf("TaskMemory(%s) = %d, %v; want %d, %v", task, got, gotOK, bytes, ok)
		}
	}

	beat("a", map[string]int64{"t1": 100, "bad": -1})
	want("t1", 100, true)
	want("bad", 0, false)
	if _, ok := s.TaskMemory("other-worker", "t1"); ok {
		t.Error("another worker's task memory is reported")
	}

	// A process that does not hold the registration says nothing.
	beat("b", map[string]int64{"t1": 999})
	want("t1", 100, true)

	// Each heartbeat replaces the worker's figures.
	beat("a", map[string]int64{"t2": 7})
	want("t1", 0, false)
	want("t2", 7, true)
	beat("a", nil)
	want("t2", 0, false)
}

func TestLiveMemory_StaleFiguresAreDropped(t *testing.T) {
	var m liveMemory
	at := time.Now()
	m.record("w", map[string]int64{"t": 5}, at)
	if _, ok := m.get("w", "t", at.Add(time.Second), time.Minute); !ok {
		t.Error("a fresh figure is not reported")
	}
	if _, ok := m.get("w", "t", at.Add(2*time.Minute), time.Minute); ok {
		t.Error("a figure older than the timeout is reported")
	}
}

func TestLiveMemory_AnOlderReportIsIgnored(t *testing.T) {
	var m liveMemory
	at := time.Now()
	m.record("w", map[string]int64{"t": 5}, at)
	m.record("w", map[string]int64{"t": 1}, at.Add(-time.Second))
	m.record("w", nil, at.Add(-time.Second))
	if got, _ := m.get("w", "t", at, time.Minute); got != 5 {
		t.Errorf("figure after older reports = %d, want 5", got)
	}
}
