// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

// stall_test.go: stall detection end to end, with a real server and real
// workers. A task whose process sits idle and silent for the stall timeout is
// killed by its worker and failed with a stall reason, and the retry policy
// runs it again elsewhere; a queue that turns detection off leaves the same
// task running.
//
// The workers sample every 30 s, the production interval, and the first sample
// is only a baseline, so at the one-minute timeout used here a stall is
// detected about 90 s after the task starts.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/server"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// silentJobYAML is a one-task job whose task sleeps for ten minutes and prints
// nothing.
const silentJobYAML = `specificationVersion: "jobtemplate-2023-09"
name: Silent Task
steps:
  - name: Hang
    script:
      actions:
        onRun:
          command: /bin/sh
          args:
            - "-c"
            - "sleep 600"
`

// stallServer starts a server whose default stall timeout is one minute.
// Worker exclusion is on, as in a default configuration, so a retry avoids the
// worker whose task just stalled.
func stallServer(t *testing.T) *testServer {
	t.Helper()
	return startServerWith(t, func(cfg *server.Config) {
		cfg.Scheduler.DefaultStallTimeout = time.Minute
		cfg.Scheduler.DefaultWorkerFailureLimit = 2
		cfg.Scheduler.DefaultWorkerFailureCooldown = 10 * time.Minute
	})
}

// stallAttempt is the subset of one item of GET /api/v1/tasks/{id}/attempts
// these tests read.
type stallAttempt struct {
	AttemptNumber int    `json:"attempt_number"`
	Status        string `json:"status"`
	WorkerID      string `json:"worker_id"`
	Message       string `json:"message"`
}

// listStallAttempts returns the attempts of taskID, oldest first.
func listStallAttempts(t *testing.T, ts *testServer, taskID string) []stallAttempt {
	t.Helper()
	var resp struct {
		Items []stallAttempt `json:"items"`
	}
	mustDoJSONClient(t, clientFor(ts), http.MethodGet, apiURL(ts, "/api/v1/tasks/"+taskID+"/attempts"), nil, "", http.StatusOK, &resp)
	return resp.Items
}

// cancelJobAtEnd cancels jobID when the test ends, so its sleeping task does
// not outlive the assertions. A job already settled answers 409, which is
// fine.
func cancelJobAtEnd(t *testing.T, ts *testServer, jobID string) {
	t.Helper()
	t.Cleanup(func() {
		// Not t.Context: it is canceled before cleanups run.
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, apiURL(ts, "/api/v1/jobs/"+jobID+"/cancel"), nil)
		if err != nil {
			t.Logf("cancel job %s: %v", jobID, err)
			return
		}
		resp, err := clientFor(ts).Do(req)
		if err != nil {
			t.Logf("cancel job %s: %v", jobID, err)
			return
		}
		_ = resp.Body.Close()
	})
}

// stallCount returns the value of sqi_scheduler_task_stalls_total for
// queueID, and false when the server has not counted a stall in that queue.
func stallCount(t *testing.T, ts *testServer, queueID string) (float64, bool) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, apiURL(ts, "/metrics"), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := clientFor(ts).Do(req)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	prefix := `sqi_scheduler_task_stalls_total{queue="` + queueID + `"} `
	for line := range strings.SplitSeq(string(body), "\n") {
		if v, ok := strings.CutPrefix(line, prefix); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return f, true
		}
	}
	return 0, false
}

// TestStall_SilentTaskIsFailedAndRetried runs a task that sleeps silently for
// ten minutes under a one-minute stall timeout, with two attempts allowed. Its
// worker kills it and fails the first attempt with the stall reason, the
// server counts the stall, and the second attempt runs on the other worker,
// because a stall is the job's fault and the retry avoids the worker that just
// failed it.
func TestStall_SilentTaskIsFailedAndRetried(t *testing.T) {
	t.Parallel()
	ts := stallServer(t)
	farmID, queueID := seedFarmAndQueue(t, ts)
	startTwoRealWorkers(t, ts, farmID, queueID, nil)

	jobID := submitJobWithParams(t, ts, farmID, queueID, silentJobYAML,
		map[string]string{"max_attempts": "2", "retry_delay_seconds": "0"})
	cancelJobAtEnd(t, ts, jobID)
	taskID := firstTaskID(t, ts, jobID)
	want := protocol.StallReason(time.Minute)

	var attempts []stallAttempt
	deadline := time.Now().Add(4 * time.Minute)
	for {
		attempts = listStallAttempts(t, ts, taskID)
		if len(attempts) >= 2 {
			break
		}
		// The retry is leased a moment after the first attempt closes, so only
		// a first attempt that ended for another reason fails the test early.
		if len(attempts) == 1 && attempts[0].Status != "running" && attempts[0].Message != want {
			t.Fatalf("first attempt ended %s (%q), want failed %q", attempts[0].Status, attempts[0].Message, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no second attempt after 4m; attempts: %+v", attempts)
		}
		time.Sleep(time.Second)
	}

	first, second := attempts[0], attempts[1]
	if first.Status != "failed" || first.Message != want {
		t.Fatalf("first attempt = %s %q, want failed %q", first.Status, first.Message, want)
	}
	if second.AttemptNumber <= first.AttemptNumber {
		t.Errorf("second attempt number %d does not follow the first's %d", second.AttemptNumber, first.AttemptNumber)
	}
	if second.WorkerID == "" || second.WorkerID == first.WorkerID {
		t.Errorf("second attempt ran on worker %q, want the other worker than the first's %q", second.WorkerID, first.WorkerID)
	}

	// The scheduler counts the stall in the same consumer that closes the
	// attempt, so the metric can trail the attempt list by a moment.
	deadline = time.Now().Add(10 * time.Second)
	for {
		n, ok := stallCount(t, ts, queueID)
		if ok && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sqi_scheduler_task_stalls_total{queue=%q} = %v (present %v), want 1", queueID, n, ok)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestStall_QueueZeroTurnsItOff runs the same silent task in a queue whose
// stall_timeout_seconds is 0, under the same one-minute server default. The
// queue's setting wins, so the task is still running on its first attempt
// well after a stall would have been detected.
func TestStall_QueueZeroTurnsItOff(t *testing.T) {
	t.Parallel()
	ts := stallServer(t)

	var farm struct {
		ID string `json:"id"`
	}
	mustDoJSONClient(t, clientFor(ts), http.MethodPost, apiURL(ts, "/api/v1/farms"),
		[]byte(`{"name":"Stall Off Farm"}`), "application/json", http.StatusCreated, &farm)
	body, err := json.Marshal(map[string]any{
		"farm_id":               farm.ID,
		"name":                  "Stall Off Queue",
		"stall_timeout_seconds": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var queue struct {
		ID                  string `json:"id"`
		StallTimeoutSeconds *int   `json:"stall_timeout_seconds"`
	}
	mustDoJSONClient(t, clientFor(ts), http.MethodPost, apiURL(ts, "/api/v1/queues"),
		body, "application/json", http.StatusCreated, &queue)
	if queue.StallTimeoutSeconds == nil || *queue.StallTimeoutSeconds != 0 {
		t.Fatalf("created queue stall_timeout_seconds = %v, want 0", queue.StallTimeoutSeconds)
	}
	startRealWorker(t, ts, farm.ID, queue.ID)

	jobID := submitJobWithParams(t, ts, farm.ID, queue.ID, silentJobYAML,
		map[string]string{"max_attempts": "2", "retry_delay_seconds": "0"})
	cancelJobAtEnd(t, ts, jobID)
	taskID := firstTaskID(t, ts, jobID)

	deadline := time.Now().Add(30 * time.Second)
	for getTaskDetail(t, ts, taskID).Status != "running" {
		if time.Now().After(deadline) {
			t.Fatalf("task not running after 30s: %+v", getTaskDetail(t, ts, taskID))
		}
		time.Sleep(200 * time.Millisecond)
	}

	// A one-minute timeout would have fired after about 90 s.
	time.Sleep(120 * time.Second)

	if task := getTaskDetail(t, ts, taskID); task.Status != "running" || task.FailedAttempts != 0 {
		t.Fatalf("task = %+v after 120 s, want still running with no failed attempt", task)
	}
	if attempts := listStallAttempts(t, ts, taskID); len(attempts) != 1 || attempts[0].Status != "running" {
		t.Fatalf("attempts = %+v, want one, still running", attempts)
	}
	if n, ok := stallCount(t, ts, queue.ID); ok && n != 0 {
		t.Errorf("sqi_scheduler_task_stalls_total{queue=%q} = %v, want no stall counted", queue.ID, n)
	}
}
