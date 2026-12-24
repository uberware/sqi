// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Unit tests for the worker REST handlers.
//
// Route coverage:
//   GET  /api/v1/workers              — listWorkers
//   GET  /api/v1/workers/{id}         — getWorker
//   POST /api/v1/workers/{id}/disable — disableWorker
//   POST /api/v1/workers/{id}/enable  — enableWorker
//   DELETE /api/v1/workers/{id}       — removeWorker

import (
	"encoding/json"
	"errors"
	"fmt"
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

// recordingNotifier captures NotifyWorker events for assertions.
type recordingNotifier struct {
	ws.NoopNotifier

	events []ws.WorkerEvent
}

func (n *recordingNotifier) NotifyWorker(e ws.WorkerEvent) { n.events = append(n.events, e) }

// ── router helper ─────────────────────────────────────────────────────────────

func newWorkerRouter(st store.Store) chi.Router {
	return newWorkerRouterWithNotifier(st, nil)
}

func newWorkerRouterWithNotifier(st store.Store, notifier ws.Notifier) chi.Router {
	return newWorkerRouterWith(st, notifier, storeRevoker{store: st}, nil)
}

func newWorkerRouterWithRevoker(st store.Store, revoker WorkerRevoker) chi.Router {
	return newWorkerRouterWith(st, nil, revoker, nil)
}

// recordingWaker records the workers the handler asked the scheduler to wake.
type recordingWaker struct{ woken []string }

func (w *recordingWaker) WakeWorker(id string) { w.woken = append(w.woken, id) }

func newWorkerRouterWith(st store.Store, notifier ws.Notifier, revoker WorkerRevoker, waker workerWaker) chi.Router {
	h := newWorkerHandler(st, notifier, revoker, waker, nil, openjd.ExprLimits{}, newTestLogger())
	r := chi.NewRouter()
	r.Get("/api/v1/workers", h.listWorkers)
	r.Get("/api/v1/workers/{id}", h.getWorker)
	r.Post("/api/v1/workers/{id}/disable", h.disableWorker)
	r.Post("/api/v1/workers/{id}/enable", h.enableWorker)
	r.Delete("/api/v1/workers/{id}", h.removeWorker)
	return r
}

// ── seed helper ───────────────────────────────────────────────────────────────

// seedWorker registers a worker with the given effective status. A disabled
// status is an online worker an operator then disabled; seedDisabledWorker
// seeds one with a chosen liveness.
func seedWorker(t *testing.T, st *fake.Store, status store.WorkerStatus) store.Worker {
	t.Helper()
	if status == store.WorkerStatusDisabled {
		return seedDisabledWorker(t, st, store.WorkerStatusOnline)
	}
	now := time.Now()
	w := store.Worker{
		ID:           uuid.NewString(),
		FarmID:       "farm-1",
		Name:         "worker-" + uuid.NewString()[:4],
		Hostname:     "node-" + uuid.NewString()[:8],
		OS:           "linux",
		OSVersion:    "22.04",
		Version:      "v0.1.0",
		CPUCount:     16,
		RAMMb:        32768,
		ScratchGB:    931,
		Status:       status,
		RegisteredAt: now,
		UpdatedAt:    now,
	}
	created, _, err := st.RegisterWorker(t.Context(), w)
	if err != nil {
		t.Fatalf("seedWorker: %v", err)
	}
	return created
}

// seedDisabledWorker seeds a disabled worker whose liveness is online (a paused
// machine) or offline (one that has since gone away).
func seedDisabledWorker(t *testing.T, st *fake.Store, liveness store.WorkerStatus) store.Worker {
	t.Helper()
	w := seedWorker(t, st, liveness)
	w, err := st.SetWorkerDisabled(t.Context(), w.ID, true, "")
	if err != nil {
		t.Fatalf("SetWorkerDisabled: %v", err)
	}
	return w
}

// seedWorkerTask seeds a job of its own holding one task, name, that workerID
// holds in status. See [seedWorkerTaskForJob].
func seedWorkerTask(
	t *testing.T,
	st *fake.Store,
	workerID string,
	status store.TaskStatus,
	name string,
) store.Task {
	t.Helper()
	return seedWorkerTaskForJob(t, st, workerID, "job-"+uuid.NewString()[:8], "", status, name)
}

// seedWorkerTaskForJob is like seedWorkerTask but names the job and its owner,
// so owner-scoping tests can look up the job's real owner via store.GetJob. The
// job, its step and its task are one submission: a task cannot be added to a
// job that already exists. An assigned or running task is leased to workerID
// (see [storetest.SubmitLeasing]); a succeeded one is run to completion on
// workerID, so it stays attributed to the worker the way a finished task is.
func seedWorkerTaskForJob(
	t *testing.T,
	st *fake.Store,
	workerID, jobID, owner string,
	status store.TaskStatus,
	name string,
) store.Task {
	t.Helper()
	farm, queue := seedFarmQueue(t, st)
	stepID, taskID := "step-"+uuid.NewString()[:8], uuid.NewString()
	seeded := status
	if status == store.TaskStatusSucceeded {
		seeded = store.TaskStatusRunning
	}
	out, attempts := storetest.SubmitLeasing(t, st, store.JobSubmission{
		Job: store.Job{
			ID: jobID, FarmID: farm.ID, QueueID: queue.ID, Name: jobID, Owner: owner,
			Priority: 50, Status: store.JobStatusRunning, TemplateFormat: store.TemplateFormatJSON,
		},
		Steps: []store.Step{{ID: stepID, JobID: jobID, Name: "Step1", Status: store.StepStatusRunning}},
		Tasks: []store.Task{{ID: taskID, JobID: jobID, StepID: stepID, Name: name, Status: seeded}},
	}, storetest.LeaseTo(workerID))
	if status != store.TaskStatusSucceeded {
		return out.Tasks[0]
	}
	storetest.Complete(t, st, attempts[taskID], store.TaskStatusSucceeded)
	task, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("seedWorkerTaskForJob: GetTask: %v", err)
	}
	return task
}

// ── GET /api/v1/workers ───────────────────────────────────────────────────────

func TestListWorkers(t *testing.T) {
	t.Run("empty store returns empty page", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		req := newReq(t, http.MethodGet, "/api/v1/workers", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp workerListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total != 0 {
			t.Errorf("total = %d, want 0", resp.Total)
		}
	})

	t.Run("returns seeded workers", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		seedWorker(t, st, store.WorkerStatusOnline)
		seedWorker(t, st, store.WorkerStatusOffline)

		req := newReq(t, http.MethodGet, "/api/v1/workers", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp workerListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total != 2 {
			t.Errorf("total = %d, want 2", resp.Total)
		}
	})

	t.Run("filter by status", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		seedWorker(t, st, store.WorkerStatusOnline)
		seedWorker(t, st, store.WorkerStatusDisabled)

		req := newReq(t, http.MethodGet, "/api/v1/workers?status=online", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp workerListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, item := range resp.Items {
			if item.Status != "online" {
				t.Errorf("got status %q in online filter", item.Status)
			}
		}
	})

	t.Run("filter by farm_id", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w1 := seedWorker(t, st, store.WorkerStatusOnline)

		// Insert a worker in a different farm.
		now := time.Now()
		if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
			ID:           uuid.NewString(),
			FarmID:       "farm-other",
			Hostname:     "other-node",
			Status:       store.WorkerStatusOnline,
			RegisteredAt: now,
			UpdatedAt:    now,
		}); err != nil {
			t.Fatalf("RegisterWorker other-node: %v", err)
		}

		req := newReq(t, http.MethodGet, "/api/v1/workers?farm_id=farm-1", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp workerListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, item := range resp.Items {
			if item.FarmID != "farm-1" {
				t.Errorf("got farm_id %q in farm-1 filter", item.FarmID)
			}
		}
		_ = w1
	})

	t.Run("pagination limit respected", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		seedWorker(t, st, store.WorkerStatusOnline)
		seedWorker(t, st, store.WorkerStatusOnline)
		seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodGet, "/api/v1/workers?limit=2", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp workerListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 2 {
			t.Errorf("items len = %d, want 2", len(resp.Items))
		}
		if resp.Limit != 2 {
			t.Errorf("limit = %d, want 2", resp.Limit)
		}
		if resp.Total != 3 {
			t.Errorf("total = %d, want 3", resp.Total)
		}
	})
}

func TestListWorkers_SearchParam(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	for _, w := range []store.Worker{
		{ID: "w1", Hostname: "alpha.local", Status: store.WorkerStatusOnline, Tags: map[string]string{}},
		{ID: "w2", Hostname: "beta.local", Status: store.WorkerStatusOnline, Tags: map[string]string{}},
	} {
		if _, _, err := st.RegisterWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	r := newWorkerRouter(st)

	req := newReq(t, http.MethodGet, "/api/v1/workers?search=alpha", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	var resp workerListResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 1 {
		t.Errorf("total = %d, want 1", resp.Total)
	}
}

// ── GET /api/v1/workers/{id} ──────────────────────────────────────────────────

func TestGetWorker(t *testing.T) {
	t.Run("existing worker returns 200 with detail", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp workerDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ID != w.ID {
			t.Errorf("id = %q, want %q", resp.ID, w.ID)
		}
		if resp.Name != w.Name {
			t.Errorf("name = %q, want %q", resp.Name, w.Name)
		}
		if resp.Status != "online" {
			t.Errorf("status = %q, want online", resp.Status)
		}
		if resp.OS != "linux" {
			t.Errorf("os = %q, want linux", resp.OS)
		}
		if resp.Version != "v0.1.0" {
			t.Errorf("version = %q, want v0.1.0", resp.Version)
		}
		if resp.ScratchGB != 931 {
			t.Errorf("scratch_gb = %d, want 931", resp.ScratchGB)
		}
		// No active task seeded: current_tasks should be empty.
		if len(resp.CurrentTasks) != 0 {
			t.Errorf("expected empty current_tasks, got %+v", resp.CurrentTasks)
		}
	})

	t.Run("returns all assigned and running tasks in current_tasks", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		// Two active tasks on this worker (one assigned, one running) plus a
		// finished one that must be excluded, and one on another worker.
		seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "render-001")
		seedWorkerTask(t, st, w.ID, store.TaskStatusAssigned, "render-002")
		seedWorkerTask(t, st, w.ID, store.TaskStatusSucceeded, "render-done")
		seedWorkerTask(t, st, "other-worker", store.TaskStatusRunning, "elsewhere")

		req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
		// In production the auth middleware always attaches a principal
		// (the anonymous superuser when auth is disabled) before a request
		// reaches this handler; scopeFilter's "no principal" branch is a
		// fail-closed guard against misordered middleware, not the normal
		// path this test exercises.
		req = req.WithContext(auth.NewContext(req.Context(), auth.Principal{Superuser: true, Kind: auth.KindAnonymous}))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp workerDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.CurrentTasks) != 2 {
			t.Fatalf("current_tasks len = %d, want 2 — got %+v", len(resp.CurrentTasks), resp.CurrentTasks)
		}
		names := map[string]bool{}
		for _, ct := range resp.CurrentTasks {
			names[ct.Name] = true
		}
		if !names["render-001"] || !names["render-002"] {
			t.Errorf("expected render-001 and render-002, got %+v", resp.CurrentTasks)
		}
		if names["render-done"] || names["elsewhere"] {
			t.Errorf("current_tasks leaked an excluded task: %+v", resp.CurrentTasks)
		}
	})

	t.Run("unknown worker returns 404", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		req := newReq(t, http.MethodGet, "/api/v1/workers/ghost", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})
}

// TestGetWorker_Reserved pins what a worker's tasks hold as the detail reports
// it: a task declaring no cores as the whole machine, and memory and GPUs from
// the steps that state them.
func TestGetWorker_Reserved(t *testing.T) {
	seed := func(t *testing.T) (*fake.Store, store.Worker) {
		t.Helper()
		st := fake.New()
		w := seedWorker(t, st, store.WorkerStatusOnline)
		farm, queue := seedFarmQueue(t, st)
		two, memory, gpu := 2, "3000", "1"
		job := storetest.NewJob(uuid.NewString(), farm.ID, queue.ID).StepRow(store.Step{
			ID: "render", Name: "render", Status: store.StepStatusReady,
			HostRequirements: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				{Name: "amount.worker.memory", Min: &memory}, {Name: "amount.worker.gpu", Min: &gpu},
			}},
		}).Step("plain", store.StepStatusReady)
		job.TaskRow(store.Task{ID: "t1", StepID: "render", Status: store.TaskStatusReady, RequiredCores: &two})
		job.TaskRow(store.Task{ID: "t2", StepID: "render", Status: store.TaskStatusReady, RequiredCores: &two})
		job.TaskRow(store.Task{ID: "t3", StepID: "plain", Status: store.TaskStatusReady})
		job.Submit(t, st)
		storetest.Lease(t, st, store.LeaseRequest{TaskID: "t1", WorkerID: w.ID})
		storetest.Running(t, st, store.LeaseRequest{TaskID: "t2", WorkerID: w.ID})
		storetest.Lease(t, st, store.LeaseRequest{TaskID: "t3", WorkerID: w.ID})
		return st, w
	}

	t.Run("holding tasks", func(t *testing.T) {
		st, w := seed(t)
		want := fmt.Sprintf(`{"cpu_count":%d,"memory_mb":6000,"gpu_count":2}`, 4+w.CPUCount)
		if got := string(getJSON(t, newWorkerRouter(st), "/api/v1/workers/"+w.ID)["reserved"]); got != want {
			t.Errorf("reserved = %s, want %s", got, want)
		}
	})
	t.Run("idle", func(t *testing.T) {
		st := fake.New()
		w := seedWorker(t, st, store.WorkerStatusOnline)
		want := `{"cpu_count":0,"memory_mb":0,"gpu_count":0}`
		if got := string(getJSON(t, newWorkerRouter(st), "/api/v1/workers/"+w.ID)["reserved"]); got != want {
			t.Errorf("reserved = %s, want %s", got, want)
		}
	})
	t.Run("left out when the read fails", func(t *testing.T) {
		st, w := seed(t)
		got := getJSON(t, newWorkerRouter(&workerErrStore{Store: st, commitmentErr: errInjected}), "/api/v1/workers/"+w.ID)
		if v, ok := got["reserved"]; ok || string(got["id"]) != strconv.Quote(w.ID) {
			t.Errorf("reserved = %s (present %v), id = %s; want the worker without it", v, ok, got["id"])
		}
	})
	t.Run("left out of the list", func(t *testing.T) {
		st, w := seed(t)
		if items := string(getJSON(t, newWorkerRouter(st), "/api/v1/workers")["items"]); !strings.Contains(items, w.ID) || strings.Contains(items, `"reserved"`) {
			t.Errorf("items = %s, want the worker without reserved", items)
		}
	})
}

// TestGetWorker_OwnerScoping pins that an owner-scoped caller (no
// jobs.read.all) must not see another owner's task in current_tasks,
// including its name, which for an expanded OpenJD task can carry parameter
// values such as scene paths. Unscoped principals (operator, and the auth-off
// anonymous superuser) must keep seeing every current task.
func TestGetWorker_OwnerScoping(t *testing.T) {
	newSeededRouter := func(t *testing.T) (chi.Router, store.Worker) {
		t.Helper()
		st := fake.New()
		w := seedWorker(t, st, store.WorkerStatusOnline)
		seedWorkerTaskForJob(t, st, w.ID, "job-alice", "alice", store.TaskStatusRunning, "alice-task")
		seedWorkerTaskForJob(t, st, w.ID, "job-bob", "bob", store.TaskStatusRunning, "bob-task")
		return newWorkerRouter(st), w
	}

	get := func(t *testing.T, r chi.Router, w store.Worker, principal *auth.Principal) workerDetailResponse {
		t.Helper()
		req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
		if principal != nil {
			req = req.WithContext(auth.NewContext(req.Context(), *principal))
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp workerDetailResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}

	t.Run("scoped user does not see another owner's task", func(t *testing.T) {
		r, w := newSeededRouter(t)
		alice := auth.Principal{Username: "alice", Roles: []string{"user"}}
		resp := get(t, r, w, &alice)

		if len(resp.CurrentTasks) != 1 {
			t.Fatalf("current_tasks len = %d, want 1 — got %+v", len(resp.CurrentTasks), resp.CurrentTasks)
		}
		if resp.CurrentTasks[0].Name != "alice-task" {
			t.Errorf("current_tasks[0].Name = %q, want alice-task", resp.CurrentTasks[0].Name)
		}
		for _, ct := range resp.CurrentTasks {
			if ct.JobID == "job-bob" || ct.Name == "bob-task" {
				t.Fatalf("scoped alice leaked bob's task: %+v", resp.CurrentTasks)
			}
		}
	})

	t.Run("operator (unscoped) still sees everything", func(t *testing.T) {
		r, w := newSeededRouter(t)
		bob := auth.Principal{Username: "someone", Roles: []string{"operator"}}
		resp := get(t, r, w, &bob)

		if len(resp.CurrentTasks) != 2 {
			t.Fatalf("current_tasks len = %d, want 2 — got %+v", len(resp.CurrentTasks), resp.CurrentTasks)
		}
	})

	t.Run("auth-off anonymous superuser still sees everything", func(t *testing.T) {
		r, w := newSeededRouter(t)
		anon := auth.Principal{Superuser: true, Kind: auth.KindAnonymous}
		resp := get(t, r, w, &anon)

		if len(resp.CurrentTasks) != 2 {
			t.Fatalf("current_tasks len = %d, want 2 — got %+v", len(resp.CurrentTasks), resp.CurrentTasks)
		}
	})
}

// ── POST /api/v1/workers/{id}/disable ────────────────────────────────────────

func TestDisableWorker(t *testing.T) {
	t.Run("online worker becomes disabled", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp workerActionResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "disabled" {
			t.Errorf("status = %q, want disabled", resp.Status)
		}
		if resp.ID != w.ID {
			t.Errorf("id = %q, want %q", resp.ID, w.ID)
		}
		// Confirm store state: disabled, liveness untouched.
		stored, err := st.GetWorker(t.Context(), w.ID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if !stored.Disabled || stored.Status != store.WorkerStatusOnline {
			t.Errorf("stored = %q disabled=%v, want online disabled", stored.Status, stored.Disabled)
		}
	})

	t.Run("disabling an already-disabled worker is idempotent (200)", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusDisabled)

		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 (idempotent), got %d", rr.Code)
		}
	})

	t.Run("a reason in the body is stored as an operator disable", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", strings.NewReader(`{"reason":"bad RAM"}`))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		stored, err := st.GetWorker(t.Context(), w.ID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if !stored.Disabled || stored.DisabledReason != "bad RAM" || stored.DisabledAuto {
			t.Errorf("stored = disabled %v reason %q auto %v, want disabled, \"bad RAM\", not auto",
				stored.Disabled, stored.DisabledReason, stored.DisabledAuto)
		}
	})

	t.Run("an empty body disables with no reason", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", strings.NewReader(""))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		stored, err := st.GetWorker(t.Context(), w.ID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if !stored.Disabled || stored.DisabledReason != "" {
			t.Errorf("stored = disabled %v reason %q", stored.Disabled, stored.DisabledReason)
		}
	})

	t.Run("a malformed or oversized reason is rejected", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)
		for name, body := range map[string]string{
			"malformed": "{bad json}",
			"too long":  `{"reason":"` + strings.Repeat("x", maxDisableReasonLen+1) + `"}`,
		} {
			req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", strings.NewReader(body))
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Errorf("%s: expected 400, got %d", name, rr.Code)
			}
		}
		if stored, err := st.GetWorker(t.Context(), w.ID); err != nil || stored.Disabled {
			t.Errorf("a rejected request disabled the worker (err %v)", err)
		}
	})

	t.Run("a reason at the bound written entirely in escapes is accepted", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)
		// \u0001 is the longest escape of a single byte: six bytes on the wire.
		body := `{"reason": "` + strings.Repeat(`\u0001`, maxDisableReasonLen) + `"}`
		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", strings.NewReader(body))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		stored, err := st.GetWorker(t.Context(), w.ID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if stored.DisabledReason != strings.Repeat("\x01", maxDisableReasonLen) {
			t.Errorf("stored reason is %d bytes, want the %d-byte reason", len(stored.DisabledReason), maxDisableReasonLen)
		}
	})

	t.Run("unknown worker returns 404", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		req := newReq(t, http.MethodPost, "/api/v1/workers/ghost/disable", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})
}

// ── POST /api/v1/workers/{id}/enable ─────────────────────────────────────────

func TestEnableWorker(t *testing.T) {
	t.Run("disabled worker becomes online", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusDisabled)

		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/enable", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp workerActionResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "online" {
			t.Errorf("status = %q, want online", resp.Status)
		}
		// Confirm store state.
		stored, err := st.GetWorker(t.Context(), w.ID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if stored.Disabled || stored.Status != store.WorkerStatusOnline {
			t.Errorf("stored = %q disabled=%v, want online enabled", stored.Status, stored.Disabled)
		}
	})

	t.Run("enabling a disabled worker that went offline leaves it offline", func(t *testing.T) {
		// Enable clears the operator's flag and nothing else: liveness is the
		// worker's to report, so a machine that is gone stays offline until it
		// registers again.
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedDisabledWorker(t, st, store.WorkerStatusOffline)

		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/enable", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp workerActionResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "offline" {
			t.Errorf("status = %q, want offline", resp.Status)
		}
		stored, err := st.GetWorker(t.Context(), w.ID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if stored.Disabled || stored.Status != store.WorkerStatusOffline {
			t.Errorf("stored = %q disabled=%v, want offline enabled", stored.Status, stored.Disabled)
		}
	})

	t.Run("enabling an already-online worker is idempotent (200)", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/enable", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 (idempotent), got %d", rr.Code)
		}
	})

	t.Run("unknown worker returns 404", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		req := newReq(t, http.MethodPost, "/api/v1/workers/ghost/enable", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})
}

// TestEnableWorker_WakesItsParkedLeases pins that enabling a worker wakes the
// lease requests the scheduler parked while it was disabled, so it is leased
// work at once rather than after the rest of the hold; disabling wakes nothing,
// and neither does an enable that fails.
func TestEnableWorker_WakesItsParkedLeases(t *testing.T) {
	st := fake.New()
	waker := &recordingWaker{}
	r := newWorkerRouterWith(st, nil, storeRevoker{store: st}, waker)
	w := seedWorker(t, st, store.WorkerStatusOnline)

	for _, step := range []struct {
		path      string
		wantCode  int
		wantWoken []string
	}{
		{"/api/v1/workers/" + w.ID + "/disable", http.StatusOK, nil},
		{"/api/v1/workers/" + w.ID + "/enable", http.StatusOK, []string{w.ID}},
		{"/api/v1/workers/ghost/enable", http.StatusNotFound, []string{w.ID}},
	} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodPost, step.path, nil))
		if rr.Code != step.wantCode {
			t.Fatalf("POST %s: expected %d, got %d — body: %s", step.path, step.wantCode, rr.Code, rr.Body)
		}
		if !slices.Equal(waker.woken, step.wantWoken) {
			t.Fatalf("after POST %s: woken = %v, want %v", step.path, waker.woken, step.wantWoken)
		}
	}
}

// ── DELETE /api/v1/workers/{id} ──────────────────────────────────────────────

func TestRemoveWorker(t *testing.T) {
	t.Run("offline worker is removed (204) and emits a removed event", func(t *testing.T) {
		st := fake.New()
		notifier := &recordingNotifier{}
		r := newWorkerRouterWithNotifier(st, notifier)
		w := seedWorker(t, st, store.WorkerStatusOffline)

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
		if _, err := st.GetWorker(t.Context(), w.ID); err == nil {
			t.Error("worker should be deleted")
		}
		if len(notifier.events) != 1 || notifier.events[0].WorkerID != w.ID ||
			notifier.events[0].Status != ws.WorkerStatusRemoved {
			t.Errorf("events = %+v, want one removed event for %s", notifier.events, w.ID)
		}
	})

	t.Run("dead disabled worker is removed (204)", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedDisabledWorker(t, st, store.WorkerStatusOffline)

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("online worker returns 409", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409, got %d", rr.Code)
		}
		if _, err := st.GetWorker(t.Context(), w.ID); err != nil {
			t.Error("worker should survive a rejected remove")
		}
	})

	t.Run("live disabled worker returns 409", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		// Still online: a paused machine, not a gone one.
		w := seedDisabledWorker(t, st, store.WorkerStatusOnline)

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409, got %d", rr.Code)
		}
	})

	t.Run("offline worker with a running task returns 409 until it is idle", func(t *testing.T) {
		// The guarded delete refuses a worker with work in flight, which the
		// status-only pre-check cannot see.
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOffline)
		task := seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "busy")

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409, got %d — body: %s", rr.Code, rr.Body)
		}
		if _, err := st.GetWorker(t.Context(), w.ID); err != nil {
			t.Fatalf("worker should survive a refused remove: GetWorker: %v", err)
		}

		attempt, err := st.LatestTaskAttempt(t.Context(), task.ID)
		if err != nil {
			t.Fatalf("LatestTaskAttempt: %v", err)
		}
		storetest.Complete(t, st, attempt, store.TaskStatusSucceeded)
		rr = httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("once idle: expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("unknown worker returns 404", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		req := newReq(t, http.MethodDelete, "/api/v1/workers/ghost", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("active credential is revoked", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOffline)
		if _, err := st.CreateWorkerCredential(t.Context(), store.WorkerCredential{
			ID: uuid.NewString(), WorkerID: w.ID, PublicKey: genPublicKey(t), EnrolledAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("seed CreateWorkerCredential: %v", err)
		}

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
		if _, err := storetest.ActiveWorkerCredential(t.Context(), st, w.ID); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("ActiveWorkerCredential after delete = %v, want store.ErrNotFound (credential revoked)", err)
		}
	})

	t.Run("no credential still succeeds", func(t *testing.T) {
		st := fake.New()
		rev := &recordingRevoker{err: store.ErrNotFound}
		r := newWorkerRouterWithRevoker(st, rev)
		w := seedWorker(t, st, store.WorkerStatusOffline)

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
		if rev.calledWith != w.ID {
			t.Errorf("revoker called with %q, want %q — delete must still call through the revoker even when it has nothing to revoke", rev.calledWith, w.ID)
		}
	})

	t.Run("already-revoked credential still succeeds", func(t *testing.T) {
		st := fake.New()
		r := newWorkerRouter(st)
		w := seedWorker(t, st, store.WorkerStatusOffline)
		if _, err := st.CreateWorkerCredential(t.Context(), store.WorkerCredential{
			ID: uuid.NewString(), WorkerID: w.ID, PublicKey: genPublicKey(t), EnrolledAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("seed CreateWorkerCredential: %v", err)
		}
		if err := st.RevokeWorkerCredential(t.Context(), w.ID, time.Now().UTC()); err != nil {
			t.Fatalf("seed RevokeWorkerCredential: %v", err)
		}

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("revoker failure blocks the delete", func(t *testing.T) {
		// The worker row must survive a revoke failure: revoking runs
		// before deleting so that a failure here never leaves a deleted
		// worker whose credential nothing revoked and nothing will reap.
		st := fake.New()
		rev := &recordingRevoker{err: errors.New("store write failed")}
		r := newWorkerRouterWithRevoker(st, rev)
		w := seedWorker(t, st, store.WorkerStatusOffline)

		req := newReq(t, http.MethodDelete, "/api/v1/workers/"+w.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d — body: %s", rr.Code, rr.Body)
		}
		if _, err := st.GetWorker(t.Context(), w.ID); err != nil {
			t.Errorf("worker should NOT be deleted when the revoke fails: GetWorker: %v", err)
		}
	})
}

// TestWorkerResponse_Removable verifies the server-authoritative removable flag
// for each status/liveness combination via the detail endpoint.
func TestWorkerResponse_Removable(t *testing.T) {
	cases := []struct {
		name       string
		liveness   store.WorkerStatus
		disabled   bool
		wantStatus string
		want       bool
	}{
		{"offline", store.WorkerStatusOffline, false, "offline", true},
		{"online", store.WorkerStatusOnline, false, "online", false},
		{"disabled dead", store.WorkerStatusOffline, true, "disabled", true},
		{"disabled live", store.WorkerStatusOnline, true, "disabled", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			r := newWorkerRouter(st)
			var w store.Worker
			if tc.disabled {
				w = seedDisabledWorker(t, st, tc.liveness)
			} else {
				w = seedWorker(t, st, tc.liveness)
			}

			req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", rr.Code)
			}
			var resp workerDetailResponse
			if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Removable != tc.want {
				t.Errorf("removable = %v, want %v", resp.Removable, tc.want)
			}
			if resp.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", resp.Status, tc.wantStatus)
			}
		})
	}
}

// TestWorkerResponse_PowerAndInterfaces covers the capacity fields of a
// worker: power_state is always present (awake when the row holds none), the
// optional fields are left out when empty, and has_wake_address says whether
// an interface carries a MAC and an IPv4 address. The interfaces themselves
// are in the detail only (TestWorkerDetailResponse_Interfaces), so a list row
// stays small.
func TestWorkerResponse_PowerAndInterfaces(t *testing.T) {
	at := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		worker store.Worker
		want   map[string]any
		absent []string
	}{
		{
			name:   "an unmanaged worker",
			worker: store.Worker{ID: "w1"},
			want:   map[string]any{"power_state": "awake", "has_wake_address": false},
			absent: []string{"power_state_at", "power_reason", "cloud_instance_id", "interfaces", "started_at"},
		},
		{
			name:   "a worker whose process start is recorded",
			worker: store.Worker{ID: "w5", StartedAt: &at},
			want:   map[string]any{"started_at": at.Format(time.RFC3339)},
		},
		{
			name: "interfaces with no MAC",
			worker: store.Worker{
				ID: "w3", Interfaces: []store.NetInterface{{Name: "tun0", Addrs: []string{"10.8.0.2/24"}}},
			},
			want:   map[string]any{"has_wake_address": false},
			absent: []string{"interfaces"},
		},
		{
			name: "a MAC with only an IPv6 address",
			worker: store.Worker{
				ID: "w4", Interfaces: []store.NetInterface{{Name: "eth0", MAC: "aa:bb:cc:dd:ee:ff", Addrs: []string{"fe80::1/64"}}},
			},
			want:   map[string]any{"has_wake_address": false},
			absent: []string{"interfaces"},
		},
		{
			name: "a retiring cloud member",
			worker: store.Worker{
				ID: "w2", PowerState: store.PowerRetiring, PowerStateAt: &at, PowerReason: "idle for 10m0s",
				CloudInstanceID: "i-0abc",
				Interfaces: []store.NetInterface{
					{Name: "eth0", MAC: "aa:bb:cc:dd:ee:ff", Addrs: []string{"10.0.0.5/24"}},
					{Name: "eth1", MAC: "aa:bb:cc:dd:ee:00"},
				},
			},
			want: map[string]any{
				"power_state": "retiring", "power_state_at": at.Format(time.RFC3339),
				"power_reason": "idle for 10m0s", "cloud_instance_id": "i-0abc", "has_wake_address": true,
			},
			absent: []string{"interfaces"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(toWorkerResponse(tc.worker, openjd.ExprLimits{}.Normalized()))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			for k, want := range tc.want {
				if g, w := mustJSON(t, got[k]), mustJSON(t, want); g != w {
					t.Errorf("%s = %s, want %s", k, g, w)
				}
			}
			for _, k := range tc.absent {
				if v, present := got[k]; present {
					t.Errorf("%s = %v, want it left out", k, v)
				}
			}
		})
	}
}

// TestWorkerResponse_QueueIDs pins the worker's queue list on the wire: always
// present, [] for a worker that takes any queue, and no queue_id key.
func TestWorkerResponse_QueueIDs(t *testing.T) {
	for _, tc := range []struct {
		queues []string
		want   string
	}{
		{[]string{"q1", "q2"}, `["q1","q2"]`},
		{nil, `[]`},
	} {
		raw, err := json.Marshal(toWorkerResponse(store.Worker{ID: "w1", QueueIDs: tc.queues}, openjd.ExprLimits{}.Normalized()))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if string(got["queue_ids"]) != tc.want {
			t.Errorf("queue_ids = %s, want %s", got["queue_ids"], tc.want)
		}
		if _, present := got["queue_id"]; present {
			t.Errorf("response carries queue_id; the field is queue_ids")
		}
	}
}

// TestListWorkers_QueueFilter pins that ?queue_id= returns the workers whose
// queue list contains that queue.
func TestListWorkers_QueueFilter(t *testing.T) {
	st := fake.New()
	ctx := t.Context()
	for _, w := range []store.Worker{
		{ID: "w1", Hostname: "a", Status: store.WorkerStatusOnline, QueueIDs: []string{"q2", "q1"}},
		{ID: "w2", Hostname: "b", Status: store.WorkerStatusOnline, QueueIDs: []string{"q2"}},
		{ID: "w3", Hostname: "c", Status: store.WorkerStatusOnline},
	} {
		if _, _, err := st.RegisterWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	rr := httptest.NewRecorder()
	newWorkerRouter(st).ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/workers?queue_id=q1", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	var resp workerListResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 1 || len(resp.Items) != 1 || resp.Items[0].ID != "w1" {
		t.Fatalf("workers = %+v (total %d), want only w1", resp.Items, resp.Total)
	}
}

// TestWorkerDetailResponse_Interfaces: the detail carries the interfaces, an
// array with its addrs included, never null.
func TestWorkerDetailResponse_Interfaces(t *testing.T) {
	tests := []struct {
		name   string
		worker store.Worker
		want   string
	}{
		{"none", store.Worker{ID: "w1"}, `[]`},
		{
			"two",
			store.Worker{ID: "w2", Interfaces: []store.NetInterface{
				{Name: "eth0", MAC: "aa:bb:cc:dd:ee:ff", Addrs: []string{"10.0.0.5/24"}},
				{Name: "eth1", MAC: "aa:bb:cc:dd:ee:00"},
			}},
			`[{"name":"eth0","mac":"aa:bb:cc:dd:ee:ff","addrs":["10.0.0.5/24"]},{"name":"eth1","mac":"aa:bb:cc:dd:ee:00","addrs":[]}]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(toWorkerDetailResponse(tc.worker, openjd.ExprLimits{}.Normalized()))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if g := string(got["interfaces"]); g != tc.want {
				t.Errorf("interfaces = %s, want %s", g, tc.want)
			}
		})
	}
}

// TestGetWorker_ReportsPowerState: the detail and list responses of a stored
// worker carry its power state; only the detail carries its interfaces.
func TestGetWorker_ReportsPowerState(t *testing.T) {
	st := fake.New()
	w := seedWorker(t, st, store.WorkerStatusOnline)
	r := newWorkerRouter(st)
	for _, tc := range []struct {
		path       string
		interfaces bool
	}{{"/api/v1/workers/" + w.ID, true}, {"/api/v1/workers", false}} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, tc.path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", tc.path, rr.Code)
		}
		body := rr.Body.String()
		if !strings.Contains(body, `"power_state":"awake"`) || !strings.Contains(body, `"has_wake_address":false`) {
			t.Errorf("GET %s lacks power_state or has_wake_address: %s", tc.path, body)
		}
		if got := strings.Contains(body, `"interfaces":[]`); got != tc.interfaces {
			t.Errorf("GET %s carries interfaces = %v, want %v: %s", tc.path, got, tc.interfaces, body)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ── health, auto-disable and exclusions ──────────────────────────────────────

func TestWorkerResponse_HealthAndAutoDisable(t *testing.T) {
	st := fake.New()
	r := newWorkerRouter(st)
	ctx := t.Context()
	w := seedWorker(t, st, store.WorkerStatusOnline)
	if _, err := st.UpdateWorkerHeartbeat(ctx, w.ID, "", time.Now(), nil, nil, "scratch disk full"); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	at := time.Date(2026, 11, 28, 9, 30, 0, 0, time.UTC)
	if ok, err := st.AutoDisableWorker(ctx, w.ID, w.FarmID, "failed tasks of 3 jobs in 1h", 5, at.Add(-time.Hour), at); err != nil || !ok {
		t.Fatalf("AutoDisableWorker = %v, %v", ok, err)
	}

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d: %s", rr.Code, rr.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["health_reason"] != "scratch disk full" {
		t.Errorf("health_reason = %v", got["health_reason"])
	}
	if got["disabled_reason"] != "failed tasks of 3 jobs in 1h" {
		t.Errorf("disabled_reason = %v", got["disabled_reason"])
	}
	if got["disabled_auto"] != true {
		t.Errorf("disabled_auto = %v, want true", got["disabled_auto"])
	}
	if got["disabled_at"] != "2026-11-28T09:30:00Z" {
		t.Errorf("disabled_at = %v", got["disabled_at"])
	}
}

func TestWorkerResponse_HealthyOmitsNewFields(t *testing.T) {
	st := fake.New()
	r := newWorkerRouter(st)
	w := seedWorker(t, st, store.WorkerStatusOnline)

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil))
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"health_reason", "disabled_reason", "disabled_at"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s present on a healthy worker", k)
		}
	}
	if got["disabled_auto"] != false {
		t.Errorf("disabled_auto = %v, want false", got["disabled_auto"])
	}
	if jobs, ok := got["excluded_jobs"].([]any); !ok || len(jobs) != 0 {
		t.Errorf("excluded_jobs = %v, want []", got["excluded_jobs"])
	}
}

func TestGetWorker_ExcludedJobs(t *testing.T) {
	st := fake.New()
	r := newWorkerRouter(st)
	ctx := t.Context()
	w := seedWorker(t, st, store.WorkerStatusOnline)
	task := seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "t")
	other := seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "t")
	now := time.Now().UTC().Truncate(time.Second)
	firstFailed := now.Add(-5 * time.Minute)
	pol := store.ExclusionPolicy{Limit: 2, Cooldown: time.Hour}
	for _, at := range []time.Time{firstFailed, now} {
		if _, err := st.InjectWorkerJobFailure(ctx, task.JobID, w.ID, false, pol, at); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	// One failure, below the limit: never excluded, so not listed.
	if _, err := st.InjectWorkerJobFailure(ctx, other.JobID, w.ID, false, pol, now); err != nil {
		t.Fatalf("record: %v", err)
	}

	get := func(p auth.Principal) workerDetailResponse {
		req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
		req = req.WithContext(auth.NewContext(req.Context(), p))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var resp workerDetailResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}
	// A caller scoped to another owner's jobs does not see the exclusion.
	if got := get(auth.Principal{Username: "nobody", Roles: []string{"user"}}).ExcludedJobs; len(got) != 0 {
		t.Errorf("scoped caller saw %+v", got)
	}
	resp := get(auth.Principal{Username: "someone", Roles: []string{"operator"}})
	if len(resp.ExcludedJobs) != 1 {
		t.Fatalf("excluded_jobs = %+v, want one", resp.ExcludedJobs)
	}
	e := resp.ExcludedJobs[0]
	if e.JobID != task.JobID || e.JobName != task.JobID || e.Failures != 2 {
		t.Errorf("entry = %+v", e)
	}
	if !e.ExcludedUntil.Equal(now.Add(time.Hour)) || !e.FirstExcludedAt.Equal(now) || !e.FirstFailedAt.Equal(firstFailed) {
		t.Errorf("times = %v / %v / %v", e.ExcludedUntil, e.FirstExcludedAt, e.FirstFailedAt)
	}
}

// TestWorker_AutoDisableReasonHidesOtherOwnersJobs: a worker the server
// disabled after failing three of alice's jobs is read by bob, whose role
// reads only his own jobs. Neither the list nor the detail tells him alice's
// job names or failure messages; an operator sees the jobs as excluded_jobs.
func TestWorker_AutoDisableReasonHidesOtherOwnersJobs(t *testing.T) {
	st := fake.New()
	r := newWorkerRouter(st)
	ctx := t.Context()
	w := seedWorker(t, st, store.WorkerStatusOnline)
	now := time.Now().UTC().Truncate(time.Second)
	pol := store.ExclusionPolicy{Limit: 2, Cooldown: time.Hour}
	secret := []string{"alice-secret-a", "alice-secret-b", "alice-secret-c"}
	for _, name := range secret {
		task := seedWorkerTaskForJob(t, st, w.ID, name, "alice", store.TaskStatusRunning, "t")
		for range 2 {
			if _, err := st.InjectWorkerJobFailure(ctx, task.JobID, w.ID, false, pol, now); err != nil {
				t.Fatalf("record: %v", err)
			}
		}
	}
	if ok, err := st.AutoDisableWorker(ctx, w.ID, w.FarmID, scheduler.AutoDisableReason(3, 30*time.Minute), 5, now.Add(-30*time.Minute), now); err != nil || !ok {
		t.Fatalf("AutoDisableWorker = %v, %v", ok, err)
	}

	read := func(p auth.Principal, path string) string {
		t.Helper()
		req := newReq(t, http.MethodGet, path, nil)
		req = req.WithContext(auth.NewContext(req.Context(), p))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rr.Code, rr.Body)
		}
		return rr.Body.String()
	}
	bob := auth.Principal{Username: "bob", Roles: []string{"user"}}
	for _, path := range []string{"/api/v1/workers", "/api/v1/workers/" + w.ID} {
		body := read(bob, path)
		if !strings.Contains(body, `"disabled_reason":"failed tasks of 3 jobs in 30m"`) {
			t.Errorf("GET %s as bob: no name-free disabled_reason: %s", path, body)
		}
		for _, name := range secret {
			if strings.Contains(body, name) {
				t.Errorf("GET %s as bob shows alice's job %q: %s", path, name, body)
			}
		}
	}
	body := read(auth.Principal{Username: "op", Roles: []string{"operator"}}, "/api/v1/workers/"+w.ID)
	for _, name := range secret {
		if !strings.Contains(body, name) {
			t.Errorf("operator's excluded_jobs lacks %q: %s", name, body)
		}
	}
}

// TestGetWorker_ExcludedJobsLeaveOutFinishedJobs: an exclusion row outlives
// its job's run; a finished job's is not shown as current.
func TestGetWorker_ExcludedJobsLeaveOutFinishedJobs(t *testing.T) {
	st := fake.New()
	r := newWorkerRouter(st)
	ctx := t.Context()
	w := seedWorker(t, st, store.WorkerStatusOnline)
	live := seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "t")
	done := seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "t")
	now := time.Now().UTC().Truncate(time.Second)
	pol := store.ExclusionPolicy{Limit: 2, Cooldown: time.Hour}
	for _, job := range []string{live.JobID, done.JobID} {
		for range 2 {
			if _, err := st.InjectWorkerJobFailure(ctx, job, w.ID, false, pol, now); err != nil {
				t.Fatalf("record: %v", err)
			}
		}
	}
	if _, err := st.CancelJobExecution(ctx, done.JobID, "test", now); err != nil {
		t.Fatalf("CancelJobExecution: %v", err)
	}
	req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
	req = req.WithContext(auth.NewContext(req.Context(), auth.Principal{Username: "someone", Roles: []string{"operator"}}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	var resp workerDetailResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.ExcludedJobs) != 1 || resp.ExcludedJobs[0].JobID != live.JobID {
		t.Errorf("excluded_jobs = %+v, want only the unfinished job %s", resp.ExcludedJobs, live.JobID)
	}
}

func TestDisableWorker_ReasonBody(t *testing.T) {
	st := fake.New()
	r := newWorkerRouter(st)
	w := seedWorker(t, st, store.WorkerStatusOnline)
	req := newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", strings.NewReader(`{"reason":"bad GPU"}`))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d: %s", rr.Code, rr.Body)
	}
	got, err := st.GetWorker(t.Context(), w.ID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if got.DisabledReason != "bad GPU" || got.DisabledAuto {
		t.Errorf("worker = reason %q auto %v", got.DisabledReason, got.DisabledAuto)
	}

	bad := httptest.NewRecorder()
	r.ServeHTTP(bad, newReq(t, http.MethodPost, "/api/v1/workers/"+w.ID+"/disable", strings.NewReader(`{`)))
	if bad.Code != http.StatusBadRequest {
		t.Errorf("malformed body code = %d, want 400", bad.Code)
	}
}

type fakeTaskMemory map[string]int64

func (f fakeTaskMemory) TaskMemory(_, taskID string) (int64, bool) {
	n, ok := f[taskID]
	return n, ok
}

func TestGetWorker_CurrentTaskMemory(t *testing.T) {
	st := fake.New()
	w := seedWorker(t, st, store.WorkerStatusOnline)
	measured := seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "measured")
	seedWorkerTask(t, st, w.ID, store.TaskStatusRunning, "unmeasured")
	h := newWorkerHandler(st, nil, nil, nil, nil, openjd.ExprLimits{}, newTestLogger())
	h.memory = fakeTaskMemory{measured.ID: 4096}
	r := chi.NewRouter()
	r.Get("/api/v1/workers/{id}", h.getWorker)

	req := newReq(t, http.MethodGet, "/api/v1/workers/"+w.ID, nil)
	req = req.WithContext(auth.NewContext(req.Context(), auth.Principal{Superuser: true, Kind: auth.KindAnonymous}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	var resp struct {
		CurrentTasks []map[string]any `json:"current_tasks"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := map[any]any{}
	for _, task := range resp.CurrentTasks {
		if v, ok := task["memory_bytes"]; ok {
			got[task["name"]] = v
		}
	}
	if len(got) != 1 || got["measured"] != float64(4096) {
		t.Errorf("memory_bytes by task = %v, want only measured: 4096", got)
	}
}
