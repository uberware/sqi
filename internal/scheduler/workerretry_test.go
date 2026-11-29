// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	fakestore "github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

type workerRetryFixture struct {
	t  *testing.T
	st store.Store
}

func newWorkerRetryFixture(t *testing.T) *workerRetryFixture {
	t.Helper()
	return newWorkerRetryFixtureOn(t, fakestore.New())
}

// newWorkerRetryFixtureOn seeds farm f1, queue q1 and online workers w1 and
// w2 into st.
func newWorkerRetryFixtureOn(t *testing.T, st store.Store) *workerRetryFixture {
	t.Helper()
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

func (f *workerRetryFixture) cancel(jobID string) {
	f.t.Helper()
	if _, err := f.st.CancelJobExecution(f.t.Context(), jobID, "", time.Now().UTC()); err != nil {
		f.t.Fatalf("CancelJobExecution: %v", err)
	}
	if err := f.st.CancelJobStatus(f.t.Context(), jobID); err != nil {
		f.t.Fatalf("CancelJobStatus: %v", err)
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
		// opts is the call's options; the loop fills in Since.
		opts WorkerRetryOptions
		// seed returns the wanted result and a check run afterwards.
		seed func(f *workerRetryFixture) (want WorkerRetryResult, check func())
	}{
		{
			"retries and counts",
			WorkerRetryOptions{},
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
			"dry run changes nothing",
			WorkerRetryOptions{DryRun: true},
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
			"majority parked job",
			WorkerRetryOptions{},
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
			"minority parked job",
			WorkerRetryOptions{},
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
			"exactly half",
			WorkerRetryOptions{},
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
			"manual pause",
			WorkerRetryOptions{},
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
			"parked job with no failed tasks",
			WorkerRetryOptions{},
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
			"allow denies",
			WorkerRetryOptions{Allow: func(j store.Job) bool { return j.ID != "jb" }},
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
			"no access wins over parked elsewhere",
			WorkerRetryOptions{Allow: func(store.Job) bool { return false }},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 3)
				f.fail(a[0], "w1")
				f.fail(a[1], "w2")
				f.fail(a[2], "w2")
				f.park("ja", parked)
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipNoAccess}}}, func() {}
			},
		},
		{
			"canceled job skipped",
			WorkerRetryOptions{},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 2)
				f.fail(a[0], "w1")
				f.fail(a[1], "w1")
				f.cancel("ja")
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipCanceled}}}, func() {
					if got := f.job1("ja").Status; got != store.JobStatusCanceled {
						t.Errorf("job status = %s, want canceled", got)
					}
					if got := f.taskStatus(a[0]); got != store.TaskStatusFailed {
						t.Errorf("task = %s, want failed", got)
					}
				}
			},
		},
		{
			"canceled job skipped on a dry run",
			WorkerRetryOptions{DryRun: true},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 1)
				f.fail(a[0], "w1")
				f.cancel("ja")
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipCanceled}}}, func() {}
			},
		},
		{
			"no access wins over canceled",
			WorkerRetryOptions{Allow: func(store.Job) bool { return false }},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 1)
				f.fail(a[0], "w1")
				f.cancel("ja")
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipNoAccess}}}, func() {}
			},
		},
		{
			"canceled wins over parked elsewhere",
			WorkerRetryOptions{},
			func(f *workerRetryFixture) (WorkerRetryResult, func()) {
				a := f.job("ja", 3)
				f.fail(a[0], "w1")
				f.fail(a[1], "w2")
				f.fail(a[2], "w2")
				f.park("ja", parked)
				f.cancel("ja")
				return WorkerRetryResult{Skipped: []SkippedJob{{ID: "ja", Reason: skipCanceled}}}, func() {}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerRetryFixture(t)
			s, _ := newTestSchedulerWithNotifier(t, f.st)
			since := time.Now().UTC().Add(-time.Minute)
			want, check := tc.seed(f)
			opts := tc.opts
			opts.Since = since
			got, err := s.RetryWorkerFailures(t.Context(), "w1", opts)
			if err != nil {
				t.Fatalf("RetryWorkerFailures: %v", err)
			}
			if got.Tasks != want.Tasks || got.Jobs != want.Jobs || got.ResumedJobs != want.ResumedJobs ||
				len(got.Skipped) != len(want.Skipped) || len(got.FailedJobs) != 0 {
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

// vanishingStore reports ErrNotFound from the retry and resume writes of one
// job, as if it were deleted after the call listed it.
type vanishingStore struct {
	store.Store

	jobID string
}

func (v vanishingStore) RetryTasksAndDependents(ctx context.Context, jobID string, ids []string, now time.Time) ([]store.Task, error) {
	if jobID == v.jobID {
		return nil, store.ErrNotFound
	}
	return v.Store.RetryTasksAndDependents(ctx, jobID, ids, now)
}

func (v vanishingStore) ResumeJob(ctx context.Context, jobID string, now time.Time) error {
	if jobID == v.jobID {
		return store.ErrNotFound
	}
	return v.Store.ResumeJob(ctx, jobID, now)
}

func TestRetryWorkerFailures_JobDeletedMidRun(t *testing.T) {
	f := newWorkerRetryFixture(t)
	a := f.job("ja", 1)
	b := f.job("jb", 1)
	f.fail(a[0], "w1")
	f.fail(b[0], "w1")
	f.park("ja", "failure limit reached (3)")
	s, _ := newTestSchedulerWithNotifier(t, vanishingStore{Store: f.st, jobID: "ja"})
	got, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute)})
	if err != nil {
		t.Fatalf("RetryWorkerFailures: %v", err)
	}
	if got.Tasks != 1 || got.Jobs != 1 || got.ResumedJobs != 0 || len(got.FailedJobs) != 0 {
		t.Fatalf("result = %+v, want only jb retried and no failed job", got)
	}
	if f.taskStatus(b[0]) == store.TaskStatusFailed {
		t.Error("the other job was not processed")
	}
}

func TestApplyWorkerRetry_DecidesFromFreshJob(t *testing.T) {
	since := time.Now().UTC().Add(-time.Minute)
	t.Run("a plan to resume a job no longer parked resumes nothing", func(t *testing.T) {
		f := newWorkerRetryFixture(t)
		a := f.job("ja", 1)
		f.fail(a[0], "w1")
		s, _ := newTestSchedulerWithNotifier(t, f.st)
		var res WorkerRetryResult
		p := &workerRetryPlan{taskIDs: a, resume: true}
		if err := s.applyWorkerRetry(t.Context(), "ja", p, WorkerRetryOptions{Since: since}, &res); err != nil {
			t.Fatal(err)
		}
		if res.ResumedJobs != 0 || res.Tasks != 1 {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("a job parked since listing is not resumed without a majority", func(t *testing.T) {
		f := newWorkerRetryFixture(t)
		a := f.job("ja", 1)
		f.fail(a[0], "w1")
		f.park("ja", "failure limit reached (3)")
		s, _ := newTestSchedulerWithNotifier(t, f.st)
		var res WorkerRetryResult
		p := &workerRetryPlan{taskIDs: a}
		if err := s.applyWorkerRetry(t.Context(), "ja", p, WorkerRetryOptions{Since: since}, &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Skipped) != 1 || res.Skipped[0].Reason != skipParkedElsewhere || res.Tasks != 0 {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("dry run counts a resume only for a job parked now", func(t *testing.T) {
		f := newWorkerRetryFixture(t)
		a := f.job("ja", 1)
		f.fail(a[0], "w1")
		s, _ := newTestSchedulerWithNotifier(t, f.st)
		var res WorkerRetryResult
		p := &workerRetryPlan{taskIDs: a, resume: true}
		if err := s.applyWorkerRetry(t.Context(), "ja", p, WorkerRetryOptions{Since: since, DryRun: true}, &res); err != nil {
			t.Fatal(err)
		}
		if res.ResumedJobs != 0 {
			t.Fatalf("ResumedJobs = %d", res.ResumedJobs)
		}
	})
}

func TestRetryWorkerFailures_SummaryLogsDryRun(t *testing.T) {
	for _, dry := range []bool{false, true} {
		f := newWorkerRetryFixture(t)
		s, _ := newTestSchedulerWithNotifier(t, f.st)
		logs := &bytes.Buffer{}
		s.logger = slog.New(slog.NewTextHandler(logs, nil))
		if _, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute), DryRun: dry}); err != nil {
			t.Fatal(err)
		}
		want := "dry_run=false"
		if dry {
			want = "dry_run=true"
		}
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log %q lacks %s", logs.String(), want)
		}
	}
}

// TestRetryWorkerFailures_RevivesTheDownstreamCascade pins that retrying a
// worker's failure in an upstream step also revives the downstream tasks that
// failure cascade-canceled, without counting them, so the downstream step
// runs once the upstream task succeeds.
func TestRetryWorkerFailures_RevivesTheDownstreamCascade(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newWorkerRetryFixtureOn(t, st)
			s, _ := newTestSchedulerWithNotifier(t, st)
			storetest.NewJob("jm", "f1", "q1").As(store.JobStatusRunning).
				Step("jm-a", store.StepStatusReady).
				StepRow(store.Step{ID: "jm-b", StepOrder: 1, DependsOn: []string{"jm-a"}, Status: store.StepStatusPending}).
				Task("jm-a0", "jm-a", store.TaskStatusReady).
				Task("jm-b0", "jm-b", store.TaskStatusPending).
				Task("jm-b1", "jm-b", store.TaskStatusPending).
				Submit(t, st)
			f.fail("jm-a0", "w1")
			if err := s.checkStepCompletion(ctx, "jm-a", "jm"); err != nil {
				t.Fatalf("checkStepCompletion: %v", err)
			}
			for _, id := range []string{"jm-b0", "jm-b1"} {
				if task := mustTaskOf(t, st, id); task.Status != store.TaskStatusCanceled || task.FailureReason != store.FailureReasonUpstreamFailed {
					t.Fatalf("precondition: %s = %q (%q), want cascade-canceled", id, task.Status, task.FailureReason)
				}
			}

			opts := WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute)}
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				got, err := s.RetryWorkerFailures(ctx, "w1", opts)
				if err != nil {
					t.Fatalf("dry=%v: RetryWorkerFailures: %v", dry, err)
				}
				if got.Tasks != 1 || got.Jobs != 1 || len(got.FailedJobs) != 0 {
					t.Fatalf("dry=%v: result = %+v, want the worker's one task in one job", dry, got)
				}
			}
			if got := mustTaskOf(t, st, "jm-a0").Status; got != store.TaskStatusReady {
				t.Errorf("upstream task = %q, want ready", got)
			}
			for _, id := range []string{"jm-b0", "jm-b1"} {
				if got := mustTaskOf(t, st, id).Status; got != store.TaskStatusPending {
					t.Errorf("downstream task %s = %q, want pending", id, got)
				}
			}
			if got := mustStep(t, st, "jm-b").Status; got != store.StepStatusPending {
				t.Errorf("downstream step = %q, want pending", got)
			}

			a := storetest.Lease(t, st, store.LeaseRequest{TaskID: "jm-a0", WorkerID: "w2"})
			storetest.Complete(t, st, a, store.TaskStatusSucceeded)
			if err := s.checkStepCompletion(ctx, "jm-a", "jm"); err != nil {
				t.Fatalf("checkStepCompletion after success: %v", err)
			}
			for _, id := range []string{"jm-b0", "jm-b1"} {
				if got := mustTaskOf(t, st, id).Status; got != store.TaskStatusReady {
					t.Errorf("downstream task %s = %q after the upstream succeeded, want ready", id, got)
				}
			}
		})
	}
}

// failingStore fails one job's writes with a store error that is not
// [store.ErrNotFound]: the retry write itself (retry), the resume (resume),
// or the step listing the re-gating after the retry write runs (regate).
type failingStore struct {
	store.Store

	jobID                 string
	retry, resume, regate bool
}

var errBoom = errors.New("boom")

func (f failingStore) RetryTasksAndDependents(ctx context.Context, jobID string, ids []string, now time.Time) ([]store.Task, error) {
	if f.retry && jobID == f.jobID {
		return nil, errBoom
	}
	return f.Store.RetryTasksAndDependents(ctx, jobID, ids, now)
}

func (f failingStore) ResumeJob(ctx context.Context, jobID string, now time.Time) error {
	if f.resume && jobID == f.jobID {
		return errBoom
	}
	return f.Store.ResumeJob(ctx, jobID, now)
}

func (f failingStore) ListSteps(ctx context.Context, jobID string) ([]store.Step, error) {
	if f.regate && jobID == f.jobID {
		return nil, errBoom
	}
	return f.Store.ListSteps(ctx, jobID)
}

// TestRetryWorkerFailures_ReportsFailedJobs pins that a job whose retry or
// resume errors is listed in FailedJobs while the other jobs are processed,
// and the call itself succeeds, so the caller learns what was done.
func TestRetryWorkerFailures_ReportsFailedJobs(t *testing.T) {
	cases := []struct {
		name string
		st   func(store.Store) failingStore
		want WorkerRetryResult
	}{
		{
			"retry write fails", func(s store.Store) failingStore { return failingStore{Store: s, jobID: "ja", retry: true} },
			WorkerRetryResult{Tasks: 1, Jobs: 1, FailedJobs: []string{"ja"}},
		},
		{
			"resume fails", func(s store.Store) failingStore { return failingStore{Store: s, jobID: "ja", resume: true} },
			WorkerRetryResult{Tasks: 1, Jobs: 1, FailedJobs: []string{"ja"}},
		},
		// The retry write committed, so its task is counted as retried.
		{
			"re-gating fails after the retry write", func(s store.Store) failingStore { return failingStore{Store: s, jobID: "ja", regate: true} },
			WorkerRetryResult{Tasks: 2, Jobs: 2, FailedJobs: []string{"ja"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerRetryFixture(t)
			a := f.job("ja", 1)
			b := f.job("jb", 1)
			f.fail(a[0], "w1")
			f.fail(b[0], "w1")
			f.park("ja", "failure limit reached (3)")
			s, _ := newTestSchedulerWithNotifier(t, tc.st(f.st))
			logs := &bytes.Buffer{}
			s.logger = slog.New(slog.NewTextHandler(logs, nil))
			got, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute)})
			if err != nil {
				t.Fatalf("RetryWorkerFailures: %v, want nil for a per-job failure", err)
			}
			if got.Tasks != tc.want.Tasks || got.Jobs != tc.want.Jobs || !slices.Equal(got.FailedJobs, tc.want.FailedJobs) {
				t.Fatalf("result = %+v, want %+v", got, tc.want)
			}
			if f.taskStatus(b[0]) == store.TaskStatusFailed {
				t.Error("the other job was not processed")
			}
			if !strings.Contains(logs.String(), "job_id=ja") || !strings.Contains(logs.String(), "boom") {
				t.Errorf("log %q lacks the failed job and its error", logs.String())
			}
		})
	}
}

// TestRetryWorkerFailures_WakesTheQueueWhenRegatingFails pins that tasks a
// retry write revived are offered to waiting workers even when a later step
// of that job's retry errors.
func TestRetryWorkerFailures_WakesTheQueueWhenRegatingFails(t *testing.T) {
	f := newWorkerRetryFixture(t)
	a := f.job("ja", 1)
	f.fail(a[0], "w1")
	s, _ := newTestSchedulerWithNotifier(t, failingStore{Store: f.st, jobID: "ja", regate: true})
	before := s.waiters.ticket("q1")
	got, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute)})
	if err != nil || !slices.Equal(got.FailedJobs, []string{"ja"}) {
		t.Fatalf("RetryWorkerFailures = (%+v, %v), want ja failed", got, err)
	}
	if s.waiters.ticket("q1") == before {
		t.Error("queue not woken after the retry write revived a task")
	}
}

// cancelingStore cancels one job right after GetJob first reads it, as a
// cancel landing between the retry's fresh read and its write does.
type cancelingStore struct {
	store.Store

	t     *testing.T
	jobID string
	done  *bool
}

func (c cancelingStore) GetJob(ctx context.Context, id string) (store.Job, error) {
	job, err := c.Store.GetJob(ctx, id)
	if err == nil && id == c.jobID && !*c.done {
		*c.done = true
		if _, err := c.CancelJobExecution(ctx, id, "", time.Now().UTC()); err != nil {
			c.t.Fatalf("CancelJobExecution: %v", err)
		}
		if err := c.CancelJobStatus(ctx, id); err != nil {
			c.t.Fatalf("CancelJobStatus: %v", err)
		}
	}
	return job, err
}

// TestRetryWorkerFailures_SkipsAJobCanceledAfterItsRead pins that a job
// canceled after the retry read it as live is skipped as canceled, never
// revived, and not reported as failed.
func TestRetryWorkerFailures_SkipsAJobCanceledAfterItsRead(t *testing.T) {
	f := newWorkerRetryFixture(t)
	a := f.job("ja", 1)
	b := f.job("jb", 1)
	f.fail(a[0], "w1")
	f.fail(b[0], "w1")
	done := false
	s, _ := newTestSchedulerWithNotifier(t, cancelingStore{Store: f.st, t: t, jobID: "ja", done: &done})
	got, err := s.RetryWorkerFailures(t.Context(), "w1", WorkerRetryOptions{Since: time.Now().UTC().Add(-time.Minute)})
	if err != nil {
		t.Fatalf("RetryWorkerFailures: %v", err)
	}
	if got.Tasks != 1 || got.Jobs != 1 || len(got.FailedJobs) != 0 ||
		len(got.Skipped) != 1 || got.Skipped[0] != (SkippedJob{ID: "ja", Reason: skipCanceled}) {
		t.Fatalf("result = %+v, want jb retried and ja skipped as canceled", got)
	}
	if got := f.taskStatus(a[0]); got != store.TaskStatusFailed {
		t.Errorf("task of the canceled job = %s, want failed", got)
	}
	if got := f.job1("ja").Status; got != store.JobStatusCanceled {
		t.Errorf("job = %s, want canceled", got)
	}
}
