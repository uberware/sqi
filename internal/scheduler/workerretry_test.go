// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"errors"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	fakestore "github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

type workerRetryFixture struct {
	t  *testing.T
	st *fakestore.Store
}

func newWorkerRetryFixture(t *testing.T) *workerRetryFixture {
	t.Helper()
	st := fakestore.New()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "f1", Name: "f1"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: "f1", Name: "q1"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	now := time.Now().UTC()
	for _, id := range []string{"w1", "w2"} {
		if _, _, err := st.RegisterWorker(ctx, store.Worker{
			ID: id, FarmID: "f1", Hostname: id,
			Status: store.WorkerStatusOnline, CPUCount: 4, LastHeartbeatAt: &now,
		}); err != nil {
			t.Fatalf("RegisterWorker: %v", err)
		}
	}
	return &workerRetryFixture{t: t, st: st}
}

// job submits a running job of n ready tasks named "<id>-<i>" and returns their IDs.
func (f *workerRetryFixture) job(id string, n int) []string {
	f.t.Helper()
	seed := storetest.NewJob(id, "f1", "q1").As(store.JobStatusRunning).Step(id+"-s", store.StepStatusReady)
	ids := make([]string, n)
	for i := range ids {
		ids[i] = id + "-t" + string(rune('0'+i))
		seed.Task(ids[i], id+"-s", store.TaskStatusReady)
	}
	seed.Submit(f.t, f.st)
	return ids
}

func (f *workerRetryFixture) fail(taskID, worker string) {
	f.t.Helper()
	a := storetest.Lease(f.t, f.st, store.LeaseRequest{TaskID: taskID, WorkerID: worker})
	storetest.Complete(f.t, f.st, a, store.TaskStatusFailed)
}

func (f *workerRetryFixture) park(jobID, reason string) {
	f.t.Helper()
	if reason == "" {
		if err := f.st.PauseJob(f.t.Context(), jobID, time.Now().UTC()); err != nil {
			f.t.Fatalf("PauseJob: %v", err)
		}
		return
	}
	if err := f.st.ParkJob(f.t.Context(), jobID, reason, time.Now().UTC()); err != nil {
		f.t.Fatalf("ParkJob: %v", err)
	}
}

func (f *workerRetryFixture) taskStatus(id string) store.TaskStatus {
	f.t.Helper()
	task, err := f.st.GetTask(f.t.Context(), id)
	if err != nil {
		f.t.Fatalf("GetTask %s: %v", id, err)
	}
	return task.Status
}

func (f *workerRetryFixture) job1(id string) store.Job {
	f.t.Helper()
	j, err := f.st.GetJob(f.t.Context(), id)
	if err != nil {
		f.t.Fatalf("GetJob %s: %v", id, err)
	}
	return j
}

func TestRetryWorkerFailures(t *testing.T) {
	const parked = "failure limit reached (3)"
	cases := []struct {
		name string
		opts func(since time.Time) WorkerRetryOptions
		// seed returns the wanted result and a check run afterwards.
		seed func(f *workerRetryFixture) (want WorkerRetryResult, check func())
	}{
		{
			"retries and counts", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 2)
				b := f.job("jb", 1)
				f.fail(a[0], "w1")
				f.fail(a[1], "w1")
				f.fail(b[0], "w1")
				return WorkerRetryResult{Tasks: 3, Jobs: 2}, func() {
					for _, id := range append(a, b...) {
						if got := f.taskStatus(id); got == store.TaskStatusFailed {
							t.Errorf("task %s still failed", id)
						}
					}
				}
			},
		},
		{
			"dry run changes nothing", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s, DryRun: true} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 2)
				b := f.job("jb", 1)
				f.fail(a[0], "w1")
				f.fail(a[1], "w1")
				f.fail(b[0], "w1")
				f.park("ja", parked)
				return WorkerRetryResult{Tasks: 3, Jobs: 2, ResumedJobs: 1}, func() {
					for _, id := range append(a, b...) {
						if got := f.taskStatus(id); got != store.TaskStatusFailed {
							t.Errorf("task %s = %s, want failed", id, got)
						}
					}
					if f.job1("ja").Status != store.JobStatusPaused {
						t.Error("dry run resumed the job")
					}
				}
			},
		},
		{
			"majority parked job", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 3)
				f.fail(a[0], "w1")
				f.fail(a[1], "w1")
				f.fail(a[2], "w2")
				f.park("ja", parked)
				return WorkerRetryResult{Tasks: 2, Jobs: 1, ResumedJobs: 1}, func() {
					j := f.job1("ja")
					if j.Status == store.JobStatusPaused || j.ParkReason != "" || j.FailedAttempts != 0 {
						t.Errorf("job not resumed: %+v", j)
					}
				}
			},
		},
		{
			"minority parked job", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 3)
				f.fail(a[0], "w1")
				f.fail(a[1], "w2")
				f.fail(a[2], "w2")
				f.park("ja", parked)
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipParkedElsewhere}}}, func() {
					if f.job1("ja").Status != store.JobStatusPaused {
						t.Error("minority job was resumed")
					}
					if got := f.taskStatus(a[0]); got != store.TaskStatusFailed {
						t.Error("w1 task of a minority parked job was retried")
					}
				}
			},
		},
		{
			"exactly half", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 2)
				f.fail(a[0], "w1")
				f.fail(a[1], "w2")
				f.park("ja", parked)
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipParkedElsewhere}}}, func() {
					if f.job1("ja").Status != store.JobStatusPaused {
						t.Error("half-share job was resumed")
					}
					if got := f.taskStatus(a[0]); got != store.TaskStatusFailed {
						t.Error("w1 task of a half-share parked job was retried")
					}
				}
			},
		},
		{
			"manual pause", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 2)
				f.fail(a[0], "w1")
				f.fail(a[1], "w1")
				f.park("ja", "")
				return WorkerRetryResult{Tasks: 2, Jobs: 1}, func() {
					if f.job1("ja").Status != store.JobStatusPaused {
						t.Error("manually paused job was resumed")
					}
				}
			},
		},
		{
			"parked job with no failed tasks", func(s time.Time) WorkerRetryOptions { return WorkerRetryOptions{Since: s} },
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 1)
				storetest.FailAndRequeue(f.t, f.st, store.LeaseRequest{TaskID: a[0], WorkerID: "w1"}, time.Now().UTC())
				f.park("ja", parked)
				return WorkerRetryResult{ResumedJobs: 1}, func() {
					if f.job1("ja").Status == store.JobStatusPaused {
						t.Error("job not resumed")
					}
				}
			},
		},
		{
			"allow denies", func(s time.Time) WorkerRetryOptions {
				return WorkerRetryOptions{Since: s, Allow: func(j store.Job) bool { return j.ID != "jb" }}
			},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 1)
				b := f.job("jb", 1)
				f.fail(a[0], "w1")
				f.fail(b[0], "w1")
				return WorkerRetryResult{Tasks: 1, Jobs: 1, Skipped: []SkippedJob{{ID: "jb", Reason: "no access"}}}, func() {
					if got := f.taskStatus(b[0]); got != store.TaskStatusFailed {
						t.Errorf("denied task = %s, want failed", got)
					}
					if got := f.taskStatus(a[0]); got == store.TaskStatusFailed {
						t.Error("allowed task not retried")
					}
				}
			},
		},
		{
			"no access wins over parked elsewhere", func(s time.Time) WorkerRetryOptions {
				return WorkerRetryOptions{Since: s, Allow: func(store.Job) bool { return false }}
			},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 3)
				f.fail(a[0], "w1")
				f.fail(a[1], "w2")
				f.fail(a[2], "w2")
				f.park("ja", parked)
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipNoAccess}}}, func() {}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerRetryFixture(t)
			s, _ := newTestSchedulerWithNotifier(t, f.st)
			since := time.Now().UTC().Add(-time.Minute)
			want, check := tc.seed(f)
			got, err := s.RetryWorkerFailures(t.Context(), "w1", tc.opts(since))
			if err != nil {
				t.Fatalf("RetryWorkerFailures: %v", err)
			}
			if got.Tasks != want.Tasks || got.Jobs != want.Jobs || got.ResumedJobs != want.ResumedJobs ||
				len(got.Skipped) != len(want.Skipped) {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
			for i := range want.Skipped {
				if got.Skipped[i] != want.Skipped[i] {
					t.Errorf("Skipped[%d] = %+v, want %+v", i, got.Skipped[i], want.Skipped[i])
				}
			}
			check()
		})
	}
}

func TestRetryWorkerFailures_UnknownWorker(t *testing.T) {
	f := newWorkerRetryFixture(t)
	s, _ := newTestSchedulerWithNotifier(t, f.st)
	_, err := s.RetryWorkerFailures(t.Context(), "nope", WorkerRetryOptions{Since: time.Now().Add(-time.Hour)})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestRetryWorkerFailures_Repeatable(t *testing.T) {
	f := newWorkerRetryFixture(t)
	s, _ := newTestSchedulerWithNotifier(t, f.st)
	a := f.job("ja", 2)
	f.fail(a[0], "w1")
	f.fail(a[1], "w1")
	opts := WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute)}
	first, err := s.RetryWorkerFailures(t.Context(), "w1", opts)
	if err != nil || first.Tasks != 2 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := s.RetryWorkerFailures(t.Context(), "w1", opts)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.Tasks != 0 || second.Jobs != 0 {
		t.Fatalf("second = %+v, want zero", second)
	}
}

func TestRetryWorkerFailures_PagesThroughEveryTask(t *testing.T) {
	old := workerRetryPageSize
	workerRetryPageSize = 2
	t.Cleanup(func() { workerRetryPageSize = old })
	for _, dry := range []bool{true, false} {
		f := newWorkerRetryFixture(t)
		s, _ := newTestSchedulerWithNotifier(t, f.st)
		a := f.job("ja", 3)
		b := f.job("jb", 2)
		for _, id := range append(append([]string{}, a...), b...) {
			f.fail(id, "w1")
		}
		got, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute), DryRun: dry})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		if got.Tasks != 5 || got.Jobs != 2 {
			t.Fatalf("dry=%v: result = %+v, want 5 tasks in 2 jobs", dry, got)
		}
	}
}
