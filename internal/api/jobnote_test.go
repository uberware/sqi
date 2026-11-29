// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/ws"
)

func TestNormalizeJobNote(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    string
		problem bool
	}{
		{name: "empty", raw: "", want: ""},
		{name: "only whitespace", raw: " \n\t ", want: ""},
		{name: "trimmed", raw: "  hi \n", want: "hi"},
		{name: "line endings normalized", raw: "a\r\nb\rc", want: "a\nb\nc"},
		{name: "tab kept", raw: "col1\tcol2", want: "col1\tcol2"},
		{name: "inner blank line kept", raw: "one\n\ntwo", want: "one\n\ntwo"},
		{name: "NUL rejected", raw: "a\x00b", problem: true},
		{name: "escape rejected", raw: "a\x1bb", problem: true},
		{name: "DEL rejected", raw: "a\x7fb", problem: true},
		{name: "C1 control rejected", raw: "a\u0085b", problem: true},
		{name: "invalid UTF-8 rejected", raw: "\xff", problem: true},
		{name: "1000 emoji accepted", raw: strings.Repeat("😀", 1000), want: strings.Repeat("😀", 1000)},
		{name: "1001 emoji rejected", raw: strings.Repeat("😀", 1001), problem: true},
		{name: "counted after trimming", raw: strings.Repeat("a", 1000) + "\n\n", want: strings.Repeat("a", 1000)},
		{name: "CRLF counted as one", raw: strings.Repeat("a\r\n", 333) + "a", want: strings.Repeat("a\n", 333) + "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, problem := normalizeJobNote(tc.raw)
			if tc.problem {
				if problem == "" {
					t.Fatalf("normalizeJobNote(%q) = %q, no problem; want a problem", tc.raw, got)
				}
				return
			}
			if problem != "" {
				t.Fatalf("normalizeJobNote(%q) problem = %q, want none", tc.raw, problem)
			}
			if got != tc.want {
				t.Fatalf("normalizeJobNote(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestNormalizeJobNote_LengthProblemNamesTheLimit(t *testing.T) {
	_, problem := normalizeJobNote(strings.Repeat("a", 1001))
	if !strings.Contains(problem, "1000") || !strings.Contains(problem, "1001") {
		t.Fatalf("problem = %q, want it to name the limit 1000 and the length 1001", problem)
	}
}

func TestSubmitJob_Note(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		wantCode int
		wantNote string
	}{
		{"note", "&note=v3%20lighting", http.StatusCreated, "v3 lighting"},
		{"normalized", "&note=%20%20a%0D%0Ab%20", http.StatusCreated, "a\nb"},
		{"omitted", "", http.StatusCreated, ""},
		{"NUL rejected", "&note=a%00b", http.StatusBadRequest, ""},
		{"too long", "&note=" + strings.Repeat("a", 1001), http.StatusBadRequest, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			farm, queue := seedFarmQueue(t, st)
			r := newJobRouter(st, &fakeScheduler{})

			req := newReq(t, http.MethodPost,
				"/api/v1/jobs?farm_id="+farm.ID+"&queue_id="+queue.ID+tc.query,
				strings.NewReader(minimalOpenJDJSON("NoteTest")))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			if rr.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d — body: %s", rr.Code, tc.wantCode, rr.Body)
			}
			if tc.wantCode != http.StatusCreated {
				if !strings.Contains(rr.Body.String(), "note must") {
					t.Errorf("body = %s, want the note problem", rr.Body)
				}
				page, err := st.ListJobs(t.Context(), store.ListJobsOptions{Pagination: store.Pagination{Limit: 10}})
				if err != nil || len(page.Items) != 0 {
					t.Fatalf("jobs after a rejected note = %d (%v), want none", len(page.Items), err)
				}
				return
			}
			raw := decodeMap(t, rr)
			if got, ok := raw["note"]; tc.wantNote == "" && ok {
				t.Errorf("response note = %v, want the key omitted", got)
			} else if tc.wantNote != "" && got != tc.wantNote {
				t.Errorf("response note = %v, want %q", got, tc.wantNote)
			}
			id, ok := raw["id"].(string)
			if !ok {
				t.Fatalf("response id = %v, want a string", raw["id"])
			}
			if stored, err := st.GetJob(t.Context(), id); err != nil || stored.Note != tc.wantNote {
				t.Errorf("stored note = %q (%v), want %q", stored.Note, err, tc.wantNote)
			}
		})
	}
}

func TestProducts_SubmitNote(t *testing.T) {
	cases := []struct {
		name     string
		note     string
		wantCode int
		wantNote string
	}{
		{"trimmed", "  hi  ", http.StatusCreated, "hi"},
		{"NUL rejected", "a\x00b", http.StatusBadRequest, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newProductTestServer(t)
			farmID, queueID := seedProductSubmitPrereqs(t, srv)

			body := jsonBody(t, map[string]any{
				"farm_id": farmID, "queue_id": queueID, "note": tc.note,
				"parameters": map[string]string{"Command": "echo hi"},
			})
			req := newReq(t, http.MethodPost, "/api/v1/products/script/jobs", bytes.NewReader(body.Bytes()))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("submit status = %d, want %d — body=%s", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantCode != http.StatusCreated {
				if !strings.Contains(rec.Body.String(), "note must") {
					t.Errorf("body = %s, want the note problem", rec.Body)
				}
				return
			}
			var resp jobResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Note != tc.wantNote {
				t.Errorf("note = %q, want %q", resp.Note, tc.wantNote)
			}
		})
	}
}

// newNoteRouter serves the note route plus the job routes a note test reads
// and edits through, with notifier receiving the job events.
func newNoteRouter(st store.Store, notifier ws.Notifier) chi.Router {
	h := newJobHandler(st, openjd.NewSubmitter(st), &fakeScheduler{}, notifier,
		newTestLogger(), testRetryDefaults, false, 0)
	r := chi.NewRouter()
	r.Get("/api/v1/jobs/{id}", h.getJob)
	r.Patch("/api/v1/jobs/{id}", h.patchJob)
	r.Put("/api/v1/jobs/{id}/note", h.putJobNote)
	return r
}

// putNote sends PUT /jobs/{id}/note with body and returns the recorder.
func putNote(t *testing.T, r http.Handler, jobID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := newReq(t, http.MethodPut, "/api/v1/jobs/"+jobID+"/note", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestPutJobNote(t *testing.T) {
	statuses := []store.JobStatus{
		store.JobStatusPending, store.JobStatusRunning, store.JobStatusPaused,
		store.JobStatusCompleted, store.JobStatusFailed, store.JobStatusCanceled,
	}
	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			st := fake.New()
			job := seedJob(t, st, status)
			rr := putNote(t, newNoteRouter(st, ws.NoopNotifier{}), job.ID, `{"note":"  approved\r\n"}`)
			if rr.Code != http.StatusOK {
				t.Fatalf("PUT note on a %s job: code = %d, want 200 — body: %s", status, rr.Code, rr.Body)
			}
			var resp jobResponse
			if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Note != "approved" || resp.Status != string(status) {
				t.Fatalf("response note %q status %s, want approved, %s", resp.Note, resp.Status, status)
			}
			if stored, err := st.GetJob(t.Context(), job.ID); err != nil || stored.Note != "approved" {
				t.Fatalf("stored note = %q (%v), want approved", stored.Note, err)
			}
		})
	}
}

func TestPutJobNote_Clears(t *testing.T) {
	st := fake.New()
	job := seedJob(t, st, store.JobStatusCompleted)
	r := newNoteRouter(st, ws.NoopNotifier{})
	if rr := putNote(t, r, job.ID, `{"note":"temporary"}`); rr.Code != http.StatusOK {
		t.Fatalf("set: code = %d — body: %s", rr.Code, rr.Body)
	}
	rr := putNote(t, r, job.ID, `{"note":""}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("clear: code = %d, want 200 — body: %s", rr.Code, rr.Body)
	}
	if raw := decodeMap(t, rr); raw["note"] != nil {
		t.Fatalf("cleared response note = %v, want the key omitted", raw["note"])
	}
}

func TestPutJobNote_RejectsBadBodies(t *testing.T) {
	for name, body := range map[string]string{
		"empty object": `{}`,
		"null note":    `{"note":null}`,
		"NUL":          `{"note":"a\u0000b"}`,
		"too long":     `{"note":"` + strings.Repeat("a", 1001) + `"}`,
		"not JSON":     `note=x`,
		"wrong type":   `{"note":5}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := fake.New()
			job := seedJob(t, st, store.JobStatusPending)
			if _, err := st.SetJobNote(t.Context(), job.ID, "keep"); err != nil {
				t.Fatalf("SetJobNote: %v", err)
			}
			rr := putNote(t, newNoteRouter(st, ws.NoopNotifier{}), job.ID, body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400 — body: %s", rr.Code, rr.Body)
			}
			if stored, err := st.GetJob(t.Context(), job.ID); err != nil || stored.Note != "keep" {
				t.Fatalf("stored note = %q (%v), want keep", stored.Note, err)
			}
		})
	}
}

func TestPutJobNote_NotFound(t *testing.T) {
	rr := putNote(t, newNoteRouter(fake.New(), ws.NoopNotifier{}), "no-such-job", `{"note":"x"}`)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404 — body: %s", rr.Code, rr.Body)
	}
}

func TestPutJobNote_ThenPatchKeepsNote(t *testing.T) {
	st := fake.New()
	job := seedJob(t, st, store.JobStatusPending)
	r := newNoteRouter(st, ws.NoopNotifier{})
	if rr := putNote(t, r, job.ID, `{"note":"keep me"}`); rr.Code != http.StatusOK {
		t.Fatalf("PUT: code = %d — body: %s", rr.Code, rr.Body)
	}
	req := newReq(t, http.MethodPatch, "/api/v1/jobs/"+job.ID, strings.NewReader(`{"priority":80}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH: code = %d — body: %s", rr.Code, rr.Body)
	}
	var resp jobResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Note != "keep me" || resp.Priority != 80 {
		t.Fatalf("after PATCH: note %q priority %d, want keep me, 80", resp.Note, resp.Priority)
	}
}

func TestPutJobNote_NotifiesNote(t *testing.T) {
	st := fake.New()
	job := seedJob(t, st, store.JobStatusCompleted)
	notifier := &recordingJobNotifier{}
	if rr := putNote(t, newNoteRouter(st, notifier), job.ID, `{"note":"approved"}`); rr.Code != http.StatusOK {
		t.Fatalf("PUT: code = %d — body: %s", rr.Code, rr.Body)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("NotifyJob called %d times, want 1", len(notifier.events))
	}
	got := notifier.events[0]
	if got.JobID != job.ID || got.Change != ws.JobChangeNote || got.Owner != job.Owner {
		t.Fatalf("event = %+v, want job %s owner %q change %q", got, job.ID, job.Owner, ws.JobChangeNote)
	}
}

func TestPutJobNote_RejectedNoteSendsNoEvent(t *testing.T) {
	st := fake.New()
	job := seedJob(t, st, store.JobStatusPending)
	notifier := &recordingJobNotifier{}
	if rr := putNote(t, newNoteRouter(st, notifier), job.ID, `{}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT {}: code = %d, want 400", rr.Code)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("NotifyJob called %d times for a rejected note, want 0", len(notifier.events))
	}
}
