// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// releasedLog is the message of the log line a release writes per job.
const releasedLog = "scheduler: released worker exclusions after a policy change"

// setJobWorkerLimit sets jobID's worker-failure limit override.
func setJobWorkerLimit(t *testing.T, st store.Store, jobID string, limit *int, cooldownSecs *int) {
	t.Helper()
	j, err := st.GetJob(t.Context(), jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	j.WorkerFailureLimit, j.WorkerFailureCooldownSeconds = limit, cooldownSecs
	if _, err := st.UpdateJob(t.Context(), j); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}
}

func TestReconcileExclusions_PolicyChange(t *testing.T) {
	t.Run("a raised job limit releases the exclusion", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, ids := f.submit(t, 3, nil)
		f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
		if got := f.lease(t, f.w1); len(got) != 0 {
			t.Fatalf("excluded w1 leased %v, want nothing", got)
		}
		setJobWorkerLimit(t, f.st, job, new(5), nil)

		f.s.reconcileExclusions(t.Context())

		r := f.mustRow(t, job, "w1")
		if r.ExcludedUntil != nil || r.Failures != 2 || r.FirstExcludedAt == nil {
			t.Fatalf("row = %+v, want released with its 2 failures and first exclusion kept", r)
		}
		// Released, not probing: w1 takes every task, not one.
		if got := f.lease(t, f.w1); !sameIDs(got, ids) {
			t.Fatalf("w1 leased %v, want all of %v", got, ids)
		}
		if n := strings.Count(f.logs.String(), releasedLog); n != 1 {
			t.Fatalf("%d release log lines, want 1", n)
		}
	})

	t.Run("a farm limit of 0 also clears avoidance", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, ids := f.submit(t, 3, nil)
		f.fail(t, ids[0], "w1")
		f.fail(t, ids[1], "w1")
		if task := mustTask(t, f.st, ids[1]); task.AvoidWorkerID != "w1" {
			t.Fatalf("retried task avoids %q, want w1", task.AvoidWorkerID)
		}
		farm, err := f.st.GetFarm(t.Context(), "f1")
		if err != nil {
			t.Fatal(err)
		}
		farm.WorkerFailureLimit = new(0)
		if _, err := f.st.UpdateFarm(t.Context(), farm); err != nil {
			t.Fatalf("UpdateFarm: %v", err)
		}

		f.s.reconcileExclusions(t.Context())

		if r := f.mustRow(t, job, "w1"); r.ExcludedUntil != nil || r.Failures != 2 {
			t.Fatalf("row = %+v, want released with its 2 failures", r)
		}
		for _, id := range ids {
			if task := mustTask(t, f.st, id); task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
				t.Fatalf("task %s avoidance = (%q, %v), want cleared", id, task.AvoidWorkerID, task.AvoidWorkerUntil)
			}
		}
		if got := f.lease(t, f.w1); !sameIDs(got, ids) {
			t.Fatalf("w1 leased %v, want all of %v", got, ids)
		}
	})

	t.Run("a shorter cooldown alone releases nothing", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, _ := f.submit(t, 3, nil)
		f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
		before := f.mustRow(t, job, "w1")
		setJobWorkerLimit(t, f.st, job, nil, new(60))

		f.s.reconcileExclusions(t.Context())

		after := f.mustRow(t, job, "w1")
		if after.ExcludedUntil == nil || !after.ExcludedUntil.Equal(*before.ExcludedUntil) {
			t.Fatalf("excluded until %v, want %v kept", after.ExcludedUntil, before.ExcludedUntil)
		}
		if got := f.lease(t, f.w1); len(got) != 0 {
			t.Fatalf("excluded w1 leased %v, want nothing", got)
		}
		if strings.Contains(f.logs.String(), releasedLog) {
			t.Fatal("a release was logged, want none")
		}
	})

	t.Run("an unchanged policy makes no write", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, _ := f.submit(t, 1, nil)
		f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
		before := f.calls.snapshot()

		f.s.reconcileExclusions(t.Context())

		if n := f.calls.snapshot()["ReleaseJobExclusions"] - before["ReleaseJobExclusions"]; n != 0 {
			t.Fatalf("ReleaseJobExclusions x%d, want none while every excluded row is at the limit", n)
		}
		if r := f.mustRow(t, job, "w1"); r.ExcludedUntil == nil {
			t.Fatalf("row = %+v, want still excluded", r)
		}
	})

	t.Run("queue and farm are read once per pass", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		jobA, _ := f.submit(t, 1, nil)
		jobB, _ := f.submit(t, 1, nil)
		f.exclude(t, jobA, "w1", 10*time.Minute, time.Now().UTC())
		f.exclude(t, jobB, "w1", 10*time.Minute, time.Now().UTC())
		setJobWorkerLimit(t, f.st, jobA, new(0), nil)
		before := f.calls.snapshot()

		f.s.reconcileExclusions(t.Context())

		after := f.calls.snapshot()
		if q, fm := after["GetQueue"]-before["GetQueue"], after["GetFarm"]-before["GetFarm"]; q != 1 || fm != 1 {
			t.Fatalf("GetQueue x%d, GetFarm x%d, want once each", q, fm)
		}
		if r := f.mustRow(t, jobA, "w1"); r.ExcludedUntil != nil {
			t.Fatalf("job A row = %+v, want released", r)
		}
		if r := f.mustRow(t, jobB, "w1"); r.ExcludedUntil == nil {
			t.Fatalf("job B row = %+v, want still excluded under the default limit", r)
		}
	})

	t.Run("a release wakes the job's queue", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, _ := f.submit(t, 1, nil)
		f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
		setJobWorkerLimit(t, f.st, job, new(0), nil)
		woke := parkWaiter(t, f.s, "q1")

		f.s.reconcileExclusions(t.Context())

		select {
		case <-woke:
		case <-time.After(5 * time.Second):
			t.Fatal("no waiter on the job's queue was woken")
		}
	})

	t.Run("nothing released wakes no one", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, _ := f.submit(t, 1, nil)
		f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
		// A list read before a failure raised the row (the read pool lags a
		// write): the release is called and frees nothing.
		f.s.store = staleExclusionList{Store: f.calls}
		woke := parkWaiter(t, f.s, "q1")

		f.s.reconcileExclusions(t.Context())

		if n := f.calls.snapshot()["ReleaseJobExclusions"]; n != 1 {
			t.Fatalf("ReleaseJobExclusions x%d, want 1", n)
		}
		select {
		case <-woke:
			t.Fatal("a waiter was woken although nothing was released")
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("a deposed scheduler releases nothing", func(t *testing.T) {
		f := newExclusionFixture(t, nil)
		job, _ := f.submit(t, 1, nil)
		f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
		setJobWorkerLimit(t, f.st, job, new(0), nil)
		f.s.fence.deposed.Store(true)

		f.s.reconcileExclusions(t.Context())

		if r := f.mustRow(t, job, "w1"); r.ExcludedUntil == nil {
			t.Fatalf("row = %+v, want still excluded", r)
		}
	})
}

// TestReconcileExclusions_InSweep: the release runs on the sweep tick.
func TestReconcileExclusions_InSweep(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, ids := f.submit(t, 2, nil)
	f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
	setJobWorkerLimit(t, f.st, job, new(0), nil)

	f.s.sweepOnce(t.Context())

	if got := f.lease(t, f.w1); !sameIDs(got, ids) {
		t.Fatalf("w1 leased %v after a sweep, want all of %v", got, ids)
	}
}

// staleExclusionList reports every listed job's MinFailures as 0, as a list
// read before a failure raised a row would, so the release is called.
type staleExclusionList struct {
	store.Store
}

func (s staleExclusionList) ListJobsWithExclusions(ctx context.Context) ([]store.ExcludingJob, error) {
	jobs, err := s.Store.ListJobsWithExclusions(ctx)
	for i := range jobs {
		jobs[i].MinFailures = 0
	}
	return jobs, err
}
