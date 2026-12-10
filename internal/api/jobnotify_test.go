// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// newNotifyingJobRouter routes PATCH /api/v1/jobs/{id} to a handler over st
// that records its job events.
func newNotifyingJobRouter(st store.Store) (*chi.Mux, *recordingJobNotifier) {
	notifier := &recordingJobNotifier{}
	h := newJobHandler(st, openjd.NewSubmitter(st), &fakeScheduler{}, notifier,
		newTestLogger(), testRetryDefaults, false, 0)
	r := chi.NewRouter()
	r.Patch("/api/v1/jobs/{id}", h.patchJob)
	return r, notifier
}

// TestNotifyJob_OnPause pins that a PATCH pause announces the job's move to
// paused, as a status change (no Change marker) carrying the job's owner.
func TestNotifyJob_OnPause(t *testing.T) {
	for _, from := range []store.JobStatus{store.JobStatusPending, store.JobStatusRunning} {
		t.Run(string(from), func(t *testing.T) {
			st := fake.New()
			j := seedJob(t, st, from)
			r, notifier := newNotifyingJobRouter(st)

			patchAction(t, r, j.ID, "pause")
			assertOneStatusEvent(t, notifier, j.ID, store.JobStatusPaused)
		})
	}
}

// TestNotifyJob_OnResume pins that a PATCH resume announces the job's move
// out of paused: to pending, or to blocked for a job that still holds its
// cross-job dependencies.
func TestNotifyJob_OnResume(t *testing.T) {
	t.Run("to pending", func(t *testing.T) {
		st := fake.New()
		j := seedJob(t, st, store.JobStatusPaused)
		r, notifier := newNotifyingJobRouter(st)

		patchAction(t, r, j.ID, "resume")
		assertOneStatusEvent(t, notifier, j.ID, store.JobStatusPending)
	})
	t.Run("to blocked", func(t *testing.T) {
		st := fake.New()
		held := seedHeldJob(t, st, store.JobStatusPending)
		r, notifier := newNotifyingJobRouter(st)

		patchAction(t, r, held.ID, "pause")
		notifier.events = nil
		patchAction(t, r, held.ID, "resume")
		assertOneStatusEvent(t, notifier, held.ID, store.JobStatusBlocked)
	})
}

// assertOneStatusEvent fails unless notifier recorded exactly one event, a
// status change of jobID to want.
func assertOneStatusEvent(t *testing.T, notifier *recordingJobNotifier, jobID string, want store.JobStatus) {
	t.Helper()
	if len(notifier.events) != 1 {
		t.Fatalf("job events = %+v, want exactly one", notifier.events)
	}
	got := notifier.events[0]
	if got.JobID != jobID || got.Status != string(want) || got.Change != "" {
		t.Errorf("event = %+v, want job %s status %s with no Change", got, jobID, want)
	}
}
