// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

// badworker_test.go: one bad worker among three real ones. Every task it is
// given fails, because the worker's environment makes the task's own command
// exit non-zero; the two good workers run the identical command and succeed.
// The bad worker therefore differs from the others only in the environment it
// was started with, so the scheduler can route around it only by what it
// learns from the failures.

import (
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/server"
)

// badWorkerJobYAML is a six-task job. The good workers sleep a second so they
// stay busy while the bad one, which fails at once, asks for more. A task with
// no cost declared takes a whole worker, so each worker runs one at a time and
// the good workers' one second of work leaves tasks for the bad worker.
const badWorkerJobYAML = `specificationVersion: "jobtemplate-2023-09"
name: %s
steps:
  - name: Render
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "1-6"
    script:
      actions:
        onRun:
          command: /bin/sh
          args:
            - "-c"
            - '[ -z "$SQI_TEST_BAD" ] && sleep 1'
`

func TestBadWorker_IsExcludedThenDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tasks run /bin/sh")
	}
	ts := startServerWith(t, func(cfg *server.Config) {
		cfg.Scheduler.DefaultWorkerFailureLimit = 2
		cfg.Scheduler.DefaultWorkerFailureCooldown = 10 * time.Minute
		cfg.Scheduler.QuarantineJobs = 3
		cfg.Scheduler.QuarantineWindow = 30 * time.Minute
	})
	farmID, queueID := seedFarmAndQueue(t, ts)

	// The bad worker registers alone first, so its ID is the only one online.
	badID := startRealWorkerWithOptions(t, ts, farmID, queueID, nil, []string{"SQI_TEST_BAD=1"})
	for range 2 {
		startRealWorkerNoWait(t, ts, farmID, queueID, nil, nil, false)
	}
	waitOnlineWorkers(t, ts, farmID, 3)

	var jobIDs []string
	for i := range 3 {
		jobIDs = append(jobIDs, submitJobWithParams(t, ts, farmID, queueID,
			fmt.Sprintf(badWorkerJobYAML, fmt.Sprintf("Bad Worker %d", i+1)),
			map[string]string{"max_attempts": "4", "retry_delay_seconds": "0"}))
	}

	pending := slices.Clone(jobIDs)
	deadline := time.Now().Add(2 * time.Minute)
	for len(pending) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("jobs not completed after 2m: %v", pending)
		}
		pending = slices.DeleteFunc(pending, func(id string) bool {
			var j jobResp
			mustDoJSONClient(t, clientFor(ts), http.MethodGet, apiURL(ts, "/api/v1/jobs/"+id), nil, "", http.StatusOK, &j)
			switch j.Status {
			case "paused", "failed", "canceled":
				t.Fatalf("job %s is %s, want it to complete", id, j.Status)
			}
			return j.Status == "completed"
		})
		time.Sleep(200 * time.Millisecond)
	}

	// The quarantine runs after the exclusion that triggers it commits, so the
	// disable can trail the last job's completion by a moment.
	var bad struct {
		Status         string `json:"status"`
		DisabledAuto   bool   `json:"disabled_auto"`
		DisabledReason string `json:"disabled_reason"`
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		mustDoJSONClient(t, clientFor(ts), http.MethodGet, apiURL(ts, "/api/v1/workers/"+badID), nil, "", http.StatusOK, &bad)
		if bad.Status == "disabled" || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if bad.Status != "disabled" || !bad.DisabledAuto {
		t.Fatalf("bad worker = %+v, want disabled by the server", bad)
	}
	if !strings.HasPrefix(bad.DisabledReason, "failed tasks of 3 jobs") {
		t.Errorf("disabled_reason = %q, want it to start with %q", bad.DisabledReason, "failed tasks of 3 jobs")
	}
}

// missingCommandJobYAML is a twelve-task job whose command exists on no
// worker. Each task asks for one core, so a worker leases several at once and
// they all fail together.
const missingCommandJobYAML = `specificationVersion: "jobtemplate-2023-09"
name: Missing Command
steps:
  - name: Render
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "1-12"
    hostRequirements:
      amounts:
        - name: amount.worker.vcpu
          min: 1
    script:
      actions:
        onRun:
          command: /no/such/sqi-test-binary
`

// TestBadWorker_MissingCommandLeavesWorkersHealthy runs a job whose command
// does not exist on three real workers. Each failure is reported as a worker
// fault, and the server charges them to the job once a second worker reports
// one, so the job fails normally. The workers must not count them toward
// their own health.fault_limit: a batch of such tasks would otherwise make
// every worker that ran one unhealthy.
func TestBadWorker_MissingCommandLeavesWorkersHealthy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the command path is POSIX")
	}
	ts := startServerWith(t, func(cfg *server.Config) {
		// Exclusion off: with it on, three workers excluded after two failures
		// each would leave the job's last tasks waiting for a cooldown.
		cfg.Scheduler.DefaultWorkerFailureLimit = 0
	})
	farmID, queueID := seedFarmAndQueue(t, ts)
	health := []string{"SQI_WORKER_HEALTH_FAULT_LIMIT=3", "SQI_WORKER_HEALTH_FAULT_COOLDOWN=10m"}
	startRealWorkerWithOptions(t, ts, farmID, queueID, nil, health)
	for range 2 {
		startRealWorkerNoWait(t, ts, farmID, queueID, nil, health, false)
	}
	waitOnlineWorkers(t, ts, farmID, 3)

	jobID := submitJobWithParams(t, ts, farmID, queueID, missingCommandJobYAML,
		map[string]string{"max_attempts": "2", "retry_delay_seconds": "0"})

	type workerHealth struct {
		ID           string `json:"id"`
		FarmID       string `json:"farm_id"`
		HealthReason string `json:"health_reason"`
	}
	assertHealthy := func() {
		t.Helper()
		var resp struct {
			Items []workerHealth `json:"items"`
		}
		mustDoJSONClient(t, clientFor(ts), http.MethodGet, apiURL(ts, "/api/v1/workers"), nil, "", http.StatusOK, &resp)
		for _, w := range resp.Items {
			if w.FarmID == farmID && w.HealthReason != "" {
				t.Fatalf("worker %s reports health_reason %q, want none", w.ID, w.HealthReason)
			}
		}
	}

	deadline := time.Now().Add(2 * time.Minute)
	for {
		assertHealthy()
		var j jobResp
		mustDoJSONClient(t, clientFor(ts), http.MethodGet, apiURL(ts, "/api/v1/jobs/"+jobID), nil, "", http.StatusOK, &j)
		if j.Status == "failed" {
			break
		}
		if j.Status == "completed" || j.Status == "canceled" || j.Status == "paused" {
			t.Fatalf("job is %s, want failed", j.Status)
		}
		if time.Now().After(deadline) {
			t.Fatalf("job is %s after 2m, want failed", j.Status)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// A worker reports its health on its next heartbeat (every second here),
	// so keep watching for a few after the last failure.
	for range 15 {
		assertHealthy()
		time.Sleep(200 * time.Millisecond)
	}
}
