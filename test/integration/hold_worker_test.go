// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

// hold_worker_test.go — checks, through a real server and templates submitted
// over the API, that scheduler.hold_worker_after lets a task needing a whole
// worker start while smaller tasks wait. The worker is a mock, so its core count
// is the same on every machine and the test decides when each task ends.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/server"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestHoldWorker_LargeTaskStarts fills a 4-core worker from twenty 1-core tasks,
// submits a task stating no cores at a higher priority, and finishes one task at
// a time. The first core that frees goes to a small task, since the large one
// has not waited long enough. After that the worker is held: no small task takes
// the cores that free, and the large one is leased once all four are free.
func TestHoldWorker_LargeTaskStarts(t *testing.T) {
	const (
		holdAfter = 2 * time.Second
		cores     = 4
		small     = 20
	)
	ts := startServerWith(t, func(c *server.Config) { c.Scheduler.HoldWorkerAfter = holdAfter })
	farmID, queueID := seedFarmAndQueue(t, ts)
	w := newMockWorker(t, "nats://"+ts.NATSAddr, "held-worker", farmID, queueID)
	w.registerCPUs(cores)
	w.startHeartbeat(5 * time.Second)
	waitForOnlineWorkers(t, ts, farmID, 1)

	smallJob := submitJobWithParams(t, ts, farmID, queueID, fmt.Sprintf(`specificationVersion: "jobtemplate-2023-09"
name: Hold Worker Small Tasks
steps:
  - name: Run
    parameterSpace:
      taskParameterDefinitions:
        - { name: N, type: INT, range: "1-%d" }
    hostRequirements:
      amounts:
        - { name: amount.worker.vcpu, min: 1 }
    script:
      actions:
        onRun: { command: render }
`, small), map[string]string{"priority": "10"})
	running := w.pullAssignments(20 * time.Second)
	if len(running) != cores {
		t.Fatalf("first lease = %d tasks, want %d: one per core", len(running), cores)
	}
	for _, a := range running {
		w.publishStatus(a, "running", nil)
	}
	largeJob := submitJobWithParams(t, ts, farmID, queueID, `specificationVersion: "jobtemplate-2023-09"
name: Hold Worker Large Task
steps:
  - name: Run
    script:
      actions:
        onRun: { command: render }
`, map[string]string{"priority": "90"})

	pull := func() <-chan []protocol.AssignMsg {
		leased := make(chan []protocol.AssignMsg, 1)
		ctx := t.Context() // canceled before the server and w's connection close
		go func() { leased <- awaitLease(ctx, w) }()
		return leased
	}
	finish := func(a protocol.AssignMsg) {
		exit := 0
		w.publishStatus(a, "succeeded", &exit)
	}
	// oneOf returns the only task of the next lease, which must be of jobID.
	oneOf := func(leased <-chan []protocol.AssignMsg, jobID string) protocol.AssignMsg {
		t.Helper()
		select {
		case got := <-leased:
			if len(got) != 1 || got[0].JobID != jobID {
				t.Fatalf("lease = %+v, want one task of job %s", got, jobID)
			}
			return got[0]
		case <-time.After(60 * time.Second):
			t.Fatalf("no lease within 60s, want a task of job %s", jobID)
			return protocol.AssignMsg{}
		}
	}

	// The walk that leases the fifth small task passes over the large one, which
	// starts its wait.
	leased := pull()
	finish(running[0])
	next := oneOf(leased, smallJob)
	w.publishStatus(next, "running", nil)
	running = append(running[1:], next)
	time.Sleep(holdAfter)

	leased = pull()
	for i, a := range running {
		finish(a)
		if i == len(running)-1 {
			break // the worker is empty: the large task fits
		}
		// Wait for the lease walk the finished task woke, so that the next one
		// ends with the worker already held.
		waitHeldWithout(t, ts, w.id, cores-i-1, leased)
	}
	large := oneOf(leased, largeJob)

	ready := 0
	for _, task := range capacityJobTasks(t, ts, smallJob) {
		if task.Status == "ready" {
			ready++
		}
	}
	if want := small - cores - 1; ready != want {
		t.Errorf("%d small tasks are ready when the large one is leased, want %d", ready, want)
	}
	if v := metricValue(t, ts, "sqi_scheduler_worker_holds"); v != 0 {
		t.Errorf("sqi_scheduler_worker_holds = %v once the large task is leased, want 0", v)
	}
	if v := metricValue(t, ts, `sqi_scheduler_worker_holds_ended_total{outcome="leased"}`); v != 1 {
		t.Errorf("holds ended as leased = %v, want 1", v)
	}

	// The worker takes small work again once the large task ends.
	w.publishStatus(large, "running", nil)
	leased = pull()
	finish(large)
	select {
	case got := <-leased:
		if len(got) != cores || got[0].JobID != smallJob {
			t.Errorf("lease after the large task = %+v, want %d tasks of job %s", got, cores, smallJob)
		}
	case <-time.After(60 * time.Second):
		t.Error("no lease within 60s of the large task finishing")
	}
}

// awaitLease requests leases for w until one holds tasks, and returns those. It
// returns nil once ctx ends, or when a request fails or its reply is malformed.
// It does not use the test, so it may run in a goroutine that outlives it.
func awaitLease(ctx context.Context, w *mockWorker) []protocol.AssignMsg {
	req, err := json.Marshal(map[string]string{"worker_id": w.id})
	if err != nil {
		return nil
	}
	for {
		// Longer than the server holds a request with no work for it.
		reqCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		msg, err := w.nc.RequestWithContext(reqCtx, bus.WorkLeaseSubject(w.id, w.queueID), req)
		cancel()
		if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout)) {
			continue
		}
		var rep struct {
			Assignments []protocol.AssignMsg `json:"assignments"`
		}
		if err != nil || json.Unmarshal(msg.Data, &rep) != nil {
			return nil
		}
		if len(rep.Assignments) > 0 {
			return rep.Assignments
		}
	}
}

// waitHeldWithout waits until workerID is held and its tasks reserve only
// reserved cores, failing the test when leased delivers first.
func waitHeldWithout(
	t *testing.T, ts *testServer, workerID string, reserved int, leased <-chan []protocol.AssignMsg,
) {
	t.Helper()
	what := fmt.Sprintf("1 worker held and %d cores reserved", reserved)
	waitUntil(t, 30*time.Second, what, func() (bool, string) {
		var detail struct {
			Reserved reservedWire `json:"reserved"`
		}
		mustDoJSON(t, http.MethodGet, apiURL(ts, "/api/v1/workers/"+workerID), nil, "", http.StatusOK, &detail)
		held := metricValue(t, ts, "sqi_scheduler_worker_holds")
		if held == 1 && detail.Reserved.CPUCount == reserved {
			return true, ""
		}
		select {
		case got := <-leased:
			t.Fatalf("lease = %+v while the large task waited for the worker to empty, want none", got)
		default:
		}
		return false, fmt.Sprintf("%v held, %d reserved", held, detail.Reserved.CPUCount)
	})
}
