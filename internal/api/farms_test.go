// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Unit tests for farm REST handlers.
//
// Coverage targets:
//   POST   /api/v1/farms      — invalid JSON, missing name, conflict, store error
//   GET    /api/v1/farms      — success
//   GET    /api/v1/farms/{id} — not found
//   PUT    /api/v1/farms/{id} — invalid JSON, missing name, not found, conflict
//   DELETE /api/v1/farms/{id} — not found, success

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

func newFarmRouter(st store.Store) chi.Router {
	h := newFarmHandler(st, newTestLogger())
	r := chi.NewRouter()
	r.Post("/api/v1/farms", h.createFarm)
	r.Get("/api/v1/farms", h.listFarms)
	r.Get("/api/v1/farms/{id}", h.getFarm)
	r.Put("/api/v1/farms/{id}", h.updateFarm)
	r.Delete("/api/v1/farms/{id}", h.deleteFarm)
	return r
}

func seedFarm(t *testing.T, st *fake.Store) store.Farm {
	t.Helper()
	now := time.Now()
	f := store.Farm{ID: uuid.NewString(), Name: "farm-" + uuid.NewString(), CreatedAt: now, UpdatedAt: now}
	created, err := st.CreateFarm(t.Context(), f)
	if err != nil {
		t.Fatalf("seedFarm: %v", err)
	}
	return created
}

// ── createFarm ────────────────────────────────────────────────────────────────

func TestCreateFarm_InvalidJSON(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPost, "/api/v1/farms", badJSON())
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

func TestCreateFarm_MissingName(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, map[string]any{}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

func TestCreateFarm_Conflict(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, map[string]any{
		"name": farm.Name, // duplicate
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d", rr.Code)
	}
}

func TestCreateFarm_Success(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, map[string]any{
		"name": "brand-new-farm",
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestCreateFarm_PersistsRetryPolicy verifies that max_attempts,
// retry_delay_seconds, and failure_limit are threaded through to the
// persisted farm and echoed in the create response.
func TestCreateFarm_PersistsRetryPolicy(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, map[string]any{
		"name":                "retry-policy-farm",
		"max_attempts":        4,
		"retry_delay_seconds": 15,
		"failure_limit":       10,
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["max_attempts"] != float64(4) {
		t.Errorf("max_attempts = %v, want 4", resp["max_attempts"])
	}
	if resp["retry_delay_seconds"] != float64(15) {
		t.Errorf("retry_delay_seconds = %v, want 15", resp["retry_delay_seconds"])
	}
	if resp["failure_limit"] != float64(10) {
		t.Errorf("failure_limit = %v, want 10", resp["failure_limit"])
	}

	id, ok := resp["id"].(string)
	if !ok {
		t.Fatalf("id not a string: %v", resp["id"])
	}
	stored, err := st.GetFarm(t.Context(), id)
	if err != nil {
		t.Fatalf("GetFarm: %v", err)
	}
	if stored.MaxAttempts == nil || *stored.MaxAttempts != 4 {
		t.Errorf("stored max_attempts = %v, want 4", stored.MaxAttempts)
	}
	if stored.RetryDelaySeconds == nil || *stored.RetryDelaySeconds != 15 {
		t.Errorf("stored retry_delay_seconds = %v, want 15", stored.RetryDelaySeconds)
	}
	if stored.FailureLimit == nil || *stored.FailureLimit != 10 {
		t.Errorf("stored failure_limit = %v, want 10", stored.FailureLimit)
	}
}

// TestUpdateFarm_PersistsRetryPolicy verifies that PUT updates the retry
// policy overrides and echoes them in the response.
func TestUpdateFarm_PersistsRetryPolicy(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPut, "/api/v1/farms/"+farm.ID, jsonBody(t, map[string]any{
		"name":                farm.Name,
		"max_attempts":        7,
		"retry_delay_seconds": 30,
		"failure_limit":       40,
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["max_attempts"] != float64(7) {
		t.Errorf("max_attempts = %v, want 7", resp["max_attempts"])
	}
	if resp["retry_delay_seconds"] != float64(30) {
		t.Errorf("retry_delay_seconds = %v, want 30", resp["retry_delay_seconds"])
	}
	if resp["failure_limit"] != float64(40) {
		t.Errorf("failure_limit = %v, want 40", resp["failure_limit"])
	}

	stored, err := st.GetFarm(t.Context(), farm.ID)
	if err != nil {
		t.Fatalf("GetFarm: %v", err)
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
}

// ── listFarms ─────────────────────────────────────────────────────────────────

func TestListFarms_Success(t *testing.T) {
	st := fake.New()
	defer st.Close()
	seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodGet, "/api/v1/farms", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
}

// ── getFarm ───────────────────────────────────────────────────────────────────

func TestGetFarm_NotFound(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodGet, "/api/v1/farms/missing", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rr.Code)
	}
}

func TestGetFarm_Found(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodGet, "/api/v1/farms/"+farm.ID, nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
}

// ── updateFarm ────────────────────────────────────────────────────────────────

func TestUpdateFarm_InvalidJSON(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPut, "/api/v1/farms/"+farm.ID, badJSON())
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

func TestUpdateFarm_MissingName(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPut, "/api/v1/farms/"+farm.ID, jsonBody(t, map[string]any{}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

func TestUpdateFarm_NotFound(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPut, "/api/v1/farms/missing", jsonBody(t, map[string]any{
		"name": "anything",
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rr.Code)
	}
}

func TestUpdateFarm_Conflict(t *testing.T) {
	st := fake.New()
	defer st.Close()
	f1 := seedFarm(t, st)
	f2 := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPut, "/api/v1/farms/"+f1.ID, jsonBody(t, map[string]any{
		"name": f2.Name, // collision
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d", rr.Code)
	}
}

func TestUpdateFarm_Success(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodPut, "/api/v1/farms/"+farm.ID, jsonBody(t, map[string]any{
		"name":                 farm.Name,
		"max_concurrent_tasks": 5,
	}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ── deleteFarm ────────────────────────────────────────────────────────────────

func TestDeleteFarm_NotFound(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	req := newReq(t, http.MethodDelete, "/api/v1/farms/missing", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rr.Code)
	}
}

func TestDeleteFarm_Success(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	r := newFarmRouter(st)

	req := newReq(t, http.MethodDelete, "/api/v1/farms/"+farm.ID, nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("want 204, got %d", rr.Code)
	}
}

func TestDeleteFarm_StillInUse(t *testing.T) {
	st := fake.New()
	defer st.Close()
	farm := seedFarm(t, st)
	if _, err := st.CreateQueue(t.Context(), store.Queue{ID: "q1", FarmID: farm.ID, Name: "q"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	r := newFarmRouter(st)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodDelete, "/api/v1/farms/"+farm.ID, nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestFarmRetryOverrides_Rejected asserts create/update validate the retry
// override bounds at the API boundary (max_attempts >= 1, delay >= 0,
// failure_limit >= 0) instead of storing values the scheduler would clamp.
func TestFarmRetryOverrides_Rejected(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	// One farm to exercise the update path.
	created := mustCreateFarmViaAPI(t, r, "override-bounds-farm")

	tests := []struct {
		name string
		body map[string]any
		want string
	}{
		{"zero max_attempts", map[string]any{"name": "x1", "max_attempts": 0}, "max_attempts must be >= 1"},
		{"negative retry_delay_seconds", map[string]any{"name": "x2", "retry_delay_seconds": -1}, "retry_delay_seconds must be >= 0"},
		{"negative failure_limit", map[string]any{"name": "x3", "failure_limit": -5}, "failure_limit must be >= 0"},
	}
	for _, tt := range tests {
		t.Run("create "+tt.name, func(t *testing.T) {
			req := newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, tt.body))
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400 — body: %s", rr.Code, rr.Body)
			}
			if !strings.Contains(rr.Body.String(), tt.want) {
				t.Errorf("body %q does not contain %q", rr.Body.String(), tt.want)
			}
		})
		t.Run("update "+tt.name, func(t *testing.T) {
			req := newReq(t, http.MethodPut, "/api/v1/farms/"+created, jsonBody(t, tt.body))
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400 — body: %s", rr.Code, rr.Body)
			}
		})
	}
}

// TestFarmWorkerFailurePolicy round-trips the worker-failure overrides
// through create and update and rejects out-of-range values.
func TestFarmWorkerFailurePolicy(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, map[string]any{
		"name": "wf-farm", "worker_failure_limit": 0, "worker_failure_cooldown_seconds": 300,
	})))
	if rr.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["worker_failure_limit"] != float64(0) || resp["worker_failure_cooldown_seconds"] != float64(300) {
		t.Errorf("create response = %v", resp)
	}
	id, ok := resp["id"].(string)
	if !ok {
		t.Fatalf("id not a string: %v", resp["id"])
	}
	stored, err := st.GetFarm(t.Context(), id)
	if err != nil {
		t.Fatalf("GetFarm: %v", err)
	}
	if stored.WorkerFailureLimit == nil || *stored.WorkerFailureLimit != 0 ||
		stored.WorkerFailureCooldownSeconds == nil || *stored.WorkerFailureCooldownSeconds != 300 {
		t.Errorf("stored = %v / %v", stored.WorkerFailureLimit, stored.WorkerFailureCooldownSeconds)
	}

	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, newReq(t, http.MethodPut, "/api/v1/farms/"+id, jsonBody(t, map[string]any{
		"name": "wf-farm", "worker_failure_limit": 3, "worker_failure_cooldown_seconds": 7200,
	})))
	if rr.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rr.Code, rr.Body)
	}
	stored, err = st.GetFarm(t.Context(), id)
	if err != nil {
		t.Fatalf("GetFarm: %v", err)
	}
	if stored.WorkerFailureLimit == nil || *stored.WorkerFailureLimit != 3 ||
		stored.WorkerFailureCooldownSeconds == nil || *stored.WorkerFailureCooldownSeconds != 7200 {
		t.Errorf("updated = %v / %v", stored.WorkerFailureLimit, stored.WorkerFailureCooldownSeconds)
	}

	for _, tt := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"name": "b1", "worker_failure_limit": -1}, "worker_failure_limit must be >= 0 (0 turns exclusion off)"},
		{map[string]any{"name": "b2", "worker_failure_cooldown_seconds": 59}, "worker_failure_cooldown_seconds must be between 60 and 86400"},
		{map[string]any{"name": "b3", "worker_failure_cooldown_seconds": 86401}, "worker_failure_cooldown_seconds must be between 60 and 86400"},
	} {
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			url := "/api/v1/farms"
			if method == http.MethodPut {
				url += "/" + id
			}
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, newReq(t, method, url, jsonBody(t, tt.body)))
			if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), tt.want) {
				t.Errorf("%s %v: code %d body %q, want 400 containing %q", method, tt.body, rr.Code, rr.Body, tt.want)
			}
		}
	}
}

// mustCreateFarmViaAPI creates a farm through the router and returns its id.
func mustCreateFarmViaAPI(t *testing.T, r chi.Router, name string) string {
	t.Helper()
	req := newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, map[string]any{"name": name}))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create farm: %d — %s", rr.Code, rr.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	id, ok := resp["id"].(string)
	if !ok || id == "" {
		t.Fatal("no id in create response")
	}
	return id
}

func TestFarmResponse_FailureAlert(t *testing.T) {
	st := fake.New()
	defer st.Close()
	f := seedFarm(t, st)
	r := newFarmRouter(st)
	at := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

	get := func() map[string]any {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, newReq(t, http.MethodGet, "/api/v1/farms/"+f.ID, nil))
		var m map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return m
	}
	m := get()
	if _, ok := m["failure_alert_reason"]; ok {
		t.Errorf("failure_alert_reason present with no alert: %v", m)
	}
	if _, ok := m["failure_alert_at"]; ok {
		t.Errorf("failure_alert_at present with no alert: %v", m)
	}
	if err := st.SetFarmFailureAlert(t.Context(), f.ID, "farm-wide failures: 4 workers would be disabled (cap 2): a, b", at); err != nil {
		t.Fatalf("SetFarmFailureAlert: %v", err)
	}
	m = get()
	if m["failure_alert_reason"] != "farm-wide failures: 4 workers would be disabled (cap 2): a, b" {
		t.Errorf("failure_alert_reason = %v", m["failure_alert_reason"])
	}
	if m["failure_alert_at"] != "2026-11-28T10:00:00Z" {
		t.Errorf("failure_alert_at = %v", m["failure_alert_at"])
	}
}

// intPtrEq reports whether two optional ints are both nil or hold the same value.
func intPtrEq(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

const stallTimeoutProblem = "stall_timeout_seconds must be 0 (off) or between 60 and 86400"

// TestFarmStallTimeout round-trips stall_timeout_seconds through create and
// update (a PUT replaces it, so an omitted key clears it like the retry
// fields) and rejects out-of-range values on both.
func TestFarmStallTimeout(t *testing.T) {
	st := fake.New()
	defer st.Close()
	r := newFarmRouter(st)

	ptr := func(v int) *int { return &v }
	cases := []struct {
		name string
		body map[string]any
		want *int
	}{
		{"set", map[string]any{"stall_timeout_seconds": 900}, ptr(900)},
		{"off", map[string]any{"stall_timeout_seconds": 0}, ptr(0)},
		{"absent", map[string]any{}, nil},
	}
	for _, tc := range cases {
		t.Run("create "+tc.name, func(t *testing.T) {
			body := map[string]any{"name": "stall-create-" + tc.name}
			maps.Copy(body, tc.body)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, newReq(t, http.MethodPost, "/api/v1/farms", jsonBody(t, body)))
			if rr.Code != http.StatusCreated {
				t.Fatalf("want 201, got %d: %s", rr.Code, rr.Body)
			}
			var resp farmResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !intPtrEq(resp.StallTimeoutSeconds, tc.want) {
				t.Errorf("response stall_timeout_seconds = %v, want %v", resp.StallTimeoutSeconds, tc.want)
			}
			stored, err := st.GetFarm(t.Context(), resp.ID)
			if err != nil {
				t.Fatalf("GetFarm: %v", err)
			}
			if !intPtrEq(stored.StallTimeoutSeconds, tc.want) {
				t.Errorf("stored stall timeout = %v, want %v", stored.StallTimeoutSeconds, tc.want)
			}
		})
	}

	id := mustCreateFarmViaAPI(t, r, "stall-update-farm")
	for _, tc := range cases {
		t.Run("update "+tc.name, func(t *testing.T) {
			body := map[string]any{"name": "stall-update-farm"}
			maps.Copy(body, tc.body)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, newReq(t, http.MethodPut, "/api/v1/farms/"+id, jsonBody(t, body)))
			if rr.Code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body)
			}
			var resp farmResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !intPtrEq(resp.StallTimeoutSeconds, tc.want) {
				t.Errorf("response stall_timeout_seconds = %v, want %v", resp.StallTimeoutSeconds, tc.want)
			}
			stored, err := st.GetFarm(t.Context(), id)
			if err != nil {
				t.Fatalf("GetFarm: %v", err)
			}
			if !intPtrEq(stored.StallTimeoutSeconds, tc.want) {
				t.Errorf("stored stall timeout = %v, want %v", stored.StallTimeoutSeconds, tc.want)
			}
		})
	}

	for _, v := range []int{30, 59, 90000, -1} {
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			url := "/api/v1/farms"
			if method == http.MethodPut {
				url += "/" + id
			}
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, newReq(t, method, url, jsonBody(t, map[string]any{"name": "stall-bad", "stall_timeout_seconds": v})))
			if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), stallTimeoutProblem) {
				t.Errorf("%s stall_timeout_seconds=%d: code %d body %q, want 400 containing %q", method, v, rr.Code, rr.Body, stallTimeoutProblem)
			}
		}
	}
}
