// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// numberParamsTemplate declares a FLOAT, an INT, a LIST[FLOAT] and a STRING
// parameter, each with a default, so a request can supply any one of them
// alone. The list type needs the EXPR extension.
const numberParamsTemplate = `
specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: Numbers
parameterDefinitions:
- {name: F, type: FLOAT, default: 1}
- {name: I, type: INT, default: 1}
- {name: L, type: "LIST[FLOAT]", default: [1]}
- {name: S, type: STRING, default: s}
steps:
- name: S
  script:
    actions:
      onRun:
        command: echo
`

// TestSubmitJobWithParameterObject pins raw submit's parameters query value:
// a JSON object whose values are strings, numbers or arrays, combinable with
// param.* keys, with a FLOAT number bound as Python's repr.
func TestSubmitJobWithParameterObject(t *testing.T) {
	st := fake.New()
	seedFarmQueue(t, st)
	r := newJobRouter(st, &fakeScheduler{})

	tests := []struct {
		name       string
		query      string
		wantStatus int
		want       map[string]string
		wantDetail string
	}{
		{
			"numbers and an array", "parameters=" + url.QueryEscape(`{"F":3,"I":4,"L":[2,1e20]}`),
			http.StatusCreated,
			map[string]string{"F": "3.0", "I": "4", "L": "[2,1e20]"},
			"",
		},
		{"a string keeps its text", "parameters=" + url.QueryEscape(`{"F":"3"}`), http.StatusCreated, map[string]string{"F": "3"}, ""},
		{
			"combined with param.*", "param.I=4&parameters=" + url.QueryEscape(`{"F":3}`),
			http.StatusCreated,
			map[string]string{"F": "3.0", "I": "4"},
			"",
		},
		{"given both ways", "param.F=3&parameters=" + url.QueryEscape(`{"F":3}`), http.StatusBadRequest, nil, `parameter "F" is given both as param.F and in parameters`},
		{
			"given both ways with a bad value", "param.F=3&parameters=" + url.QueryEscape(`{"F":true}`),
			http.StatusBadRequest, nil, `parameter "F" is given both as param.F and in parameters`,
		},
		{
			"several given both ways names the first in name order",
			"param.S=x&param.L=1&param.I=4&param.F=3&parameters=" + url.QueryEscape(`{"S":"y","L":[2],"I":5,"F":6}`),
			http.StatusBadRequest, nil, `parameter "F" is given both as param.F and in parameters`,
		},
		{
			"several bad values names the first in name order",
			"parameters=" + url.QueryEscape(`{"S":true,"L":{},"I":null,"F":false,"H":true,"G":true,"E":true,"D":true}`),
			http.StatusUnprocessableEntity, nil, `parameter "D" must be a string, number or array`,
		},
		{
			"an INT past int64 as a number", "parameters=" + url.QueryEscape(`{"I":9223372036854775808}`),
			http.StatusUnprocessableEntity, nil, "is not a valid INT",
		},
		{"not an object", "parameters=" + url.QueryEscape(`[1]`), http.StatusBadRequest, nil, "parameters must be a JSON object"},
		{"not JSON", "parameters=" + url.QueryEscape(`{bad`), http.StatusBadRequest, nil, "parameters must be a JSON object"},
		{
			"given twice", "parameters=" + url.QueryEscape(`{"F":3}`) + "&parameters=" + url.QueryEscape(`{"I":4}`),
			http.StatusBadRequest, nil, "parameters may be given once",
		},
		{"a boolean", "parameters=" + url.QueryEscape(`{"F":true}`), http.StatusUnprocessableEntity, nil, `parameter "F" must be a string, number or array`},
		{"a null", "parameters=" + url.QueryEscape(`{"F":null}`), http.StatusUnprocessableEntity, nil, `parameter "F" must be a string, number or array`},
		{"an object", "parameters=" + url.QueryEscape(`{"F":{}}`), http.StatusUnprocessableEntity, nil, `parameter "F" must be a string, number or array`},
		{"out of range", "parameters=" + url.QueryEscape(`{"F":1e400}`), http.StatusUnprocessableEntity, nil, "is not a valid FLOAT"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id=farm-1&queue_id=queue-1&"+tc.query,
				strings.NewReader(numberParamsTemplate))
			req.Header.Set("Content-Type", "application/x-yaml")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rr.Code, tc.wantStatus, rr.Body)
			}
			if tc.wantDetail != "" && !strings.Contains(rr.Body.String(), jsonText(t, tc.wantDetail)) {
				t.Errorf("body = %s, want it to contain %q", rr.Body, tc.wantDetail)
			}
			assertStoredParams(t, st, rr.Body.Bytes(), tc.want)
		})
	}
}

// TestProducts_SubmitWithNumberParameters pins product submit's parameters
// object: a value may be a JSON number, which binds as Python's repr for a
// FLOAT, or a string, which keeps its text.
func TestProducts_SubmitWithNumberParameters(t *testing.T) {
	srv := newProductTestServer(t)
	farmID, queueID := seedProductSubmitPrereqs(t, srv)
	create := newReq(t, http.MethodPost, "/api/v1/products", jsonBody(t, map[string]any{
		"name": "numbers", "title": "Numbers", "version": "1.0.0",
		"template": numberParamsTemplate, "format": "yaml",
	}))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, create)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d; body=%s", rec.Code, rec.Body)
	}

	tests := []struct {
		name       string
		params     string
		wantStatus int
		want       map[string]string
		wantDetail string
	}{
		{"a number", `{"F": 3, "S": "x"}`, http.StatusCreated, map[string]string{"F": "3.0", "S": "x"}, ""},
		{"a string keeps its text", `{"F": "3"}`, http.StatusCreated, map[string]string{"F": "3"}, ""},
		{"an array", `{"L": [2, 1e20]}`, http.StatusCreated, map[string]string{"L": "[2,1e20]"}, ""},
		{"a boolean", `{"F": true}`, http.StatusUnprocessableEntity, nil, `parameter "F" must be a string, number or array`},
		{"not an object", `[1]`, http.StatusBadRequest, nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"farm_id": "` + farmID + `", "queue_id": "` + queueID + `", "parameters": ` + tc.params + `}`
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/products/numbers/jobs",
				bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rr.Code, tc.wantStatus, rr.Body)
			}
			if tc.wantDetail != "" && !strings.Contains(rr.Body.String(), jsonText(t, tc.wantDetail)) {
				t.Errorf("body = %s, want it to contain %q", rr.Body, tc.wantDetail)
			}
			assertStoredParams(t, srv.st, rr.Body.Bytes(), tc.want)
		})
	}
}

// jsonText returns s as it appears inside a JSON string, so a detail holding
// quotes can be found in a problem body.
func jsonText(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b[1 : len(b)-1])
}

// assertStoredParams reads the created job named in body from st and checks
// that each entry of want is its bound value. A nil want checks nothing.
func assertStoredParams(t *testing.T, st store.Store, body []byte, want map[string]string) {
	t.Helper()
	if want == nil {
		return
	}
	var job jobResponse
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	stored, err := st.GetJob(t.Context(), job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	for name, v := range want {
		if got := stored.Parameters[name]; got != v {
			t.Errorf("bound %s = %q, want %q", name, got, v)
		}
	}
}
