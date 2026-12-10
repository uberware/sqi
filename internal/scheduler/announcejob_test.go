// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"log/slog"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

func newAnnounceScheduler(st store.Store, n *jobRecordingNotifier) *Scheduler {
	return New(DefaultConfig(), st, nil, nil, slog.New(slog.DiscardHandler), n, nil)
}

// TestAnnounceJob_ReadsCommittedRow writes a job twice, the second time with a
// clock older than the first write's stamp, so the store stamps the row ahead
// of the caller's time. Each event must carry the row's stamp and the second
// must be later than the first.
func TestAnnounceJob_ReadsCommittedRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := fake.New()
	job, _, _ := seedCancelJob(t, st)
	n := &jobRecordingNotifier{}
	s := newAnnounceScheduler(st, n)

	future := time.Now().UTC().Add(time.Hour)
	if err := st.PauseJob(ctx, job.ID, future); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}
	s.announceJob(ctx, job.ID, "")
	if err := st.ResumeJob(ctx, job.ID, future.Add(-time.Minute)); err != nil {
		t.Fatalf("ResumeJob: %v", err)
	}
	s.announceJob(ctx, job.ID, "")

	if len(n.jobs) != 2 {
		t.Fatalf("got %d events, want 2", len(n.jobs))
	}
	got, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !n.jobs[1].UpdatedAt.Equal(got.UpdatedAt) {
		t.Errorf("second event UpdatedAt = %v, want the row's %v", n.jobs[1].UpdatedAt, got.UpdatedAt)
	}
	if !n.jobs[1].UpdatedAt.After(n.jobs[0].UpdatedAt) {
		t.Errorf("second event %v is not after the first %v", n.jobs[1].UpdatedAt, n.jobs[0].UpdatedAt)
	}
	if n.jobs[0].Status != string(store.JobStatusPaused) || n.jobs[1].Status != string(got.Status) {
		t.Errorf("statuses = %q, %q; want paused then %q", n.jobs[0].Status, n.jobs[1].Status, got.Status)
	}
	if n.jobs[1].Name != job.Name || n.jobs[1].QueueID != job.QueueID {
		t.Errorf("event omits the row's name or queue: %+v", n.jobs[1])
	}
}

func TestAnnounceJob_DeletedJobSendsNothing(t *testing.T) {
	t.Parallel()
	n := &jobRecordingNotifier{}
	s := newAnnounceScheduler(fake.New(), n)
	s.announceJob(t.Context(), "no-such-job", "")
	if len(n.jobs) != 0 {
		t.Errorf("got %d events for a missing job, want 0", len(n.jobs))
	}
}
