// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/uberware/sqi/internal/health"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// defaultWorkerExprLimitsJSON is the five worker defaults on the wire, what a
// worker that reported no EXPR limits is assumed to enforce.
const defaultWorkerExprLimitsJSON = `{"operation_limit":1000000,"memory_limit":20000000,` +
	`"assignment_positions":10000,"assignment_retained_bytes":20000000,"let_retained_bytes":10000000}`

// workerJSON marshals wk as the API does against srv and decodes it into its
// top-level keys.
func workerJSON(t *testing.T, wk store.Worker, srv openjd.ExprLimits) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(toWorkerResponse(wk, srv))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// TestWorkerResponse_ExprLimits pins the worker's EXPR fields on the wire: the
// effective limits (defaults filled in), whether the worker reported them, the
// scheduler's verdict, and its advertised extensions.
func TestWorkerResponse_ExprLimits(t *testing.T) {
	srv := openjd.ExprLimits{}.Normalized()
	partial := store.WorkerExprLimits{OperationLimit: 5_000}
	tests := []struct {
		name       string
		worker     store.Worker
		limits     string
		reported   string
		reason     string // "" means the key is left out
		extensions string
	}{
		{
			// A default worker against a default server is not withheld, though
			// the retained-bytes pairing has no headroom (10,000,000 each).
			name:       "defaults-vs-zero-config",
			worker:     store.Worker{ID: "w1"},
			limits:     defaultWorkerExprLimitsJSON,
			reported:   "false",
			extensions: `[]`,
		},
		{
			name:   "partial",
			worker: store.Worker{ID: "w1", ExprLimits: partial},
			limits: `{"operation_limit":5000,"memory_limit":20000000,"assignment_positions":10000,` +
				`"assignment_retained_bytes":20000000,"let_retained_bytes":10000000}`,
			reported:   "true",
			reason:     openjd.WorkerExprShortfall(partial, srv),
			extensions: `[]`,
		},
		{
			name: "wide",
			worker: store.Worker{ID: "w1", ExprLimits: store.WorkerExprLimits{
				OperationLimit: 2_000_000, MemoryLimit: 30_000_000, AssignmentPositions: 20_000,
				AssignmentRetainedBytes: 30_000_000, LetRetainedBytes: 20_000_000,
			}},
			limits: `{"operation_limit":2000000,"memory_limit":30000000,"assignment_positions":20000,` +
				`"assignment_retained_bytes":30000000,"let_retained_bytes":20000000}`,
			reported:   "true",
			extensions: `[]`,
		},
		{
			name:       "extensions",
			worker:     store.Worker{ID: "w1", Extensions: []string{"SQI_LOG_CHECKS"}},
			limits:     defaultWorkerExprLimitsJSON,
			reported:   "false",
			extensions: `["SQI_LOG_CHECKS"]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := workerJSON(t, tc.worker, srv)
			if g := string(got["expr_limits"]); g != tc.limits {
				t.Errorf("expr_limits = %s, want %s", g, tc.limits)
			}
			if g := string(got["expr_limits_reported"]); g != tc.reported {
				t.Errorf("expr_limits_reported = %s, want %s", g, tc.reported)
			}
			if g := string(got["extensions"]); g != tc.extensions {
				t.Errorf("extensions = %s, want %s", g, tc.extensions)
			}
			raw, present := got["expr_withheld_reason"]
			switch {
			case tc.reason == "" && present:
				t.Errorf("expr_withheld_reason = %s, want it left out", raw)
			case tc.reason != "":
				var reason string
				if err := json.Unmarshal(raw, &reason); err != nil || reason != tc.reason {
					t.Errorf("expr_withheld_reason = %s, want %q", raw, tc.reason)
				}
			}
		})
	}
}

// TestWorkerResponse_WithheldReasonIsTheSchedulersVerdict checks that an
// operator who raised a server limit sees, on a default worker, exactly the
// reason the scheduler withholds its EXPR work for.
func TestWorkerResponse_WithheldReasonIsTheSchedulersVerdict(t *testing.T) {
	srv := openjd.ExprLimits{SubmissionOperations: 2_000_000}.Normalized()
	want := openjd.WorkerExprShortfall(store.WorkerExprLimits{}, srv)
	if want == "" {
		t.Fatal("precondition: a default worker should be short of a 2,000,000-operation server")
	}
	var got string
	if err := json.Unmarshal(workerJSON(t, store.Worker{ID: "w1"}, srv)["expr_withheld_reason"], &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("expr_withheld_reason = %q, want the scheduler's %q", got, want)
	}
}

// TestGetWorker_CarriesExprLimits checks the fields through the list and
// detail routes, with the handler built from a zero-value limits config.
func TestGetWorker_CarriesExprLimits(t *testing.T) {
	st := fake.New()
	t.Cleanup(func() { st.Close() })
	wk := seedWorker(t, st, store.WorkerStatusOnline)
	r := newWorkerRouter(st)

	for _, path := range []string{"/api/v1/workers/" + wk.ID, "/api/v1/workers"} {
		t.Run(path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, newReq(t, http.MethodGet, path, nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if items, ok := body["items"]; ok {
				var list []map[string]json.RawMessage
				if err := json.Unmarshal(items, &list); err != nil || len(list) != 1 {
					t.Fatalf("items = %s", items)
				}
				body = list[0]
			}
			if g := string(body["expr_limits"]); g != defaultWorkerExprLimitsJSON {
				t.Errorf("expr_limits = %s, want %s", g, defaultWorkerExprLimitsJSON)
			}
			if g := string(body["expr_limits_reported"]); g != "false" {
				t.Errorf("expr_limits_reported = %s, want false", g)
			}
			if g := string(body["extensions"]); g != "[]" {
				t.Errorf("extensions = %s, want []", g)
			}
			if raw, present := body["expr_withheld_reason"]; present {
				t.Errorf("expr_withheld_reason = %s, want it left out against the default server", raw)
			}
		})
	}
}

// TestCapacityGroupMembers_CarryExprLimits checks the worker responses a
// capacity group returns: its members list and the add-member reply.
func TestCapacityGroupMembers_CarryExprLimits(t *testing.T) {
	e := newCapacityEnv(t, false)
	id := e.createGroupID(func(b map[string]any) { b["kind"] = "named" })
	w := e.seedWorkerIn(e.farmID)

	rr := e.do(http.MethodPut, "/api/v1/capacity-groups/"+id+"/members/"+w.ID, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("add member: %d %s", rr.Code, rr.Body.String())
	}
	var added map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &added); err != nil {
		t.Fatal(err)
	}
	if g := string(added["expr_limits"]); g != defaultWorkerExprLimitsJSON {
		t.Errorf("add-member expr_limits = %s, want %s", g, defaultWorkerExprLimitsJSON)
	}

	rr = e.do(http.MethodGet, "/api/v1/capacity-groups/"+id+"/members", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list members: %d %s", rr.Code, rr.Body.String())
	}
	var members []map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &members); err != nil || len(members) != 1 {
		t.Fatalf("members = %s (%v)", rr.Body.String(), err)
	}
	if g := string(members[0]["expr_limits"]); g != defaultWorkerExprLimitsJSON {
		t.Errorf("members expr_limits = %s, want %s", g, defaultWorkerExprLimitsJSON)
	}
	if g := string(members[0]["extensions"]); g != "[]" {
		t.Errorf("members extensions = %s, want []", g)
	}
}

// TestNewRouter_WorkerResponsesUseTheConfiguredExprLimits checks the wiring
// from Config.ExprLimits to every route that returns a worker. A default
// worker shows no reason against a default server, so only a raised server
// limit can tell the configured limits from a zero value.
func TestNewRouter_WorkerResponsesUseTheConfiguredExprLimits(t *testing.T) {
	e := newCapacityEnv(t, false)
	cfg := Config{DisableRateLimit: true, ExprLimits: openjd.ExprLimits{SubmissionOperations: 2_000_000}}
	e.router = NewRouter(cfg, Deps{Store: e.st, WorkerRevoker: storeRevoker{store: e.st}},
		newTestLogger(), metrics.New(), health.NewRegistry())
	want := openjd.WorkerExprShortfall(store.WorkerExprLimits{}, cfg.ExprLimits.Normalized())

	w := e.seedWorkerIn(e.farmID)
	group := e.createGroupID(func(b map[string]any) { b["kind"] = "named" })

	reasonOf := func(t *testing.T, raw []byte, path string) {
		t.Helper()
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			var list []map[string]json.RawMessage
			if err := json.Unmarshal(raw, &list); err != nil || len(list) != 1 {
				t.Fatalf("%s: body = %s", path, raw)
			}
			body = list[0]
		}
		if items, ok := body["items"]; ok {
			var list []map[string]json.RawMessage
			if err := json.Unmarshal(items, &list); err != nil || len(list) != 1 {
				t.Fatalf("%s: items = %s", path, items)
			}
			body = list[0]
		}
		var got string
		if err := json.Unmarshal(body["expr_withheld_reason"], &got); err != nil || got != want {
			t.Errorf("%s: expr_withheld_reason = %s, want %q", path, body["expr_withheld_reason"], want)
		}
	}

	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/workers/" + w.ID},
		{http.MethodGet, "/api/v1/workers"},
		{http.MethodPut, "/api/v1/capacity-groups/" + group + "/members/" + w.ID},
		{http.MethodGet, "/api/v1/capacity-groups/" + group + "/members"},
	} {
		rr := e.do(rt.method, rt.path, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: status = %d: %s", rt.method, rt.path, rr.Code, rr.Body.String())
		}
		reasonOf(t, rr.Body.Bytes(), rt.path)
	}
}
