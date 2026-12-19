// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/uberware/sqi/internal/health"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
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
			worker: store.Worker{ID: "w1", Extensions: []string{"SQI_LOG_CHECKS"}, ExprLimits: store.WorkerExprLimits{
				OperationLimit: 2_000_000, MemoryLimit: 30_000_000, AssignmentPositions: 20_000,
				AssignmentRetainedBytes: 30_000_000, LetRetainedBytes: 20_000_000,
			}},
			limits: `{"operation_limit":2000000,"memory_limit":30000000,"assignment_positions":20000,` +
				`"assignment_retained_bytes":30000000,"let_retained_bytes":20000000}`,
			reported:   "true",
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

// TestNewRouter_WorkerResponsesUseTheConfiguredExprLimits checks the wiring
// from Config.ExprLimits to every route that returns a worker: the worker
// list and detail, and a capacity group's add-member reply and members list.
// A default worker shows no reason against a default server, so only a raised
// server limit can tell the configured limits from a zero value.
func TestNewRouter_WorkerResponsesUseTheConfiguredExprLimits(t *testing.T) {
	e := newCapacityEnv(t, false)
	cfg := Config{DisableRateLimit: true, ExprLimits: openjd.ExprLimits{SubmissionOperations: 2_000_000}}
	e.router = NewRouter(cfg, Deps{Store: e.st, WorkerRevoker: storeRevoker{store: e.st}},
		newTestLogger(), metrics.New(), health.NewRegistry())
	want := openjd.WorkerExprShortfall(store.WorkerExprLimits{}, cfg.ExprLimits.Normalized())

	w := e.seedWorkerIn(e.farmID)
	group := e.createGroupID(func(b map[string]any) { b["kind"] = "named" })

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
		body := firstWorkerObject(t, rr.Body.Bytes())
		var got string
		if err := json.Unmarshal(body["expr_withheld_reason"], &got); err != nil || got != want {
			t.Errorf("%s: expr_withheld_reason = %s, want %q", rt.path, body["expr_withheld_reason"], want)
		}
		if g := string(body["expr_limits"]); g != defaultWorkerExprLimitsJSON {
			t.Errorf("%s: expr_limits = %s, want %s", rt.path, g, defaultWorkerExprLimitsJSON)
		}
	}
}

// firstWorkerObject decodes the one worker in a response body: a worker
// object, a bare list of workers, or a page whose items list them.
func firstWorkerObject(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var list []map[string]json.RawMessage
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("body = %s: %v", raw, err)
		}
	} else {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("body = %s: %v", raw, err)
		}
		items, ok := obj["items"]
		if !ok {
			return obj
		}
		if err := json.Unmarshal(items, &list); err != nil {
			t.Fatalf("items = %s: %v", items, err)
		}
	}
	if len(list) != 1 {
		t.Fatalf("body = %s, want exactly one worker", raw)
	}
	return list[0]
}
