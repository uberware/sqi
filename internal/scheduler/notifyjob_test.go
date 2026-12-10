// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Every write that moves a job's status must reach Notifier.NotifyJob, or a
// subscriber to the job (the web UI's jobs feed, a client waiting for the job
// to finish) never hears of the move.

import (
	"log/slog"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// newNotifyingScheduler returns a scheduler over st and bus that records its
// job events.
func newNotifyingScheduler(st store.Store, bus busClient) (*Scheduler, *jobRecordingNotifier) {
	n := &jobRecordingNotifier{}
	return New(DefaultConfig(), st, bus, nil, slog.New(slog.DiscardHandler), n, nil), n
}

// TestNotifyJob_OnCancel pins that a job cancel announces the job's move to
// canceled, whether or not a task was in flight.
func TestNotifyJob_OnCancel(t *testing.T) {
	cases := []struct {
		name  string
		tasks []cancelTask
	}{
		{"no tasks", nil},
		{"ready task", []cancelTask{{status: store.TaskStatusReady}}},
		{"running task", []cancelTask{{status: store.TaskStatusRunning, worker: "worker-1"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			s, n := newNotifyingScheduler(st, &stubBus{})
			job, _, _ := seedCancelJob(t, st, tc.tasks...)

			if err := s.CancelJob(t.Context(), job.ID); err != nil {
				t.Fatalf("CancelJob: %v", err)
			}
			if !n.hasJobStatus(job.ID, string(store.JobStatusCanceled)) {
				t.Fatalf("job events = %+v, want one for %s with status canceled", n.jobs, job.ID)
			}
		})
	}
}

// TestNotifyJob_CancelOfFinishedJobAnnouncesNothing pins that a cancel that
// finds the job already completed does not announce it as canceled.
func TestNotifyJob_CancelOfFinishedJobAnnouncesNothing(t *testing.T) {
	st := newCheckedFake(t)
	s, n := newNotifyingScheduler(st, &stubBus{})
	storetest.NewJob("j1", "f1", "q1").As(store.JobStatusCompleted).
		Step("s1", store.StepStatusCompleted).
		Task("t1", "s1", store.TaskStatusSucceeded).
		Submit(t, st)

	if err := s.CancelJob(t.Context(), "j1"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	if len(n.jobs) != 0 {
		t.Fatalf("job events = %+v, want none", n.jobs)
	}
}

// TestNotifyJob_OnWorkerRetryResume pins that resuming a parked job from a
// worker's failure retry announces the job's move out of paused, even when
// the job has no failed task of the worker's left to retry (so no retry
// write follows the resume to announce it).
func TestNotifyJob_OnWorkerRetryResume(t *testing.T) {
	f := newWorkerRetryFixture(t)
	s, n := newNotifyingScheduler(f.st, nil)
	since := time.Now().UTC().Add(-time.Minute)
	a := f.job("ja", 1)
	storetest.FailAndRequeue(f.t, f.st, store.LeaseRequest{TaskID: a[0], WorkerID: "w1"}, time.Now().UTC())
	f.park("ja", "failure limit reached (3)")

	got, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: since})
	if err != nil {
		t.Fatalf("RetryWorkerFailures: %v", err)
	}
	if got.ResumedJobs != 1 {
		t.Fatalf("ResumedJobs = %d, want 1", got.ResumedJobs)
	}
	if !n.hasJobStatus("ja", string(store.JobStatusPending)) {
		t.Fatalf("job events = %+v, want one for ja with status pending", n.jobs)
	}
}
