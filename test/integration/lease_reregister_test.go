// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/server"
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
// fail; the removal is then retried until the row is gone.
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

// startServerWithShortWorkerTimeout starts a server that takes a silent
// worker offline after 10 s, sweeping every 2 s, so a test of what follows
// does not wait out the 30 s default. The sweep's grace after the bus comes
// up is cut to 1 s as well: by default it covers a worker's longest redial
// wait (about 2.8 min here), and the sweep acts on nothing until it passes.
func startServerWithShortWorkerTimeout(t *testing.T) *testServer {
	t.Helper()
	return startServerWith(t, func(c *server.Config) {
		c.Scheduler.WorkerTimeout = 10 * time.Second
		c.Scheduler.HeartbeatSweepInterval = 2 * time.Second
		c.Scheduler.BusReconnectGrace = time.Second
	})
}

// waitForWorkerInstance waits up to within for workerID's row to be online
// with instance ID want, and returns it.
func waitForWorkerInstance(t *testing.T, st store.Store, workerID, want string, within time.Duration) store.Worker {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		w, err := st.GetWorker(t.Context(), workerID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if w.Status == store.WorkerStatusOnline && w.InstanceID == want {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker %s not online as instance %q within %v: status %s, instance %q",
				workerID, want, within, w.Status, w.InstanceID)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestWorkerRegistersAgainWhenAnotherInstanceIsStored pins recovery from a
// restart whose registration was lost while the previous process's row
// survives. The test stands a "ghost" process's registration in for that row
// over a live worker. The live worker's heartbeats are then not recorded (they
// come from another instance), so the ghost row goes stale, the sweep takes it
// offline, the worker's lease requests are refused as "not registered", and
// it registers again and is leased work.
func TestWorkerRegistersAgainWhenAnotherInstanceIsStored(t *testing.T) {
	ts := startServerWithShortWorkerTimeout(t)
	farmID, queueID := seedFarmAndQueue(t, ts)
	workerID := startRealWorker(t, ts, farmID, queueID)
	st := openTestStore(t, ts.Store)

	w, err := st.GetWorker(t.Context(), workerID)
	if err != nil || w.InstanceID == "" {
		t.Fatalf("GetWorker = (instance %q, %v), want a live worker with an instance ID", w.InstanceID, err)
	}
	live := w.InstanceID
	ghost := w
	ghost.InstanceID = "ghost"
	now := time.Now().UTC()
	ghost.LastHeartbeatAt = &now
	if _, _, err := st.RegisterWorker(t.Context(), ghost); err != nil {
		t.Fatalf("RegisterWorker(ghost): %v", err)
	}

	waitForWorkerInstance(t, st, workerID, live, 120*time.Second)

	jobID := submitJob(t, ts, farmID, queueID)
	if status := pollJobStatus(t, ts, jobID, []string{"completed", "failed", "canceled"}, 60*time.Second); status != "completed" {
		t.Fatalf("job after registering again = %q, want completed", status)
	}
}

// TestSecondProcessWithTheSameWorkerIDIsToldItsIDIsInUse pins what happens
// when two live processes share a worker ID, as a copied data directory or a
// cloned machine image makes them: the process whose registration is stored
// keeps it and is leased work, and the other logs an Error naming the problem
// instead of taking the ID back.
func TestSecondProcessWithTheSameWorkerIDIsToldItsIDIsInUse(t *testing.T) {
	ts := startServerWithShortWorkerTimeout(t)
	farmID, queueID := seedFarmAndQueue(t, ts)
	st := openTestStore(t, ts.Store)

	dirA, dirB := t.TempDir(), t.TempDir()
	outA := &lockedBuffer{}
	startRealWorkerTo(t, ts, farmID, queueID, nil, []string{"SQI_WORKER_DATA_DIR=" + dirA}, false, outA)
	workerID := pollForOnlineWorker(t, ts, farmID, 30*time.Second)
	first, err := st.GetWorker(t.Context(), workerID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}

	id, err := os.ReadFile(filepath.Join(dirA, "worker.id"))
	if err != nil {
		t.Fatalf("read worker.id: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "worker.id"), id, 0o600); err != nil {
		t.Fatalf("copy worker.id: %v", err)
	}
	startRealWorkerTo(t, ts, farmID, queueID, nil, []string{"SQI_WORKER_DATA_DIR=" + dirB}, false, nil)

	// B registers last, so its registration is the stored one.
	deadline := time.Now().Add(30 * time.Second)
	var second store.Worker
	for {
		second, err = st.GetWorker(t.Context(), workerID)
		if err == nil && second.InstanceID != "" && second.InstanceID != first.InstanceID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the second process did not register within 30s (instance %q, %v)", second.InstanceID, err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	const inUse = "another worker process is registered with this worker ID"
	deadline = time.Now().Add(90 * time.Second)
	for !strings.Contains(outA.String(), inUse) {
		if time.Now().After(deadline) {
			t.Fatalf("the first process did not log %q within 90s; its output:\n%s", inUse, outA.String())
		}
		time.Sleep(500 * time.Millisecond)
	}

	jobID := submitJob(t, ts, farmID, queueID)
	if status := pollJobStatus(t, ts, jobID, []string{"completed", "failed", "canceled"}, 60*time.Second); status != "completed" {
		t.Fatalf("job with two processes on one worker ID = %q, want completed", status)
	}
	if w, err := st.GetWorker(t.Context(), workerID); err != nil || w.InstanceID != second.InstanceID {
		t.Fatalf("stored instance = (%q, %v), want still the second process's %q: the two traded the ID",
			w.InstanceID, err, second.InstanceID)
	}
}
