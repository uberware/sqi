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
	"os/exec"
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
// 2023-09/base/jobs and 2023-09/EXPR/jobs through a real sqi-server and two
// real sqi-worker processes, and scores each one by the rules of the spec's
// own runner (conformance-tests/run_openjd_cli_tests.py). The scoring itself
// is in test/conformance (jobscore.go); this file owns the farm, submission,
// waiting and log collection.
//
// Run it with `make test-conformance-jobs`. It needs the spec submodule and a
// python (or python3) on PATH; SQI_REQUIRE_PYTHON=1 turns a missing Python
// into a failure instead of a skip.

// jobSuiteRoot is the conformance suite root, relative to this package.
const jobSuiteRoot = "../../third_party/openjd-specifications/conformance-tests/2023-09"

// jobBaselinePath is the reasoned baseline of job fixtures sqi fails.
const jobBaselinePath = "../conformance/baseline-jobs.txt"

const (
	// logPollInterval is how often settleLogs and the job wait re-read.
	logPollInterval = 250 * time.Millisecond
	// logQuiet is how long a job's log must stay unchanged before it counts
	// as fully stored: status and logs reach the server through separate
	// consumers, so a job can be terminal before its last chunk is stored.
	logQuiet = 2 * time.Second
	// logMinAfterTerminal is the least time settleLogs waits after the job
	// went terminal, unless every expected line is already present.
	logMinAfterTerminal = 3 * time.Second
	// logMaxWait caps the wait for a log that keeps changing.
	logMaxWait = 20 * time.Second
	// fixtureJobTimeout bounds one fixture's wait for a terminal or
	// unschedulable job. It includes time queued behind other fixtures' tasks:
	// a few fixtures expand to 1,024 tasks and hold both workers for tens of
	// seconds while the jobs submitted beside them wait.
	fixtureJobTimeout = 4 * time.Minute
	// fixtureParallelism is how many fixtures run at once.
	fixtureParallelism = 8
)

// fakeClock is a clock whose sleep advances it, so settleLogs runs instantly.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time                  { return c.now }
func (c *fakeClock) Sleep(d time.Duration)           { c.now = c.now.Add(d) }
func (c *fakeClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }

func TestSettleLogs_WaitsForQuietAfterTerminal(t *testing.T) {
	t.Run("returns at once when every expected line is present", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1000, 0)}
		terminal := clk.now
		reads := 0
		got := settleLogs(func() string { reads++; return "ALL" }, terminal,
			func(s string) bool { return s == "ALL" }, clk.Now, clk.Sleep)
		if got != "ALL" || reads != 1 || clk.Since(terminal) != 0 {
			t.Fatalf("got %q after %d reads and %s; want ALL after one read at once", got, reads, clk.Since(terminal))
		}
	})
	t.Run("waits for quiet and the minimum after terminal", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1000, 0)}
		terminal := clk.now
		logs := []string{"a", "ab", "abc"}
		reads := 0
		read := func() string {
			reads++
			if reads <= len(logs) {
				return logs[reads-1]
			}
			return "abc"
		}
		got := settleLogs(read, terminal, func(string) bool { return false }, clk.Now, clk.Sleep)
		if got != "abc" {
			t.Fatalf("got %q, want the settled log %q", got, "abc")
		}
		waited := clk.Since(terminal)
		if waited < logMinAfterTerminal {
			t.Errorf("returned %s after terminal, want at least %s", waited, logMinAfterTerminal)
		}
		// The last change was the third read; quiet must have lasted logQuiet.
		lastChange := terminal.Add(2 * logPollInterval)
		if quiet := clk.now.Sub(lastChange); quiet < logQuiet {
			t.Errorf("returned after %s of quiet, want at least %s", quiet, logQuiet)
		}
		if waited >= logMaxWait {
			t.Errorf("returned at the %s cap; want it to settle earlier", logMaxWait)
		}
	})
	t.Run("gives up at the cap", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1000, 0)}
		terminal := clk.now
		n := 0
		read := func() string { n++; return string(rune('a' + n%26)) }
		got := settleLogs(read, terminal, func(string) bool { return false }, clk.Now, clk.Sleep)
		if waited := clk.Since(terminal); waited < logMaxWait || waited > logMaxWait+logPollInterval {
			t.Errorf("returned after %s, want the %s cap", waited, logMaxWait)
		}
		if got == "" {
			t.Error("want the last read returned")
		}
	})
}

// settleLogs reads a finished job's log until it is complete enough to score.
// It returns at once when want reports the log has every expected line;
// otherwise it returns once the log has been unchanged for logQuiet and at
// least logMinAfterTerminal has passed since terminalAt, or at logMaxWait
// after terminalAt with the last read. now and sleep are injected so the rule
// can be tested without waiting.
func settleLogs(read func() string, terminalAt time.Time, want func(string) bool, now func() time.Time, sleep func(time.Duration)) string {
	last := read()
	lastChange := now()
	for {
		if want(last) {
			return last
		}
		t := now()
		if t.Sub(lastChange) >= logQuiet && t.Sub(terminalAt) >= logMinAfterTerminal {
			return last
		}
		if t.Sub(terminalAt) >= logMaxWait {
			return last
		}
		sleep(logPollInterval)
		if cur := read(); cur != last {
			last, lastChange = cur, now()
		}
	}
}

// conformanceFarm is one server and two real workers that run every fixture.
type conformanceFarm struct {
	ts              *testServer
	farmID, queueID string
}

// findPython returns the absolute path of the host's python, or of python3
// when there is no python, or "".
func TestIsTemplateRefusal_OnlyUnprocessableEntity(t *testing.T) {
	tests := []struct {
		code int
		want bool
	}{
		{http.StatusUnprocessableEntity, true},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusNotFound, false},
		{http.StatusRequestEntityTooLarge, false},
		{http.StatusRequestURITooLong, false},
		{http.StatusTooManyRequests, false},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			if got := isTemplateRefusal(tc.code); got != tc.want {
				t.Errorf("isTemplateRefusal(%d) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

func findPython() string {
	for _, name := range []string{"python", "python3"} {
		if p, err := exec.LookPath(name); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
		}
	}
	return ""
}

// newConformanceFarm starts the server and two workers. The settings below
// are operator configuration chosen for a farm that runs hundreds of
// one-task jobs, many of them meant to fail; production code paths run
// unchanged.
func newConformanceFarm(t *testing.T) conformanceFarm {
	t.Helper()
	python := findPython()
	if python == "" {
		if os.Getenv("SQI_REQUIRE_PYTHON") == "1" {
			t.Fatal("no python or python3 on PATH, and SQI_REQUIRE_PYTHON=1")
		}
		t.Skip("no python or python3 on PATH; set SQI_REQUIRE_PYTHON=1 to fail instead")
	}

	ts := startServerWith(t, func(cfg *server.Config) {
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
	// to the host's interpreter, which on macOS is often only python3.
	cfgFile := filepath.Join(t.TempDir(), "worker.yaml")
	body, err := yaml.Marshal(map[string]any{
		"worker": map[string]any{
			"commands": map[string]any{"python": map[string]any{"path": filepath.ToSlash(python)}},
		},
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

// conformanceTask is the part of a task the scoring loop reads.
type conformanceTask struct {
	ID                  string `json:"id"`
	Status              string `json:"status"`
	UnschedulableReason string `json:"unschedulable_reason"`
	FailureReason       string `json:"failure_reason"`
}

// run submits fx and waits for sqi's answer: a refusal, an unschedulable
// task, or a terminal job, whose task logs it then collects.
func (f conformanceFarm) run(t *testing.T, fx conformance.JobFixture) conformance.JobRun {
	t.Helper()
	jobID, refusal := f.submit(t, fx)
	if jobID == "" {
		return conformance.JobRun{Outcome: conformance.RunRefused, Detail: refusal}
	}

	var (
		status     string
		tasks      []conformanceTask
		terminalAt time.Time
	)
	deadline := time.Now().Add(fixtureJobTimeout)
	for {
		status = f.jobStatus(t, jobID)
		tasks = f.tasks(t, jobID)
		if status == "completed" || status == "failed" || status == "canceled" {
			terminalAt = time.Now()
			break
		}
		for _, task := range tasks {
			if task.UnschedulableReason != "" {
				return conformance.JobRun{Outcome: conformance.RunUnschedulable, Detail: task.UnschedulableReason}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s is still %q after %s, and no task is flagged unschedulable", jobID, status, fixtureJobTimeout)
		}
		time.Sleep(logPollInterval)
	}

	run := conformance.JobRun{Outcome: conformance.RunFailed, Detail: status}
	if status == "completed" {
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
	want := func(out string) bool {
		if fx.Case.Invalid || len(fx.Forbidden) > 0 || len(fx.Output) == 0 {
			return false
		}
		return conformance.ScoreJob(fx, conformance.JobRun{Outcome: conformance.RunSucceeded, Output: out}).Passed
	}
	read := func() string {
		var sb strings.Builder
		for _, task := range tasks {
			sb.WriteString(taskLogText(t, f.ts, task.ID))
		}
		return sb.String()
	}
	run.Output = settleLogs(read, terminalAt, want, time.Now, time.Sleep)
	if run.Outcome == conformance.RunFailed {
		run.ExitCode = f.failedExitCode(t, tasks)
	}
	t.Logf("job %s: %s (%s)", jobID, run.Outcome, run.Detail)
	return run
}

// isTemplateRefusal reports whether a submission status means the server
// refused the template or its parameters. Only 422 does: every other 4xx is
// about the request the harness built (a missing farm, a URL too long), and
// counting it would pass an .invalid fixture for a reason that is not sqi's.
func isTemplateRefusal(code int) bool {
	return code == http.StatusUnprocessableEntity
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
	for name, value := range fx.Parameters {
		q.Set("param."+name, value)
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
	case isTemplateRefusal(resp.StatusCode):
		return "", fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	default:
		t.Fatalf("submit: unexpected %d: %s", resp.StatusCode, body)
		return "", ""
	}
}

func (f conformanceFarm) jobStatus(t *testing.T, jobID string) string {
	t.Helper()
	var job jobResp
	mustDoJSONClient(t, clientFor(f.ts), http.MethodGet, apiURL(f.ts, "/api/v1/jobs/"+jobID), nil, "", http.StatusOK, &job)
	return job.Status
}

// tasks returns every task of jobID, reading as many pages as it takes: a
// page holds at most 1,000 tasks and some fixtures expand to more.
func (f conformanceFarm) tasks(t *testing.T, jobID string) []conformanceTask {
	t.Helper()
	var all []conformanceTask
	for {
		var page struct {
			Items []conformanceTask `json:"items"`
			Total int               `json:"total"`
		}
		mustDoJSONClient(t, clientFor(f.ts), http.MethodGet,
			apiURL(f.ts, fmt.Sprintf("/api/v1/jobs/%s/tasks?limit=1000&offset=%d", jobID, len(all))),
			nil, "", http.StatusOK, &page)
		all = append(all, page.Items...)
		if len(page.Items) == 0 || len(all) >= page.Total {
			return all
		}
	}
}

// failedExitCode is the exit code of the latest attempt of the first failed
// task, or nil.
func (f conformanceFarm) failedExitCode(t *testing.T, tasks []conformanceTask) *int {
	t.Helper()
	for _, task := range tasks {
		if task.Status != "failed" {
			continue
		}
		var resp struct {
			Items []struct {
				AttemptNumber int  `json:"attempt_number"`
				ExitCode      *int `json:"exit_code"`
			} `json:"items"`
		}
		mustDoJSONClient(t, clientFor(f.ts), http.MethodGet, apiURL(f.ts, "/api/v1/tasks/"+task.ID+"/attempts"),
			nil, "", http.StatusOK, &resp)
		var latest *int
		best := 0
		for _, a := range resp.Items {
			if a.AttemptNumber > best {
				best, latest = a.AttemptNumber, a.ExitCode
			}
		}
		return latest
	}
	return nil
}

// jobFixturePaths returns every base/jobs and EXPR/jobs fixture, relative to
// the suite root.
func jobFixturePaths(t *testing.T) []string {
	t.Helper()
	var rels []string
	for _, dir := range []string{"base/jobs", "EXPR/jobs"} {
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
		t.Fatal("no base/jobs or EXPR/jobs fixtures found; is the submodule checked out?")
	}
	return rels
}

// TestConformance_JobFixtures runs every base/jobs and EXPR/jobs fixture and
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
		runOnSkipped = map[string]bool{}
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
			if fx.RunOn != nil && !fx.HasEnvironments {
				runOnSkipped[rel] = true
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
// skips a location whose two roots are equal. detectPathFormat sets the
// rule's source format: WINDOWS for a backslash or a drive letter, otherwise
// POSIX, so a URI source reaches the worker labeled POSIX. Each fixture rule
// becomes one storage location whose default root is the rule's source and
// whose conformance root is its destination.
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
func judgeJobResults(t *testing.T, results []conformance.Result, baseline map[string]string, runOnSkipped map[string]bool) {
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
