// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Unit tests for the job REST handlers.
//
// Each sub-test spins up a chi router wired to the in-memory fake store so no
// real database or NATS instance is required.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/ws"
)

// ── fakeScheduler ─────────────────────────────────────────────────────────────

// fakeScheduler implements [jobCanceler] for tests so cancelJob and retryJob
// can run without a live NATS/scheduler instance.
type fakeScheduler struct {
	cancelErr      error      // non-nil forces CancelJob to return this error
	retryCount     int        // value returned by RetryJob
	retryErr       error      // non-nil forces RetryJob to return this error
	reconcileErr   error      // non-nil forces ReconcileDependents to return this error
	wokenQueue     []string   // queue IDs passed to WakeQueue, in call order
	wokenForTasks  []taskWake // WakeQueueForTasks calls, in call order
	canceledJobs   []string   // job IDs passed to CancelJob, in call order
	retriedJobs    []string   // job IDs passed to RetryJob, in call order
	reconciledJobs []string   // upstream job IDs passed to ReconcileDependents, in call order
	// reconciledBlocked are the job IDs passed to ReconcileBlockedJob, in call
	// order; onReconcileBlocked, when set, runs for each and its error is
	// returned.
	reconciledBlocked  []string
	onReconcileBlocked func(ctx context.Context, jobID string) error
}

func (f *fakeScheduler) CancelJob(_ context.Context, id string) error {
	f.canceledJobs = append(f.canceledJobs, id)
	return f.cancelErr
}

func (f *fakeScheduler) RetryJob(_ context.Context, id string) (int, error) {
	f.retriedJobs = append(f.retriedJobs, id)
	return f.retryCount, f.retryErr
}

func (f *fakeScheduler) WakeQueue(queueID string) {
	f.wokenQueue = append(f.wokenQueue, queueID)
}

// taskWake is one WakeQueueForTasks call.
type taskWake struct {
	queueID, farmID string
	tasks           int
}

func (f *fakeScheduler) WakeQueueForTasks(queueID, farmID string, tasks int) {
	f.wokenForTasks = append(f.wokenForTasks, taskWake{queueID, farmID, tasks})
}

func (f *fakeScheduler) ReconcileBlockedJob(ctx context.Context, jobID string) error {
	f.reconciledBlocked = append(f.reconciledBlocked, jobID)
	if f.onReconcileBlocked != nil {
		return f.onReconcileBlocked(ctx, jobID)
	}
	return nil
}

func (f *fakeScheduler) ReconcileDependents(_ context.Context, upstreamJobID string) error {
	f.reconciledJobs = append(f.reconciledJobs, upstreamJobID)
	return f.reconcileErr
}

// ── router helpers ────────────────────────────────────────────────────────────

func TestListJobs_SearchParam(t *testing.T) {
	st := fake.New()
	seedFarmQueue(t, st)
	for _, j := range []store.Job{
		{ID: "a", FarmID: "farm-1", QueueID: "queue-1", Name: "Alpha", Status: store.JobStatusPending, Priority: 50, TemplateFormat: store.TemplateFormatYAML},
		{ID: "b", FarmID: "farm-1", QueueID: "queue-1", Name: "Beta", Status: store.JobStatusPending, Priority: 50, TemplateFormat: store.TemplateFormatYAML},
	} {
		storetest.Submit(t, st, store.JobSubmission{Job: j})
	}
	r := newJobRouter(st, &fakeScheduler{})

	// The test targets the search filter, so it uses an explicit unscoped
	// principal (jobs.read.all) rather than matching the seeded jobs' empty
	// Owner against a request's fail-closed owner of "".
	req := newUnscopedJobsReq(t, "/api/v1/jobs?search=alpha")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	var resp jobListResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 1 {
		t.Errorf("total = %d, want 1", resp.Total)
	}
}

// testRetryDefaults is the server-level retry-policy fallback wired into the
// test router. It is non-zero so effective_retry assertions can tell
// "server default" apart from the clamp floor.
var testRetryDefaults = scheduler.RetryPolicy{
	MaxAttempts:  3,
	RetryDelay:   30 * time.Second,
	FailureLimit: 0,

	WorkerFailureLimit:       2,
	WorkerFailureCooldown:    10 * time.Minute,
	WorkerFailureMaxCooldown: 4 * time.Hour,
}

// newUnscopedJobsReq builds a GET request against target (an /api/v1/jobs
// list URL) carrying an explicit unscoped principal (jobs.read.all, via the
// operator role). listJobs owner-scopes a request with no principal to
// fail closed (see jobscope.go), so filter, sort and pagination subtests
// need an explicit unscoped principal.
func newUnscopedJobsReq(t *testing.T, target string) *http.Request {
	t.Helper()
	req := newReq(t, http.MethodGet, target, nil)
	return req.WithContext(auth.NewContext(req.Context(), auth.Principal{
		Username: "test-operator", Roles: []string{"operator"},
	}))
}

// newJobRouter wires a jobHandler onto a chi router with the same paths as
// router.go, using the provided store and fakeScheduler. Owner validation is
// disabled: it is unit-tested directly in submitidentity_test.go, and the many
// unrelated tests sharing this helper never provision the "bob"/"proxy" style
// owners they use as real store users.
func newJobRouter(st store.Store, sched jobCanceler) chi.Router {
	return newJobRouterWithNotifier(st, sched, ws.NoopNotifier{})
}

// newJobRouterWithNotifier is newJobRouter with notifier receiving the job
// events.
func newJobRouterWithNotifier(st store.Store, sched jobCanceler, notifier ws.Notifier) chi.Router {
	sub := openjd.NewSubmitter(st)
	h := newJobHandler(st, sub, sched, notifier, newTestLogger(), testRetryDefaults, false, 0)
	r := chi.NewRouter()
	r.Post("/api/v1/jobs", h.submitJob)
	r.Get("/api/v1/jobs", h.listJobs)
	r.Get("/api/v1/jobs/{id}", h.getJob)
	r.Patch("/api/v1/jobs/{id}", h.patchJob)
	r.Put("/api/v1/jobs/{id}/note", h.putJobNote)
	r.Post("/api/v1/jobs/{id}/cancel", h.cancelJob)
	r.Post("/api/v1/jobs/{id}/retry", h.retryJob)
	r.Delete("/api/v1/jobs/{id}", h.deleteJob)
	return r
}

// seedFarmQueue creates farm-1 and queue-1 in st, or returns the rows an
// earlier seed in the same store already created.
func seedFarmQueue(t *testing.T, st store.Store) (store.Farm, store.Queue) {
	t.Helper()
	ctx := t.Context()

	farm, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "f"})
	if err != nil {
		// Farm may already exist from a prior seed call in the same store.
		farms, listErr := st.ListFarms(ctx)
		if listErr != nil {
			t.Fatalf("seedFarmQueue: ListFarms: %v", listErr)
		}
		for _, f := range farms {
			if f.ID == "farm-1" {
				farm = f
				break
			}
		}
	}

	queue, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: farm.ID, Name: "q"})
	if err != nil {
		page, listErr := st.ListQueues(ctx, store.ListQueuesOptions{})
		if listErr != nil {
			t.Fatalf("seedFarmQueue: ListQueues: %v", listErr)
		}
		for _, q := range page.Items {
			if q.ID == "queue-1" {
				queue = q
				break
			}
		}
	}
	return farm, queue
}

// seedJob pre-populates a store (the fake, or a real backend for the race
// tests) with one farm, one queue, and one job. Returns the seeded job for use
// in subsequent assertions.
func seedJob(t *testing.T, st store.Store, status store.JobStatus) store.Job {
	t.Helper()
	job, _ := seedJobTasks(t, st, status)
	return job
}

// seedJobTasks is seedJob plus one running step holding a task for each entry
// of tasks, all written by one submission. Only an entry's Name, Status and
// FailureReason are used; the IDs are filled in and a missing name is "t". A
// task seeded assigned or running is submitted ready and then leased (see
// [storetest.SubmitLeasing]), so it comes with the attempt a real lease writes.
// The returned tasks are as stored after the leases, in the order given.
func seedJobTasks(t *testing.T, st store.Store, status store.JobStatus, tasks ...store.Task) (store.Job, []store.Task) {
	t.Helper()
	farm, queue := seedFarmQueue(t, st)

	sub := store.JobSubmission{Job: store.Job{
		ID:             uuid.NewString(),
		FarmID:         farm.ID,
		QueueID:        queue.ID,
		Name:           "test-job",
		Owner:          "alice",
		Priority:       50,
		Status:         status,
		TemplateFormat: store.TemplateFormatJSON,
	}}
	if len(tasks) > 0 {
		step := store.Step{
			ID: uuid.NewString(), JobID: sub.Job.ID, Name: "Step1", Status: store.StepStatusRunning,
		}
		sub.Steps = []store.Step{step}
		for _, task := range tasks {
			task.ID, task.JobID, task.StepID = uuid.NewString(), sub.Job.ID, step.ID
			if task.Name == "" {
				task.Name = "t"
			}
			sub.Tasks = append(sub.Tasks, task)
		}
	}
	out, _ := storetest.SubmitLeasing(t, st, sub, storetest.LeaseTo("worker-1"))
	return out.Job, out.Tasks
}

// minimalOpenJDJSON returns a minimal valid OpenJD template as a JSON string.
// It uses a unique job name so repeated submissions don't collide.
func minimalOpenJDJSON(name string) string {
	return `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "` + name + `",
  "steps": [
    {
      "name": "Step1",
      "script": {
        "actions": {
          "onRun": { "command": "echo", "args": ["hello"] }
        }
      }
    }
  ]
}`
}

// ── POST /api/v1/jobs ─────────────────────────────────────────────────────────

func TestSubmitJob(t *testing.T) {
	st := fake.New()

	// Pre-seed a farm + queue so the submission can reference them.
	ctx := t.Context()
	_, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"})
	if err != nil {
		t.Fatalf("create farm: %v", err)
	}
	_, err = st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"})
	if err != nil {
		t.Fatalf("create queue: %v", err)
	}

	r := newJobRouter(st, &fakeScheduler{})

	t.Run("valid submission returns 201 and job body", func(t *testing.T) {
		body := strings.NewReader(minimalOpenJDJSON("SubmitTest"))
		req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&owner=alice", body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ID == "" {
			t.Error("id must not be empty")
		}
		if resp.FarmID != "farm-1" {
			t.Errorf("farm_id = %q, want farm-1", resp.FarmID)
		}
		if resp.Owner != "alice" {
			t.Errorf("owner = %q, want alice", resp.Owner)
		}
		if resp.Status != "pending" {
			t.Errorf("status = %q, want pending", resp.Status)
		}
	})

	t.Run("missing farm_id returns 400", func(t *testing.T) {
		body := strings.NewReader(minimalOpenJDJSON("MissingFarm"))
		req := newReq(t, http.MethodPost, "/api/v1/jobs?queue_id=queue-1", body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rr.Code)
		}
	})

	t.Run("missing queue_id returns 400", func(t *testing.T) {
		body := strings.NewReader(minimalOpenJDJSON("MissingQueue"))
		req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1", body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rr.Code)
		}
	})

	t.Run("invalid JSON template returns 422", func(t *testing.T) {
		body := strings.NewReader(`{"specificationVersion": "bad-version", "name": "x", "steps": []}`)
		req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1", body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("YAML content type accepted", func(t *testing.T) {
		yaml := `specificationVersion: jobtemplate-2023-09
name: YAMLJob
steps:
  - name: S1
    script:
      actions:
        onRun:
          command: echo
          args: ["ok"]
`
		body := strings.NewReader(yaml)
		req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1", body)
		req.Header.Set("Content-Type", "application/yaml")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("expected 201 for YAML, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("response includes Content-Type application/json", func(t *testing.T) {
		body := strings.NewReader(minimalOpenJDJSON("CTCheck"))
		req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1", body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		ct := rr.Header().Get("Content-Type")
		if !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
	})
}

// TestSubmitJob_PersistsRetryPolicy verifies that the max_attempts,
// retry_delay_seconds, and failure_limit query parameters are threaded through
// to the persisted job and echoed in the create response.
func TestSubmitJob_PersistsRetryPolicy(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}

	r := newJobRouter(st, &fakeScheduler{})

	body := strings.NewReader(minimalOpenJDJSON("RetryPolicyTest"))
	req := newReq(t, http.MethodPost,
		"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&max_attempts=5&retry_delay_seconds=10&failure_limit=25", body)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d — body: %s", rr.Code, rr.Body)
	}

	var resp jobResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.MaxAttempts == nil || *resp.MaxAttempts != 5 {
		t.Errorf("max_attempts = %v, want 5", resp.MaxAttempts)
	}
	if resp.RetryDelaySeconds == nil || *resp.RetryDelaySeconds != 10 {
		t.Errorf("retry_delay_seconds = %v, want 10", resp.RetryDelaySeconds)
	}
	if resp.FailureLimit == nil || *resp.FailureLimit != 25 {
		t.Errorf("failure_limit = %v, want 25", resp.FailureLimit)
	}

	stored, err := st.GetJob(ctx, resp.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if stored.MaxAttempts == nil || *stored.MaxAttempts != 5 {
		t.Errorf("stored max_attempts = %v, want 5", stored.MaxAttempts)
	}
	if stored.RetryDelaySeconds == nil || *stored.RetryDelaySeconds != 10 {
		t.Errorf("stored retry_delay_seconds = %v, want 10", stored.RetryDelaySeconds)
	}
	if stored.FailureLimit == nil || *stored.FailureLimit != 25 {
		t.Errorf("stored failure_limit = %v, want 25", stored.FailureLimit)
	}
}

// twoStepOpenJDJSON is a template whose step Later, of two tasks, depends on
// step First, of four.
const twoStepOpenJDJSON = `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "TwoStep",
  "steps": [
    {
      "name": "First",
      "parameterSpace": { "taskParameterDefinitions": [ { "name": "F", "type": "INT", "range": "1-4" } ] },
      "script": { "actions": { "onRun": { "command": "echo", "args": ["{{Task.Param.F}}"] } } }
    },
    {
      "name": "Later",
      "dependencies": [ { "dependsOn": "First" } ],
      "parameterSpace": { "taskParameterDefinitions": [ { "name": "F", "type": "INT", "range": "1-2" } ] },
      "script": { "actions": { "onRun": { "command": "echo", "args": ["{{Task.Param.F}}"] } } }
    }
  ]
}`

// TestSubmitJobWakesQueue verifies that a successful submission wakes the
// created job's queue for as many lease requests as it made tasks ready, and
// sends no broadcast.
func TestSubmitJobWakesQueue(t *testing.T) {
	cases := []struct {
		name     string
		template string
		want     int
	}{
		{"one step", minimalOpenJDJSON("WakeTest"), 1},
		{"dependent step held back", twoStepOpenJDJSON, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			ctx := t.Context()
			if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
				t.Fatalf("create farm: %v", err)
			}
			if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
				t.Fatalf("create queue: %v", err)
			}

			sched := &fakeScheduler{}
			r := newJobRouter(st, sched)

			req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1", strings.NewReader(tc.template))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			if rr.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d — body: %s", rr.Code, rr.Body)
			}
			want := []taskWake{{"queue-1", "farm-1", tc.want}}
			if !slices.Equal(sched.wokenForTasks, want) {
				t.Errorf("WakeQueueForTasks calls = %v, want %v", sched.wokenForTasks, want)
			}
			if len(sched.wokenQueue) != 0 {
				t.Errorf("WakeQueue calls = %v, want none", sched.wokenQueue)
			}
		})
	}
}

// TestSubmitJob_DependsOn_ReturnsBlocked verifies that submitting a job with
// depends_on pointing at a still-pending upstream job creates the new job in
// the "blocked" status and echoes depends_on in the create response.
func TestSubmitJob_DependsOn_ReturnsBlocked(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}

	r := newJobRouter(st, &fakeScheduler{})

	// Submit the upstream job and leave it pending (no worker completes it).
	upBody := strings.NewReader(minimalOpenJDJSON("Upstream"))
	upReq := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1", upBody)
	upReq.Header.Set("Content-Type", "application/json")
	upRR := httptest.NewRecorder()
	r.ServeHTTP(upRR, upReq)
	if upRR.Code != http.StatusCreated {
		t.Fatalf("upstream submit: expected 201, got %d — body: %s", upRR.Code, upRR.Body)
	}
	var up jobResponse
	if err := json.NewDecoder(upRR.Body).Decode(&up); err != nil {
		t.Fatalf("decode upstream: %v", err)
	}

	depBody := strings.NewReader(minimalOpenJDJSON("Dependent"))
	depReq := newReq(t, http.MethodPost,
		"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&depends_on="+up.ID, depBody)
	depReq.Header.Set("Content-Type", "application/json")
	depRR := httptest.NewRecorder()
	r.ServeHTTP(depRR, depReq)
	if depRR.Code != http.StatusCreated {
		t.Fatalf("dependent submit: expected 201, got %d — body: %s", depRR.Code, depRR.Body)
	}
	var dep jobResponse
	if err := json.NewDecoder(depRR.Body).Decode(&dep); err != nil {
		t.Fatalf("decode dependent: %v", err)
	}
	if dep.Status != "blocked" {
		t.Errorf("status = %q, want blocked", dep.Status)
	}
	if len(dep.DependsOn) != 1 || dep.DependsOn[0] != up.ID {
		t.Errorf("depends_on = %v, want [%s]", dep.DependsOn, up.ID)
	}
}

// TestSubmitJob_DependsOn_MissingUpstream422 verifies that depends_on
// referencing a nonexistent job is rejected with 422 (validation error).
func TestSubmitJob_DependsOn_MissingUpstream422(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}

	r := newJobRouter(st, &fakeScheduler{})

	body := strings.NewReader(minimalOpenJDJSON("MissingUpstream"))
	req := newReq(t, http.MethodPost,
		"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&depends_on=nope", body)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d — body: %s", rr.Code, rr.Body)
	}
}

// ── GET /api/v1/jobs ──────────────────────────────────────────────────────────

func TestListJobs(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})

	t.Run("empty store returns empty items", func(t *testing.T) {
		req := newUnscopedJobsReq(t, "/api/v1/jobs")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total != 0 {
			t.Errorf("total = %d, want 0", resp.Total)
		}
	})

	// Seed two jobs: one pending, one running. The IDs are not used in
	// subsequent assertions — the sub-tests query via filters and totals.
	_ = seedJob(t, st, store.JobStatusPending)
	_ = seedJob(t, st, store.JobStatusRunning)

	t.Run("lists all jobs", func(t *testing.T) {
		req := newUnscopedJobsReq(t, "/api/v1/jobs")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total < 2 {
			t.Errorf("total = %d, want >= 2", resp.Total)
		}
		if resp.Limit != store.DefaultLimit {
			t.Errorf("limit = %d, want %d", resp.Limit, store.DefaultLimit)
		}
		if resp.Offset != 0 {
			t.Errorf("offset = %d, want 0", resp.Offset)
		}
	})

	t.Run("includes task_counts per item", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		job, _ := seedJobTasks(t, st, store.JobStatusRunning,
			store.Task{Status: store.TaskStatusSucceeded}, store.Task{Status: store.TaskStatusRunning})

		req := newUnscopedJobsReq(t, "/api/v1/jobs")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var found *jobListItemResponse
		for i := range resp.Items {
			if resp.Items[i].ID == job.ID {
				found = &resp.Items[i]
				break
			}
		}
		if found == nil {
			t.Fatal("seeded job not present in list response")
		}
		if found.TaskCounts.Total != 2 {
			t.Errorf("task_counts.total = %d, want 2", found.TaskCounts.Total)
		}
		if found.TaskCounts.Succeeded != 1 {
			t.Errorf("task_counts.succeeded = %d, want 1", found.TaskCounts.Succeeded)
		}
		if found.TaskCounts.Running != 1 {
			t.Errorf("task_counts.running = %d, want 1", found.TaskCounts.Running)
		}
	})

	t.Run("includes unschedulable count in task_counts per item", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		ctx := t.Context()
		// Two ready-but-unschedulable tasks and one plain ready task.
		job, tasks := seedJobTasks(t, st, store.JobStatusRunning,
			store.Task{Status: store.TaskStatusReady}, store.Task{Status: store.TaskStatusReady},
			store.Task{Status: store.TaskStatusReady})
		for _, tk := range tasks[:2] {
			if _, err := st.SetTaskUnschedulableReason(ctx, tk.ID, "no worker matches"); err != nil {
				t.Fatalf("SetTaskUnschedulableReason: %v", err)
			}
		}

		req := newUnscopedJobsReq(t, "/api/v1/jobs")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var found *jobListItemResponse
		for i := range resp.Items {
			if resp.Items[i].ID == job.ID {
				found = &resp.Items[i]
				break
			}
		}
		if found == nil {
			t.Fatal("seeded job not present in list response")
		}
		if found.TaskCounts.Unschedulable != 2 {
			t.Errorf("task_counts.unschedulable = %d, want 2", found.TaskCounts.Unschedulable)
		}
	})

	t.Run("filter by status", func(t *testing.T) {
		req := newUnscopedJobsReq(t, "/api/v1/jobs?status=running")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, item := range resp.Items {
			if item.Status != "running" {
				t.Errorf("got item with status %q in running filter", item.Status)
			}
		}
	})

	t.Run("filter by queue_id", func(t *testing.T) {
		req := newUnscopedJobsReq(t, "/api/v1/jobs?queue_id=queue-1")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, item := range resp.Items {
			if item.QueueID != "queue-1" {
				t.Errorf("got item with queue_id %q in queue-1 filter", item.QueueID)
			}
		}
	})

	t.Run("filter by farm_id", func(t *testing.T) {
		// Matching farm returns the seeded jobs; a non-matching farm returns none.
		req := newUnscopedJobsReq(t, "/api/v1/jobs?farm_id=farm-1")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total < 2 {
			t.Errorf("farm-1 total = %d, want >= 2", resp.Total)
		}
		for _, item := range resp.Items {
			if item.FarmID != "farm-1" {
				t.Errorf("got item with farm_id %q in farm-1 filter", item.FarmID)
			}
		}

		req = newUnscopedJobsReq(t, "/api/v1/jobs?farm_id=does-not-exist")
		rr = httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total != 0 {
			t.Errorf("nonexistent-farm total = %d, want 0 (farm_id must filter)", resp.Total)
		}
	})

	t.Run("pagination limit and offset", func(t *testing.T) {
		req := newUnscopedJobsReq(t, "/api/v1/jobs?limit=1&offset=0")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var resp jobListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 1 {
			t.Errorf("items len = %d, want 1 (limit=1)", len(resp.Items))
		}
		if resp.Limit != 1 {
			t.Errorf("limit = %d, want 1", resp.Limit)
		}
	})
}

// ── GET /api/v1/jobs/{id} ─────────────────────────────────────────────────────

func TestGetJob(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})

	j := seedJob(t, st, store.JobStatusPending)

	t.Run("existing job returns 200 with steps and task counts", func(t *testing.T) {
		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ID != j.ID {
			t.Errorf("id = %q, want %q", resp.ID, j.ID)
		}
		// Steps and task counts fields must be present (zero-value is fine for an empty job).
		if resp.Steps == nil {
			t.Error("steps must not be nil")
		}
	})

	t.Run("unknown id returns 404", func(t *testing.T) {
		req := newReq(t, http.MethodGet, "/api/v1/jobs/does-not-exist", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
		// Error body should be problem+json.
		ct := rr.Header().Get("Content-Type")
		if !strings.HasPrefix(ct, "application/problem+json") {
			t.Errorf("Content-Type = %q, want application/problem+json", ct)
		}
	})

	t.Run("includes unschedulable count in task_counts", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		ctx := t.Context()
		const wantUnschedulable = 3
		job, tasks := seedJobTasks(t, st, store.JobStatusRunning,
			store.Task{Status: store.TaskStatusReady}, store.Task{Status: store.TaskStatusReady},
			store.Task{Status: store.TaskStatusReady})
		for _, tk := range tasks {
			if _, err := st.SetTaskUnschedulableReason(ctx, tk.ID, "no worker matches"); err != nil {
				t.Fatalf("SetTaskUnschedulableReason: %v", err)
			}
		}

		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+job.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.TaskCounts.Unschedulable != wantUnschedulable {
			t.Errorf("task_counts.unschedulable = %d, want %d", resp.TaskCounts.Unschedulable, wantUnschedulable)
		}
	})
}

func TestJobDetail_FailureSummary(t *testing.T) {
	t.Run("includes failure_summary when the job has failed tasks with reasons", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		job, _ := seedJobTasks(t, st, store.JobStatusRunning,
			store.Task{Status: store.TaskStatusFailed, FailureReason: "staging"},
			store.Task{Status: store.TaskStatusFailed, FailureReason: "staging"})

		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+job.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}

		var resp map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		fs, ok := resp["failure_summary"].(map[string]any)
		if !ok {
			t.Fatalf("failure_summary missing or wrong type: %v", resp["failure_summary"])
		}
		if fs["failed_count"] != float64(2) {
			t.Errorf("failure_summary.failed_count = %v, want 2", fs["failed_count"])
		}
		if fs["dominant_reason"] != "staging" {
			t.Errorf("failure_summary.dominant_reason = %v, want %q", fs["dominant_reason"], "staging")
		}
		if fs["distinct_reasons"] != float64(1) {
			t.Errorf("failure_summary.distinct_reasons = %v, want 1", fs["distinct_reasons"])
		}
	})

	t.Run("omits failure_summary when the job has no failed tasks", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		job := seedJob(t, st, store.JobStatusPending)

		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+job.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}

		var resp map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if _, ok := resp["failure_summary"]; ok {
			t.Errorf("failure_summary should be omitted, got %v", resp["failure_summary"])
		}
	})
}

// ── PATCH /api/v1/jobs/{id} ───────────────────────────────────────────────────

func TestPatchJob(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})

	t.Run("update priority persists the new value", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		p := 99
		body := jsonBody(t, patchJobRequest{Priority: &p})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Priority != 99 {
			t.Errorf("priority = %d, want 99", resp.Priority)
		}
		// Verify the store was updated.
		stored, err := st.GetJob(t.Context(), j.ID)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if stored.Priority != 99 {
			t.Errorf("stored priority = %d, want 99", stored.Priority)
		}
	})

	t.Run("update retry policy persists the new values", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		maxAttempts, delay, limit := 7, 30, 40
		body := jsonBody(t, patchJobRequest{retryOverridesJSON: retryOverridesJSON{
			MaxAttempts:       &maxAttempts,
			RetryDelaySeconds: &delay,
			FailureLimit:      &limit,
		}})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.MaxAttempts == nil || *resp.MaxAttempts != 7 {
			t.Errorf("max_attempts = %v, want 7", resp.MaxAttempts)
		}
		if resp.RetryDelaySeconds == nil || *resp.RetryDelaySeconds != 30 {
			t.Errorf("retry_delay_seconds = %v, want 30", resp.RetryDelaySeconds)
		}
		if resp.FailureLimit == nil || *resp.FailureLimit != 40 {
			t.Errorf("failure_limit = %v, want 40", resp.FailureLimit)
		}
		// Verify the store was updated.
		stored, err := st.GetJob(t.Context(), j.ID)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if stored.MaxAttempts == nil || *stored.MaxAttempts != 7 {
			t.Errorf("stored max_attempts = %v, want 7", stored.MaxAttempts)
		}
		if stored.RetryDelaySeconds == nil || *stored.RetryDelaySeconds != 30 {
			t.Errorf("stored retry_delay_seconds = %v, want 30", stored.RetryDelaySeconds)
		}
		if stored.FailureLimit == nil || *stored.FailureLimit != 40 {
			t.Errorf("stored failure_limit = %v, want 40", stored.FailureLimit)
		}
	})

	t.Run("pause a running job", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusRunning)
		body := jsonBody(t, patchJobRequest{Action: "pause"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "paused" {
			t.Errorf("status = %q, want paused", resp.Status)
		}
	})

	t.Run("resume a paused job", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPaused)
		body := jsonBody(t, patchJobRequest{Action: "resume"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "pending" {
			t.Errorf("status = %q, want pending after resume", resp.Status)
		}
	})

	t.Run("resume an auto-parked job clears park state and re-arms the limit", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusRunning)
		if err := st.ParkJob(t.Context(), j.ID, "failure limit reached (2)", time.Now().UTC()); err != nil {
			t.Fatalf("ParkJob: %v", err)
		}

		body := jsonBody(t, patchJobRequest{Action: "resume"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "pending" {
			t.Errorf("status = %q, want pending after resume", resp.Status)
		}
		if resp.ParkReason != "" {
			t.Errorf("park_reason = %q, want cleared in the response", resp.ParkReason)
		}
		if resp.FailedAttempts != 0 {
			t.Errorf("failed_attempts = %d, want 0 in the response", resp.FailedAttempts)
		}

		// The reset is persisted, not only echoed.
		stored, err := st.GetJob(t.Context(), j.ID)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if stored.ParkReason != "" || stored.FailedAttempts != 0 || stored.Status != store.JobStatusPending {
			t.Errorf("persisted park state not cleared: %+v", stored)
		}
	})

	t.Run("patch a failed job returns 409 (terminal)", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusFailed)
		p := 80
		body := jsonBody(t, patchJobRequest{Priority: &p})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 for failed job, got %d", rr.Code)
		}
	})

	t.Run("patch a canceled job returns 409 (terminal)", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusCanceled)
		p := 80
		body := jsonBody(t, patchJobRequest{Priority: &p})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 for canceled job, got %d", rr.Code)
		}
	})

	t.Run("pause a completed job returns 409", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusCompleted)
		body := jsonBody(t, patchJobRequest{Action: "pause"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409, got %d", rr.Code)
		}
	})

	t.Run("resume a non-paused job returns 409", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		body := jsonBody(t, patchJobRequest{Action: "resume"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 resuming non-paused job, got %d", rr.Code)
		}
	})

	t.Run("unknown action returns 400", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		body := jsonBody(t, patchJobRequest{Action: "explode"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad action, got %d", rr.Code)
		}
	})

	t.Run("move to valid queue_id", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		// Create a second queue to move the job into. Ignore ErrConflict —
		// queue-2 may already exist from a prior sub-test on the shared store.
		if _, err := st.CreateQueue(t.Context(), store.Queue{
			ID:     "queue-2",
			FarmID: "farm-1",
			Name:   "queue-two",
		}); err != nil && !errors.Is(err, store.ErrConflict) {
			t.Fatalf("CreateQueue queue-2: %v", err)
		}
		body := jsonBody(t, patchJobRequest{QueueID: "queue-2"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.QueueID != "queue-2" {
			t.Errorf("queue_id = %q, want queue-2", resp.QueueID)
		}
	})

	t.Run("move to non-existent queue_id returns 400", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		body := jsonBody(t, patchJobRequest{QueueID: "ghost-queue"})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for unknown queue, got %d", rr.Code)
		}
	})

	t.Run("unknown job id returns 404", func(t *testing.T) {
		p := 10
		body := jsonBody(t, patchJobRequest{Priority: &p})
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/no-such-job", body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("invalid JSON body returns 400", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, bytes.NewBufferString("{bad json"))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for malformed body, got %d", rr.Code)
		}
	})
}

// ── POST /api/v1/jobs/{id}/cancel ────────────────────────────────────────────

func TestCancelJob(t *testing.T) {
	t.Run("existing job returns 204 and is marked canceled in store", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		j := seedJob(t, st, store.JobStatusRunning)
		req := newReq(t, http.MethodPost, "/api/v1/jobs/"+j.ID+"/cancel", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
		stored, err := st.GetJob(t.Context(), j.ID)
		if err != nil {
			t.Fatalf("GetJob after cancel: %v", err)
		}
		if stored.Status != store.JobStatusCanceled {
			t.Errorf("status = %q, want canceled", stored.Status)
		}
	})

	t.Run("unknown id returns 404", func(t *testing.T) {
		st := fake.New()
		r := newJobRouter(st, &fakeScheduler{})
		req := newReq(t, http.MethodPost, "/api/v1/jobs/ghost/cancel", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("scheduler error returns 500", func(t *testing.T) {
		st := fake.New()
		sched := &fakeScheduler{cancelErr: errors.New("nats unavailable")}
		r := newJobRouter(st, sched)
		j := seedJob(t, st, store.JobStatusRunning)
		req := newReq(t, http.MethodPost, "/api/v1/jobs/"+j.ID+"/cancel", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 when scheduler errors, got %d — body: %s", rr.Code, rr.Body)
		}
	})
}

// ── DELETE /api/v1/jobs/{id} ──────────────────────────────────────────────────

func TestJobHandler_DeleteJob_RemovesJob(t *testing.T) {
	t.Parallel()
	st := fake.New()
	j := seedJob(t, st, store.JobStatusCompleted)

	r := newJobRouter(st, &fakeScheduler{})
	req := newReq(t, http.MethodDelete, "/api/v1/jobs/"+j.ID, nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204; body=%s", rr.Code, rr.Body)
	}
	if _, err := st.GetJob(t.Context(), j.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("job still present after delete: err=%v", err)
	}
}

// recordingJobNotifier captures NotifyJob events for assertions.
type recordingJobNotifier struct {
	ws.NoopNotifier

	events []ws.JobEvent
}

func (n *recordingJobNotifier) NotifyJob(e ws.JobEvent) { n.events = append(n.events, e) }

// TestJobHandler_DeleteJob_NotifiesWithOwner pins the owner on a delete
// event: the delete handler deletes the row before emitting the removal event,
// so the event must carry Owner explicitly (from the job it already loaded).
// The hub's ownerCache fallback would call GetJob on a row that has been
// deleted and drop the envelope for every owner-scoped subscriber, including
// the job's own owner.
func TestJobHandler_DeleteJob_NotifiesWithOwner(t *testing.T) {
	t.Parallel()
	st := fake.New()
	j := seedJob(t, st, store.JobStatusCompleted)

	notifier := &recordingJobNotifier{}
	sub := openjd.NewSubmitter(st)
	h := newJobHandler(st, sub, &fakeScheduler{}, notifier, newTestLogger(), testRetryDefaults, false, 0)
	r := chi.NewRouter()
	r.Delete("/api/v1/jobs/{id}", h.deleteJob)

	req := newReq(t, http.MethodDelete, "/api/v1/jobs/"+j.ID, nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204; body=%s", rr.Code, rr.Body)
	}

	if len(notifier.events) != 1 {
		t.Fatalf("NotifyJob called %d times, want 1", len(notifier.events))
	}
	got := notifier.events[0]
	if got.Owner != "alice" {
		t.Errorf("JobEvent.Owner = %q, want %q", got.Owner, "alice")
	}
	if got.Status != ws.JobStatusRemoved {
		t.Errorf("JobEvent.Status = %q, want %q", got.Status, ws.JobStatusRemoved)
	}
	if got.JobID != j.ID {
		t.Errorf("JobEvent.JobID = %q, want %q", got.JobID, j.ID)
	}
}

func TestJobHandler_DeleteJob_NotFound(t *testing.T) {
	t.Parallel()
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	req := newReq(t, http.MethodDelete, "/api/v1/jobs/missing", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

// TestJobHandler_DeleteJob_ReconcilesDependents verifies that deleting a job
// calls the scheduler's ReconcileDependents so any jobs blocked on it are
// canceled immediately rather than waiting for the periodic sweep. The test
// covers the handler's wiring (a spy on the interface); the scheduler tests
// cover the cancel-on-reconcile behavior.
func TestJobHandler_DeleteJob_ReconcilesDependents(t *testing.T) {
	t.Parallel()
	st := fake.New()
	j := seedJob(t, st, store.JobStatusCompleted)

	sched := &fakeScheduler{}
	r := newJobRouter(st, sched)
	req := newReq(t, http.MethodDelete, "/api/v1/jobs/"+j.ID, nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204; body=%s", rr.Code, rr.Body)
	}
	if len(sched.reconciledJobs) != 1 || sched.reconciledJobs[0] != j.ID {
		t.Errorf("ReconcileDependents calls = %v, want [%s]", sched.reconciledJobs, j.ID)
	}
}

// TestJobHandler_CancelJob_ReconcilesDependents verifies that canceling a job
// calls the scheduler's ReconcileDependents so any jobs blocked on it are
// canceled immediately rather than waiting for the periodic sweep, mirroring
// TestJobHandler_DeleteJob_ReconcilesDependents. The test covers the
// handler's wiring (a spy on the interface); the scheduler tests cover the
// cancel-on-reconcile behavior.
func TestJobHandler_CancelJob_ReconcilesDependents(t *testing.T) {
	t.Parallel()
	st := fake.New()
	j := seedJob(t, st, store.JobStatusRunning)

	sched := &fakeScheduler{}
	r := newJobRouter(st, sched)
	req := newReq(t, http.MethodPost, "/api/v1/jobs/"+j.ID+"/cancel", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("cancel status = %d, want 204; body=%s", rr.Code, rr.Body)
	}
	if len(sched.reconciledJobs) != 1 || sched.reconciledJobs[0] != j.ID {
		t.Errorf("ReconcileDependents calls = %v, want [%s]", sched.reconciledJobs, j.ID)
	}
}

func TestJobHandler_CancelJob_NewRoute(t *testing.T) {
	t.Parallel()
	st := fake.New()
	j := seedJob(t, st, store.JobStatusRunning)

	r := newJobRouter(st, &fakeScheduler{})
	req := newReq(t, http.MethodPost, "/api/v1/jobs/"+j.ID+"/cancel", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("cancel status = %d, want 204; body=%s", rr.Code, rr.Body)
	}
}

// ── POST /api/v1/jobs/{id}/retry ─────────────────────────────────────────────

// TestRetryJob_OK verifies that retrying a failed job returns 200 with the
// number of tasks revived.
func TestRetryJob_OK(t *testing.T) {
	st := fake.New()
	j := seedJob(t, st, store.JobStatusFailed)

	sched := &fakeScheduler{retryCount: 1}
	r := newJobRouter(st, sched)
	rr := httptest.NewRecorder()
	req := newReq(t, http.MethodPost, "/api/v1/jobs/"+j.ID+"/retry", nil)
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		JobID   string `json:"job_id"`
		Retried int    `json:"retried"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.JobID != j.ID || resp.Retried != 1 {
		t.Errorf("resp = %+v, want {%s 1}", resp, j.ID)
	}
}

// TestRetryJob_NotFound verifies that retrying a non-existent job returns 404.
func TestRetryJob_NotFound(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	rr := httptest.NewRecorder()
	req := newReq(t, http.MethodPost, "/api/v1/jobs/missing/retry", nil)
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

// TestRetryJob_NoEligibleTasks verifies that retrying a job with no
// failed/canceled tasks is idempotent and returns 200 with retried=0.
func TestRetryJob_NoEligibleTasks(t *testing.T) {
	st := fake.New()
	j := seedJob(t, st, store.JobStatusCompleted)

	r := newJobRouter(st, &fakeScheduler{}) // retryCount defaults to 0
	rr := httptest.NewRecorder()
	req := newReq(t, http.MethodPost, "/api/v1/jobs/"+j.ID+"/retry", nil)
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var resp struct {
		Retried int `json:"retried"`
	}
	//nolint:errcheck // best-effort decode; zero value is the right fallback on failure
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Retried != 0 {
		t.Errorf("retried = %d, want 0", resp.Retried)
	}
}

// ── parseParamQueryParams unit tests ─────────────────────────────────────────

func TestParseParamQueryParams(t *testing.T) {
	tests := []struct {
		name  string
		query map[string][]string
		want  map[string]string
	}{
		{
			name:  "nil input returns nil",
			query: nil,
			want:  nil,
		},
		{
			name:  "no param. keys returns nil",
			query: map[string][]string{"farm_id": {"f1"}, "queue_id": {"q1"}},
			want:  nil,
		},
		{
			name: "single param.* key extracted",
			query: map[string][]string{
				"farm_id":          {"f1"},
				"param.FrameStart": {"1"},
			},
			want: map[string]string{"FrameStart": "1"},
		},
		{
			name: "multiple param.* keys extracted",
			query: map[string][]string{
				"param.FrameStart": {"1"},
				"param.FrameEnd":   {"100"},
				"owner":            {"alice"},
			},
			want: map[string]string{"FrameStart": "1", "FrameEnd": "100"},
		},
		{
			name: "bare 'param.' prefix with empty name is ignored",
			query: map[string][]string{
				"param.": {"val"},
			},
			want: nil,
		},
		{
			name: "first value wins when multi-valued",
			query: map[string][]string{
				"param.Scene": {"shot_010", "shot_020"},
			},
			want: map[string]string{"Scene": "shot_010"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseParamQueryParams(tc.query)
			if len(got) != len(tc.want) {
				t.Fatalf("len(got) = %d, want %d — got: %v", len(got), len(tc.want), got)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("got[%q] = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// ── POST /api/v1/jobs with param.* query parameters ──────────────────────────

// templateWithIntParam is a minimal OpenJD template with a single required
// INT job parameter so that submit tests can exercise param.* binding.
func templateWithIntParam(jobName string) string {
	return `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "` + jobName + `",
  "parameterDefinitions": [
    { "name": "Frame", "type": "INT" }
  ],
  "steps": [
    {
      "name": "Render",
      "script": { "actions": { "onRun": { "command": "render" } } }
    }
  ]
}`
}

func TestSubmitJobWithParams(t *testing.T) {
	st := fake.New()
	ctx := t.Context()

	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}

	r := newJobRouter(st, &fakeScheduler{})

	t.Run("valid param.* value yields 201", func(t *testing.T) {
		body := strings.NewReader(templateWithIntParam("ParamJob1"))
		req := newReq(t, http.MethodPost,
			"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&param.Frame=42",
			body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("invalid param.* value (non-INT) yields 422", func(t *testing.T) {
		body := strings.NewReader(templateWithIntParam("ParamJob2"))
		req := newReq(t, http.MethodPost,
			"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&param.Frame=not-an-int",
			body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for invalid param value, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("missing required param yields 422", func(t *testing.T) {
		body := strings.NewReader(templateWithIntParam("ParamJob3"))
		req := newReq(t, http.MethodPost,
			"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1",
			// Frame is required but no param.Frame is provided.
			body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for missing required param, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("unknown param.* key yields 422", func(t *testing.T) {
		body := strings.NewReader(templateWithIntParam("ParamJob4"))
		req := newReq(t, http.MethodPost,
			"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&param.Frame=1&param.Ghost=x",
			body)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for unknown param, got %d — body: %s", rr.Code, rr.Body)
		}
	})
}

// ── DELETE /api/v1/jobs/{id} — active-job cancel-then-delete ─────────────────

// newJobRouterWithSched is like newJobRouter but returns the fakeScheduler
// pointer so tests can inspect recorded CancelJob calls.
func newJobRouterWithSched(st store.Store) (chi.Router, *fakeScheduler) {
	sched := &fakeScheduler{}
	return newJobRouter(st, sched), sched
}

// TestJobHandler_DeleteJob_ActiveJobCancelsAndDeletes verifies that deleting a
// non-terminal job calls CancelJob on the scheduler before hard-deleting the row.
func TestJobHandler_DeleteJob_ActiveJobCancelsAndDeletes(t *testing.T) {
	t.Parallel()
	st := fake.New()
	ctx := t.Context()

	seedFarmQueue(t, st)
	storetest.Submit(t, st, store.JobSubmission{Job: store.Job{
		ID:             "job-active",
		FarmID:         "farm-1",
		QueueID:        "queue-1",
		Name:           "active-job",
		Status:         store.JobStatusRunning,
		TemplateFormat: store.TemplateFormatJSON,
	}})

	r, sched := newJobRouterWithSched(st)
	req := newReq(t, http.MethodDelete, "/api/v1/jobs/job-active", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204; body=%s", rr.Code, rr.Body)
	}
	if _, err := st.GetJob(ctx, "job-active"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("job still present after active-job delete: err=%v", err)
	}
	if len(sched.canceledJobs) != 1 || sched.canceledJobs[0] != "job-active" {
		t.Errorf("CancelJob calls = %v, want [job-active]", sched.canceledJobs)
	}
}

// TestJobHandler_DeleteJob_CancelFailureReturns500 verifies that when the
// scheduler's CancelJob returns an error the handler responds 500 and does not
// delete the job.
func TestJobHandler_DeleteJob_CancelFailureReturns500(t *testing.T) {
	t.Parallel()
	st := fake.New()
	ctx := t.Context()

	seedFarmQueue(t, st)
	storetest.Submit(t, st, store.JobSubmission{Job: store.Job{
		ID:             "job-run-fail",
		FarmID:         "farm-1",
		QueueID:        "queue-1",
		Name:           "running-job",
		Status:         store.JobStatusRunning,
		TemplateFormat: store.TemplateFormatJSON,
	}})

	sched := &fakeScheduler{cancelErr: errors.New("scheduler unavailable")}
	r := newJobRouter(st, sched)
	req := newReq(t, http.MethodDelete, "/api/v1/jobs/job-run-fail", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("DELETE status = %d, want 500 when CancelJob fails; body=%s", rr.Code, rr.Body)
	}
	// Job must not have been deleted.
	if _, err := st.GetJob(ctx, "job-run-fail"); err != nil {
		t.Fatalf("job should still exist after cancel failure: err=%v", err)
	}
}

// TestSubmitJob_RetryOverrideQueryValidation asserts the submit endpoint
// rejects malformed or out-of-range retry-override query parameters with 400,
// and accepts the boundary value failure_limit=0 ("disable an inherited
// limit").
func TestSubmitJob_RetryOverrideQueryValidation(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}
	r := newJobRouter(st, &fakeScheduler{})

	tests := []struct {
		name     string
		query    string
		wantCode int
		wantBody string
	}{
		{"non-integer max_attempts", "max_attempts=3O", http.StatusBadRequest, "max_attempts must be an integer"},
		{"zero max_attempts", "max_attempts=0", http.StatusBadRequest, "max_attempts must be >= 1"},
		{"negative retry_delay_seconds", "retry_delay_seconds=-1", http.StatusBadRequest, "retry_delay_seconds must be >= 0"},
		{"negative failure_limit", "failure_limit=-5", http.StatusBadRequest, "failure_limit must be >= 0"},
		{"failure_limit zero is a valid override", "failure_limit=0", http.StatusCreated, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := strings.NewReader(minimalOpenJDJSON("OverrideValidation-" + tt.name))
			req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&"+tt.query, body)
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			if rr.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d — body: %s", rr.Code, tt.wantCode, rr.Body)
			}
			if tt.wantBody != "" && !strings.Contains(rr.Body.String(), tt.wantBody) {
				t.Errorf("body %q does not contain %q", rr.Body.String(), tt.wantBody)
			}
		})
	}
}

// TestPatchJob_RejectsInvalidRetryOverrides asserts PATCH validates the retry
// override fields at the boundary rather than storing values that would be
// echoed to clients and clamped at schedule time.
func TestPatchJob_RejectsInvalidRetryOverrides(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	j := seedJob(t, st, store.JobStatusPending)

	zero, neg := 0, -1
	tests := []struct {
		name string
		req  patchJobRequest
		want string
	}{
		{"zero max_attempts", patchJobRequest{retryOverridesJSON: retryOverridesJSON{MaxAttempts: &zero}}, "max_attempts must be >= 1"},
		{"negative retry_delay_seconds", patchJobRequest{retryOverridesJSON: retryOverridesJSON{RetryDelaySeconds: &neg}}, "retry_delay_seconds must be >= 0"},
		{"negative failure_limit", patchJobRequest{retryOverridesJSON: retryOverridesJSON{FailureLimit: &neg}}, "failure_limit must be >= 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, jsonBody(t, tt.req))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			if rr.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400 — body: %s", rr.Code, rr.Body)
			}
			if !strings.Contains(rr.Body.String(), tt.want) {
				t.Errorf("body %q does not contain %q", rr.Body.String(), tt.want)
			}
		})
	}
}

// TestGetJob_EffectiveRetry asserts the job detail response reports the
// resolved retry policy after job -> queue -> farm -> server-default
// inheritance, alongside the configured nullable overrides.
func TestGetJob_EffectiveRetry(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	ctx := t.Context()

	t.Run("all inherited from server defaults", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)
		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("code = %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.EffectiveRetry == nil {
			t.Fatal("effective_retry missing from job detail")
		}
		want := effectiveRetryResponse{MaxAttempts: 3, RetryDelaySeconds: 30, FailureLimit: 0, WorkerFailureLimit: 2, WorkerFailureCooldownSeconds: 600}
		if *resp.EffectiveRetry != want {
			t.Errorf("effective_retry = %+v, want server defaults %+v", *resp.EffectiveRetry, want)
		}
	})

	t.Run("job and farm overrides win over defaults", func(t *testing.T) {
		j := seedJob(t, st, store.JobStatusPending)

		// Farm supplies the delay; the job itself supplies max attempts.
		farm, err := st.GetFarm(ctx, j.FarmID)
		if err != nil {
			t.Fatalf("GetFarm: %v", err)
		}
		delay := 60
		farm.RetryDelaySeconds = &delay
		if _, err := st.UpdateFarm(ctx, farm); err != nil {
			t.Fatalf("UpdateFarm: %v", err)
		}
		maxAttempts := 5
		j.MaxAttempts = &maxAttempts
		if _, err := st.UpdateJob(ctx, j); err != nil {
			t.Fatalf("UpdateJob: %v", err)
		}

		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("code = %d — body: %s", rr.Code, rr.Body)
		}
		var resp jobDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.EffectiveRetry == nil {
			t.Fatal("effective_retry missing from job detail")
		}
		want := effectiveRetryResponse{MaxAttempts: 5, RetryDelaySeconds: 60, FailureLimit: 0, WorkerFailureLimit: 2, WorkerFailureCooldownSeconds: 600}
		if *resp.EffectiveRetry != want {
			t.Errorf("effective_retry = %+v, want %+v", *resp.EffectiveRetry, want)
		}
	})
}

// TestGetJob_EffectiveWorkerFailure asserts the job detail reports the
// resolved worker-failure policy: an explicit 0 on the job beats the farm's 2.
func TestGetJob_EffectiveWorkerFailure(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	ctx := t.Context()
	j := seedJob(t, st, store.JobStatusPending)

	farm, err := st.GetFarm(ctx, j.FarmID)
	if err != nil {
		t.Fatalf("GetFarm: %v", err)
	}
	farmLimit, farmCool := 4, 900
	farm.WorkerFailureLimit, farm.WorkerFailureCooldownSeconds = &farmLimit, &farmCool
	if _, err := st.UpdateFarm(ctx, farm); err != nil {
		t.Fatalf("UpdateFarm: %v", err)
	}
	zero := 0
	j.WorkerFailureLimit = &zero
	if _, err := st.UpdateJob(ctx, j); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d — body: %s", rr.Code, rr.Body)
	}
	var resp jobDetailResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.EffectiveRetry == nil {
		t.Fatal("effective_retry missing")
	}
	if resp.EffectiveRetry.WorkerFailureLimit != 0 || resp.EffectiveRetry.WorkerFailureCooldownSeconds != 900 {
		t.Errorf("effective_retry = %+v, want limit 0 cooldown 900", *resp.EffectiveRetry)
	}
	if resp.WorkerFailureLimit == nil || *resp.WorkerFailureLimit != 0 {
		t.Errorf("worker_failure_limit = %v, want configured 0", resp.WorkerFailureLimit)
	}
}

// TestGetJob_EffectiveWorkerFailureCooldownIsClamped checks that a cooldown
// override above the server's maximum is reported as the maximum, the
// cooldown the scheduler applies.
func TestGetJob_EffectiveWorkerFailureCooldownIsClamped(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	j := seedJob(t, st, store.JobStatusPending)
	day := 86400
	j.WorkerFailureCooldownSeconds = &day
	if _, err := st.UpdateJob(t.Context(), j); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d — body: %s", rr.Code, rr.Body)
	}
	var resp jobDetailResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.EffectiveRetry == nil {
		t.Fatal("effective_retry missing")
	}
	if got, want := resp.EffectiveRetry.WorkerFailureCooldownSeconds, int((4 * time.Hour).Seconds()); got != want {
		t.Errorf("effective worker_failure_cooldown_seconds = %d, want the 4h maximum %d", got, want)
	}
	if resp.WorkerFailureCooldownSeconds == nil || *resp.WorkerFailureCooldownSeconds != day {
		t.Errorf("worker_failure_cooldown_seconds = %v, want the configured %d", resp.WorkerFailureCooldownSeconds, day)
	}
}

// TestSubmitJob_PersistsWorkerFailurePolicy checks the submit query
// parameters reach the stored job and the response.
func TestSubmitJob_PersistsWorkerFailurePolicy(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}
	r := newJobRouter(st, &fakeScheduler{})
	req := newReq(t, http.MethodPost,
		"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&worker_failure_limit=0&worker_failure_cooldown_seconds=120",
		strings.NewReader(minimalOpenJDJSON("WorkerFailurePolicy")))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d — body: %s", rr.Code, rr.Body)
	}
	var resp jobResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.WorkerFailureLimit == nil || *resp.WorkerFailureLimit != 0 ||
		resp.WorkerFailureCooldownSeconds == nil || *resp.WorkerFailureCooldownSeconds != 120 {
		t.Errorf("response = %v / %v, want 0 / 120", resp.WorkerFailureLimit, resp.WorkerFailureCooldownSeconds)
	}
	stored, err := st.GetJob(ctx, resp.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if stored.WorkerFailureLimit == nil || *stored.WorkerFailureLimit != 0 ||
		stored.WorkerFailureCooldownSeconds == nil || *stored.WorkerFailureCooldownSeconds != 120 {
		t.Errorf("stored = %v / %v, want 0 / 120", stored.WorkerFailureLimit, stored.WorkerFailureCooldownSeconds)
	}
}

// TestSubmitJob_WorkerFailureQueryValidation covers the submit endpoint's
// rejection of malformed or out-of-range worker-failure query parameters.
func TestSubmitJob_WorkerFailureQueryValidation(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
		t.Fatalf("create farm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
		t.Fatalf("create queue: %v", err)
	}
	r := newJobRouter(st, &fakeScheduler{})
	tests := []struct {
		name, query, want string
		code              int
	}{
		{"non-integer limit", "worker_failure_limit=x", "worker_failure_limit must be an integer", http.StatusBadRequest},
		{"negative limit", "worker_failure_limit=-1", "worker_failure_limit must be >= 0 (0 turns exclusion off)", http.StatusBadRequest},
		{"non-integer cooldown", "worker_failure_cooldown_seconds=x", "worker_failure_cooldown_seconds must be an integer", http.StatusBadRequest},
		{"cooldown too small", "worker_failure_cooldown_seconds=59", "worker_failure_cooldown_seconds must be between 60 and 86400", http.StatusBadRequest},
		{"cooldown too large", "worker_failure_cooldown_seconds=86401", "worker_failure_cooldown_seconds must be between 60 and 86400", http.StatusBadRequest},
		{"cooldown bounds ok", "worker_failure_cooldown_seconds=86400", "", http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&"+tt.query,
				strings.NewReader(minimalOpenJDJSON("WFQuery-"+tt.name)))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != tt.code {
				t.Fatalf("code = %d, want %d — body: %s", rr.Code, tt.code, rr.Body)
			}
			if tt.want != "" && !strings.Contains(rr.Body.String(), tt.want) {
				t.Errorf("body %q does not contain %q", rr.Body.String(), tt.want)
			}
		})
	}
}

// TestPatchJob_WorkerFailurePolicy checks PATCH validation and persistence.
func TestPatchJob_WorkerFailurePolicy(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	j := seedJob(t, st, store.JobStatusPending)

	neg, low := -1, 30
	for _, tt := range []struct {
		name string
		req  patchJobRequest
		want string
	}{
		{"negative limit", patchJobRequest{retryOverridesJSON: retryOverridesJSON{WorkerFailureLimit: &neg}}, "worker_failure_limit must be >= 0 (0 turns exclusion off)"},
		{"low cooldown", patchJobRequest{retryOverridesJSON: retryOverridesJSON{WorkerFailureCooldownSeconds: &low}}, "worker_failure_cooldown_seconds must be between 60 and 86400"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, jsonBody(t, tt.req))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), tt.want) {
				t.Fatalf("code = %d body %q, want 400 containing %q", rr.Code, rr.Body, tt.want)
			}
		})
	}

	limit, cool := 5, 600
	req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, jsonBody(t, patchJobRequest{retryOverridesJSON: retryOverridesJSON{WorkerFailureLimit: &limit, WorkerFailureCooldownSeconds: &cool}}))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d — body: %s", rr.Code, rr.Body)
	}
	stored, err := st.GetJob(t.Context(), j.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if stored.WorkerFailureLimit == nil || *stored.WorkerFailureLimit != 5 ||
		stored.WorkerFailureCooldownSeconds == nil || *stored.WorkerFailureCooldownSeconds != 600 {
		t.Errorf("stored = %v / %v", stored.WorkerFailureLimit, stored.WorkerFailureCooldownSeconds)
	}
}

// ── progress_percent ──────────────────────────────────────────────────────────

// progressJobs seeds a job with one succeeded and one running task at 50%, and
// one holding only a canceled task.
func progressJobs(t *testing.T, st *fake.Store) (running, canceled store.Job) {
	t.Helper()
	running, tasks := seedJobTasks(t, st, store.JobStatusRunning,
		store.Task{Name: "a", Status: store.TaskStatusSucceeded},
		store.Task{Name: "b", Status: store.TaskStatusRunning})
	recordProgress(t, st, tasks[1].ID, 50, "", time.Now().UTC())
	canceled, _ = seedJobTasks(t, st, store.JobStatusCanceled,
		store.Task{Name: "c", Status: store.TaskStatusCanceled})
	return running, canceled
}

func TestListJobs_ProgressPercent(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	running, canceled := progressJobs(t, st)

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newUnscopedJobsReq(t, "/api/v1/jobs"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range resp.Items {
		var id string
		_ = json.Unmarshal(it["id"], &id) //nolint:errcheck // test decode
		raw, ok := it["progress_percent"]
		if !ok {
			t.Fatalf("job %s lacks progress_percent", id)
		}
		got[id] = string(raw)
	}
	if got[running.ID] != "75" || got[canceled.ID] != "null" {
		t.Fatalf("progress_percent = %v", got)
	}
}

func TestGetJob_ProgressPercent(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	running, canceled := progressJobs(t, st)

	for id, want := range map[string]string{running.ID: `"progress_percent":75`, canceled.ID: `"progress_percent":null`} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/jobs/"+id, nil))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), want) {
			t.Fatalf("job %s: status %d, want %s in %s", id, rr.Code, want, rr.Body)
		}
	}
}

func TestGetJob_StepProgress(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	sub := store.JobSubmission{Job: store.Job{
		ID: uuid.NewString(), FarmID: farm.ID, QueueID: queue.ID, Name: "steps", Owner: "alice",
		Priority: 50, Status: store.JobStatusRunning, TemplateFormat: store.TemplateFormatJSON,
	}}
	stepIDs := map[string]string{}
	for _, name := range []string{"A", "B", "C"} {
		step := store.Step{ID: uuid.NewString(), JobID: sub.Job.ID, Name: name, Status: store.StepStatusRunning}
		stepIDs[name] = step.ID
		sub.Steps = append(sub.Steps, step)
	}
	addTask := func(step string, status store.TaskStatus) {
		sub.Tasks = append(sub.Tasks, store.Task{
			ID: uuid.NewString(), JobID: sub.Job.ID, StepID: stepIDs[step], Name: "t", Status: status,
		})
	}
	addTask("A", store.TaskStatusSucceeded)
	addTask("A", store.TaskStatusSucceeded)
	addTask("A", store.TaskStatusRunning)
	addTask("B", store.TaskStatusReady)
	addTask("B", store.TaskStatusCanceled)
	out, _ := storetest.SubmitLeasing(t, st, sub, storetest.LeaseTo("worker-1"))
	for _, task := range out.Tasks {
		if task.StepID == stepIDs["A"] && task.Status == store.TaskStatusRunning {
			recordProgress(t, st, task.ID, 40, "", time.Now().UTC())
		}
	}

	rr := httptest.NewRecorder()
	newJobRouter(st, &fakeScheduler{}).ServeHTTP(rr, newUnscopedJobsReq(t, "/api/v1/jobs/"+out.Job.ID))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct {
		Steps []struct {
			Name            string          `json:"name"`
			TaskCounts      json.RawMessage `json:"task_counts"`
			ProgressPercent json.RawMessage `json:"progress_percent"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{ counts, progress string }{
		"A": {`{"total":3,"pending":0,"ready":0,"assigned":0,"running":1,"succeeded":2,"failed":0,"canceled":0}`, "80"},
		"B": {`{"total":2,"pending":0,"ready":1,"assigned":0,"running":0,"succeeded":0,"failed":0,"canceled":1}`, "0"},
		"C": {`{"total":0,"pending":0,"ready":0,"assigned":0,"running":0,"succeeded":0,"failed":0,"canceled":0}`, "null"},
	}
	if len(resp.Steps) != 3 {
		t.Fatalf("steps = %d, want 3: %s", len(resp.Steps), rr.Body)
	}
	for _, s := range resp.Steps {
		w := want[s.Name]
		if string(s.TaskCounts) != w.counts {
			t.Errorf("step %s task_counts = %s, want %q", s.Name, s.TaskCounts, w.counts)
		}
		if string(s.ProgressPercent) != w.progress {
			t.Errorf("step %s progress_percent = %s, want %s", s.Name, s.ProgressPercent, w.progress)
		}
	}
}

func TestGetJob_StepProgressErrorDegrades(t *testing.T) {
	base := fake.New()
	j, _ := seedJobTasks(t, base, store.JobStatusRunning, store.Task{Name: "a", Status: store.TaskStatusSucceeded})
	st := &stepStatsFailStore{Store: base}

	rr := httptest.NewRecorder()
	newJobRouter(st, &fakeScheduler{}).ServeHTTP(rr, newUnscopedJobsReq(t, "/api/v1/jobs/"+j.ID))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if steps := stepsJSON(t, rr.Body.Bytes()); strings.Contains(steps, "task_counts") || strings.Contains(steps, "progress_percent") {
		t.Fatalf("steps carry step fields despite store errors: %s", steps)
	}
}

func TestGetJob_StepRunningProgressReadOnlyWhileTasksRun(t *testing.T) {
	cases := []struct {
		name      string
		status    store.TaskStatus
		wantCalls int
	}{
		{"no task running", store.TaskStatusSucceeded, 0},
		{"a task running", store.TaskStatusRunning, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := fake.New()
			j, _ := seedJobTasks(t, base, store.JobStatusRunning, store.Task{Name: "a", Status: tc.status})
			st := &stepProgressCallStore{Store: base}

			rr := httptest.NewRecorder()
			newJobRouter(st, &fakeScheduler{}).ServeHTTP(rr, newUnscopedJobsReq(t, "/api/v1/jobs/"+j.ID))
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rr.Code, rr.Body)
			}
			if st.calls != tc.wantCalls {
				t.Fatalf("RunningProgressByJobSteps calls = %d, want %d", st.calls, tc.wantCalls)
			}
			if steps := stepsJSON(t, rr.Body.Bytes()); !strings.Contains(steps, "progress_percent") {
				t.Fatalf("steps carry no progress_percent: %s", steps)
			}
		})
	}
}

// stepProgressCallStore counts per-step running-progress lookups.
type stepProgressCallStore struct {
	store.Store

	calls int
}

func (s *stepProgressCallStore) RunningProgressByJobSteps(ctx context.Context, id string) (map[string]float64, error) {
	s.calls++
	return s.Store.RunningProgressByJobSteps(ctx, id)
}

// stepsJSON returns the raw steps array of a job detail body.
func stepsJSON(t *testing.T, body []byte) string {
	t.Helper()
	var d struct {
		Steps json.RawMessage `json:"steps"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatal(err)
	}
	return string(d.Steps)
}

// stepStatsFailStore fails both per-step lookups.
type stepStatsFailStore struct{ store.Store }

func (*stepStatsFailStore) CountTasksByJobSteps(context.Context, string) (map[string]map[store.TaskStatus]int, error) {
	return nil, errors.New("read pool unavailable")
}

func (*stepStatsFailStore) RunningProgressByJobSteps(context.Context, string) (map[string]float64, error) {
	return nil, errors.New("read pool unavailable")
}

// progressCallStore counts progress lookups and can fail the batched one.
type progressCallStore struct {
	store.Store

	batchCalls  int
	batchedIDs  []string
	singleCalls int
	batchErr    error
	singleErr   error
}

func (s *progressCallStore) RunningProgressByJobs(ctx context.Context, ids []string) (map[string]float64, error) {
	s.batchCalls++
	s.batchedIDs = append(s.batchedIDs, ids...)
	if s.batchErr != nil {
		return nil, s.batchErr
	}
	return s.Store.RunningProgressByJobs(ctx, ids)
}

func (s *progressCallStore) RunningProgressByJob(ctx context.Context, id string) (float64, error) {
	s.singleCalls++
	if s.singleErr != nil {
		return 0, s.singleErr
	}
	return s.Store.RunningProgressByJob(ctx, id)
}

func listProgressPercents(t *testing.T, st store.Store) map[string]string {
	t.Helper()
	rr := httptest.NewRecorder()
	newJobRouter(st, &fakeScheduler{}).ServeHTTP(rr, newUnscopedJobsReq(t, "/api/v1/jobs"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range resp.Items {
		var id string
		_ = json.Unmarshal(it["id"], &id) //nolint:errcheck // test decode
		got[id] = string(it["progress_percent"])
	}
	return got
}

func TestListJobs_ProgressBatchedAcrossPage(t *testing.T) {
	base := fake.New()
	st := &progressCallStore{Store: base}
	// Each job: one succeeded task and one running task at the given percent.
	want := map[string]string{}
	var runningIDs []string
	for _, pct := range []int{20, 50, 80} {
		j, tasks := seedJobTasks(t, base, store.JobStatusRunning,
			store.Task{Name: "a", Status: store.TaskStatusSucceeded},
			store.Task{Name: "b", Status: store.TaskStatusRunning})
		recordProgress(t, base, tasks[1].ID, pct, "", time.Now().UTC())
		want[j.ID] = strconv.FormatFloat(50+float64(pct)/2, 'f', -1, 64)
		runningIDs = append(runningIDs, j.ID)
	}
	idle, _ := seedJobTasks(t, base, store.JobStatusRunning,
		store.Task{Name: "c", Status: store.TaskStatusSucceeded},
		store.Task{Name: "d", Status: store.TaskStatusReady})
	want[idle.ID] = "50"

	got := listProgressPercents(t, st)
	for id, w := range want {
		if got[id] != w {
			t.Errorf("job %s progress_percent = %s, want %s", id, got[id], w)
		}
	}
	if st.batchCalls != 1 || st.singleCalls != 0 {
		t.Fatalf("batch calls = %d, single calls = %d; want 1 and 0", st.batchCalls, st.singleCalls)
	}
	if len(st.batchedIDs) != len(runningIDs) {
		t.Fatalf("batched %v, want only the %d jobs with running tasks", st.batchedIDs, len(runningIDs))
	}
}

func TestListJobs_NoRunningTasksSkipsProgressLookup(t *testing.T) {
	base := fake.New()
	st := &progressCallStore{Store: base}
	seedJobTasks(t, base, store.JobStatusCompleted, store.Task{Name: "a", Status: store.TaskStatusSucceeded})
	listProgressPercents(t, st)
	if st.batchCalls != 0 || st.singleCalls != 0 {
		t.Fatalf("progress lookups = %d batch, %d single; want none", st.batchCalls, st.singleCalls)
	}
}

func TestListJobs_ProgressBatchErrorDegradesToZero(t *testing.T) {
	base := fake.New()
	st := &progressCallStore{Store: base, batchErr: errors.New("read pool unavailable")}
	j, tasks := seedJobTasks(t, base, store.JobStatusRunning,
		store.Task{Name: "a", Status: store.TaskStatusSucceeded},
		store.Task{Name: "b", Status: store.TaskStatusRunning})
	recordProgress(t, base, tasks[1].ID, 50, "", time.Now().UTC())

	// The running task contributes nothing, leaving the succeeded share of 1/2.
	if got := listProgressPercents(t, st)[j.ID]; got != "50" {
		t.Fatalf("progress_percent = %s, want 50", got)
	}
}

func TestGetJob_ProgressErrorDegradesToZero(t *testing.T) {
	base := fake.New()
	st := &progressCallStore{Store: base, singleErr: errors.New("read pool unavailable")}
	j, tasks := seedJobTasks(t, base, store.JobStatusRunning,
		store.Task{Name: "a", Status: store.TaskStatusSucceeded},
		store.Task{Name: "b", Status: store.TaskStatusRunning})
	recordProgress(t, base, tasks[1].ID, 50, "", time.Now().UTC())

	rr := httptest.NewRecorder()
	newJobRouter(st, &fakeScheduler{}).ServeHTTP(rr, newUnscopedJobsReq(t, "/api/v1/jobs/"+j.ID))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body)
	}
	var resp struct {
		ProgressPercent *float64 `json:"progress_percent"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// The running task contributes nothing, leaving the succeeded share of 1/2.
	if resp.ProgressPercent == nil || *resp.ProgressPercent != 50 {
		t.Fatalf("progress_percent = %v, want 50", resp.ProgressPercent)
	}
}

func TestSubmitJob_EstimatedSeconds(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		wantCode int
		wantBody string
		wantKey  bool
	}{
		{"valid", "&estimated_seconds=3600", http.StatusCreated, `"estimated_seconds":3600`, true},
		{"absent", "", http.StatusCreated, "", false},
		{"zero", "&estimated_seconds=0", http.StatusBadRequest, "estimated_seconds", false},
		{"negative", "&estimated_seconds=-5", http.StatusBadRequest, "estimated_seconds", false},
		{"non-integer", "&estimated_seconds=abc", http.StatusBadRequest, "estimated_seconds", false},
		{"empty", "&estimated_seconds=", http.StatusBadRequest, "estimated_seconds", false},
		{"overflow", "&estimated_seconds=2147483648", http.StatusBadRequest, "estimated_seconds", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := fake.New()
			ctx := t.Context()
			if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm-one"}); err != nil {
				t.Fatalf("create farm: %v", err)
			}
			if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "render"}); err != nil {
				t.Fatalf("create queue: %v", err)
			}
			r := newJobRouter(st, &fakeScheduler{})
			req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1"+tt.query,
				strings.NewReader(minimalOpenJDJSON("Est-"+tt.name)))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d — body: %s", rr.Code, tt.wantCode, rr.Body)
			}
			if tt.wantBody != "" && !strings.Contains(rr.Body.String(), tt.wantBody) {
				t.Errorf("body %q does not contain %q", rr.Body.String(), tt.wantBody)
			}
			if tt.wantCode == http.StatusCreated {
				if got := strings.Contains(rr.Body.String(), `"estimated_seconds"`); got != tt.wantKey {
					t.Errorf("estimated_seconds key present = %v, want %v", got, tt.wantKey)
				}
				if strings.Contains(rr.Body.String(), `"product_name"`) {
					t.Errorf("raw-template job has product_name: %s", rr.Body)
				}
			}
		})
	}
}

func TestPatchJob_EstimatedSeconds(t *testing.T) {
	seedEst := func(t *testing.T, st store.Store, status store.JobStatus, est *int) store.Job {
		t.Helper()
		j := seedJob(t, st, status)
		if est != nil {
			j.EstimatedSeconds = est
			if _, err := st.UpdateJob(t.Context(), j); err != nil {
				t.Fatalf("UpdateJob: %v", err)
			}
		}
		return j
	}
	one := 3600
	tests := []struct {
		name     string
		status   store.JobStatus
		initial  *int
		body     string
		wantCode int
		wantKey  bool
		wantVal  int
	}{
		{"set", store.JobStatusPending, nil, `{"estimated_seconds":7200}`, 200, true, 7200},
		{"null clears", store.JobStatusPending, &one, `{"estimated_seconds":null}`, 200, false, 0},
		{"omitted leaves", store.JobStatusPending, &one, `{"priority":60}`, 200, true, 3600},
		{"zero rejected", store.JobStatusPending, nil, `{"estimated_seconds":0}`, 400, false, 0},
		{"string rejected", store.JobStatusPending, nil, `{"estimated_seconds":"1h"}`, 400, false, 0},
		{"fraction rejected", store.JobStatusPending, nil, `{"estimated_seconds":1.5}`, 400, false, 0},
		{"exponent rejected", store.JobStatusPending, nil, `{"estimated_seconds":1e10}`, 400, false, 0},
		{"completed", store.JobStatusCompleted, nil, `{"estimated_seconds":7200}`, 409, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := fake.New()
			r := newJobRouter(st, &fakeScheduler{})
			j := seedEst(t, st, tt.status, tt.initial)
			req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d — body: %s", rr.Code, tt.wantCode, rr.Body)
			}
			if tt.wantCode == http.StatusBadRequest && !strings.Contains(rr.Body.String(), "estimated_seconds must be an integer") {
				t.Errorf("400 body does not name the field: %s", rr.Body)
			}
			if tt.wantCode != http.StatusOK {
				return
			}
			if got := strings.Contains(rr.Body.String(), `"estimated_seconds"`); got != tt.wantKey {
				t.Errorf("key present = %v, want %v: %s", got, tt.wantKey, rr.Body)
			}
			stored, err := st.GetJob(t.Context(), j.ID)
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			if tt.wantKey {
				if stored.EstimatedSeconds == nil || *stored.EstimatedSeconds != tt.wantVal {
					t.Errorf("stored = %v, want %d", stored.EstimatedSeconds, tt.wantVal)
				}
			} else if stored.EstimatedSeconds != nil {
				t.Errorf("stored = %d, want nil", *stored.EstimatedSeconds)
			}
		})
	}
}

// TestJobHandler_PatchJob_EstimateNotifies pins that a PATCH which changes the
// estimate tells other sessions (their queue and job lists show the figures
// derived from it), and that PATCHes which leave it alone stay silent.
func TestJobHandler_PatchJob_EstimateNotifies(t *testing.T) {
	t.Parallel()
	hundred, twoHours := 100, 7200
	tests := []struct {
		name       string
		seed       *int
		body       string
		wantEvents int
	}{
		{"estimate set", nil, `{"estimated_seconds":7200}`, 1},
		{"estimate changed", &hundred, `{"estimated_seconds":7200}`, 1},
		{"estimate cleared", &hundred, `{"estimated_seconds":null}`, 1},
		{"estimate unchanged", &twoHours, `{"estimated_seconds":7200}`, 0},
		{"clear when already absent", nil, `{"estimated_seconds":null}`, 0},
		{"priority only", &hundred, `{"priority":70}`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := fake.New()
			j := seedJob(t, st, store.JobStatusPending)
			j.EstimatedSeconds = tt.seed
			if _, err := st.UpdateJob(t.Context(), j); err != nil {
				t.Fatalf("seed estimate: %v", err)
			}

			notifier := &recordingJobNotifier{}
			h := newJobHandler(st, openjd.NewSubmitter(st), &fakeScheduler{}, notifier,
				newTestLogger(), testRetryDefaults, false, 0)
			r := chi.NewRouter()
			r.Patch("/api/v1/jobs/{id}", h.patchJob)

			req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, strings.NewReader(tt.body))
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("PATCH status = %d, want 200; body=%s", rr.Code, rr.Body)
			}
			if len(notifier.events) != tt.wantEvents {
				t.Fatalf("NotifyJob called %d times, want %d", len(notifier.events), tt.wantEvents)
			}
			if tt.wantEvents == 1 {
				got := notifier.events[0]
				if got.JobID != j.ID || got.Owner != "alice" || got.Status != string(store.JobStatusPending) {
					t.Errorf("event = %+v, want job %s owner alice status pending", got, j.ID)
				}
				if got.Change != ws.JobChangeEstimate {
					t.Errorf("event Change = %q, want %q", got.Change, ws.JobChangeEstimate)
				}
			}
		})
	}
}

func TestGetJob_ExcludedWorkers(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	ctx := t.Context()
	j := seedJob(t, st, store.JobStatusRunning)
	w := seedWorker(t, st, store.WorkerStatusOnline)
	quiet := seedWorker(t, st, store.WorkerStatusOnline)
	now := time.Now().UTC().Truncate(time.Second)
	pol := store.ExclusionPolicy{Limit: 2, Cooldown: time.Hour}
	for range 2 {
		if _, err := st.InjectWorkerJobFailure(ctx, j.ID, w.ID, false, pol, now); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	if _, err := st.InjectWorkerJobFailure(ctx, j.ID, quiet.ID, false, pol, now); err != nil {
		t.Fatalf("record: %v", err)
	}

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil))
	var resp jobDetailResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.ExcludedWorkers) != 1 {
		t.Fatalf("excluded_workers = %+v, want one", resp.ExcludedWorkers)
	}
	e := resp.ExcludedWorkers[0]
	if e.WorkerID != w.ID || e.WorkerName != w.Name || e.Failures != 2 || !e.ExcludedUntil.Equal(now.Add(time.Hour)) {
		t.Errorf("entry = %+v", e)
	}
}

func TestGetJob_NoExcludedWorkersIsEmptyArray(t *testing.T) {
	st := fake.New()
	r := newJobRouter(st, &fakeScheduler{})
	j := seedJob(t, st, store.JobStatusRunning)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID, nil))
	var m map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v, ok := m["excluded_workers"].([]any); !ok || len(v) != 0 {
		t.Errorf("excluded_workers = %v, want []", m["excluded_workers"])
	}
}

// TestJobHandler_PatchStatus_AnnouncesCommittedRow pins that a pause pushes the
// row's updated_at, not the handler's clock: the job is stamped in the future,
// so the store's strictly-increasing stamp lands ahead of the handler's time.
func TestJobHandler_PatchStatus_AnnouncesCommittedRow(t *testing.T) {
	t.Parallel()
	st := fake.New()
	j := seedJob(t, st, store.JobStatusPending)
	future := time.Now().UTC().Add(time.Hour)
	if err := st.PauseJob(t.Context(), j.ID, future); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}
	if err := st.ResumeJob(t.Context(), j.ID, future); err != nil {
		t.Fatalf("ResumeJob: %v", err)
	}

	notifier := &recordingJobNotifier{}
	h := newJobHandler(st, openjd.NewSubmitter(st), &fakeScheduler{}, notifier, newTestLogger(), testRetryDefaults, false, 0)
	r := chi.NewRouter()
	r.Patch("/api/v1/jobs/{id}", h.patchJob)

	req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+j.ID, jsonBody(t, patchJobRequest{Action: "pause"}))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d; body=%s", rr.Code, rr.Body)
	}

	stored, err := st.GetJob(t.Context(), j.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("NotifyJob called %d times, want 1", len(notifier.events))
	}
	got := notifier.events[0]
	if !got.UpdatedAt.Equal(stored.UpdatedAt) || got.Status != string(store.JobStatusPaused) {
		t.Errorf("event = {%s %v}, want {paused %v}", got.Status, got.UpdatedAt, stored.UpdatedAt)
	}
	if !got.UpdatedAt.After(future) {
		t.Errorf("event UpdatedAt %v is not past the future stamp: the handler's clock was used", got.UpdatedAt)
	}
}
