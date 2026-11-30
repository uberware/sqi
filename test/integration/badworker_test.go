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
// stay busy while the bad one, which fails at once, asks for more. A task with no cost declared takes a
// whole worker, so each worker runs one at a time and the good workers' one
// second of work leaves tasks for the bad worker, which fails at once.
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
