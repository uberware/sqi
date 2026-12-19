// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
)

type fakeRetrier struct {
	called bool
	id     string
	opts   scheduler.WorkerRetryOptions
	ctx    context.Context //nolint:containedctx // records the context the handler passed
	result scheduler.WorkerRetryResult
	err    error
}

func (f *fakeRetrier) RetryWorkerFailures(ctx context.Context, id string, opts scheduler.WorkerRetryOptions) (scheduler.WorkerRetryResult, error) {
	f.called, f.id, f.opts, f.ctx = true, id, opts, ctx
	return f.result, f.err
}

func TestRetryFailedTasks(t *testing.T) {
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	body := func(s time.Time, dry bool) string {
		b, err := json.Marshal(map[string]any{"since": s, "dry_run": dry})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	scoped := auth.Principal{Username: "alice", Roles: []string{"user"}}

	tests := []struct {
		name      string
		body      string
		principal *auth.Principal
		fake      *fakeRetrier
		nilRetry  bool
		wantCode  int
		wantMsg   string
		wantCall  bool
		check     func(t *testing.T, f *fakeRetrier, rec *httptest.ResponseRecorder)
	}{
		{
			name: "ok", body: body(since, false), wantCode: 200, wantCall: true,
			fake: &fakeRetrier{result: scheduler.WorkerRetryResult{
				Tasks: 3, Jobs: 2, ResumedJobs: 1,
				Skipped: []scheduler.SkippedJob{{ID: "j9", Reason: "no access"}},
			}},
			check: func(t *testing.T, f *fakeRetrier, rec *httptest.ResponseRecorder) {
				t.Helper()
				if f.id != "w1" || !f.opts.Since.Equal(since) || f.opts.DryRun || f.opts.Caller != "anonymous" {
					t.Fatalf("opts = %+v id=%q", f.opts, f.id)
				}
				want := `{"tasks":3,"jobs":2,"resumed_jobs":1,"skipped_jobs":[{"id":"j9","reason":"no access"}],"failed_jobs":[]}`
				if got := strings.TrimSpace(rec.Body.String()); got != want {
					t.Fatalf("body = %s, want %s", got, want)
				}
			},
		},
		{
			name: "empty skipped is an array", body: body(since, false), wantCode: 200, wantCall: true,
			fake: &fakeRetrier{},
			check: func(t *testing.T, _ *fakeRetrier, rec *httptest.ResponseRecorder) {
				t.Helper()
				if !strings.Contains(rec.Body.String(), `"skipped_jobs":[]`) || !strings.Contains(rec.Body.String(), `"failed_jobs":[]`) {
					t.Fatalf("body = %s", rec.Body.String())
				}
			},
		},
		{
			name: "dry run", body: body(since, true), wantCode: 200, wantCall: true, fake: &fakeRetrier{},
			check: func(t *testing.T, f *fakeRetrier, _ *httptest.ResponseRecorder) {
				t.Helper()
				if !f.opts.DryRun {
					t.Fatal("DryRun not passed")
				}
			},
		},
		{name: "missing since", body: `{}`, wantCode: 400, wantMsg: "since is required (RFC 3339)", fake: &fakeRetrier{}},
		{name: "future since", body: body(time.Now().Add(time.Hour), false), wantCode: 400, wantMsg: "since must not be in the future", fake: &fakeRetrier{}},
		{name: "bad json", body: `{`, wantCode: 400, fake: &fakeRetrier{}},
		{name: "unknown field", body: `{"since":"2026-01-01T00:00:00Z","dryrun":true}`, wantCode: 400, fake: &fakeRetrier{}},
		{name: "unparsable since", body: `{"since":"yesterday"}`, wantCode: 400, wantMsg: "since is required (RFC 3339)", fake: &fakeRetrier{}},
		{
			name: "unknown worker", body: body(since, false), wantCode: 404, wantMsg: "worker not found", wantCall: true,
			fake: &fakeRetrier{err: store.ErrNotFound},
		},
		{
			name: "partial failure reports what was done", body: body(since, false), wantCode: 200, wantCall: true,
			fake: &fakeRetrier{result: scheduler.WorkerRetryResult{Tasks: 1, Jobs: 1, FailedJobs: []string{"j2", "j5"}}},
			check: func(t *testing.T, _ *fakeRetrier, rec *httptest.ResponseRecorder) {
				t.Helper()
				want := `{"tasks":1,"jobs":1,"resumed_jobs":0,"skipped_jobs":[],"failed_jobs":["j2","j5"]}`
				if got := strings.TrimSpace(rec.Body.String()); got != want {
					t.Fatalf("body = %s, want %s", got, want)
				}
			},
		},
		{
			name: "failure before any job", body: body(since, false), wantCode: 500, wantMsg: "failed to retry the worker's tasks", wantCall: true,
			fake: &fakeRetrier{err: context.DeadlineExceeded},
		},
		{name: "no scheduler", body: body(since, false), nilRetry: true, wantCode: 503, wantMsg: "scheduler unavailable", fake: &fakeRetrier{}},
		{
			name: "scoped caller", body: body(since, false), principal: &scoped, wantCode: 200, wantCall: true, fake: &fakeRetrier{},
			check: func(t *testing.T, f *fakeRetrier, _ *httptest.ResponseRecorder) {
				t.Helper()
				if f.opts.Allow == nil {
					t.Fatal("Allow is nil for a scoped caller")
				}
				if f.opts.Caller != "alice" {
					t.Fatalf("caller = %q", f.opts.Caller)
				}
				if !f.opts.Allow(store.Job{Owner: "Alice"}) || f.opts.Allow(store.Job{Owner: "bob"}) || f.opts.Allow(store.Job{}) {
					t.Fatal("Allow does not follow ownership")
				}
			},
		},
		{
			name: "caller without jobs.write", body: body(since, false),
			principal: &auth.Principal{Username: "viewer", Roles: []string{"viewer"}},
			wantCode:  200, wantCall: true, fake: &fakeRetrier{},
			check: func(t *testing.T, f *fakeRetrier, _ *httptest.ResponseRecorder) {
				t.Helper()
				if f.opts.Allow == nil {
					t.Fatal("Allow is nil for a caller without jobs.write")
				}
				if f.opts.Allow(store.Job{Owner: "viewer"}) {
					t.Fatal("Allow admits a job for a caller without jobs.write")
				}
			},
		},
		{
			name: "unscoped caller", body: body(since, false), principal: &auth.Principal{Username: "ops", Superuser: true},
			wantCode: 200, wantCall: true, fake: &fakeRetrier{},
			check: func(t *testing.T, f *fakeRetrier, _ *httptest.ResponseRecorder) {
				t.Helper()
				if f.opts.Allow != nil {
					t.Fatal("Allow set for an unscoped caller")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newWorkerHandler(nil, nil, nil, nil, nil, openjd.ExprLimits{}, newTestLogger())
			if !tc.nilRetry {
				h.retrier = tc.fake
			}
			r := chi.NewRouter()
			r.Post("/api/v1/workers/{id}/retry-failed-tasks", h.retryFailedTasks)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/workers/w1/retry-failed-tasks", strings.NewReader(tc.body))
			if tc.principal != nil {
				req = req.WithContext(auth.NewContext(req.Context(), *tc.principal))
			} else {
				req = req.WithContext(auth.NewContext(req.Context(), auth.Principal{Superuser: true}))
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
			}
			if tc.wantMsg != "" && !strings.Contains(rec.Body.String(), tc.wantMsg) {
				t.Fatalf("body = %s, want %q", rec.Body.String(), tc.wantMsg)
			}
			if tc.fake.called != tc.wantCall {
				t.Fatalf("called = %v, want %v", tc.fake.called, tc.wantCall)
			}
			if tc.check != nil {
				tc.check(t, tc.fake, rec)
			}
		})
	}
}

func TestRetryFailedTasks_ClientDisconnect(t *testing.T) {
	for _, dry := range []bool{false, true} {
		f := &fakeRetrier{}
		h := newWorkerHandler(nil, nil, nil, nil, nil, openjd.ExprLimits{}, newTestLogger())
		h.retrier = f
		r := chi.NewRouter()
		r.Post("/api/v1/workers/{id}/retry-failed-tasks", h.retryFailedTasks)
		ctx, cancel := context.WithCancel(auth.NewContext(context.Background(), auth.Principal{Superuser: true}))
		cancel()
		b, err := json.Marshal(map[string]any{"since": time.Now().Add(-time.Hour).UTC(), "dry_run": dry})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/workers/w1/retry-failed-tasks", strings.NewReader(string(b)))
		r.ServeHTTP(httptest.NewRecorder(), req)
		if !f.called {
			t.Fatalf("dry=%v: retrier not called", dry)
		}
		if got := f.ctx.Err() == nil; got == dry {
			t.Errorf("dry=%v: context live = %v; a real run must outlive the client and a dry run must not", dry, got)
		}
	}
}
