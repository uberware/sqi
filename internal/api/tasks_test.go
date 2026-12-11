// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Unit tests for the task REST handlers.
//
// Route coverage:
//   GET  /api/v1/jobs/{id}/tasks    — listJobTasks
//   GET  /api/v1/tasks/{id}         — getTask
//   GET  /api/v1/tasks/{id}/logs    — getTaskLogs (non-streaming path)
//   POST /api/v1/tasks/{id}/retry   — retryTask
//   POST /api/v1/tasks/{id}/cancel  — cancelTask

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

// ── router helper ─────────────────────────────────────────────────────────────

// fakeTaskCanceler implements [taskCanceler] for tests.
type fakeTaskCanceler struct {
	cancelErr     error            // non-nil forces CancelTask to return this error
	canceledTasks []string         // task IDs passed to CancelTask, in call order
	retryErr      error            // non-nil forces RetryTask to return this error
	retriedTasks  []string         // task IDs passed to RetryTask, in call order
	retryStore    store.Store      // if set, RetryTask updates the task status in the store
	retryStatus   store.TaskStatus // status to set via retryStore (defaults to TaskStatusReady)
}

func (f *fakeTaskCanceler) CancelTask(_ context.Context, id string) error {
	f.canceledTasks = append(f.canceledTasks, id)
	return f.cancelErr
}

func (f *fakeTaskCanceler) RetryTask(ctx context.Context, id string) error {
	f.retriedTasks = append(f.retriedTasks, id)
	if f.retryErr != nil {
		return f.retryErr
	}
	if f.retryStore != nil {
		status := f.retryStatus
		if status == "" {
			status = store.TaskStatusReady
		}
		// Revive through RetryTasks, the same store call the real scheduler
		// makes: failed → ready is not a task state-machine arrow, production
		// revives inside RetryTasks (ready under a live step, else pending) and
		// then promotes pending to ready via dependency resolution.
		task, err := f.retryStore.GetTask(ctx, id)
		if err != nil {
			return err
		}
		if _, err := f.retryStore.RetryTasks(ctx, task.JobID, []string{id}, time.Now()); err != nil {
			return err
		}
		if status != store.TaskStatusPending {
			// RetryTasks lands on pending under a step that is not live; release
			// the step, as dependency resolution does once the task's
			// dependencies are satisfied, when the test wants the
			// post-resolution status (a no-op when it already landed ready).
			_, _, err := f.retryStore.ReleaseStep(ctx, task.StepID, time.Now())
			return err
		}
		return nil
	}
	return nil
}

func newTaskRouter(st store.Store) chi.Router {
	return newTaskRouterCanceler(st, &fakeTaskCanceler{retryStore: st})
}

func newTaskRouterCanceler(st store.Store, sched taskCanceler) chi.Router {
	h := newTaskHandler(st, sched, newTestLogger())
	r := chi.NewRouter()
	r.Get("/api/v1/jobs/{id}/tasks", h.listJobTasks)
	r.Get("/api/v1/tasks/{id}", h.getTask)
	r.Get("/api/v1/tasks/{id}/logs", h.getTaskLogs)
	r.Get("/api/v1/tasks/{id}/attempts", h.getTaskAttempts)
	r.Post("/api/v1/tasks/{id}/retry", h.retryTask)
	r.Post("/api/v1/tasks/{id}/cancel", h.cancelTask)
	return r
}

// ── seed helpers ──────────────────────────────────────────────────────────────

// seedTask inserts a minimal job + task into st, returning both.
func seedTask(t *testing.T, st *fake.Store, taskStatus store.TaskStatus) (store.Job, store.Task) {
	t.Helper()
	job, task, _ := seedTaskWith(t, st, seedTaskSpec{status: taskStatus})
	return job, task
}

// seedTaskSpec configures [seedTaskWith].
type seedTaskSpec struct {
	// status is the task's status. An assigned or running task is submitted
	// ready and then leased (see [storetest.SubmitLeasing]), so it comes with
	// the attempt a real lease writes.
	status store.TaskStatus
	// stepStatus is the step's status; "" is running, a reserved status that
	// counts as live.
	stepStatus store.StepStatus
	// failureReason is the FailureReason the task is submitted with.
	failureReason string
}

// seedTaskWith inserts a minimal job, one step and one task into st in a single
// submission, returning all three and the attempt a leased task holds (the zero
// value for any other task status).
func seedTaskWith(t *testing.T, st *fake.Store, spec seedTaskSpec) (store.Job, store.Task, store.TaskAttempt) {
	t.Helper()
	seedFarmQueue(t, st)

	stepStatus := spec.stepStatus
	if stepStatus == "" {
		stepStatus = store.StepStatusRunning
	}
	job := store.Job{
		ID:             uuid.NewString(),
		FarmID:         "farm-1",
		QueueID:        "queue-1",
		Name:           "job-for-task-test",
		Priority:       50,
		Status:         store.JobStatusRunning,
		TemplateFormat: store.TemplateFormatJSON,
	}
	step := store.Step{
		ID:        uuid.NewString(),
		JobID:     job.ID,
		Name:      "Step1",
		StepOrder: 0,
		Status:    stepStatus,
	}
	task := store.Task{
		ID:            uuid.NewString(),
		JobID:         job.ID,
		StepID:        step.ID,
		Name:          "task-0",
		Status:        spec.status,
		FailureReason: spec.failureReason,
	}
	out, attempts := storetest.SubmitLeasing(t, st, store.JobSubmission{
		Job: job, Steps: []store.Step{step}, Tasks: []store.Task{task},
	}, storetest.LeaseTo("worker-1"))
	return out.Job, out.Tasks[0], attempts[task.ID]
}

// ── GET /api/v1/jobs/{id}/tasks ───────────────────────────────────────────────

func TestListJobTasks(t *testing.T) {
	t.Run("returns tasks for existing job", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		j, tk := seedTask(t, st, store.TaskStatusReady)

		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID+"/tasks", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Total != 1 {
			t.Errorf("total = %d, want 1", resp.Total)
		}
		if len(resp.Items) != 1 {
			t.Fatalf("items len = %d, want 1", len(resp.Items))
		}
		if resp.Items[0].ID != tk.ID {
			t.Errorf("task id = %q, want %q", resp.Items[0].ID, tk.ID)
		}
	})

	t.Run("unknown job id returns 404", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		req := newReq(t, http.MethodGet, "/api/v1/jobs/no-such-job/tasks", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("filter by status", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		j, _ := seedTask(t, st, store.TaskStatusFailed)

		// Only failed tasks should appear.
		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID+"/tasks?status=failed", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp taskListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, item := range resp.Items {
			if item.Status != "failed" {
				t.Errorf("unexpected status %q in failed filter", item.Status)
			}
		}
	})

	t.Run("pagination parameters respected", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		j, _ := seedTask(t, st, store.TaskStatusReady)

		req := newReq(t, http.MethodGet, "/api/v1/jobs/"+j.ID+"/tasks?limit=1&offset=0", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		var resp taskListResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Limit != 1 {
			t.Errorf("limit = %d, want 1", resp.Limit)
		}
	})
}

// ── GET /api/v1/tasks/{id} ────────────────────────────────────────────────────

func TestGetTask(t *testing.T) {
	t.Run("returns task for existing id", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusRunning)

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ID != tk.ID {
			t.Errorf("id = %q, want %q", resp.ID, tk.ID)
		}
		if resp.Status != "running" {
			t.Errorf("status = %q, want running", resp.Status)
		}
	})

	t.Run("unknown task id returns 404", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		req := newReq(t, http.MethodGet, "/api/v1/tasks/ghost", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("includes unschedulable_reason when set", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusReady)

		const reason = "no online worker satisfies required capabilities"
		if _, err := st.SetTaskUnschedulableReason(t.Context(), tk.ID, reason); err != nil {
			t.Fatalf("SetTaskUnschedulableReason: %v", err)
		}

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.UnschedulableReason != reason {
			t.Errorf("unschedulable_reason = %q, want %q", resp.UnschedulableReason, reason)
		}
	})

	t.Run("includes failed_attempts and retry_after when set", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusReady)
		retryAfter := time.Now().Add(30 * time.Second)
		storetest.FailAndRequeue(t, st, store.LeaseRequest{TaskID: tk.ID, WorkerID: "worker-1"}, retryAfter)

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.FailedAttempts != 1 {
			t.Errorf("failed_attempts = %d, want 1", resp.FailedAttempts)
		}
		if resp.RetryAfter == nil || !resp.RetryAfter.Equal(retryAfter) {
			t.Errorf("retry_after = %v, want %v", resp.RetryAfter, retryAfter)
		}
	})

	t.Run("includes failure_reason when set", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		const reason = "staging"
		_, tk, _ := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusFailed, failureReason: reason})

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.FailureReason != reason {
			t.Errorf("failure_reason = %q, want %q", resp.FailureReason, reason)
		}
	})
}

// ── GET /api/v1/tasks/{id}/logs ───────────────────────────────────────────────

func TestGetTaskLogs(t *testing.T) {
	t.Run("task with no attempt returns empty log list", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusReady)

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/logs", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskLogsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 0 {
			t.Errorf("expected empty log list, got %d items", len(resp.Items))
		}
	})

	t.Run("unknown task id returns 404", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		req := newReq(t, http.MethodGet, "/api/v1/tasks/ghost/logs", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("returns log chunks from latest attempt", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		ctx := t.Context()
		// The running task's lease wrote its attempt; insert two log chunks.
		_, tk, attempt := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})

		now := time.Now()
		for i, msg := range []string{"line one", "line two"} {
			_, err := st.CreateTaskLog(ctx, store.TaskLog{
				ID:         uuid.NewString(),
				TaskID:     tk.ID,
				AttemptID:  attempt.ID,
				SeqNum:     int64(i + 1),
				NATSSeq:    int64(i + 1),
				Stream:     store.LogStreamStdout,
				Data:       msg,
				At:         now,
				ReceivedAt: now,
			})
			if err != nil {
				t.Fatalf("CreateTaskLog: %v", err)
			}
		}

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/logs", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskLogsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 2 {
			t.Errorf("expected 2 log items, got %d", len(resp.Items))
		}
		if resp.Items[0].Data != "line one" {
			t.Errorf("items[0].data = %q, want %q", resp.Items[0].Data, "line one")
		}
	})

	t.Run("after_nats_seq returns the cursor to advance to", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		ctx := t.Context()
		_, tk, attempt := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})

		now := time.Now()
		for _, seq := range []int64{5, 9, 12} {
			if _, err := st.CreateTaskLog(ctx, store.TaskLog{
				ID:         uuid.NewString(),
				TaskID:     tk.ID,
				AttemptID:  attempt.ID,
				SeqNum:     seq,
				NATSSeq:    seq,
				Stream:     store.LogStreamStdout,
				Data:       "x",
				At:         now,
				ReceivedAt: now,
			}); err != nil {
				t.Fatalf("CreateTaskLog: %v", err)
			}
		}

		// A page with chunks reports the highest nats_seq it returned, so the
		// next poll (after_nats_seq=12) fetches only newer chunks. Echoing the
		// request instead would leave the cursor stuck at 0.
		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/logs", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var resp taskLogsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.AfterNATSSeq != 12 {
			t.Errorf("after_nats_seq = %d, want 12 (highest returned nats_seq)", resp.AfterNATSSeq)
		}

		// An empty page leaves the cursor where the caller asked, so a poller
		// holds its position instead of rewinding.
		req = newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/logs?after_nats_seq=12", nil)
		rr = httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 0 {
			t.Fatalf("expected empty page after cursor, got %d items", len(resp.Items))
		}
		if resp.AfterNATSSeq != 12 {
			t.Errorf("empty-page after_nats_seq = %d, want 12 (echo request)", resp.AfterNATSSeq)
		}
	})
}

func TestGetTaskLogs_Last(t *testing.T) {
	seed := func(t *testing.T, withAttempt bool) (http.Handler, string) {
		t.Helper()
		st := fake.New()
		r := newTaskRouter(st)
		if !withAttempt {
			_, tk, _ := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusReady})
			return r, tk.ID
		}
		_, tk, attempt := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})
		now := time.Now()
		for _, seq := range []int64{5, 9, 12, 20} {
			if _, err := st.CreateTaskLog(t.Context(), store.TaskLog{
				ID: uuid.NewString(), TaskID: tk.ID, AttemptID: attempt.ID, SeqNum: seq, NATSSeq: seq,
				Stream: store.LogStreamStdout, Data: "x", At: now, ReceivedAt: now,
			}); err != nil {
				t.Fatalf("CreateTaskLog: %v", err)
			}
		}
		return r, tk.ID
	}

	t.Run("returns the last chunks ascending", func(t *testing.T) {
		r, id := seed(t, true)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/tasks/"+id+"/logs?last=2&after_nats_seq=99&limit=1", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
		}
		var resp taskLogsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Items) != 2 || resp.Items[0].NATSSeq != 12 || resp.Items[1].NATSSeq != 20 || resp.AfterNATSSeq != 20 {
			t.Fatalf("resp = %+v, want chunks 12,20 and after_nats_seq 20", resp)
		}
	})

	t.Run("no attempt yet is empty", func(t *testing.T) {
		r, id := seed(t, false)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/tasks/"+id+"/logs?last=5", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
		}
		var resp taskLogsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Items) != 0 {
			t.Fatalf("items = %+v, want none", resp.Items)
		}
	})

	for _, q := range []string{"last=0", "last=1001", "last=-1", "last=x", "last=", "last=2&tail=true"} {
		t.Run("rejects "+q, func(t *testing.T) {
			r, id := seed(t, true)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/tasks/"+id+"/logs?"+q, nil))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", rr.Code, rr.Body)
			}
		})
	}
}

// ── GET /api/v1/tasks/{id}/attempts ───────────────────────────────────────────

func TestGetTaskAttempts(t *testing.T) {
	t.Run("returns attempts ordered by attempt number", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		ctx := t.Context()
		_, tk, attempt1 := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})

		// Attempt 1: failed with a message and exit code, then requeued for a
		// retry — what the scheduler does with a genuine failure.
		failedAt := time.Now()
		exitCode := 1
		if _, err := st.RecordTaskFailure(ctx, attempt1.ID, tk.ID, &exitCode, "",
			"worker not configured for staging", false, store.ExclusionPolicy{}, failedAt); err != nil {
			t.Fatalf("RecordTaskFailure: %v", err)
		}
		if requeued, err := st.RequeueTaskForRetry(ctx, tk.ID, attempt1.ID, failedAt, time.Time{}, failedAt); err != nil || !requeued {
			t.Fatalf("RequeueTaskForRetry: requeued=%v err=%v", requeued, err)
		}

		// Attempt 2: leased by another worker and still running, no exit code
		// or end time.
		storetest.Running(t, st, store.LeaseRequest{TaskID: tk.ID, WorkerID: "worker-2"})

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/attempts", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 2 {
			t.Fatalf("want 2 attempts, got %d", len(resp.Items))
		}
		if resp.Items[0]["attempt_number"] != float64(1) ||
			resp.Items[0]["message"] != "worker not configured for staging" ||
			resp.Items[0]["exit_code"] != float64(1) ||
			resp.Items[0]["status"] != "failed" {
			t.Fatalf("attempt 1 wrong: %v", resp.Items[0])
		}
		if resp.Items[1]["attempt_number"] != float64(2) ||
			resp.Items[1]["status"] != "running" {
			t.Fatalf("attempt 2 wrong: %v", resp.Items[1])
		}
		if _, ok := resp.Items[1]["exit_code"]; ok {
			t.Errorf("attempt 2 exit_code should be omitted while running, got %v", resp.Items[1]["exit_code"])
		}
		if _, ok := resp.Items[1]["ended_at"]; ok {
			t.Errorf("attempt 2 ended_at should be omitted while running, got %v", resp.Items[1]["ended_at"])
		}
		if _, ok := resp.Items[0]["session_id"]; ok {
			t.Errorf("session_id should be omitted from the wire, got %v", resp.Items[0]["session_id"])
		}
		if _, ok := resp.Items[0]["created_at"]; ok {
			t.Errorf("created_at should be omitted from the wire, got %v", resp.Items[0]["created_at"])
		}
	})

	t.Run("unknown task id returns 404", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		req := newReq(t, http.MethodGet, "/api/v1/tasks/ghost/attempts", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})

	t.Run("task with no attempts returns empty items", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusReady)

		req := newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/attempts", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp taskAttemptsResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Items == nil || len(resp.Items) != 0 {
			t.Fatalf("expected empty items, got %v", resp.Items)
		}
	})
}

// ── POST /api/v1/tasks/{id}/retry ─────────────────────────────────────────────

func TestRetryTask(t *testing.T) {
	t.Run("failed task is revived via scheduler", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusFailed)

		req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp retryResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "ready" && resp.Status != "pending" {
			t.Errorf("status = %q, want ready or pending", resp.Status)
		}
		if resp.TaskID != tk.ID {
			t.Errorf("task_id = %q, want %q", resp.TaskID, tk.ID)
		}
	})

	t.Run("canceled task is reset to ready", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusCanceled)

		req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d — body: %s", rr.Code, rr.Body)
		}
	})

	t.Run("running task returns 409", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusRunning)

		req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 for running task, got %d", rr.Code)
		}
	})

	t.Run("succeeded task returns 409", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		_, tk := seedTask(t, st, store.TaskStatusSucceeded)

		req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 for succeeded task, got %d", rr.Code)
		}
	})

	t.Run("retry under a live step returns ready status", func(t *testing.T) {
		// seedTask's step is running (a live status), so RetryTasks
		// revives the task ready: nothing would release it from pending there.
		st := fake.New()
		sched := &fakeTaskCanceler{retryStore: st, retryStatus: store.TaskStatusPending}
		r := newTaskRouterCanceler(st, sched)
		_, tk := seedTask(t, st, store.TaskStatusFailed)

		req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp retryResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "ready" {
			t.Errorf("status = %q, want ready", resp.Status)
		}
	})

	t.Run("retry with unsatisfied deps returns pending status", func(t *testing.T) {
		st := fake.New()
		sched := &fakeTaskCanceler{retryStore: st, retryStatus: store.TaskStatusPending}
		r := newTaskRouterCanceler(st, sched)
		// The failed task's step failed with it. RetryTasks resets that step to
		// pending and, because the step is then not live, revives the task
		// pending too, for ResolveDependencies to gate.
		_, tk, _ := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusFailed, stepStatus: store.StepStatusFailed})

		req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)

		if rr.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %d — body: %s", rr.Code, rr.Body)
		}
		var resp retryResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Status != "pending" {
			t.Errorf("status = %q, want pending", resp.Status)
		}
		if resp.TaskID != tk.ID {
			t.Errorf("task_id = %q, want %q", resp.TaskID, tk.ID)
		}
	})

	t.Run("unknown task id returns 404", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouter(st)
		req := newReq(t, http.MethodPost, "/api/v1/tasks/ghost/retry", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})
}

// ── POST /api/v1/tasks/{id}/cancel ────────────────────────────────────────────

func TestCancelTask(t *testing.T) {
	cancelable := []store.TaskStatus{
		store.TaskStatusPending,
		store.TaskStatusReady,
		store.TaskStatusAssigned,
		store.TaskStatusRunning,
	}
	for _, status := range cancelable {
		t.Run("non-terminal "+string(status)+" → 202", func(t *testing.T) {
			st := fake.New()
			sched := &fakeTaskCanceler{}
			r := newTaskRouterCanceler(st, sched)
			_, tk := seedTask(t, st, status)

			req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/cancel", nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			if rr.Code != http.StatusAccepted {
				t.Fatalf("expected 202, got %d — body: %s", rr.Code, rr.Body)
			}
			var resp cancelResponse
			if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Status != "canceled" {
				t.Errorf("status = %q, want canceled", resp.Status)
			}
			if resp.TaskID != tk.ID {
				t.Errorf("task_id = %q, want %q", resp.TaskID, tk.ID)
			}
			if len(sched.canceledTasks) != 1 || sched.canceledTasks[0] != tk.ID {
				t.Errorf("CancelTask calls = %v, want [%s]", sched.canceledTasks, tk.ID)
			}
		})
	}

	terminal := []store.TaskStatus{
		store.TaskStatusSucceeded,
		store.TaskStatusFailed,
		store.TaskStatusCanceled,
	}
	for _, status := range terminal {
		t.Run("terminal "+string(status)+" → 409", func(t *testing.T) {
			st := fake.New()
			sched := &fakeTaskCanceler{}
			r := newTaskRouterCanceler(st, sched)
			_, tk := seedTask(t, st, status)

			req := newReq(t, http.MethodPost, "/api/v1/tasks/"+tk.ID+"/cancel", nil)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			if rr.Code != http.StatusConflict {
				t.Fatalf("expected 409 for %s, got %d", status, rr.Code)
			}
			if len(sched.canceledTasks) != 0 {
				t.Errorf("CancelTask should not be called for terminal task, got %v", sched.canceledTasks)
			}
		})
	}

	t.Run("unknown task → 404", func(t *testing.T) {
		st := fake.New()
		r := newTaskRouterCanceler(st, &fakeTaskCanceler{})
		req := newReq(t, http.MethodPost, "/api/v1/tasks/ghost/cancel", nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rr.Code)
		}
	})
}

// ── progress ──────────────────────────────────────────────────────────────────

// recordProgress records a progress snapshot on the task's latest attempt.
func recordProgress(t *testing.T, st store.Store, taskID string, pct int, text string, at time.Time) {
	t.Helper()
	a, err := st.LatestTaskAttempt(t.Context(), taskID)
	if err != nil {
		t.Fatalf("LatestTaskAttempt: %v", err)
	}
	out, _, err := st.RecordAttemptProgress(t.Context(), store.AttemptProgress{
		AttemptID: a.ID, TaskID: taskID, Progress: &pct, StatusText: text, At: at,
	})
	if err != nil || out != store.ProgressRecorded {
		t.Fatalf("RecordAttemptProgress = (%v, %v)", out, err)
	}
}

func TestListJobTasks_IncludesProgress(t *testing.T) {
	st := fake.New()
	r := newTaskRouter(st)
	job, tasks := seedJobTasks(t, st, store.JobStatusRunning,
		store.Task{Name: "a", Status: store.TaskStatusRunning},
		store.Task{Name: "b", Status: store.TaskStatusReady})
	t0 := time.Now().UTC().Truncate(time.Millisecond)
	recordProgress(t, st, tasks[0].ID, 42, "frame 3", t0)

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/jobs/"+job.ID+"/tasks?sort_by=name&sort_dir=asc", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || len(resp.Items) != 2 {
		t.Fatalf("decode: %v items=%d", err, len(resp.Items))
	}
	first, second := resp.Items[0], resp.Items[1]
	if first["progress"] != float64(42) || first["status_text"] != "frame 3" {
		t.Fatalf("first = %v", first)
	}
	atStr := fmt.Sprint(first["progress_at"])
	at, err := time.Parse(time.RFC3339Nano, atStr)
	if err != nil || !at.Equal(t0) {
		t.Fatalf("progress_at = %v (%v), want %v", first["progress_at"], err, t0)
	}
	for _, k := range []string{"progress", "status_text", "progress_at"} {
		if _, ok := second[k]; ok {
			t.Errorf("ready task has key %q: %v", k, second)
		}
	}
}

func TestGetTask_IncludesProgress(t *testing.T) {
	st := fake.New()
	r := newTaskRouter(st)
	_, tk, _ := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})
	t0 := time.Now().UTC().Truncate(time.Millisecond)
	recordProgress(t, st, tk.ID, 42, "frame 3", t0)

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["progress"] != float64(42) || got["status_text"] != "frame 3" || got["progress_at"] == nil {
		t.Fatalf("got %v", got)
	}
}

// failWithProgress records progress on a leased task's attempt, fails the
// attempt, and (when requeue is set) returns the task to ready.
func failWithProgress(t *testing.T, st *fake.Store, task store.Task, a store.TaskAttempt, requeue bool) {
	t.Helper()
	now := time.Now().UTC()
	recordProgress(t, st, task.ID, 77, "frame 40", now)
	if !requeue {
		if _, err := st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{
			AttemptID: a.ID, TaskID: task.ID, TaskStatus: store.TaskStatusFailed,
			AttemptStatus: store.AttemptStatusFailed, Message: "boom", EndedAt: now,
		}); err != nil {
			t.Fatalf("CompleteTaskAttempt: %v", err)
		}
		return
	}
	if _, err := st.RecordTaskFailure(t.Context(), a.ID, task.ID, nil, "", "boom", false, store.ExclusionPolicy{}, now); err != nil {
		t.Fatalf("RecordTaskFailure: %v", err)
	}
	if ok, err := st.RequeueTaskForRetry(t.Context(), task.ID, a.ID, now.Add(-time.Minute), time.Time{}, now); err != nil || !ok {
		t.Fatalf("RequeueTaskForRetry = (%v, %v)", ok, err)
	}
}

func TestTaskProgress_NotShownForRequeuedTask(t *testing.T) {
	st := fake.New()
	r := newTaskRouter(st)
	job, tk, a := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})
	failWithProgress(t, st, tk, a, true)

	for _, path := range []string{"/api/v1/tasks/" + tk.ID, "/api/v1/jobs/" + job.ID + "/tasks"} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, rr.Code, rr.Body)
		}
		var got map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if items, ok := got["items"].([]any); ok {
			first, isMap := items[0].(map[string]any)
			if !isMap {
				t.Fatalf("%s: item is %T", path, items[0])
			}
			got = first
		}
		if got["status"] != "ready" {
			t.Fatalf("%s: status = %v, want ready", path, got["status"])
		}
		for _, k := range []string{"progress", "status_text", "progress_at"} {
			if _, ok := got[k]; ok {
				t.Errorf("%s: requeued task has key %q: %v", path, k, got)
			}
		}
	}
}

func TestTaskProgress_KeptForFailedTask(t *testing.T) {
	st := fake.New()
	r := newTaskRouter(st)
	job, tk, a := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})
	failWithProgress(t, st, tk, a, false)

	for _, path := range []string{"/api/v1/tasks/" + tk.ID, "/api/v1/jobs/" + job.ID + "/tasks"} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, path, nil))
		var got map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if items, ok := got["items"].([]any); ok {
			first, isMap := items[0].(map[string]any)
			if !isMap {
				t.Fatalf("%s: item is %T", path, items[0])
			}
			got = first
		}
		if got["status"] != "failed" || got["progress"] != float64(77) || got["status_text"] != "frame 40" {
			t.Errorf("%s: got %v", path, got)
		}
	}
}

func TestGetTaskAttempts_IncludesProgress(t *testing.T) {
	st := fake.New()
	r := newTaskRouter(st)
	_, tk, _ := seedTaskWith(t, st, seedTaskSpec{status: store.TaskStatusRunning})
	recordProgress(t, st, tk.ID, 42, "frame 3", time.Now().UTC())

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/tasks/"+tk.ID+"/attempts", nil))
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || len(resp.Items) != 1 {
		t.Fatalf("decode: %v body=%s", err, rr.Body)
	}
	it := resp.Items[0]
	if it["progress"] != float64(42) || it["status_text"] != "frame 3" || it["progress_at"] == nil {
		t.Fatalf("attempt = %v", it)
	}
}
