// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/health"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/ws"
)

// ── helpers ───────────────────────────────────────────────────────────────────

// newJobLabelsRouter is newJobRouterWithNotifier plus PUT /jobs/{id}/labels
// and the product routes a labeled submission goes through.
func newJobLabelsRouter(st *fake.Store, notifier ws.Notifier) chi.Router {
	sub := openjd.NewSubmitter(st)
	h := newJobHandler(st, sub, &fakeScheduler{}, notifier, newTestLogger(), testRetryDefaults, false, 0)
	ph := newProductHandler(product.NewCatalog(st), sub, nil, st, newTestLogger(), false, 0, openjd.ExprLimits{})
	r := chi.NewRouter()
	r.Post("/api/v1/jobs", h.submitJob)
	r.Get("/api/v1/jobs", h.listJobs)
	r.Get("/api/v1/jobs/{id}", h.getJob)
	r.Patch("/api/v1/jobs/{id}", h.patchJob)
	r.Put("/api/v1/jobs/{id}/note", h.putJobNote)
	r.Put("/api/v1/jobs/{id}/labels", h.putJobLabels)
	r.Put("/api/v1/products/{name}/labels", ph.putProductLabels)
	r.Post("/api/v1/products/{name}/jobs", ph.submitProductJob)
	return r
}

// submitRaw posts the minimal template to POST /jobs with extra appended to
// the query string.
func submitRaw(t *testing.T, r http.Handler, farmID, queueID, extra string) *httptest.ResponseRecorder {
	t.Helper()
	req := newReq(t, http.MethodPost, "/api/v1/jobs?farm_id="+farmID+"&queue_id="+queueID+extra,
		strings.NewReader(minimalOpenJDJSON("LabelJob")))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// labelNamesIn returns the names of the labels in a decoded job response,
// failing unless the key is present and a list.
func labelNamesIn(t *testing.T, m map[string]any) []string {
	t.Helper()
	raw, ok := m["labels"]
	if !ok {
		t.Fatalf("response has no labels key: %v", m)
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("labels = %#v, want a list", raw)
	}
	out := []string{}
	for _, item := range list {
		l, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("label = %#v, want an object", item)
		}
		out = append(out, fmt.Sprint(l["name"]))
	}
	return out
}

// decodeBody decodes rec's body as a JSON object.
func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return m
}

// jobTotal is how many jobs st holds.
func jobTotal(t *testing.T, st store.Store) int {
	t.Helper()
	page, err := st.ListJobs(t.Context(), store.ListJobsOptions{Pagination: store.Pagination{Limit: 1}})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	return page.Total
}

// seedLabeledJob submits a pending job owned by owner and carrying labels.
func seedLabeledJob(t *testing.T, st store.Store, owner string, labels ...string) store.Job {
	t.Helper()
	farm, queue := seedFarmQueue(t, st)
	seed := storetest.NewJob(uuid.NewString(), farm.ID, queue.ID)
	seed.Sub.Job.Owner = owner
	seed.Sub.Labels = labels
	return seed.Submit(t, st).Job
}

// jobLabelsTooMany is the 400 detail for a job write naming too many labels.
const jobLabelsTooMany = "a job may carry at most 16 labels"

// ── submission ────────────────────────────────────────────────────────────────

func TestSubmitJob_Labels(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	seedLabel(t, st, "maya", "blue")
	rec := submitRaw(t, newJobLabelsRouter(st, ws.NoopNotifier{}), farm.ID, queue.ID, "&label=Maya&label=maya")
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 — body: %s", rec.Code, rec.Body)
	}
	if got := labelNamesIn(t, decodeBody(t, rec.Body.Bytes())); !slices.Equal(got, []string{"maya"}) {
		t.Fatalf("labels = %v, want [maya]", got)
	}
}

func TestSubmitJob_LabelRefusals(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		wantDetail string
	}{
		{name: "unknown", query: "&label=maya&label=nope", wantDetail: "unknown label(s): nope"},
		{name: "several unknown", query: "&label=nope&label=maya&label=gone", wantDetail: "unknown label(s): nope, gone"},
		{name: "invalid name is unknown", query: "&label=-bad", wantDetail: "unknown label(s): -bad"},
		{name: "too many", query: "&label=" + strings.Join(seventeenLabelNames(), "&label="), wantDetail: jobLabelsTooMany},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			farm, queue := seedFarmQueue(t, st)
			seedLabel(t, st, "maya", "blue")
			for _, n := range seventeenLabelNames() {
				seedLabel(t, st, n, "gray")
			}
			rec := submitRaw(t, newJobLabelsRouter(st, ws.NoopNotifier{}), farm.ID, queue.ID, tc.query)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400 — body: %s", rec.Code, rec.Body)
			}
			if got := problemDetail(t, rec); got != tc.wantDetail {
				t.Errorf("detail = %q, want %q", got, tc.wantDetail)
			}
			if n := jobTotal(t, st); n != 0 {
				t.Errorf("jobs after a refused submission = %d, want 0", n)
			}
		})
	}
}

// TestSubmitJob_NoLabelsLeavesResponseUnchanged pins that a submission naming
// no labels answers the usual job response plus "labels": [].
func TestSubmitJob_NoLabelsLeavesResponseUnchanged(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	rec := submitRaw(t, newJobLabelsRouter(st, ws.NoopNotifier{}), farm.ID, queue.ID, "&owner=alice&submitter=cli")
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 — body: %s", rec.Code, rec.Body)
	}
	got := decodeBody(t, rec.Body.Bytes())
	if names := labelNamesIn(t, got); len(names) != 0 {
		t.Fatalf("labels = %v, want []", names)
	}
	if !strings.Contains(rec.Body.String(), `"labels":[]`) {
		t.Errorf("body = %s, want labels marshaled as []", rec.Body)
	}
	delete(got, "labels")

	stored, err := st.GetJob(t.Context(), fmt.Sprint(got["id"]))
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	ts := func(tm time.Time) string { return tm.Format(time.RFC3339Nano) }
	golden := map[string]any{
		"id":              stored.ID,
		"farm_id":         farm.ID,
		"queue_id":        queue.ID,
		"name":            "LabelJob",
		"owner":           "alice",
		"submitter":       "cli",
		"priority":        float64(50),
		"status":          "pending",
		"template_format": "json",
		"created_at":      ts(stored.CreatedAt),
		"updated_at":      ts(stored.UpdatedAt),
		"failed_attempts": float64(0),
	}
	if len(got) != len(golden) {
		t.Errorf("response keys = %v, want exactly %v", mapKeys(got), mapKeys(golden))
	}
	for k, want := range golden {
		if got[k] != want {
			t.Errorf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

// mapKeys returns m's keys, sorted.
func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// submitProduct posts body to POST /products/{name}/jobs.
func submitProduct(t *testing.T, r http.Handler, name string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return serveJSON(t, r, http.MethodPost, "/api/v1/products/"+name+"/jobs", body)
}

func TestProductSubmit_Labels(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	seedLabel(t, st, "maya", "blue")
	seedLabel(t, st, "lighting", "amber")
	if _, err := st.SetProductLabels(t.Context(), "script", []string{"maya"}); err != nil {
		t.Fatalf("SetProductLabels: %v", err)
	}
	rec := submitProduct(t, newJobLabelsRouter(st, ws.NoopNotifier{}), "script", map[string]any{
		"farm_id": farm.ID, "queue_id": queue.ID, "labels": []string{"lighting"},
		"parameters": map[string]string{"Command": "echo hi"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 — body: %s", rec.Code, rec.Body)
	}
	if got := labelNamesIn(t, decodeBody(t, rec.Body.Bytes())); !slices.Equal(got, []string{"lighting", "maya"}) {
		t.Fatalf("labels = %v, want [lighting maya]", got)
	}
}

// TestProductLabels_PathCaseInsensitive pins that defaults set through one
// spelling of a product's name apply to a submission through another.
func TestProductLabels_PathCaseInsensitive(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	seedLabel(t, st, "maya", "blue")
	if _, err := product.NewCatalog(st).Create(t.Context(), store.Product{
		Name: "Maya-Render", Title: "Maya", Template: validTemplate, Format: store.TemplateFormatYAML,
	}); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	r := newJobLabelsRouter(st, ws.NoopNotifier{})
	if rec := serveJSON(t, r, http.MethodPut, "/api/v1/products/Maya-Render/labels",
		map[string]any{"labels": []string{"maya"}}); rec.Code != http.StatusOK {
		t.Fatalf("PUT defaults: code = %d — body: %s", rec.Code, rec.Body)
	}
	rec := submitProduct(t, r, "maya-render", map[string]any{"farm_id": farm.ID, "queue_id": queue.ID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("submit: code = %d, want 201 — body: %s", rec.Code, rec.Body)
	}
	if got := labelNamesIn(t, decodeBody(t, rec.Body.Bytes())); !slices.Equal(got, []string{"maya"}) {
		t.Fatalf("labels = %v, want [maya]", got)
	}
}

func TestProductSubmit_LabelRefusals(t *testing.T) {
	cases := []struct {
		name       string
		defaults   int
		labels     []string
		wantDetail string
	}{
		{name: "unknown", defaults: 1, labels: []string{"nope", "extra", "gone"}, wantDetail: "unknown label(s): nope, gone"},
		{
			name: "defaults and requested over the limit", defaults: store.MaxLabelsPerJob, labels: []string{"extra"},
			wantDetail: jobLabelsTooMany,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			farm, queue := seedFarmQueue(t, st)
			seedLabel(t, st, "extra", "red")
			names := make([]string, tc.defaults)
			for i := range names {
				names[i] = fmt.Sprintf("default-%02d", i)
				seedLabel(t, st, names[i], "gray")
			}
			if _, err := st.SetProductLabels(t.Context(), "script", names); err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}
			rec := submitProduct(t, newJobLabelsRouter(st, ws.NoopNotifier{}), "script", map[string]any{
				"farm_id": farm.ID, "queue_id": queue.ID, "labels": tc.labels,
				"parameters": map[string]string{"Command": "echo hi"},
			})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400 — body: %s", rec.Code, rec.Body)
			}
			if got := problemDetail(t, rec); got != tc.wantDetail {
				t.Errorf("detail = %q, want %q", got, tc.wantDetail)
			}
			if n := jobTotal(t, st); n != 0 {
				t.Errorf("jobs after a refused submission = %d, want 0", n)
			}
		})
	}
}

// ── responses carrying labels ─────────────────────────────────────────────────

// TestJobResponses_CarryLabels pins that the routes whose store call leaves a
// job's labels unread still answer them.
func TestJobResponses_CarryLabels(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{name: "detail", method: http.MethodGet, path: ""},
		{name: "patch", method: http.MethodPatch, path: "", body: map[string]any{"priority": 70}},
		{name: "pause", method: http.MethodPatch, path: "", body: map[string]any{"action": "pause"}},
		{name: "estimate", method: http.MethodPatch, path: "", body: map[string]any{"estimated_seconds": 60}},
		{name: "note", method: http.MethodPut, path: "/note", body: map[string]any{"note": "hi"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			seedLabel(t, st, "maya", "blue")
			seedLabel(t, st, "Lighting", "amber")
			job := seedLabeledJob(t, st, "alice", "maya", "lighting")
			rec := serveJSON(t, newJobLabelsRouter(st, ws.NoopNotifier{}), tc.method, "/api/v1/jobs/"+job.ID+tc.path, tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200 — body: %s", rec.Code, rec.Body)
			}
			if got := labelNamesIn(t, decodeBody(t, rec.Body.Bytes())); !slices.Equal(got, []string{"Lighting", "maya"}) {
				t.Fatalf("labels = %v, want [Lighting maya]", got)
			}
		})
	}
}

func TestJobResponses_ResumeCarriesLabels(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "maya", "blue")
	job := seedLabeledJob(t, st, "alice", "maya")
	r := newJobLabelsRouter(st, ws.NoopNotifier{})
	if rec := serveJSON(t, r, http.MethodPatch, "/api/v1/jobs/"+job.ID, map[string]any{"action": "pause"}); rec.Code != http.StatusOK {
		t.Fatalf("pause: code = %d — body: %s", rec.Code, rec.Body)
	}
	rec := serveJSON(t, r, http.MethodPatch, "/api/v1/jobs/"+job.ID, map[string]any{"action": "resume"})
	if rec.Code != http.StatusOK {
		t.Fatalf("resume: code = %d — body: %s", rec.Code, rec.Body)
	}
	if got := labelNamesIn(t, decodeBody(t, rec.Body.Bytes())); !slices.Equal(got, []string{"maya"}) {
		t.Fatalf("labels = %v, want [maya]", got)
	}
}

func TestJobResponses_EmptyLabelsAreAList(t *testing.T) {
	st := fake.New()
	job := seedLabeledJob(t, st, "alice")
	r := newJobLabelsRouter(st, ws.NoopNotifier{})
	for _, path := range []string{"/api/v1/jobs/" + job.ID, "/api/v1/jobs"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, newUnscopedJobsReq(t, path))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: code = %d — body: %s", path, rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), `"labels":[]`) {
			t.Errorf("GET %s body = %s, want labels marshaled as []", path, rec.Body)
		}
	}
}

func TestDependsOnSubmit_KeepsLabels(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	seedLabel(t, st, "maya", "blue")
	upstream := seedLabeledJob(t, st, "alice")
	rec := submitRaw(t, newJobLabelsRouter(st, ws.NoopNotifier{}), farm.ID, queue.ID,
		"&label=maya&depends_on="+upstream.ID)
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 — body: %s", rec.Code, rec.Body)
	}
	got := decodeBody(t, rec.Body.Bytes())
	if names := labelNamesIn(t, got); !slices.Equal(names, []string{"maya"}) {
		t.Fatalf("labels = %v, want [maya]", names)
	}
	if deps, ok := got["depends_on"].([]any); !ok || len(deps) != 1 {
		t.Errorf("depends_on = %v, want the upstream", got["depends_on"])
	}
}

// ── PUT /jobs/{id}/labels ─────────────────────────────────────────────────────

func TestPutJobLabels(t *testing.T) {
	st := fake.New()
	farm, queue := seedFarmQueue(t, st)
	seedLabel(t, st, "maya", "blue")
	seedLabel(t, st, "lighting", "amber")
	if _, err := st.SetProductLabels(t.Context(), "script", []string{"maya"}); err != nil {
		t.Fatalf("SetProductLabels: %v", err)
	}
	notifier := &recordingJobNotifier{}
	r := newJobLabelsRouter(st, notifier)
	rec := submitProduct(t, r, "script", map[string]any{
		"farm_id": farm.ID, "queue_id": queue.ID, "parameters": map[string]string{"Command": "echo hi"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("submit: code = %d — body: %s", rec.Code, rec.Body)
	}
	job := decodeBody(t, rec.Body.Bytes())
	jobID := fmt.Sprint(job["id"])
	if len(notifier.events) != 0 {
		t.Fatalf("a submission sent %d job events, want 0", len(notifier.events))
	}

	// Replaces the set, the product default included.
	rec = serveJSON(t, r, http.MethodPut, "/api/v1/jobs/"+jobID+"/labels", map[string]any{"labels": []string{"LIGHTING"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: code = %d, want 200 — body: %s", rec.Code, rec.Body)
	}
	resp := decodeBody(t, rec.Body.Bytes())
	if got := labelNamesIn(t, resp); !slices.Equal(got, []string{"lighting"}) {
		t.Fatalf("labels = %v, want [lighting]", got)
	}
	if resp["id"] != jobID || resp["status"] != job["status"] {
		t.Errorf("response = %v, want the job", resp)
	}
	stored, err := st.ListJobLabels(t.Context(), []string{jobID})
	if err != nil || len(stored[jobID]) != 1 || stored[jobID][0].Name != "lighting" {
		t.Fatalf("stored labels = %+v (%v), want [lighting]", stored[jobID], err)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("NotifyJob called %d times, want 1", len(notifier.events))
	}
	if e := notifier.events[0]; e.JobID != jobID || e.Change != ws.JobChangeLabels {
		t.Fatalf("event = %+v, want job %s change %q", e, jobID, ws.JobChangeLabels)
	}

	// An empty list clears them.
	rec = serveJSON(t, r, http.MethodPut, "/api/v1/jobs/"+jobID+"/labels", map[string]any{"labels": []string{}})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: code = %d — body: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"labels":[]`) {
		t.Errorf("clear body = %s, want labels []", rec.Body)
	}
}

func TestPutJobLabels_Refusals(t *testing.T) {
	cases := []struct {
		name       string
		jobID      string // empty means the seeded job
		body       string
		wantCode   int
		wantDetail string
	}{
		{name: "unknown", body: `{"labels":["maya","nope","gone"]}`, wantCode: http.StatusBadRequest, wantDetail: "unknown label(s): nope, gone"},
		{name: "invalid name", body: `{"labels":["a b"]}`, wantCode: http.StatusBadRequest, wantDetail: "unknown label(s): a b"},
		{
			name: "too many", body: `{"labels":["` + strings.Join(seventeenLabelNames(), `","`) + `"]}`,
			wantCode: http.StatusBadRequest, wantDetail: jobLabelsTooMany,
		},
		{name: "missing labels", body: `{}`, wantCode: http.StatusBadRequest, wantDetail: "missing required field: labels"},
		{name: "null labels", body: `{"labels":null}`, wantCode: http.StatusBadRequest, wantDetail: "missing required field: labels"},
		{name: "not JSON", body: `labels=x`, wantCode: http.StatusBadRequest},
		{name: "unknown job", jobID: "no-such-job", body: `{"labels":["maya"]}`, wantCode: http.StatusNotFound, wantDetail: "job not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			seedLabel(t, st, "maya", "blue")
			seedLabel(t, st, "keep", "green")
			for _, n := range seventeenLabelNames() {
				seedLabel(t, st, n, "gray")
			}
			job := seedLabeledJob(t, st, "alice", "keep")
			id := tc.jobID
			if id == "" {
				id = job.ID
			}
			notifier := &recordingJobNotifier{}
			rec := serveJSON(t, newJobLabelsRouter(st, notifier), http.MethodPut, "/api/v1/jobs/"+id+"/labels", tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d — body: %s", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantDetail != "" {
				if got := problemDetail(t, rec); got != tc.wantDetail {
					t.Errorf("detail = %q, want %q", got, tc.wantDetail)
				}
			}
			stored, err := st.ListJobLabels(t.Context(), []string{job.ID})
			if err != nil || len(stored[job.ID]) != 1 || stored[job.ID][0].Name != "keep" {
				t.Errorf("labels after a refused PUT = %+v (%v), want [keep]", stored[job.ID], err)
			}
			if len(notifier.events) != 0 {
				t.Errorf("NotifyJob called %d times for a refused PUT, want 0", len(notifier.events))
			}
		})
	}
}

// ── GET /jobs?label= ──────────────────────────────────────────────────────────

func TestListJobs_LabelFilter(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		wantCode   int
		wantJobs   []string // owners of the jobs listed, sorted
		wantDetail string   // the 400 detail; empty means the label limit's
	}{
		{name: "one label", query: "?label=maya", wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only"}},
		{name: "every label", query: "?label=maya&label=LIGHTING", wantCode: http.StatusOK, wantJobs: []string{"both"}},
		{name: "unknown label", query: "?label=nope", wantCode: http.StatusOK, wantJobs: []string{}},
		{name: "invalid name", query: "?label=-x", wantCode: http.StatusOK, wantJobs: []string{}},
		{name: "16 filters", query: "?label=maya" + strings.Repeat("&label=maya", 15), wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only"}},
		{name: "17 copies of one name", query: "?label=maya" + strings.Repeat("&label=MAYA", 16), wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only"}},
		{name: "17 names", query: "?label=maya" + distinctLabelQuery(16), wantCode: http.StatusBadRequest},
		{name: "16 names and blanks", query: "?label=maya" + distinctLabelQuery(15) + "&label=&label=%20", wantCode: http.StatusOK, wantJobs: []string{}},
		{name: "bare label", query: "?label=", wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only", "none"}},
		{name: "blank and a name", query: "?label=&label=maya", wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only"}},
		{name: "match all", query: "?label=maya&label=lighting&label_match=all", wantCode: http.StatusOK, wantJobs: []string{"both"}},
		{name: "match any", query: "?label=lighting&label=MAYA&label_match=any", wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only"}},
		{name: "match any of one", query: "?label=lighting&label_match=any", wantCode: http.StatusOK, wantJobs: []string{"both"}},
		{name: "match any with an unknown name", query: "?label=nope&label=lighting&label_match=any", wantCode: http.StatusOK, wantJobs: []string{"both"}},
		{name: "match any with an invalid name", query: "?label=-x&label=lighting&label_match=any", wantCode: http.StatusOK, wantJobs: []string{"both"}},
		{name: "match any of no names", query: "?label_match=any", wantCode: http.StatusOK, wantJobs: []string{"both", "maya-only", "none"}},
		{name: "match any of 17 names", query: "?label_match=any&label=maya" + distinctLabelQuery(16), wantCode: http.StatusBadRequest},
		{name: "empty match", query: "?label=maya&label=lighting&label_match=", wantCode: http.StatusOK, wantJobs: []string{"both"}},
		{name: "unknown match", query: "?label=maya&label_match=ANY", wantCode: http.StatusBadRequest, wantDetail: `label_match must be "all" or "any"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			seedLabel(t, st, "maya", "blue")
			seedLabel(t, st, "lighting", "amber")
			seedLabeledJob(t, st, "both", "maya", "lighting")
			seedLabeledJob(t, st, "maya-only", "maya")
			seedLabeledJob(t, st, "none")
			rec := httptest.NewRecorder()
			newJobLabelsRouter(st, ws.NoopNotifier{}).ServeHTTP(rec, newUnscopedJobsReq(t, "/api/v1/jobs"+tc.query))
			if rec.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d — body: %s", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantCode != http.StatusOK {
				want := cmp.Or(tc.wantDetail, "at most 16 label filters are allowed")
				if got := problemDetail(t, rec); got != want {
					t.Errorf("detail = %q, want %q", got, want)
				}
				return
			}
			var page struct {
				Items []map[string]any `json:"items"`
				Total int              `json:"total"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("decode: %v", err)
			}
			owners := []string{}
			for _, it := range page.Items {
				owners = append(owners, fmt.Sprint(it["owner"]))
				labelNamesIn(t, it)
			}
			slices.Sort(owners)
			if !slices.Equal(owners, tc.wantJobs) || page.Total != len(tc.wantJobs) {
				t.Errorf("jobs = %v (total %d), want %v", owners, page.Total, tc.wantJobs)
			}
		})
	}
}

// distinctLabelQuery returns n "&label=" parameters, each naming a different
// label.
func distinctLabelQuery(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "&label=l%d", i)
	}
	return b.String()
}

// ── auth ──────────────────────────────────────────────────────────────────────

// authedJSON sends method url with body (JSON-encoded unless a string) and
// cookie, returning the status and body.
func authedJSON(t *testing.T, method, url string, body any, cookie *http.Cookie) (int, []byte) {
	t.Helper()
	var resp *http.Response
	if s, ok := body.(string); ok {
		resp = doRawRequest(t, method, url, s, cookie)
	} else {
		resp = doRequest(t, method, url, body, cookie)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return resp.StatusCode, raw
}

func TestPutJobLabels_OwnerScoping(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "maya", "blue")
	seedAuthUser(t, st, "alice", "pw-secret-1", "user")
	seedAuthUser(t, st, "bob", "pw-secret-1", "user")
	job := seedLabeledJob(t, st, "alice")
	srv := newAuthTestServer(t, st)
	url := srv.URL + "/api/v1/jobs/" + job.ID + "/labels"
	body := map[string]any{"labels": []string{"maya"}}

	if code, raw := authedJSON(t, http.MethodPut, url, body, loginCookie(t, srv, "bob", "pw-secret-1")); code != http.StatusForbidden {
		t.Fatalf("bob on alice's job: code = %d, want 403 — body: %s", code, raw)
	}
	if stored, err := st.ListJobLabels(t.Context(), []string{job.ID}); err != nil || len(stored[job.ID]) != 0 {
		t.Fatalf("labels after refused PUTs = %+v (%v), want none", stored[job.ID], err)
	}
	code, raw := authedJSON(t, http.MethodPut, url, body, loginCookie(t, srv, "alice", "pw-secret-1"))
	if code != http.StatusOK {
		t.Fatalf("alice on her job: code = %d, want 200 — body: %s", code, raw)
	}
	if got := labelNamesIn(t, decodeBody(t, raw)); !slices.Equal(got, []string{"maya"}) {
		t.Fatalf("labels = %v, want [maya]", got)
	}
}

func TestListJobs_LabelFilterKeepsOwnerScope(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "maya", "blue")
	seedAuthUser(t, st, "alice", "pw-secret-1", "user")
	mine := seedLabeledJob(t, st, "alice", "maya")
	seedLabeledJob(t, st, "bob", "maya")
	srv := newAuthTestServer(t, st)

	code, raw := authedJSON(t, http.MethodGet, srv.URL+"/api/v1/jobs?label=maya&owner=bob", nil,
		loginCookie(t, srv, "alice", "pw-secret-1"))
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200 — body: %s", code, raw)
	}
	var page struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0]["id"] != mine.ID {
		t.Fatalf("page = %s, want only alice's job", raw)
	}
}

// TestRouter_PutJobLabelsAuthOff pins the route through the real router with
// auth disabled: any caller may set labels.
func TestRouter_PutJobLabelsAuthOff(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "maya", "blue")
	job := seedLabeledJob(t, st, "alice")
	deps := Deps{Store: st, Auth: auth.Anonymous(), CookieName: "sqi_session"}
	srv := httptest.NewServer(NewRouter(Config{DisableRateLimit: true}, deps, newTestLogger(), metrics.New(), health.NewRegistry()))
	t.Cleanup(srv.Close)
	code, raw := authedJSON(t, http.MethodPut, srv.URL+"/api/v1/jobs/"+job.ID+"/labels",
		map[string]any{"labels": []string{"maya"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("auth-off PUT /jobs/{id}/labels: code = %d, want 200 — body: %s", code, raw)
	}
	if got := labelNamesIn(t, decodeBody(t, raw)); !slices.Equal(got, []string{"maya"}) {
		t.Fatalf("labels = %v, want [maya]", got)
	}
}
