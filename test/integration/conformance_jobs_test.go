// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration && conformance

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/uberware/sqi/internal/server"
	"github.com/uberware/sqi/test/conformance"
)

// conformance_jobs_test.go runs the OpenJD job-execution fixtures in
// 2023-09/base/jobs, EXPR/jobs and FEATURE_BUNDLE_1/jobs (jobFixtureDirs)
// through a real sqi-server and two real sqi-worker processes, and scores
// each one by the rules of the spec's own runner (conformance-tests/run_openjd_cli_tests.py). The scoring itself
// is in test/conformance (jobscore.go); this file owns the farm, submission,
// waiting and log collection.
//
// Run it with `make test-conformance-jobs`. It needs the spec submodule and a
// Python 3 on PATH; SQI_REQUIRE_PYTHON=1 turns a missing Python
// into a failure instead of a skip.

// jobSuiteRoot is the conformance suite root, relative to this package.
const jobSuiteRoot = "../../third_party/openjd-specifications/conformance-tests/2023-09"

// jobBaselinePath is the reasoned baseline of job fixtures sqi fails.
const jobBaselinePath = "../conformance/baseline-jobs.txt"

const (
	// fixtureJobTimeout bounds one fixture's wait for a terminal or
	// unschedulable job. It includes time queued behind other fixtures' tasks:
	// a few fixtures expand to 1,024 tasks and hold both workers for tens of
	// seconds while the jobs submitted beside them wait.
	fixtureJobTimeout = 4 * time.Minute
	// fixtureParallelism is how many fixtures run at once.
	fixtureParallelism = 8
)

// conformanceFarm is one server and two real workers that run every fixture.
type conformanceFarm struct {
	ts              *testServer
	farmID, queueID string
}

// newConformanceFarm starts the server and two workers. The settings below
// are operator configuration chosen for a farm that runs hundreds of short
// jobs, many of them meant to fail; production code paths run unchanged.
func newConformanceFarm(t *testing.T) conformanceFarm {
	t.Helper()
	python := findPython3(t)
	if python == "" {
		if os.Getenv("SQI_REQUIRE_PYTHON") == "1" {
			t.Fatal("no working Python 3 on PATH, and SQI_REQUIRE_PYTHON=1")
		}
		t.Skip("no working Python 3 on PATH; set SQI_REQUIRE_PYTHON=1 to fail instead")
	}

	ts := startServerWith(t, func(cfg *server.Config) {
		// Validate templates as a production server does: the shared test
		// config leaves OpenJD's limit checks, expression limits and
		// submission deadline at their zero values, which a deployed server
		// never has.
		defaults := server.DefaultConfig()
		cfg.EnforceOpenJDLimits = defaults.EnforceOpenJDLimits
		cfg.OpenJDExprLimits = defaults.OpenJDExprLimits
		cfg.OpenJDExprSubmissionDeadline = defaults.OpenJDExprSubmissionDeadline
		// A run-time failure ends the job at once instead of after retries
		// 30 s apart: .invalid fixtures fail at run time on purpose.
		cfg.Scheduler.DefaultMaxAttempts = 1
		// Without these, a few .invalid fixtures failing at run time would
		// exclude, and then quarantine, the farm's only workers.
		cfg.Scheduler.DefaultWorkerFailureLimit = 0
		cfg.Scheduler.QuarantineJobs = 0
		// A fixture no worker can take (a host requirement on a capability
		// sqi workers cannot advertise) is flagged within seconds. The
		// unschedulable sweep runs on the heartbeat-sweep ticker.
		cfg.Scheduler.UnschedulableGrace = 2 * time.Second
		cfg.Scheduler.HeartbeatSweepInterval = time.Second
		// Hundreds of submissions and log reads come from this one process;
		// the per-IP limit (20 req/s) would throttle them.
		cfg.DisableRateLimit = true
	})
	farmID, queueID := seedFarmAndQueue(t, ts)

	// Fixtures run `command: python`. The worker's own command table maps it
	// to the host's interpreter, which on macOS is often only python3. One
	// fixture requires a GPU without using it; declaring one scores it the same
	// on hosts with and without.
	cfgFile := filepath.Join(t.TempDir(), "worker.yaml")
	body, err := yaml.Marshal(map[string]any{
		"worker": map[string]any{
			"commands": map[string]any{"python": map[string]any{"path": filepath.ToSlash(python)}},
		},
		"capabilities": map[string]any{"gpu": map[string]any{"count": 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	startRealWorkersAnyOS(t, ts, farmID, queueID, 2,
		[]string{"--config", cfgFile},
		[]string{
			// A failing fixture must not take a worker out of service.
			"SQI_WORKER_HEALTH_FAULT_LIMIT=0",
			// The compute location path-mapping fixtures map into.
			"SQI_WORKER_COMPUTE_LOCATION=" + conformanceComputeLocation,
		})
	return conformanceFarm{ts: ts, farmID: farmID, queueID: queueID}
}

// conformanceComputeLocation is the compute location both workers register.
const conformanceComputeLocation = "conformance"

// conformanceJob is the part of a job the wait loop reads.
type conformanceJob struct {
	Status     string `json:"status"`
	TaskCounts struct {
		Unschedulable int `json:"unschedulable"`
	} `json:"task_counts"`
}

// run submits fx and waits for sqi's answer: a refusal, an unschedulable
// task, or a terminal job, whose task logs it then collects.
func (f conformanceFarm) run(t *testing.T, fx conformance.JobFixture) conformance.JobRun {
	t.Helper()
	jobID, refusal := f.submit(t, fx)
	if jobID == "" {
		return conformance.JobRun{Outcome: conformance.RunRefused, Detail: refusal}
	}

	deadline := time.Now().Add(fixtureJobTimeout)
	var job conformanceJob
	for {
		job = f.job(t, jobID)
		if job.Status == "completed" || job.Status == "failed" || job.Status == "canceled" {
			break
		}
		if job.TaskCounts.Unschedulable > 0 {
			for _, task := range capacityJobTasks(t, f.ts, jobID) {
				if task.UnschedulableReason != "" {
					run := conformance.JobRun{Outcome: conformance.RunUnschedulable, Detail: task.UnschedulableReason}
					if !fx.Case.Invalid {
						run.NotApplicable = f.hostOSExcluded(t, jobID, task.StepID)
					}
					return run
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s is still %q after %s, and no task is flagged unschedulable", jobID, job.Status, fixtureJobTimeout)
		}
		time.Sleep(conformance.LogPollInterval)
	}
	terminalAt := time.Now()
	tasks := capacityJobTasks(t, f.ts, jobID)

	run := conformance.JobRun{Outcome: conformance.RunFailed, Detail: job.Status}
	if job.Status == "completed" {
		run.Outcome = conformance.RunSucceeded
	}
	// A task that fails before it prints anything (its action did not
	// resolve, its process did not start) says why only in failure_reason.
	for _, task := range tasks {
		if task.FailureReason != "" {
			run.Detail += ": " + task.FailureReason
			break
		}
	}
	read := func() string {
		var sb strings.Builder
		for _, task := range tasks {
			sb.WriteString(taskLogText(t, f.ts, task.ID))
		}
		return sb.String()
	}
	run.Output = conformance.SettleLogs(read, terminalAt, fx.OutputComplete, time.Now, time.Sleep)
	if run.Outcome == conformance.RunFailed {
		run.ExitCode = f.failedExitCode(t, tasks)
	}
	t.Logf("job %s: %s (%s)", jobID, run.Outcome, run.Detail)
	return run
}

// hostOSExcluded returns why no worker on this host can take the job's step
// stepID, when that step's attr.worker.os.family, as resolved at job
// creation, names another OS; otherwise "". The REST API does not return
// resolved host requirements, so it reads the store.
func (f conformanceFarm) hostOSExcluded(t *testing.T, jobID, stepID string) string {
	t.Helper()
	steps, err := openTestStore(t, f.ts.Store).ListSteps(context.Background(), jobID)
	if err != nil {
		t.Fatalf("list steps of job %s: %v", jobID, err)
	}
	for _, step := range steps {
		if step.ID != stepID || step.HostRequirements == nil {
			continue
		}
		for _, attr := range step.HostRequirements.Attributes {
			if strings.EqualFold(attr.Name, "attr.worker.os.family") &&
				conformance.OSFamilyExcludes(attr.AnyOf, attr.AllOf, runtime.GOOS) {
				return "host requirements exclude " + conformance.HostOSFamily(runtime.GOOS)
			}
		}
	}
	return ""
}

// submit posts fx's template with its parameters. It returns the job ID, or
// "" and the response body when the server refused the template (422). Any
// other answer fails the test: a harness failure is never a pass.
func (f conformanceFarm) submit(t *testing.T, fx conformance.JobFixture) (jobID, refusal string) {
	t.Helper()
	q := url.Values{}
	q.Set("farm_id", f.farmID)
	q.Set("queue_id", f.queueID)
	q.Set("owner", "conformance")
	if len(fx.Parameters) > 0 {
		// One parameters object, so a fixture's numbers and lists reach sqi as
		// JSON numbers and arrays and everything else as its text.
		obj := make(map[string]any, len(fx.Parameters))
		for name, value := range fx.Parameters {
			if fx.RawJSONParameters[name] {
				obj[name] = json.RawMessage(value)
			} else {
				obj[name] = value
			}
		}
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatalf("marshal parameters: %v", err)
		}
		q.Set("parameters", string(b))
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		apiURL(f.ts, "/api/v1/jobs")+"?"+q.Encode(), bytes.NewReader([]byte(fx.Template)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-yaml")
	resp, err := clientFor(f.ts).Do(req)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("submit: read response: %v", err)
	}
	switch {
	case resp.StatusCode == http.StatusCreated:
		var job jobResp
		if err := json.Unmarshal(body, &job); err != nil || job.ID == "" {
			t.Fatalf("submit: 201 with no job ID: %s", body)
		}
		return job.ID, ""
	case conformance.IsTemplateRefusal(resp.StatusCode):
		return "", fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	default:
		t.Fatalf("submit: unexpected %d: %s", resp.StatusCode, body)
		return "", ""
	}
}

func (f conformanceFarm) job(t *testing.T, jobID string) conformanceJob {
	t.Helper()
	var job conformanceJob
	mustDoJSONClient(t, clientFor(f.ts), http.MethodGet, apiURL(f.ts, "/api/v1/jobs/"+jobID), nil, "", http.StatusOK, &job)
	return job
}

// failedExitCode is the exit code of the latest attempt of the first failed
// task, or nil.
func (f conformanceFarm) failedExitCode(t *testing.T, tasks []capacityTask) *int {
	t.Helper()
	for _, task := range tasks {
		if task.Status != "failed" {
			continue
		}
		var latest *int
		best := 0
		for _, a := range taskAttempts(t, f.ts, task.ID) {
			if a.AttemptNumber > best {
				best, latest = a.AttemptNumber, a.ExitCode
			}
		}
		return latest
	}
	return nil
}

// jobFixtureDirs are the fixture directories TestConformance_JobFixtures
// scores. TASK_CHUNKING/jobs has its own runner (chunkingjobs_test.go in
// test/conformance).
var jobFixtureDirs = []string{"base/jobs", "EXPR/jobs", "FEATURE_BUNDLE_1/jobs"}

// jobFixturePaths returns every fixture in jobFixtureDirs, relative to the
// suite root.
func jobFixturePaths(t *testing.T) []string {
	t.Helper()
	var rels []string
	for _, dir := range jobFixtureDirs {
		entries, err := os.ReadDir(filepath.Join(jobSuiteRoot, filepath.FromSlash(dir)))
		if err != nil {
			t.Fatalf("read %s: %v\nRun: git submodule update --init --recursive", dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() && conformance.IsFixtureFile(e.Name()) && strings.HasSuffix(e.Name(), ".test.yaml") {
				rels = append(rels, dir+"/"+e.Name())
			}
		}
	}
	if len(rels) == 0 {
		t.Fatalf("no fixtures found in %v; is the submodule checked out?", jobFixtureDirs)
	}
	return rels
}

// TestConformance_JobFixtures runs every fixture in jobFixtureDirs and
// fails on baseline drift in any direction: a failure not in
// baseline-jobs.txt, a listed fixture that passes, or a listed path matching
// no fixture.
func TestConformance_JobFixtures(t *testing.T) {
	baseline, err := conformance.LoadReasonedBaseline(jobBaselinePath)
	if err != nil {
		t.Fatal(err)
	}
	rels := jobFixturePaths(t)
	farm := newConformanceFarm(t)

	var (
		mu           sync.Mutex
		results      []conformance.Result
		runOnSkipped = map[string]struct{}{}
	)
	record := func(r conformance.Result) {
		mu.Lock()
		defer mu.Unlock()
		results = append(results, r)
	}

	fixtures := make([]conformance.JobFixture, 0, len(rels))
	for _, rel := range rels {
		fx, err := conformance.LoadJobFixture(jobSuiteRoot, rel, runtime.GOOS)
		if err != nil {
			t.Fatal(err)
		}
		if reason := fx.NotApplicable(runtime.GOOS); reason != "" {
			if !fx.HasEnvironments && fx.ExcludedByRunOn(runtime.GOOS) {
				runOnSkipped[rel] = struct{}{}
			}
			record(conformance.NotApplicableResult(fx, reason))
			continue
		}
		fixtures = append(fixtures, fx)
	}

	sem := make(chan struct{}, fixtureParallelism)
	t.Run("fixtures", func(t *testing.T) {
		for _, fx := range fixtures {
			if len(fx.PathMapping) > 0 {
				continue // run serially below
			}
			t.Run(fx.Case.Path, func(t *testing.T) {
				t.Parallel()
				sem <- struct{}{}
				defer func() { <-sem }()
				record(conformance.ScoreJob(fx, farm.run(t, fx)))
			})
		}
	})

	// Path-mapping fixtures run one at a time after every other fixture: the
	// server sends every storage location's rule to every task, so a rule
	// set up for one fixture would reach any job running at the same time.
	t.Run("pathMapping", func(t *testing.T) {
		for _, fx := range fixtures {
			if len(fx.PathMapping) == 0 {
				continue
			}
			t.Run(fx.Case.Path, func(t *testing.T) {
				farm.withPathMapping(t, fx.PathMapping, func() {
					record(conformance.ScoreJob(fx, farm.run(t, fx)))
				})
			})
		}
		if left := farm.storageLocationIDs(t); len(left) > 0 {
			t.Errorf("storage locations left after the path-mapping phase: %q", left)
		}
	})

	// A subtest that stopped on a harness failure recorded no result; name
	// each such fixture so the totals cannot quietly shrink.
	scored := make(map[string]bool, len(results))
	for _, r := range results {
		scored[r.ID()] = true
	}
	for _, rel := range rels {
		if !scored[rel] {
			t.Errorf("NO RESULT %s: its run stopped before it was scored", rel)
		}
	}

	judgeJobResults(t, results, baseline, runOnSkipped)
}

// withPathMapping runs fn with rules in force on the farm, then removes them.
//
// sqi has no per-job rules file; the server builds each task's path map
// (protocol.AssignMsg.PathMap) from its storage locations. buildPathMap
// (internal/scheduler/assign.go) makes one rule per storage location, from
// its "default" root to its root for the worker's compute location, and
// skips a location whose two roots are equal. protocol.DetectSourceFormat
// sets the rule's source format from the root: URI for a URI root in a job that
// declares EXPR, WINDOWS for a backslash or a drive letter, otherwise POSIX.
// The harness does not store a fixture's source_path_format; the label
// derived from the root matches it for every fixture. Each
// fixture rule becomes one storage location whose default root is the rule's
// source and whose conformance root is its destination.
func (f conformanceFarm) withPathMapping(t *testing.T, rules []conformance.PathMappingRule, fn func()) {
	t.Helper()
	var ids []string
	defer func() {
		for _, id := range ids {
			mustDoJSONClient(t, clientFor(f.ts), http.MethodDelete, apiURL(f.ts, "/api/v1/storage-locations/"+id),
				nil, "", http.StatusNoContent, nil)
		}
	}()
	for i, rule := range rules {
		body, err := json.Marshal(map[string]any{
			"name": fmt.Sprintf("conformance-%d", i),
			"roots": map[string]string{
				"default":                  rule.SourcePath,
				conformanceComputeLocation: rule.DestinationPath,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		var created struct {
			ID string `json:"id"`
		}
		mustDoJSONClient(t, clientFor(f.ts), http.MethodPost, apiURL(f.ts, "/api/v1/storage-locations"),
			body, "application/json", http.StatusCreated, &created)
		ids = append(ids, created.ID)
	}
	fn()
}

// storageLocationIDs lists the IDs of every storage location on the farm.
func (f conformanceFarm) storageLocationIDs(t *testing.T) []string {
	t.Helper()
	// The list route answers a bare array, not an {"items": …} page.
	var resp []struct {
		ID string `json:"id"`
	}
	mustDoJSONClient(t, clientFor(f.ts), http.MethodGet, apiURL(f.ts, "/api/v1/storage-locations"),
		nil, "", http.StatusOK, &resp)
	ids := make([]string, 0, len(resp))
	for _, item := range resp {
		ids = append(ids, item.ID)
	}
	return ids
}

// judgeJobResults logs the rollup and fails on any baseline drift.
func judgeJobResults(t *testing.T, results []conformance.Result, baseline map[string]string, runOnSkipped map[string]struct{}) {
	t.Helper()
	slices.SortFunc(results, func(a, b conformance.Result) int { return strings.Compare(a.ID(), b.ID()) })
	set := conformance.BaselineSet(baseline)
	groups := conformance.Rollup(results, set)
	t.Logf("job fixtures on %s:\n%s", runtime.GOOS, conformance.FormatRollup(groups))
	for _, g := range groups {
		t.Logf("%s: %d passed, %d baselined, %d regressed, %d not applicable",
			g.Name, g.Passed, g.Baselined, g.Regressed, g.NotApplicable)
	}
	byID := make(map[string]conformance.Result, len(results))
	for _, r := range results {
		byID[r.ID()] = r
	}
	regressions, stale, orphaned := conformance.DiffJobBaseline(results, baseline, runOnSkipped)
	for _, id := range regressions {
		t.Errorf("REGRESSION %s: %s", id, byID[id].Reason)
	}
	for _, id := range stale {
		t.Errorf("STALE %s passes; remove it from baseline-jobs.txt (listed: %s)", id, baseline[id])
	}
	for _, id := range orphaned {
		t.Errorf("ORPHANED %s is in baseline-jobs.txt but matches no scored fixture", id)
	}
}
