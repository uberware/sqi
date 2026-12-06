// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

import (
	"errors"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// TestWorkerRegistersAgainWhenTheServerLosesItsRegistration pins recovery from
// a lost registration. A running worker's row is taken offline and deleted, as
// offline-worker retention or an operator would after a long outage, so the
// server holds no record of a worker that keeps asking for work. The server
// then refuses its lease requests as "not registered", and the worker, once
// its own registration is older than the re-register interval (30 s),
// registers again and is leased work.
func TestWorkerRegistersAgainWhenTheServerLosesItsRegistration(t *testing.T) {
	ts := startServer(t)
	farmID, queueID := seedFarmAndQueue(t, ts)
	workerID := startRealWorker(t, ts, farmID, queueID)
	st := openTestStore(t, ts.Store)

	w, err := st.GetWorker(t.Context(), workerID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	removeWorkerRow(t, st, w)

	deadline := time.Now().Add(90 * time.Second)
	for {
		got, err := st.GetWorker(t.Context(), workerID)
		if err == nil && got.Status == store.WorkerStatusOnline {
			break
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetWorker: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker %s not registered again within 90s of its row being deleted", workerID)
		}
		time.Sleep(500 * time.Millisecond)
	}

	jobID := submitJob(t, ts, farmID, queueID)
	if status := pollJobStatus(t, ts, jobID, []string{"completed", "failed", "canceled"}, 60*time.Second); status != "completed" {
		t.Fatalf("job after registering again = %q, want completed", status)
	}
}

// removeWorkerRow takes w offline and deletes its row. A heartbeat recorded
// between the two makes the server ask the (offline) worker to register again
// over the control channel, which puts it back online and makes the delete
// fail; the removal is then retried, so the recovery the test sees can only
// come from the lease refusal.
func removeWorkerRow(t *testing.T, st store.Store, w store.Worker) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		if _, _, err := st.OfflineWorker(t.Context(), w.ID, w.InstanceID, time.Now().UTC()); err != nil {
			t.Fatalf("OfflineWorker: %v", err)
		}
		err := st.DeleteWorkerIfRemovable(t.Context(), w.ID)
		if err == nil {
			return
		}
		if attempt == 5 {
			t.Fatalf("DeleteWorkerIfRemovable after %d attempts: %v", attempt, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
