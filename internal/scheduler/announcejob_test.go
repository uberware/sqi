// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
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
	if len(n.jobs) != 0 || len(n.missed) != 0 {
		t.Errorf("got %d events and %d missed for a missing job, want none", len(n.jobs), len(n.missed))
	}
}

// failingGetJob is a store whose GetJob fails with err.
type failingGetJob struct {
	store.Store

	err error
}

func (f failingGetJob) GetJob(context.Context, string) (store.Job, error) {
	return store.Job{}, f.err
}

// ctxGetJob is a store whose GetJob fails once its context is done, as a
// database read does.
type ctxGetJob struct{ store.Store }

func (c ctxGetJob) GetJob(ctx context.Context, id string) (store.Job, error) {
	if err := ctx.Err(); err != nil {
		return store.Job{}, err
	}
	return c.Store.GetJob(ctx, id)
}

// TestAnnounceJob_ReadFailureMarksMissed checks that a job whose row cannot be
// read after a write is reported as missed, so its subscribers re-read it.
func TestAnnounceJob_ReadFailureMarksMissed(t *testing.T) {
	t.Parallel()
	n := &jobRecordingNotifier{}
	s := newAnnounceScheduler(failingGetJob{Store: fake.New(), err: errors.New("connection reset")}, n)
	s.announceJob(t.Context(), "j1", "")
	if len(n.jobs) != 0 {
		t.Errorf("got %d events, want 0", len(n.jobs))
	}
	if !slices.Equal(n.missed, []string{"j1"}) {
		t.Errorf("missed = %v, want [j1]", n.missed)
	}
}

// TestAnnounceJob_CanceledContextStillAnnounces checks that a caller whose
// context ends after its write, such as an HTTP client that disconnected,
// still announces the committed row.
func TestAnnounceJob_CanceledContextStillAnnounces(t *testing.T) {
	t.Parallel()
	st := fake.New()
	job, _, _ := seedCancelJob(t, st)
	n := &jobRecordingNotifier{}
	s := newAnnounceScheduler(ctxGetJob{st}, n)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.announceJob(ctx, job.ID, "")
	if len(n.jobs) != 1 || n.jobs[0].JobID != job.ID {
		t.Fatalf("events = %+v, want one for %s", n.jobs, job.ID)
	}
	if len(n.missed) != 0 {
		t.Errorf("missed = %v, want none", n.missed)
	}
}

// TestAnnounceJobCanceled_ReadFailureMarksMissed checks the cancel path: when
// the row cannot be read to see whether the cancel moved it, subscribers are
// told they missed an event.
func TestAnnounceJobCanceled_ReadFailureMarksMissed(t *testing.T) {
	t.Parallel()
	n := &jobRecordingNotifier{}
	s := newAnnounceScheduler(failingGetJob{Store: fake.New(), err: errors.New("connection reset")}, n)
	s.announceJobCanceled(t.Context(), "j1")
	if len(n.jobs) != 0 || !slices.Equal(n.missed, []string{"j1"}) {
		t.Errorf("events = %d, missed = %v; want 0 and [j1]", len(n.jobs), n.missed)
	}
}
