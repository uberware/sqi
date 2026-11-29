// SPDX-License-Identifier: AGPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// TestJobNote_EndToEnd submits a job with a note through the real server,
// runs it to completion, edits the note on the finished job and finds the job
// by searching the new note.
func TestJobNote_EndToEnd(t *testing.T) {
	ts := startServer(t)
	farmID, queueID := seedFarmAndQueue(t, ts)

	const workerID = "worker-integ-note"
	worker := newMockWorker(t, "nats://"+ts.NATSAddr, workerID, farmID, queueID)
	worker.register()
	worker.startHeartbeat(5 * time.Second)
	pollWorkerOnline(t, ts, workerID, 10*time.Second)

	submitURL := fmt.Sprintf("%s?farm_id=%s&queue_id=%s&owner=test&note=%s",
		apiURL(ts, "/api/v1/jobs"), farmID, queueID, url.QueryEscape("first pass"))
	var created struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	mustDoJSONClient(t, clientFor(ts), http.MethodPost, submitURL, []byte(minimalJobYAML),
		"application/x-yaml", http.StatusCreated, &created)
	if created.Note != "first pass" {
		t.Fatalf("submitted note = %q, want first pass", created.Note)
	}

	assign := worker.pullAssignment(15 * time.Second)
	worker.publishStatus(assign, "running", nil)
	exitCode := 0
	worker.publishStatus(assign, "succeeded", &exitCode)
	if got := pollJobStatus(t, ts, created.ID, []string{"completed", "failed", "canceled"}, 20*time.Second); got != "completed" {
		t.Fatalf("job final status = %q, want completed", got)
	}

	var edited struct {
		Note   string `json:"note"`
		Status string `json:"status"`
	}
	mustDoJSONClient(t, clientFor(ts), http.MethodPut, apiURL(ts, "/api/v1/jobs/"+created.ID+"/note"),
		[]byte(`{"note":"approved by lighting"}`), "application/json", http.StatusOK, &edited)
	if edited.Note != "approved by lighting" || edited.Status != "completed" {
		t.Fatalf("after PUT note: note %q status %q, want approved by lighting, completed", edited.Note, edited.Status)
	}

	var page struct {
		Items []struct {
			ID   string `json:"id"`
			Note string `json:"note"`
		} `json:"items"`
	}
	mustDoJSONClient(t, clientFor(ts), http.MethodGet, apiURL(ts, "/api/v1/jobs?search=lighting"),
		nil, "", http.StatusOK, &page)
	if len(page.Items) != 1 || page.Items[0].ID != created.ID || page.Items[0].Note != "approved by lighting" {
		t.Fatalf("search lighting = %+v, want only job %s with its new note", page.Items, created.ID)
	}
}
