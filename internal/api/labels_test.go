// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/health"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/ws"
)

// ── helpers ───────────────────────────────────────────────────────────────────

// labelsRecordingNotifier counts NotifyLabels calls; every other Notify* is a
// no-op from ws.NoopNotifier.
type labelsRecordingNotifier struct {
	ws.NoopNotifier

	labels int
}

func (n *labelsRecordingNotifier) NotifyLabels() { n.labels++ }

// newLabelTestRouter mounts the label routes and the product routes that read
// or write default labels, as router.go does but with no auth middleware, so
// every request carries no principal (and so sees no usage counts).
func newLabelTestRouter(st *fake.Store, n ws.Notifier) chi.Router {
	lh := newLabelHandler(st, product.NewCatalog(st), n, newTestLogger())
	ph := newProductHandler(product.NewCatalog(st), openjd.NewSubmitter(st), nil, st, newTestLogger(), false, 0, openjd.ExprLimits{})
	ph.notifier = n
	r := chi.NewRouter()
	r.Get("/api/v1/labels", lh.listLabels)
	r.Post("/api/v1/labels", lh.createLabel)
	r.Get("/api/v1/labels/{id}", lh.getLabel)
	r.Patch("/api/v1/labels/{id}", lh.updateLabel)
	r.Delete("/api/v1/labels/{id}", lh.deleteLabel)
	r.Get("/api/v1/products", ph.listProducts)
	r.Post("/api/v1/products", ph.createProduct)
	r.Get("/api/v1/products/{name}", ph.getProduct)
	r.Delete("/api/v1/products/{name}", ph.deleteProduct)
	r.Put("/api/v1/products/{name}/labels", ph.putProductLabels)
	return r
}

// serveJSON sends method path with body (JSON-encoded unless it is a string,
// which is sent verbatim) through r.
func serveJSON(t *testing.T, r http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		rd = jsonBody(t, b)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, newReq(t, method, path, rd))
	return rec
}

// seedLabel creates a label directly in the store.
func seedLabel(t *testing.T, st store.Store, name, color string) store.Label {
	t.Helper()
	l, err := st.CreateLabel(t.Context(), store.Label{Name: name, Color: color})
	if err != nil {
		t.Fatalf("seed label %q: %v", name, err)
	}
	return l
}

// problemDetail returns the detail of a problem body recorded in rec.
func problemDetail(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var pd struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pd); err != nil {
		t.Fatalf("decode problem %q: %v", rec.Body.String(), err)
	}
	return pd.Detail
}

// labelNamesOf decodes a JSON array of labels from raw and returns their names
// in order.
func labelNamesOf(t *testing.T, raw any) []string {
	t.Helper()
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("labels = %#v, want a JSON array", raw)
	}
	names := make([]string, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			t.Fatalf("label = %#v, want an object", it)
		}
		name, _ := m["name"].(string) //nolint:errcheck // a type assertion, not an error
		names = append(names, name)
	}
	return names
}

const paletteList = "red, orange, amber, yellow, lime, green, teal, cyan, blue, indigo, purple, pink, gray"

// ── wire shape ────────────────────────────────────────────────────────────────

func TestToLabelResponses_EmptyIsArray(t *testing.T) {
	for name, in := range map[string][]store.Label{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			b, err := json.Marshal(toLabelResponses(in))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(b) != "[]" {
				t.Errorf("toLabelResponses(%s) = %s, want []", name, b)
			}
		})
	}
}

func TestToLabelResponses_NoCounts(t *testing.T) {
	b, err := json.Marshal(toLabelResponses([]store.Label{{ID: "l1", Name: "urgent", Color: "red"}}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `[{"id":"l1","name":"urgent","color":"red","description":""}]`
	if string(b) != want {
		t.Errorf("toLabelResponses = %s, want %s", b, want)
	}
}

func TestValidateLabelDescription(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		problem string // substring the problem must contain; empty means valid
	}{
		{name: "empty", in: ""},
		{name: "plain", in: "needs review before Friday"},
		{name: "200 characters", in: strings.Repeat("é", 200)},
		{name: "201 characters", in: strings.Repeat("a", 201), problem: "at most 200 characters (got 201)"},
		{name: "201 multibyte characters", in: strings.Repeat("😀", 201), problem: "at most 200 characters (got 201)"},
		{name: "invalid UTF-8", in: "a\xffb", problem: "valid UTF-8"},
		{name: "newline", in: "a\nb", problem: "control characters"},
		{name: "tab", in: "a\tb", problem: "control characters"},
		{name: "NUL", in: "a\x00b", problem: "control characters"},
		{name: "C1 control", in: "a\u0085b", problem: "control characters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := validateLabelDescription(tc.in)
			if tc.problem == "" {
				if got != "" {
					t.Fatalf("validateLabelDescription(%q) = %q, want valid", tc.in, got)
				}
				return
			}
			if !strings.Contains(got, tc.problem) {
				t.Fatalf("validateLabelDescription(%q) = %q, want it to contain %q", tc.in, got, tc.problem)
			}
		})
	}
}

// ── CRUD ──────────────────────────────────────────────────────────────────────

func TestCreateLabel(t *testing.T) {
	cases := []struct {
		name       string
		body       any
		wantCode   int
		wantDetail string // substring of the problem detail
	}{
		{name: "created", body: map[string]any{"name": "urgent", "color": "red", "description": "drop everything"}, wantCode: http.StatusCreated},
		{name: "no description", body: map[string]any{"name": "v1.2_final-cut", "color": "gray"}, wantCode: http.StatusCreated},
		{name: "32 characters", body: map[string]any{"name": strings.Repeat("a", 32), "color": "blue"}, wantCode: http.StatusCreated},
		{name: "name with space", body: map[string]any{"name": "has space", "color": "red"}, wantCode: http.StatusBadRequest, wantDetail: "name must"},
		{name: "empty name", body: map[string]any{"name": "", "color": "red"}, wantCode: http.StatusBadRequest, wantDetail: "name must"},
		{name: "33 characters", body: map[string]any{"name": strings.Repeat("a", 33), "color": "red"}, wantCode: http.StatusBadRequest, wantDetail: "name must"},
		{name: "leading dot", body: map[string]any{"name": ".hidden", "color": "red"}, wantCode: http.StatusBadRequest, wantDetail: "name must"},
		{name: "unknown color", body: map[string]any{"name": "urgent", "color": "magenta"}, wantCode: http.StatusBadRequest, wantDetail: paletteList},
		{name: "missing color", body: map[string]any{"name": "urgent"}, wantCode: http.StatusBadRequest, wantDetail: paletteList},
		{name: "color case", body: map[string]any{"name": "urgent", "color": "Red"}, wantCode: http.StatusBadRequest, wantDetail: paletteList},
		{name: "long description", body: map[string]any{"name": "urgent", "color": "red", "description": strings.Repeat("a", 201)}, wantCode: http.StatusBadRequest, wantDetail: "at most 200 characters"},
		{name: "control in description", body: map[string]any{"name": "urgent", "color": "red", "description": "a\x1bb"}, wantCode: http.StatusBadRequest, wantDetail: "control characters"},
		{name: "invalid JSON", body: "{", wantCode: http.StatusBadRequest, wantDetail: "invalid JSON"},
		{name: "duplicate ignoring case", body: map[string]any{"name": "LIGHTING", "color": "red"}, wantCode: http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			seedLabel(t, st, "Lighting", "amber")
			n := &labelsRecordingNotifier{}
			rec := serveJSON(t, newLabelTestRouter(st, n), http.MethodPost, "/api/v1/labels", tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d — body: %s", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantDetail != "" && !strings.Contains(problemDetail(t, rec), tc.wantDetail) {
				t.Errorf("detail = %q, want it to contain %q", problemDetail(t, rec), tc.wantDetail)
			}
			wantNotify := 0
			if tc.wantCode == http.StatusCreated {
				wantNotify = 1
				m := decodeMap(t, rec)
				body, _ := tc.body.(map[string]any) //nolint:errcheck // a type assertion, not an error
				if m["name"] != body["name"] || m["color"] != body["color"] {
					t.Errorf("response = %v, want name %v color %v", m, body["name"], body["color"])
				}
				if _, ok := m["description"].(string); !ok {
					t.Errorf("response description = %#v, want a string", m["description"])
				}
				id, _ := m["id"].(string) //nolint:errcheck // a type assertion, not an error
				if _, err := st.GetLabel(t.Context(), id); err != nil {
					t.Errorf("created label %q not stored: %v", id, err)
				}
				if _, ok := m["job_count"]; ok {
					t.Errorf("create response has job_count: %v", m)
				}
			}
			if n.labels != wantNotify {
				t.Errorf("NotifyLabels calls = %d, want %d", n.labels, wantNotify)
			}
		})
	}
}

func TestListLabels(t *testing.T) {
	t.Run("empty is an array", func(t *testing.T) {
		rec := serveJSON(t, newLabelTestRouter(fake.New(), nil), http.MethodGet, "/api/v1/labels", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d — body: %s", rec.Code, rec.Body)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
			t.Errorf("body = %s, want []", got)
		}
	})
	t.Run("ordered by name ignoring case", func(t *testing.T) {
		st := fake.New()
		seedLabel(t, st, "gamma", "red")
		seedLabel(t, st, "Alpha", "blue")
		seedLabel(t, st, "beta", "green")
		rec := serveJSON(t, newLabelTestRouter(st, nil), http.MethodGet, "/api/v1/labels", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d — body: %s", rec.Code, rec.Body)
		}
		var raw any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got, want := labelNamesOf(t, raw), []string{"Alpha", "beta", "gamma"}; !slices.Equal(got, want) {
			t.Errorf("names = %v, want %v", got, want)
		}
	})
}

func TestGetLabel(t *testing.T) {
	st := fake.New()
	l := seedLabel(t, st, "urgent", "red")
	r := newLabelTestRouter(st, nil)

	rec := serveJSON(t, r, http.MethodGet, "/api/v1/labels/"+l.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d — body: %s", rec.Code, rec.Body)
	}
	if m := decodeMap(t, rec); m["id"] != l.ID || m["name"] != "urgent" || m["color"] != "red" {
		t.Errorf("get = %v, want label %s urgent/red", m, l.ID)
	}

	rec = serveJSON(t, r, http.MethodGet, "/api/v1/labels/nope", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown get status = %d, want 404 — body: %s", rec.Code, rec.Body)
	}
}

func TestUpdateLabel(t *testing.T) {
	cases := []struct {
		name       string
		id         string // "" means the seeded "urgent" label
		body       any
		wantCode   int
		wantDetail string
		want       store.Label // name, color, description after the call
	}{
		{
			name: "rename and recolor", body: map[string]any{"name": "Critical", "color": "orange"},
			wantCode: http.StatusOK, want: store.Label{Name: "Critical", Color: "orange", Description: "first"},
		},
		{
			name: "description only", body: map[string]any{"description": "second"},
			wantCode: http.StatusOK, want: store.Label{Name: "urgent", Color: "red", Description: "second"},
		},
		{
			name: "clear description", body: map[string]any{"description": ""},
			wantCode: http.StatusOK, want: store.Label{Name: "urgent", Color: "red"},
		},
		{
			name: "recase own name", body: map[string]any{"name": "URGENT"},
			wantCode: http.StatusOK, want: store.Label{Name: "URGENT", Color: "red", Description: "first"},
		},
		{
			name: "unknown label", id: "nope", body: map[string]any{"color": "blue"},
			wantCode: http.StatusNotFound,
		},
		{
			name: "bad name", body: map[string]any{"name": "no spaces allowed"},
			wantCode: http.StatusBadRequest, wantDetail: "name must",
		},
		{
			name: "bad color", body: map[string]any{"color": "chartreuse"},
			wantCode: http.StatusBadRequest, wantDetail: paletteList,
		},
		{
			name: "bad description", body: map[string]any{"description": "bell\x07"},
			wantCode: http.StatusBadRequest, wantDetail: "control characters",
		},
		{
			name: "rename onto another label", body: map[string]any{"name": "lighting"},
			wantCode: http.StatusConflict,
		},
		{
			name: "invalid JSON", body: "[", wantCode: http.StatusBadRequest, wantDetail: "invalid JSON",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			l, err := st.CreateLabel(t.Context(), store.Label{Name: "urgent", Color: "red", Description: "first"})
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			seedLabel(t, st, "Lighting", "amber")
			id := tc.id
			if id == "" {
				id = l.ID
			}
			n := &labelsRecordingNotifier{}
			rec := serveJSON(t, newLabelTestRouter(st, n), http.MethodPatch, "/api/v1/labels/"+id, tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d — body: %s", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantDetail != "" && !strings.Contains(problemDetail(t, rec), tc.wantDetail) {
				t.Errorf("detail = %q, want it to contain %q", problemDetail(t, rec), tc.wantDetail)
			}
			stored, err := st.GetLabel(t.Context(), l.ID)
			if err != nil {
				t.Fatalf("get stored: %v", err)
			}
			want := tc.want
			wantNotify := 1
			if tc.wantCode != http.StatusOK {
				want = store.Label{Name: "urgent", Color: "red", Description: "first"}
				wantNotify = 0
			} else {
				m := decodeMap(t, rec)
				if m["name"] != want.Name || m["color"] != want.Color || m["description"] != want.Description {
					t.Errorf("response = %v, want %+v", m, want)
				}
			}
			if stored.Name != want.Name || stored.Color != want.Color || stored.Description != want.Description {
				t.Errorf("stored = %+v, want name %q color %q description %q", stored, want.Name, want.Color, want.Description)
			}
			if n.labels != wantNotify {
				t.Errorf("NotifyLabels calls = %d, want %d", n.labels, wantNotify)
			}
		})
	}
}

func TestDeleteLabel(t *testing.T) {
	st := fake.New()
	l := seedLabel(t, st, "urgent", "red")
	n := &labelsRecordingNotifier{}
	r := newLabelTestRouter(st, n)

	if rec := serveJSON(t, r, http.MethodDelete, "/api/v1/labels/"+l.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204 — body: %s", rec.Code, rec.Body)
	}
	if n.labels != 1 {
		t.Errorf("NotifyLabels calls after delete = %d, want 1", n.labels)
	}
	if rec := serveJSON(t, r, http.MethodGet, "/api/v1/labels/"+l.ID, nil); rec.Code != http.StatusNotFound {
		t.Errorf("get after delete status = %d, want 404", rec.Code)
	}
	if rec := serveJSON(t, r, http.MethodDelete, "/api/v1/labels/"+l.ID, nil); rec.Code != http.StatusNotFound {
		t.Errorf("second delete status = %d, want 404", rec.Code)
	}
	if n.labels != 1 {
		t.Errorf("NotifyLabels calls after a failed delete = %d, want 1", n.labels)
	}
}

// ── usage counts and permissions over the real router ────────────────────────

// anonRouter is the real router with auth off.
func anonRouter(st store.Store) chi.Router {
	return NewRouter(
		Config{DisableRateLimit: true},
		Deps{Store: st, Products: product.NewCatalog(st), Auth: auth.Anonymous(), CookieName: "sqi_session", WorkerRevoker: storeRevoker{store: st}},
		newTestLogger(), metrics.New(), health.NewRegistry(),
	)
}

func TestLabels_UsageCountsByPermission(t *testing.T) {
	cases := []struct {
		name       string
		role       string // "" means auth off
		wantCounts bool
	}{
		{name: "auth off", wantCounts: true},
		{name: "read-only", role: "read-only", wantCounts: false},
		{name: "user", role: "user", wantCounts: false},
		{name: "operator", role: "operator", wantCounts: true},
		{name: "admin", role: "admin", wantCounts: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			l := seedLabel(t, st, "urgent", "red")
			if _, err := st.SetProductLabels(t.Context(), "script", []string{"urgent"}); err != nil {
				t.Fatalf("set product labels: %v", err)
			}
			job := seedJob(t, st, store.JobStatusPending)
			if _, err := st.SetJobLabels(t.Context(), job.ID, []string{"urgent"}); err != nil {
				t.Fatalf("set job labels: %v", err)
			}

			var srv *httptest.Server
			var cookie *http.Cookie
			if tc.role == "" {
				srv = httptest.NewServer(anonRouter(st))
				t.Cleanup(srv.Close)
			} else {
				seedAuthUser(t, st, "u", "pw-secret-1", tc.role)
				srv = newAuthTestServer(t, st)
				cookie = loginCookie(t, srv, "u", "pw-secret-1")
			}

			for _, path := range []string{"/api/v1/labels", "/api/v1/labels/" + l.ID} {
				resp := doRequest(t, http.MethodGet, srv.URL+path, nil, cookie)
				body, err := readAll(resp)
				resp.Body.Close()
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("GET %s status = %d — body: %s", path, resp.StatusCode, body)
				}
				var got map[string]any
				if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
					var items []map[string]any
					if err := json.Unmarshal(body, &items); err != nil || len(items) != 1 {
						t.Fatalf("GET %s = %s (%v), want one label", path, body, err)
					}
					got = items[0]
				} else if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("GET %s decode: %v", path, err)
				}
				jc, hasJC := got["job_count"]
				pc, hasPC := got["product_count"]
				if !tc.wantCounts {
					if hasJC || hasPC {
						t.Errorf("GET %s as %s = %s, want no job_count or product_count", path, tc.name, body)
					}
					continue
				}
				if jc != float64(1) || pc != float64(1) {
					t.Errorf("GET %s as %s: job_count = %v (%v), product_count = %v (%v), want 1 and 1",
						path, tc.name, jc, hasJC, pc, hasPC)
				}
			}
		})
	}
}

func TestLabels_UnusedLabelCountsAreZero(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "idle", "gray")
	srv := httptest.NewServer(anonRouter(st))
	t.Cleanup(srv.Close)
	resp := doRequest(t, http.MethodGet, srv.URL+"/api/v1/labels", nil, nil)
	defer resp.Body.Close()
	var items []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil || len(items) != 1 {
		t.Fatalf("decode: %v (%d items)", err, len(items))
	}
	if items[0]["job_count"] != float64(0) || items[0]["product_count"] != float64(0) {
		t.Errorf("unused label = %v, want job_count 0 and product_count 0", items[0])
	}
}

// TestLabels_ProductCountSkipsMissingProducts: product_count counts only the
// products that exist, built-in or stored. Defaults kept for a product that
// was deleted (or never existed) stay in the store but are not counted.
func TestLabels_ProductCountSkipsMissingProducts(t *testing.T) {
	st := fake.New()
	l := seedLabel(t, st, "urgent", "red")
	if _, err := st.CreateProduct(t.Context(), store.Product{
		ID: "p1", Name: "Custom-Render", Source: store.SourceCustom,
		Template: validTemplate, Format: store.TemplateFormatYAML,
	}); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	for _, name := range []string{"script", "custom-render", "deleted-product"} {
		if _, err := st.SetProductLabels(t.Context(), name, []string{"urgent"}); err != nil {
			t.Fatalf("set product labels on %s: %v", name, err)
		}
	}
	srv := httptest.NewServer(anonRouter(st))
	t.Cleanup(srv.Close)

	for _, path := range []string{"/api/v1/labels", "/api/v1/labels/" + l.ID} {
		resp := doRequest(t, http.MethodGet, srv.URL+path, nil, nil)
		body, err := readAll(resp)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var got map[string]any
		if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
			var items []map[string]any
			if err := json.Unmarshal(body, &items); err != nil || len(items) != 1 {
				t.Fatalf("GET %s = %s (%v), want one label", path, body, err)
			}
			got = items[0]
		} else if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("GET %s decode: %v", path, err)
		}
		if got["product_count"] != float64(2) {
			t.Errorf("GET %s product_count = %v, want 2 (script and Custom-Render, not deleted-product)", path, got["product_count"])
		}
	}

	byProduct, err := st.ListProductLabels(t.Context(), []string{"deleted-product"})
	if err != nil {
		t.Fatalf("ListProductLabels: %v", err)
	}
	if len(byProduct["deleted-product"]) != 1 {
		t.Errorf("defaults of the missing product = %v, want them kept", byProduct["deleted-product"])
	}
}

func TestLabels_WritePermissions(t *testing.T) {
	cases := []struct {
		role      string
		wantAllow bool
	}{
		{role: "read-only", wantAllow: false},
		{role: "user", wantAllow: false},
		{role: "operator", wantAllow: true},
		{role: "admin", wantAllow: true},
	}
	for _, tc := range cases {
		t.Run(tc.role, func(t *testing.T) {
			st := fake.New()
			existing := seedLabel(t, st, "existing", "red")
			seedAuthUser(t, st, "u", "pw-secret-1", tc.role)
			srv := newAuthTestServer(t, st)
			cookie := loginCookie(t, srv, "u", "pw-secret-1")

			steps := []struct {
				method, path string
				body         any
				allowed      int
			}{
				{http.MethodGet, "/api/v1/labels", nil, http.StatusOK},
				{http.MethodGet, "/api/v1/labels/" + existing.ID, nil, http.StatusOK},
				{http.MethodPost, "/api/v1/labels", map[string]any{"name": "new", "color": "blue"}, http.StatusCreated},
				{http.MethodPatch, "/api/v1/labels/" + existing.ID, map[string]any{"color": "green"}, http.StatusOK},
				{http.MethodDelete, "/api/v1/labels/" + existing.ID, nil, http.StatusNoContent},
			}
			for _, s := range steps {
				resp := doRequest(t, s.method, srv.URL+s.path, s.body, cookie)
				resp.Body.Close()
				want := s.allowed
				if !tc.wantAllow && s.method != http.MethodGet {
					want = http.StatusForbidden
				}
				if resp.StatusCode != want {
					t.Errorf("%s %s as %s: status = %d, want %d", s.method, s.path, tc.role, resp.StatusCode, want)
				}
			}
		})
	}
}

// ── product default labels ────────────────────────────────────────────────────

func TestPutProductLabels(t *testing.T) {
	cases := []struct {
		name       string
		role       string
		product    string
		body       any
		wantCode   int
		wantNames  []string // default_labels after the call, when 200
		wantDetail []string // substrings of the problem detail
	}{
		{
			name: "stored product", role: "operator", product: "maya-render",
			body:     map[string]any{"labels": []string{"urgent", "LIGHTING"}},
			wantCode: http.StatusOK, wantNames: []string{"Lighting", "urgent"},
		},
		{
			name: "built-in product", role: "operator", product: "script",
			body:     map[string]any{"labels": []string{"urgent"}},
			wantCode: http.StatusOK, wantNames: []string{"urgent"},
		},
		{
			name: "admin", role: "admin", product: "script",
			body:     map[string]any{"labels": []string{"urgent"}},
			wantCode: http.StatusOK, wantNames: []string{"urgent"},
		},
		{
			name: "clear", role: "operator", product: "maya-render",
			body:     map[string]any{"labels": []string{}},
			wantCode: http.StatusOK, wantNames: []string{},
		},
		{
			name: "unknown product", role: "operator", product: "nope",
			body:     map[string]any{"labels": []string{"urgent"}},
			wantCode: http.StatusNotFound,
		},
		{
			name: "unknown labels", role: "operator", product: "maya-render",
			body:     map[string]any{"labels": []string{"urgent", "missing-one", "missing-two"}},
			wantCode: http.StatusBadRequest, wantDetail: []string{"unknown label(s): missing-one, missing-two"},
		},
		{
			name: "too many labels", role: "operator", product: "maya-render",
			body:     map[string]any{"labels": seventeenLabelNames()},
			wantCode: http.StatusBadRequest, wantDetail: []string{"a product may carry at most 16 default labels"},
		},
		{
			name: "labels key missing", role: "operator", product: "maya-render",
			body:     map[string]any{},
			wantCode: http.StatusBadRequest, wantDetail: []string{"missing required field: labels"},
		},
		{
			name: "labels null", role: "operator", product: "maya-render",
			body:     `{"labels":null}`,
			wantCode: http.StatusBadRequest, wantDetail: []string{"missing required field: labels"},
		},
		{
			name: "invalid JSON", role: "operator", product: "maya-render",
			body:     `{"labels":`,
			wantCode: http.StatusBadRequest, wantDetail: []string{"invalid JSON"},
		},
		{
			name: "user forbidden", role: "user", product: "maya-render",
			body:     map[string]any{"labels": []string{"urgent"}},
			wantCode: http.StatusForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			seedLabel(t, st, "urgent", "red")
			seedLabel(t, st, "Lighting", "amber")
			for i := range 17 {
				seedLabel(t, st, fmt.Sprintf("bulk-%02d", i), "gray")
			}
			if _, err := product.NewCatalog(st).Create(t.Context(), store.Product{
				Name: "maya-render", Title: "Maya", Template: validTemplate, Format: store.TemplateFormatYAML,
			}); err != nil {
				t.Fatalf("seed product: %v", err)
			}
			if _, err := st.SetProductLabels(t.Context(), "maya-render", []string{"urgent"}); err != nil {
				t.Fatalf("seed defaults: %v", err)
			}
			seedAuthUser(t, st, "u", "pw-secret-1", tc.role)
			srv := newAuthTestServer(t, st)
			cookie := loginCookie(t, srv, "u", "pw-secret-1")

			var resp *http.Response
			if raw, ok := tc.body.(string); ok {
				resp = doRawRequest(t, http.MethodPut, srv.URL+"/api/v1/products/"+tc.product+"/labels", raw, cookie)
			} else {
				resp = doRequest(t, http.MethodPut, srv.URL+"/api/v1/products/"+tc.product+"/labels", tc.body, cookie)
			}
			body, err := readAll(resp)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status = %d, want %d — body: %s", resp.StatusCode, tc.wantCode, body)
			}
			for _, d := range tc.wantDetail {
				if !strings.Contains(string(body), d) {
					t.Errorf("body = %s, want it to contain %q", body, d)
				}
			}
			if tc.wantCode != http.StatusOK {
				defaults, err := st.ListProductLabels(t.Context(), []string{"maya-render"})
				if err != nil {
					t.Fatalf("list defaults: %v", err)
				}
				if got := defaults[store.ProductLabelKey("maya-render")]; len(got) != 1 || got[0].Name != "urgent" {
					t.Errorf("maya-render defaults after a refused call = %+v, want [urgent]", got)
				}
				return
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !strings.EqualFold(fmt.Sprint(m["name"]), tc.product) {
				t.Errorf("response name = %v, want %s", m["name"], tc.product)
			}
			if got := labelNamesOf(t, m["default_labels"]); !slices.Equal(got, tc.wantNames) {
				t.Errorf("default_labels = %v, want %v", got, tc.wantNames)
			}
		})
	}
}

// seventeenLabelNames names the 17 bulk-NN labels TestPutProductLabels seeds.
func seventeenLabelNames() []string {
	out := make([]string, 17)
	for i := range out {
		out[i] = fmt.Sprintf("bulk-%02d", i)
	}
	return out
}

// doRawRequest is doRequest with body sent verbatim.
func doRawRequest(t *testing.T, method, url, body string, cookie *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
		if u, perr := neturl.Parse(url); perr == nil {
			req.Header.Set("Origin", u.Scheme+"://"+u.Host)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func TestPutProductLabels_Notifies(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "urgent", "red")
	n := &labelsRecordingNotifier{}
	r := newLabelTestRouter(st, n)

	if rec := serveJSON(t, r, http.MethodPut, "/api/v1/products/script/labels", map[string]any{"labels": []string{"urgent"}}); rec.Code != http.StatusOK {
		t.Fatalf("status = %d — body: %s", rec.Code, rec.Body)
	}
	if n.labels != 1 {
		t.Errorf("NotifyLabels calls = %d, want 1", n.labels)
	}
	for _, body := range []any{map[string]any{"labels": []string{"nope"}}, map[string]any{}} {
		if rec := serveJSON(t, r, http.MethodPut, "/api/v1/products/script/labels", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 — body: %s", rec.Code, rec.Body)
		}
	}
	if rec := serveJSON(t, r, http.MethodPut, "/api/v1/products/nope/labels", map[string]any{"labels": []string{"urgent"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 — body: %s", rec.Code, rec.Body)
	}
	if n.labels != 1 {
		t.Errorf("NotifyLabels calls after refused calls = %d, want 1", n.labels)
	}
}

func TestProducts_DefaultLabelsOnReads(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "urgent", "red")
	r := newLabelTestRouter(st, nil)

	// None set: every product carries an empty array.
	rec := serveJSON(t, r, http.MethodGet, "/api/v1/products", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, p := range list {
		if got := labelNamesOf(t, p["default_labels"]); len(got) != 0 {
			t.Errorf("product %v default_labels = %v, want []", p["name"], got)
		}
	}
	rec = serveJSON(t, r, http.MethodGet, "/api/v1/products/script", nil)
	if got := labelNamesOf(t, decodeMap(t, rec)["default_labels"]); len(got) != 0 {
		t.Errorf("script default_labels = %v, want []", got)
	}

	if _, err := st.SetProductLabels(t.Context(), "script", []string{"urgent"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	rec = serveJSON(t, r, http.MethodGet, "/api/v1/products/script", nil)
	if got := labelNamesOf(t, decodeMap(t, rec)["default_labels"]); !slices.Equal(got, []string{"urgent"}) {
		t.Errorf("script default_labels = %v, want [urgent]", got)
	}
	rec = serveJSON(t, r, http.MethodGet, "/api/v1/products", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, p := range list {
		got := labelNamesOf(t, p["default_labels"])
		want := []string{}
		if p["name"] == "script" {
			want = []string{"urgent"}
		}
		if !slices.Equal(got, want) {
			t.Errorf("product %v default_labels = %v, want %v", p["name"], got, want)
		}
	}
}

func TestProducts_DefaultLabelsSurviveDeletion(t *testing.T) {
	st := fake.New()
	seedLabel(t, st, "urgent", "red")
	r := newLabelTestRouter(st, nil)
	create := map[string]any{"name": "p", "title": "P", "template": validTemplate, "format": "yaml"}

	if rec := serveJSON(t, r, http.MethodPost, "/api/v1/products", create); rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d — body: %s", rec.Code, rec.Body)
	} else if got := labelNamesOf(t, decodeMap(t, rec)["default_labels"]); len(got) != 0 {
		t.Errorf("new product default_labels = %v, want []", got)
	}
	if rec := serveJSON(t, r, http.MethodPut, "/api/v1/products/p/labels", map[string]any{"labels": []string{"urgent"}}); rec.Code != http.StatusOK {
		t.Fatalf("set status = %d — body: %s", rec.Code, rec.Body)
	}
	if rec := serveJSON(t, r, http.MethodDelete, "/api/v1/products/p", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d — body: %s", rec.Code, rec.Body)
	}
	rec := serveJSON(t, r, http.MethodPost, "/api/v1/products", create)
	if rec.Code != http.StatusCreated {
		t.Fatalf("recreate status = %d — body: %s", rec.Code, rec.Body)
	}
	if got := labelNamesOf(t, decodeMap(t, rec)["default_labels"]); !slices.Equal(got, []string{"urgent"}) {
		t.Errorf("recreated product default_labels = %v, want [urgent]", got)
	}
	rec = serveJSON(t, r, http.MethodGet, "/api/v1/products/p", nil)
	if got := labelNamesOf(t, decodeMap(t, rec)["default_labels"]); !slices.Equal(got, []string{"urgent"}) {
		t.Errorf("GET recreated product default_labels = %v, want [urgent]", got)
	}
}
