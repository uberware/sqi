// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/health"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

// newNilSchedulerServer serves a router built by NewRouter with no scheduler
// wired, which [Deps] documents as allowed.
func newNilSchedulerServer(t *testing.T, st store.Store) *httptest.Server {
	t.Helper()
	r := NewRouter(
		Config{DisableRateLimit: true},
		Deps{Store: st, Submitter: openjd.NewSubmitter(st), Auth: auth.Anonymous(), CookieName: "sqi_session"},
		newTestLogger(), metrics.New(), health.NewRegistry(),
	)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

// TestNilScheduler_RoutesAnswerWithoutPanicking drives every job and task
// route that calls the scheduler through a router with none wired. A route
// that needs the scheduler to do its work answers 503 and changes nothing; a
// route that only calls it to act sooner (a queue wake, reconciling a resumed
// or dependent job) does its work and skips the call.
func TestNilScheduler_RoutesAnswerWithoutPanicking(t *testing.T) {
	tests := []struct {
		name string
		// seed returns the request path, with the IDs it seeded substituted.
		seed       func(t *testing.T, st store.Store) (path string, jobID string)
		method     string
		body       any
		wantStatus int
		// wantJob, when set, is the job status the response body and the
		// store must both report.
		wantJob store.JobStatus
		// check runs after the request against the store.
		check func(t *testing.T, st store.Store, jobID string)
	}{
		{
			name: "resume skips the reconcile and the queue wake and reports pending",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, _ := seedJobTasks(t, st, store.JobStatusPaused, store.Task{Status: store.TaskStatusReady})
				return "/api/v1/jobs/" + job.ID, job.ID
			},
			method:     http.MethodPatch,
			body:       map[string]string{"action": "resume"},
			wantStatus: http.StatusOK,
			wantJob:    store.JobStatusPending,
		},
		{
			name: "resume of a job holding its dependencies reports blocked",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job := seedPausedHeldJob(t, st)
				return "/api/v1/jobs/" + job.ID, job.ID
			},
			method:     http.MethodPatch,
			body:       map[string]string{"action": "resume"},
			wantStatus: http.StatusOK,
			wantJob:    store.JobStatusBlocked,
		},
		{
			name: "cancel job answers 503 and leaves the job",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, _ := seedJobTasks(t, st, store.JobStatusPending, store.Task{Status: store.TaskStatusReady})
				return "/api/v1/jobs/" + job.ID + "/cancel", job.ID
			},
			method:     http.MethodPost,
			wantStatus: http.StatusServiceUnavailable,
			check:      wantJobStatus(store.JobStatusPending),
		},
		{
			name: "retry job answers 503",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, _ := seedJobTasks(t, st, store.JobStatusFailed, store.Task{Status: store.TaskStatusFailed})
				return "/api/v1/jobs/" + job.ID + "/retry", job.ID
			},
			method:     http.MethodPost,
			wantStatus: http.StatusServiceUnavailable,
			check:      wantJobStatus(store.JobStatusFailed),
		},
		{
			name: "delete of a terminal job skips the dependent reconcile",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, _ := seedJobTasks(t, st, store.JobStatusCanceled, store.Task{Status: store.TaskStatusCanceled})
				return "/api/v1/jobs/" + job.ID, job.ID
			},
			method:     http.MethodDelete,
			wantStatus: http.StatusNoContent,
			check: func(t *testing.T, st store.Store, jobID string) {
				t.Helper()
				if _, err := st.GetJob(t.Context(), jobID); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("GetJob after delete: err = %v, want ErrNotFound", err)
				}
			},
		},
		{
			name: "delete of an active job answers 503 and keeps the job",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, _ := seedJobTasks(t, st, store.JobStatusPending, store.Task{Status: store.TaskStatusReady})
				return "/api/v1/jobs/" + job.ID, job.ID
			},
			method:     http.MethodDelete,
			wantStatus: http.StatusServiceUnavailable,
			check:      wantJobStatus(store.JobStatusPending),
		},
		{
			name: "retry task answers 503",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, tasks := seedJobTasks(t, st, store.JobStatusFailed, store.Task{Status: store.TaskStatusFailed})
				return "/api/v1/tasks/" + tasks[0].ID + "/retry", job.ID
			},
			method:     http.MethodPost,
			wantStatus: http.StatusServiceUnavailable,
			check:      wantJobStatus(store.JobStatusFailed),
		},
		{
			name: "cancel task answers 503",
			seed: func(t *testing.T, st store.Store) (string, string) {
				job, tasks := seedJobTasks(t, st, store.JobStatusPending, store.Task{Status: store.TaskStatusReady})
				return "/api/v1/tasks/" + tasks[0].ID + "/cancel", job.ID
			},
			method:     http.MethodPost,
			wantStatus: http.StatusServiceUnavailable,
			check:      wantJobStatus(store.JobStatusPending),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			srv := newNilSchedulerServer(t, st)
			path, jobID := tc.seed(t, st)

			resp := doRequest(t, tc.method, srv.URL+path, tc.body, nil)
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("%s %s: status = %d, want %d", tc.method, path, resp.StatusCode, tc.wantStatus)
			}
			if tc.wantJob != "" {
				var body jobResponse
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if body.Status != string(tc.wantJob) {
					t.Errorf("response job status = %q, want %q", body.Status, tc.wantJob)
				}
				wantJobStatus(tc.wantJob)(t, st, jobID)
			}
			if tc.check != nil {
				tc.check(t, st, jobID)
			}
		})
	}
}

// TestNilScheduler_SubmitSkipsQueueWake checks that a submission succeeds
// with no scheduler wired: the queue wake that follows it is skipped.
func TestNilScheduler_SubmitSkipsQueueWake(t *testing.T) {
	st := fake.New()
	seedFarmQueue(t, st)
	srv := newNilSchedulerServer(t, st)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+"/api/v1/jobs?farm_id=farm-1&queue_id=queue-1", strings.NewReader(minimalOpenJDJSON("NilSched")))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit: status = %d, want %d", resp.StatusCode, http.StatusCreated)
	}
}

// seedPausedHeldJob submits a paused job that still holds its dependency on a
// pending upstream, which resumes to blocked.
func seedPausedHeldJob(t *testing.T, st store.Store) store.Job {
	t.Helper()
	upstream, _ := seedJobTasks(t, st, store.JobStatusPending, store.Task{Status: store.TaskStatusReady})
	id := uuid.NewString()
	step := store.Step{ID: uuid.NewString(), JobID: id, Name: "Step1", Status: store.StepStatusPending}
	return storetest.Submit(t, st, store.JobSubmission{
		Job: store.Job{
			ID: id, FarmID: upstream.FarmID, QueueID: upstream.QueueID, Name: "held", Owner: "alice",
			Priority: 50, Status: store.JobStatusPaused, DependencyHold: true, TemplateFormat: store.TemplateFormatJSON,
		},
		DependsOn: []string{upstream.ID},
		Steps:     []store.Step{step},
		Tasks:     []store.Task{{ID: uuid.NewString(), JobID: id, StepID: step.ID, Name: "t", Status: store.TaskStatusPending}},
	}).Job
}

// wantJobStatus returns a check that the job still has status want.
func wantJobStatus(want store.JobStatus) func(t *testing.T, st store.Store, jobID string) {
	return func(t *testing.T, st store.Store, jobID string) {
		t.Helper()
		job, err := st.GetJob(t.Context(), jobID)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if job.Status != want {
			t.Errorf("job status = %q, want %q (a refused request must change nothing)", job.Status, want)
		}
	}
}
