// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// exclusionNow is the fixed instant the exclusion tests count from.
var exclusionNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// exclusionPolicy is the policy the exclusion tests use unless a case says
// otherwise: exclude at the second failure for ten minutes, doubling up to
// four hours.
var exclusionPolicy = store.ExclusionPolicy{Limit: 2, Cooldown: 10 * time.Minute, MaxCooldown: 4 * time.Hour}

// seedExclusionJob submits a running job in a new farm and queue holding one
// ready step of n ready tasks, and returns the job ID and the task IDs in
// creation order.
func seedExclusionJob(t *testing.T, st store.Store, n int) (jobID string, taskIDs []string) {
	t.Helper()
	farm := mustCreateFarm(t, st, "excl-"+uuid.NewString()[:8])
	q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
	jobID = uuid.NewString()
	stepID := uuid.NewString()
	seed := storetest.NewJob(jobID, farm.ID, q).As(store.JobStatusRunning).Step(stepID, store.StepStatusReady)
	for range n {
		id := uuid.NewString()
		seed.Task(id, stepID, store.TaskStatusReady)
		taskIDs = append(taskIDs, id)
	}
	seed.Submit(t, st)
	return jobID, taskIDs
}

// recordFailure counts one failure of jobID on workerID at at, as
// RecordTaskFailure counts the failure it records, failing the test on error.
func recordFailure(t *testing.T, st store.Store, jobID, workerID string, fault bool, p store.ExclusionPolicy, at time.Time) store.ExclusionUpdate {
	t.Helper()
	return storetest.InjectWorkerJobFailure(t, st, jobID, workerID, fault, p, at)
}

func exclusionRows(t *testing.T, st store.Store, jobID, workerID string) []store.WorkerJobExclusion {
	t.Helper()
	return storetest.ExclusionRows(t, st, jobID, workerID)
}

// timePtrEqual reports whether a and b are both nil or the same instant.
func timePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func at(d time.Duration) *time.Time {
	t := exclusionNow.Add(d)
	return &t
}

// assertExclusion compares a row field by field, times by instant.
func assertExclusion(t *testing.T, got, want store.WorkerJobExclusion) {
	t.Helper()
	if got.JobID != want.JobID || got.WorkerID != want.WorkerID || got.Failures != want.Failures ||
		got.WorkerFaults != want.WorkerFaults || got.Cooldown != want.Cooldown ||
		!timePtrEqual(got.ExcludedUntil, want.ExcludedUntil) || !timePtrEqual(got.FirstExcludedAt, want.FirstExcludedAt) ||
		!got.FirstFailedAt.Equal(want.FirstFailedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("row = %s, want %s", fmtExclusion(got), fmtExclusion(want))
	}
}

func fmtExclusion(x store.WorkerJobExclusion) string {
	ft := func(p *time.Time) string {
		if p == nil {
			return "nil"
		}
		return p.Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("{job %s worker %s failures %d faults %d until %s cooldown %s first %s first failed %s updated %s}",
		x.JobID, x.WorkerID, x.Failures, x.WorkerFaults, ft(x.ExcludedUntil), x.Cooldown,
		ft(x.FirstExcludedAt), x.FirstFailedAt.Format(time.RFC3339Nano), x.UpdatedAt.Format(time.RFC3339Nano))
}

func TestWorkerJobFailureCount(t *testing.T) {
	type call struct {
		at    time.Duration // after exclusionNow
		fault bool
	}
	cases := []struct {
		name   string
		policy store.ExclusionPolicy
		calls  []call
		// want is the row after the last call, less its job and worker, its
		// first_failed_at (the first call's instant) and its updated_at (the
		// last call's instant); newly is the last call's NewlyExcluded.
		want  store.WorkerJobExclusion
		newly bool
	}{
		{
			name:  "first failure counts",
			calls: []call{{0, false}},
			want:  store.WorkerJobExclusion{Failures: 1},
		},
		{
			name:  "second excludes",
			calls: []call{{0, false}, {0, false}},
			want: store.WorkerJobExclusion{
				Failures: 2, ExcludedUntil: at(10 * time.Minute), Cooldown: 10 * time.Minute, FirstExcludedAt: at(0),
			},
			newly: true,
		},
		{
			name:  "late failure while excluded",
			calls: []call{{0, false}, {0, false}, {5 * time.Minute, false}},
			want: store.WorkerJobExclusion{
				Failures: 3, ExcludedUntil: at(10 * time.Minute), Cooldown: 10 * time.Minute, FirstExcludedAt: at(0),
			},
		},
		{
			name:  "failed probe doubles",
			calls: []call{{0, false}, {0, false}, {11 * time.Minute, false}},
			want: store.WorkerJobExclusion{
				Failures: 3, ExcludedUntil: at(31 * time.Minute), Cooldown: 20 * time.Minute, FirstExcludedAt: at(0),
			},
		},
		{
			// 10m → 20m → 40m → 80m → 160m → 240m (the cap, not 320m): each
			// probe fails a minute after the exclusion before it ended.
			name: "doubling caps at max",
			calls: []call{
				{0, false},
				{0, false},
				{11 * time.Minute, false},
				{32 * time.Minute, false},
				{73 * time.Minute, false},
				{154 * time.Minute, false},
				{315 * time.Minute, false},
			},
			want: store.WorkerJobExclusion{
				Failures: 7, ExcludedUntil: at(315*time.Minute + 4*time.Hour), Cooldown: 4 * time.Hour, FirstExcludedAt: at(0),
			},
		},
		{
			name:   "limit 0 never excludes",
			policy: store.ExclusionPolicy{Cooldown: 10 * time.Minute, MaxCooldown: 4 * time.Hour},
			calls:  []call{{0, true}, {0, false}, {0, true}, {0, false}},
			want:   store.WorkerJobExclusion{Failures: 4, WorkerFaults: 2},
		},
		{
			name:  "worker fault counts both",
			calls: []call{{0, true}},
			want:  store.WorkerJobExclusion{Failures: 1, WorkerFaults: 1},
		},
	}
	for _, tc := range cases {
		for name, st := range newStores(t) {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				jobID, _ := seedExclusionJob(t, st, 1)
				p := tc.policy
				if p == (store.ExclusionPolicy{}) {
					p = exclusionPolicy
				}
				var up store.ExclusionUpdate
				for _, c := range tc.calls {
					up = recordFailure(t, st, jobID, "w1", c.fault, p, exclusionNow.Add(c.at))
				}
				want := tc.want
				want.JobID, want.WorkerID = jobID, "w1"
				want.FirstFailedAt = exclusionNow.Add(tc.calls[0].at)
				want.UpdatedAt = exclusionNow.Add(tc.calls[len(tc.calls)-1].at)
				assertExclusion(t, up.Row, want)
				if up.NewlyExcluded != tc.newly {
					t.Fatalf("NewlyExcluded = %v, want %v", up.NewlyExcluded, tc.newly)
				}
				rows := exclusionRows(t, st, jobID, "w1")
				if len(rows) != 1 {
					t.Fatalf("stored rows = %d, want 1", len(rows))
				}
				assertExclusion(t, rows[0], want)
			})
		}
	}

	for name, st := range newStores(t) {
		t.Run("success deletes/"+name, func(t *testing.T) {
			jobID, tasks := seedExclusionJob(t, st, 1)
			recordFailure(t, st, jobID, "w1", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobID, "w2", false, exclusionPolicy, exclusionNow)
			a := storetest.Lease(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w1"})
			storetest.Complete(t, st, a, store.TaskStatusSucceeded)
			rows := exclusionRows(t, st, jobID, "")
			if got := project(rows, func(x store.WorkerJobExclusion) string { return x.WorkerID }); !slices.Equal(got, []string{"w2"}) {
				t.Fatalf("rows after w1's success = %v, want only w2's", got)
			}
		})
	}

	// first_failed_at dates the row's failure streak: the first failure stamps
	// it, later failures and the exclusion they earn leave it, and after a
	// success deletes the row the next failure starts a new streak.
	for name, st := range newStores(t) {
		t.Run("first failure dates the streak/"+name, func(t *testing.T) {
			jobID, tasks := seedExclusionJob(t, st, 2)
			firstFailedAt := func() time.Time {
				t.Helper()
				rows := exclusionRows(t, st, jobID, "w1")
				if len(rows) != 1 {
					t.Fatalf("stored rows = %d, want 1", len(rows))
				}
				return rows[0].FirstFailedAt
			}
			up := recordFailure(t, st, jobID, "w1", false, exclusionPolicy, exclusionNow)
			if !up.Row.FirstFailedAt.Equal(exclusionNow) {
				t.Fatalf("returned FirstFailedAt = %v, want %v", up.Row.FirstFailedAt, exclusionNow)
			}
			if got := firstFailedAt(); !got.Equal(exclusionNow) {
				t.Fatalf("after the first failure FirstFailedAt = %v, want %v", got, exclusionNow)
			}
			up = recordFailure(t, st, jobID, "w1", true, exclusionPolicy, exclusionNow.Add(3*time.Minute))
			if !up.NewlyExcluded {
				t.Fatal("second failure did not exclude the worker")
			}
			if !up.Row.FirstFailedAt.Equal(exclusionNow) {
				t.Fatalf("returned FirstFailedAt after the exclusion = %v, want %v", up.Row.FirstFailedAt, exclusionNow)
			}
			if got := firstFailedAt(); !got.Equal(exclusionNow) {
				t.Fatalf("after the exclusion FirstFailedAt = %v, want %v", got, exclusionNow)
			}
			byWorker, err := st.ListWorkerExclusions(t.Context(), "w1")
			if err != nil || len(byWorker) != 1 || !byWorker[0].FirstFailedAt.Equal(exclusionNow) {
				t.Fatalf("ListWorkerExclusions(w1) = %+v (%v), want one row first failed at %v", byWorker, err, exclusionNow)
			}

			a := storetest.Lease(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w1"})
			storetest.Complete(t, st, a, store.TaskStatusSucceeded)
			if rows := exclusionRows(t, st, jobID, "w1"); len(rows) != 0 {
				t.Fatalf("rows after w1's success = %d, want 0", len(rows))
			}
			later := exclusionNow.Add(time.Hour)
			recordFailure(t, st, jobID, "w1", false, exclusionPolicy, later)
			if got := firstFailedAt(); !got.Equal(later) {
				t.Fatalf("after a new failure FirstFailedAt = %v, want %v", got, later)
			}
		})
	}

	for name, st := range newStores(t) {
		t.Run("failure does not delete/"+name, func(t *testing.T) {
			jobID, tasks := seedExclusionJob(t, st, 1)
			recordFailure(t, st, jobID, "w1", false, exclusionPolicy, exclusionNow)
			a := storetest.Lease(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w1"})
			storetest.Complete(t, st, a, store.TaskStatusFailed)
			if rows := exclusionRows(t, st, jobID, "w1"); len(rows) != 1 {
				t.Fatalf("rows after w1's failed completion = %d, want 1", len(rows))
			}
		})
	}

	for name, st := range newStores(t) {
		t.Run("missing job/"+name, func(t *testing.T) {
			_, err := storetest.InjectorFor(t, st).InjectWorkerJobFailure(t.Context(), uuid.NewString(), "w1", false, exclusionPolicy, exclusionNow)
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("InjectWorkerJobFailure on a missing job = %v, want ErrNotFound", err)
			}
		})
	}

	for name, st := range newStores(t) {
		t.Run("job delete removes rows/"+name, func(t *testing.T) {
			jobID, _ := seedExclusionJob(t, st, 1)
			recordFailure(t, st, jobID, "w1", false, exclusionPolicy, exclusionNow)
			if _, err := st.CancelJobExecution(t.Context(), jobID, "test", time.Now().UTC()); err != nil {
				t.Fatalf("CancelJobExecution: %v", err)
			}
			if err := st.DeleteJob(t.Context(), jobID); err != nil {
				t.Fatalf("DeleteJob: %v", err)
			}
			if rows := exclusionRows(t, st, "", "w1"); len(rows) != 0 {
				t.Fatalf("rows after the job's delete = %d, want 0", len(rows))
			}
		})
	}
}

// TestListJobAndWorkerExclusions: a job's and a worker's reads return only
// the rows that excluded their worker, named, and a worker's leaves out a
// finished job.
func TestListJobAndWorkerExclusions(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobA, _ := seedExclusionJob(t, st, 1)
			jobB, _ := seedExclusionJob(t, st, 1)
			named := registerQuarantineWorker(t, st, store.Worker{Name: "render-7"})
			for _, j := range []string{jobA, jobB} {
				for _, w := range []string{"w2", named} {
					recordFailure(t, st, j, w, false, exclusionPolicy, exclusionNow)
					recordFailure(t, st, j, w, false, exclusionPolicy, exclusionNow)
				}
				recordFailure(t, st, j, "w3", false, exclusionPolicy, exclusionNow) // below the limit
			}
			farm := mustCreateFarm(t, st, "excl-"+uuid.NewString()[:8])
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			done := uuid.NewString()
			storetest.NewJob(done, farm.ID, q).As(store.JobStatusCompleted).Submit(t, st)
			recordFailure(t, st, done, "w2", false, exclusionPolicy, exclusionNow)
			recordFailure(t, st, done, "w2", false, exclusionPolicy, exclusionNow)

			key := func(x store.NamedExclusion) string { return x.JobName + "/" + x.WorkerID + "/" + x.WorkerName }
			byJob, err := st.ListJobExclusions(t.Context(), jobA)
			if err != nil {
				t.Fatal(err)
			}
			// Ordered by worker ID: "w-…" sorts before "w2".
			want := []string{jobA + "/" + named + "/render-7", jobA + "/w2/"}
			if got := project(byJob, key); !slices.Equal(got, want) {
				t.Errorf("ListJobExclusions = %v, want %v", got, want)
			}
			if rows, err := st.ListJobExclusions(t.Context(), done); err != nil || len(rows) != 1 {
				t.Errorf("ListJobExclusions(finished job) = %d rows (%v), want 1", len(rows), err)
			}
			byWorker, err := st.ListWorkerExclusions(t.Context(), "w2")
			if err != nil {
				t.Fatal(err)
			}
			first, second := min(jobA, jobB), max(jobA, jobB)
			if got, want := project(byWorker, key), []string{first + "/w2/", second + "/w2/"}; !slices.Equal(got, want) {
				t.Errorf("ListWorkerExclusions(w2) = %v, want %v", got, want)
			}
			for _, x := range byWorker {
				if x.ExcludedUntil == nil || x.FirstExcludedAt == nil {
					t.Errorf("row %s has ExcludedUntil %v, FirstExcludedAt %v; want both set", key(x), x.ExcludedUntil, x.FirstExcludedAt)
				}
			}
			if rows, err := st.ListWorkerExclusions(t.Context(), "w3"); err != nil || len(rows) != 0 {
				t.Errorf("ListWorkerExclusions(w3) = %d rows (%v), want none: no row reached an exclusion", len(rows), err)
			}
		})
	}
}

func TestCountJobFaultWorkers(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobID, _ := seedExclusionJob(t, st, 1)
			other, _ := seedExclusionJob(t, st, 1)
			recordFailure(t, st, jobID, "w1", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobID, "w2", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobID, "w3", false, exclusionPolicy, exclusionNow)
			recordFailure(t, st, other, "w4", true, exclusionPolicy, exclusionNow)
			for _, tc := range []struct {
				exclude string
				want    int
			}{{"", 2}, {"w1", 1}, {"w2", 1}, {"w3", 2}, {"w4", 2}} {
				n, err := st.CountJobFaultWorkers(t.Context(), jobID, tc.exclude)
				if err != nil || n != tc.want {
					t.Errorf("CountJobFaultWorkers(job, %q) = (%d, %v), want %d", tc.exclude, n, err, tc.want)
				}
			}
		})
	}
}

func TestListWorkerExclusionsSince(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobA, _ := seedExclusionJob(t, st, 1)
			jobB, _ := seedExclusionJob(t, st, 1)
			jobC, _ := seedExclusionJob(t, st, 1)
			jobD, _ := seedExclusionJob(t, st, 1)
			jobE, _ := seedExclusionJob(t, st, 1)
			// A: w1 excluded at now. B: w1 excluded an hour later.
			for range 2 {
				recordFailure(t, st, jobA, "w1", false, exclusionPolicy, exclusionNow)
				recordFailure(t, st, jobB, "w1", false, exclusionPolicy, exclusionNow.Add(time.Hour))
			}
			// C: w1 excluded at now, but w2 faulted on it too: two fault
			// workers, so the job is to blame and C is not counted.
			recordFailure(t, st, jobC, "w1", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobC, "w1", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobC, "w2", true, exclusionPolicy, exclusionNow)
			// E: w1 alone faulted twice and was excluded: one fault worker, so
			// the worker is to blame and E is counted.
			recordFailure(t, st, jobE, "w1", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobE, "w1", true, exclusionPolicy, exclusionNow)
			// D: one failure, not excluded.
			recordFailure(t, st, jobD, "w1", true, exclusionPolicy, exclusionNow)
			// Another worker's exclusion is never counted for w1.
			for range 2 {
				recordFailure(t, st, jobD, "w3", false, exclusionPolicy, exclusionNow)
			}
			// Ordered by first exclusion, then job ID.
			atNow := []string{min(jobA, jobE), max(jobA, jobE)}
			for _, tc := range []struct {
				worker string
				since  time.Time
				want   []string
			}{
				{"w1", exclusionNow.Add(-time.Minute), append(slices.Clone(atNow), jobB)},
				{"w1", exclusionNow, append(slices.Clone(atNow), jobB)},
				{"w1", exclusionNow.Add(30 * time.Minute), []string{jobB}},
				{"w1", exclusionNow.Add(2 * time.Hour), nil},
				{"w2", exclusionNow.Add(-time.Minute), nil},
				{"w3", exclusionNow.Add(-time.Minute), []string{jobD}},
			} {
				rows, err := st.ListWorkerExclusionsSince(t.Context(), tc.worker, tc.since)
				got := project(rows, func(x store.NamedExclusion) string { return x.JobID })
				if err != nil || !slices.Equal(got, tc.want) {
					t.Errorf("ListWorkerExclusionsSince(%s, %v) = (%v, %v), want %v", tc.worker, tc.since, got, err, tc.want)
				}
				for _, x := range rows {
					if x.JobName != x.JobID {
						t.Errorf("row of job %s named %q, want the job's name", x.JobID, x.JobName)
					}
				}
			}
		})
	}
}

func TestListProbingJobs(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			// Real time: the lease below stamps the attempt with it.
			now := time.Now().UTC()
			jobA, tasksA := seedExclusionJob(t, st, 2)
			jobB, _ := seedExclusionJob(t, st, 1)
			for range 2 {
				recordFailure(t, st, jobA, "w1", false, exclusionPolicy, now)
				recordFailure(t, st, jobB, "w2", false, exclusionPolicy, now)
			}
			recordFailure(t, st, jobB, "w1", false, exclusionPolicy, now) // counted, not excluded

			probing := func(at time.Time) []store.ProbingJob {
				t.Helper()
				got, _, err := st.ListProbingJobs(t.Context(), "w1", at)
				if err != nil {
					t.Fatalf("ListProbingJobs: %v", err)
				}
				return got
			}
			if got := probing(now.Add(5 * time.Minute)); len(got) != 0 {
				t.Fatalf("while excluded: %+v, want none", got)
			}
			after := now.Add(11 * time.Minute)
			if got, want := probing(after), []store.ProbingJob{{JobID: jobA}}; !slices.Equal(got, want) {
				t.Fatalf("in the probe state: %+v, want %+v", got, want)
			}
			storetest.Lease(t, st, store.LeaseRequest{TaskID: tasksA[0], WorkerID: "w1"})
			if got, want := probing(after), []store.ProbingJob{{JobID: jobA, InFlight: true}}; !slices.Equal(got, want) {
				t.Fatalf("holding a task of the job: %+v, want %+v", got, want)
			}
			// Another worker's lease of the job's task is not w1's probe.
			if got, _, err := st.ListProbingJobs(t.Context(), "w2", after); err != nil || !slices.Equal(got, []store.ProbingJob{{JobID: jobB}}) {
				t.Fatalf("ListProbingJobs(w2) = (%+v, %v), want %s not in flight", got, err, jobB)
			}
		})
	}
}

// TestListProbingJobs_SkipsFinishedJobs: an exclusion row outlives its job's
// run, but a finished job has nothing left to probe.
func TestListProbingJobs_SkipsFinishedJobs(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			live, _ := seedExclusionJob(t, st, 1)
			done, _ := seedExclusionJob(t, st, 1)
			for _, j := range []string{live, done} {
				for range 2 {
					recordFailure(t, st, j, "w1", false, exclusionPolicy, now)
				}
			}
			if _, err := st.CancelJobExecution(t.Context(), done, "test", now); err != nil {
				t.Fatalf("CancelJobExecution: %v", err)
			}
			got, _, err := st.ListProbingJobs(t.Context(), "w1", now.Add(11*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if want := []store.ProbingJob{{JobID: live}}; !slices.Equal(got, want) {
				t.Errorf("ListProbingJobs = %+v, want only the live job %+v", got, want)
			}
		})
	}
}

// TestListProbingJobs_NextEnd: alongside the probes, ListProbingJobs returns
// the earliest exclusion of the worker still running at now on an unfinished
// job, the next instant a lease could find a new probe, or nil when none is
// running. Exclusions of finished jobs and of other workers do not count.
func TestListProbingJobs_NextEnd(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			now := exclusionNow
			if probes, next, err := st.ListProbingJobs(t.Context(), "w1", now); err != nil || len(probes) != 0 || next != nil {
				t.Fatalf("no rows: (%+v, %v, %v), want nothing", probes, next, err)
			}
			jobA, _ := seedExclusionJob(t, st, 1)
			jobB, _ := seedExclusionJob(t, st, 1)
			done, _ := seedExclusionJob(t, st, 1)
			other, _ := seedExclusionJob(t, st, 1)
			for range 2 {
				recordFailure(t, st, jobA, "w1", false, exclusionPolicy, now)                      // until +10m
				recordFailure(t, st, jobB, "w1", false, exclusionPolicy, now.Add(3*time.Minute))   // until +13m
				recordFailure(t, st, done, "w1", false, exclusionPolicy, now.Add(-5*time.Minute))  // until +5m, finished
				recordFailure(t, st, other, "w2", false, exclusionPolicy, now.Add(-8*time.Minute)) // until +2m, w2's
			}
			if _, err := st.CancelJobExecution(t.Context(), done, "test", now); err != nil {
				t.Fatalf("CancelJobExecution: %v", err)
			}
			at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
			for _, tc := range []struct {
				name   string
				at     time.Duration
				probes []string
				next   *time.Time
			}{
				{"both running", time.Minute, nil, at(10 * time.Minute)},
				{"A ended", 10*time.Minute + 30*time.Second, []string{jobA}, at(13 * time.Minute)},
				{"at B's end", 13 * time.Minute, []string{min(jobA, jobB), max(jobA, jobB)}, nil},
				{"both ended", 14 * time.Minute, []string{min(jobA, jobB), max(jobA, jobB)}, nil},
			} {
				probes, next, err := st.ListProbingJobs(t.Context(), "w1", now.Add(tc.at))
				if err != nil {
					t.Fatalf("%s: ListProbingJobs: %v", tc.name, err)
				}
				got := project(probes, func(p store.ProbingJob) string { return p.JobID })
				if !slices.Equal(got, tc.probes) || !timePtrEqual(next, tc.next) {
					t.Errorf("%s: (%v, %v), want (%v, %v)", tc.name, got, next, tc.probes, tc.next)
				}
			}
		})
	}
}

// TestWorkerJobFailureCount_OneFaultStrikePerWindow: worker faults that come
// within the policy's FaultWindow of the row's last counted failure add to
// WorkerFaults but not to Failures, so one momentary fault on a batch of the
// job's tasks is one strike, not one per task. The window is anchored at the
// last counted failure, not the last fault, so a worker that keeps faulting is
// still excluded after Limit windows; a genuine failure is always counted.
func TestWorkerJobFailureCount_OneFaultStrikePerWindow(t *testing.T) {
	p := exclusionPolicy
	p.FaultWindow = 30 * time.Second
	type step struct {
		after    time.Duration
		fault    bool
		failures int
		faults   int
		excluded bool
	}
	cases := []struct {
		name   string
		policy store.ExclusionPolicy
		steps  []step
	}{
		{"faults inside the window are one strike", p, []step{
			{0, true, 1, 1, false},
			{time.Second, true, 1, 2, false},
			{10 * time.Second, true, 1, 3, false},
			{31 * time.Second, true, 2, 4, true}, // 31s after the first counted fault
		}},
		{"a genuine failure always counts", p, []step{
			{0, true, 1, 1, false},
			{time.Second, false, 2, 1, true},
		}},
		{"a fault after a genuine failure counts", p, []step{
			{0, false, 1, 0, false},
			{time.Second, true, 2, 1, true},
		}},
		{"no window counts every fault", exclusionPolicy, []step{
			{0, true, 1, 1, false},
			{time.Second, true, 2, 2, true},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, st := range newStores(t) {
				t.Run(name, func(t *testing.T) {
					job, _ := seedExclusionJob(t, st, 1)
					start := time.Now().UTC().Truncate(time.Second)
					for i, s := range tc.steps {
						r := recordFailure(t, st, job, "w1", s.fault, tc.policy, start.Add(s.after)).Row
						if r.Failures != s.failures || r.WorkerFaults != s.faults || (r.ExcludedUntil != nil) != s.excluded {
							t.Fatalf("step %d (+%v): row = failures %d, faults %d, excluded %v; want %d, %d, %v",
								i, s.after, r.Failures, r.WorkerFaults, r.ExcludedUntil != nil, s.failures, s.faults, s.excluded)
						}
					}
				})
			}
		})
	}
}

// failTask leases taskID to workerID and records the attempt's failure, with
// workerFault, under exclusionPolicy, failing the test on error.
func failTask(t *testing.T, st store.Store, taskID, workerID string, workerFault bool) (store.TaskAttempt, store.TaskFailureResult) {
	t.Helper()
	a := storetest.Lease(t, st, store.LeaseRequest{TaskID: taskID, WorkerID: workerID})
	res, err := st.RecordTaskFailure(t.Context(), a.ID, a.TaskID, nil, "", "boom", workerFault, exclusionPolicy, time.Now().UTC())
	if err != nil {
		t.Fatalf("RecordTaskFailure(%s): %v", taskID, err)
	}
	return a, res
}

// TestRecordTaskFailure_CountsExclusion: the failure that closes an attempt
// counts toward the job's exclusion of the attempt's worker in the same call,
// at server time.
func TestRecordTaskFailure_CountsExclusion(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobID, tasks := seedExclusionJob(t, st, 2)
			_, first := failTask(t, st, tasks[0], "w1", false)
			if !first.FirstClose || first.Exclusion.NewlyExcluded || first.Exclusion.Row.Failures != 1 {
				t.Fatalf("first failure = %+v, want the first close counting 1 failure", first)
			}
			before := time.Now().UTC()
			_, second := failTask(t, st, tasks[1], "w1", false)
			after := time.Now().UTC()
			x := second.Exclusion
			if !second.FirstClose || !x.NewlyExcluded || x.Row.Failures != 2 || x.Row.JobID != jobID || x.Row.WorkerID != "w1" {
				t.Fatalf("second failure = %+v, want w1 newly excluded from %s at 2 failures", second, jobID)
			}
			if x.Row.ExcludedUntil == nil || x.Row.ExcludedUntil.Before(before.Add(exclusionPolicy.Cooldown).Truncate(time.Second)) ||
				x.Row.ExcludedUntil.After(after.Add(exclusionPolicy.Cooldown)) {
				t.Fatalf("excluded until %v, want server time + %v", x.Row.ExcludedUntil, exclusionPolicy.Cooldown)
			}
			if rows := exclusionRows(t, st, jobID, "w1"); len(rows) != 1 || rows[0].Failures != 2 || rows[0].ExcludedUntil == nil {
				t.Fatalf("stored rows = %+v, want one excluding row of 2 failures", rows)
			}
		})
	}
}

// TestRecordTaskFailure_RedeliveryCountsOnce: a redelivered failure report
// of the same attempt neither counts the failure again nor reports an
// exclusion.
func TestRecordTaskFailure_RedeliveryCountsOnce(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobID, tasks := seedExclusionJob(t, st, 1)
			a, _ := failTask(t, st, tasks[0], "w1", false)
			again, err := st.RecordTaskFailure(t.Context(), a.ID, a.TaskID, nil, "", "boom", false, exclusionPolicy, time.Now().UTC())
			if err != nil {
				t.Fatalf("redelivered RecordTaskFailure: %v", err)
			}
			if again.FirstClose || again.Exclusion != (store.ExclusionUpdate{}) {
				t.Fatalf("redelivery = %+v, want no first close and a zero exclusion", again)
			}
			if again.TaskFailed != 1 || again.JobFailed != 1 {
				t.Fatalf("redelivery counters = task %d, job %d, want 1 and 1", again.TaskFailed, again.JobFailed)
			}
			if rows := exclusionRows(t, st, jobID, "w1"); len(rows) != 1 || rows[0].Failures != 1 {
				t.Fatalf("stored rows = %+v, want one row of 1 failure", rows)
			}
		})
	}
}

// TestRecordTaskFailure_WorkerFaultFlag: a worker fault charged to the job (a
// reclassified fault) is counted as a worker fault on the row.
func TestRecordTaskFailure_WorkerFaultFlag(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobID, tasks := seedExclusionJob(t, st, 1)
			_, res := failTask(t, st, tasks[0], "w1", true)
			if res.Exclusion.Row.Failures != 1 || res.Exclusion.Row.WorkerFaults != 1 {
				t.Fatalf("exclusion = %+v, want 1 failure and 1 worker fault", res.Exclusion.Row)
			}
			if rows := exclusionRows(t, st, jobID, "w1"); len(rows) != 1 || rows[0].WorkerFaults != 1 {
				t.Fatalf("stored rows = %+v, want one row of 1 worker fault", rows)
			}
		})
	}
}

// excludeAt records exclusionPolicy.Limit failures of jobID on workerID at
// at, which excludes the worker, plus extra more failures.
func excludeAt(t *testing.T, st store.Store, jobID, workerID string, extra int, at time.Time) {
	t.Helper()
	for range exclusionPolicy.Limit + extra {
		recordFailure(t, st, jobID, workerID, false, exclusionPolicy, at)
	}
}

// releaseExclusions calls ReleaseJobExclusions, failing the test on error.
func releaseExclusions(t *testing.T, st store.Store, jobID string, limit int) int {
	t.Helper()
	n, err := st.ReleaseJobExclusions(t.Context(), jobID, limit)
	if err != nil {
		t.Fatalf("ReleaseJobExclusions(%s, %d): %v", jobID, limit, err)
	}
	return n
}

// excludedWorkers returns the workers whose exclusion row of jobID has
// ExcludedUntil set, ordered.
func excludedWorkers(t *testing.T, st store.Store, jobID string) []string {
	t.Helper()
	var out []string
	for _, x := range exclusionRows(t, st, jobID, "") {
		if x.ExcludedUntil != nil {
			out = append(out, x.WorkerID)
		}
	}
	return out
}

// TestReleaseJobExclusions_LimitZeroReleasesAllAndAvoidance: with protection
// off, every exclusion of the job is released and its tasks avoid no one;
// another job keeps both.
func TestReleaseJobExclusions_LimitZeroReleasesAllAndAvoidance(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			jobID, tasks := seedExclusionJob(t, st, 2)
			other, otherTasks := seedExclusionJob(t, st, 1)
			excludeAt(t, st, jobID, "w1", 0, now)
			excludeAt(t, st, jobID, "w2", 3, now)
			recordFailure(t, st, jobID, "w3", false, exclusionPolicy, now) // below the limit
			excludeAt(t, st, other, "w1", 0, now)
			until := now.Add(10 * time.Minute)
			for _, id := range []string{tasks[0], otherTasks[0]} {
				a, _ := failTask(t, st, id, "w1", false)
				if ok, err := st.RequeueTaskForRetry(t.Context(), a.TaskID, a.ID, now, until, now); err != nil || !ok {
					t.Fatalf("RequeueTaskForRetry(%s) = (%v, %v), want requeued", id, ok, err)
				}
			}

			if n := releaseExclusions(t, st, jobID, 0); n != 2 {
				t.Fatalf("released %d rows, want 2 (w1 and w2)", n)
			}
			if got := excludedWorkers(t, st, jobID); len(got) != 0 {
				t.Fatalf("still excluded from the job: %v, want none", got)
			}
			if task := mustTask(t, st, tasks[0]); task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
				t.Fatalf("task avoidance = (%q, %v), want cleared", task.AvoidWorkerID, task.AvoidWorkerUntil)
			}
			if got := excludedWorkers(t, st, other); !slices.Equal(got, []string{"w1"}) {
				t.Fatalf("other job excludes %v, want [w1]", got)
			}
			if task := mustTask(t, st, otherTasks[0]); task.AvoidWorkerID != "w1" || task.AvoidWorkerUntil == nil {
				t.Fatalf("other job's task avoidance = (%q, %v), want w1 kept", task.AvoidWorkerID, task.AvoidWorkerUntil)
			}
		})
	}
}

// TestReleaseJobExclusions_RaisedLimitReleasesBelowOnly: a raised limit
// releases the rows whose failures are below it and keeps the rest, and
// leaves the tasks' avoidance alone.
func TestReleaseJobExclusions_RaisedLimitReleasesBelowOnly(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			jobID, tasks := seedExclusionJob(t, st, 1)
			excludeAt(t, st, jobID, "w1", 0, now) // 2 failures
			excludeAt(t, st, jobID, "w2", 1, now) // 3 failures
			a, _ := failTask(t, st, tasks[0], "w3", false)
			until := now.Add(10 * time.Minute)
			if ok, err := st.RequeueTaskForRetry(t.Context(), a.TaskID, a.ID, now, until, now); err != nil || !ok {
				t.Fatalf("RequeueTaskForRetry = (%v, %v), want requeued", ok, err)
			}

			if n := releaseExclusions(t, st, jobID, 3); n != 1 {
				t.Fatalf("released %d rows, want 1 (w1)", n)
			}
			if got := excludedWorkers(t, st, jobID); !slices.Equal(got, []string{"w2"}) {
				t.Fatalf("still excluded: %v, want [w2]", got)
			}
			if task := mustTask(t, st, tasks[0]); task.AvoidWorkerID != "w3" || task.AvoidWorkerUntil == nil {
				t.Fatalf("task avoidance = (%q, %v), want w3 kept", task.AvoidWorkerID, task.AvoidWorkerUntil)
			}
			if n := releaseExclusions(t, st, jobID, 3); n != 0 {
				t.Fatalf("second release released %d rows, want 0", n)
			}
		})
	}
}

// TestReleaseJobExclusions_KeepsCounts: a released row keeps its counts and
// its first exclusion, so it still counts toward the worker's quarantine,
// but it excludes nothing and has nothing to probe.
func TestReleaseJobExclusions_KeepsCounts(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			jobID, _ := seedExclusionJob(t, st, 1)
			recordFailure(t, st, jobID, "w1", true, exclusionPolicy, exclusionNow)
			recordFailure(t, st, jobID, "w1", false, exclusionPolicy, exclusionNow)
			before := exclusionRows(t, st, jobID, "w1")
			if len(before) != 1 || before[0].ExcludedUntil == nil {
				t.Fatalf("rows before = %+v, want one excluding row", before)
			}
			if n := releaseExclusions(t, st, jobID, 0); n != 1 {
				t.Fatalf("released %d rows, want 1", n)
			}
			after := exclusionRows(t, st, jobID, "w1")
			if len(after) != 1 {
				t.Fatalf("rows after = %+v, want the row kept", after)
			}
			want := before[0]
			want.ExcludedUntil = nil
			assertExclusion(t, after[0], want)

			since, err := st.ListWorkerExclusionsSince(t.Context(), "w1", exclusionNow.Add(-time.Minute))
			if err != nil || len(since) != 1 || since[0].JobID != jobID {
				t.Fatalf("ListWorkerExclusionsSince = (%+v, %v), want the released row", since, err)
			}
			probing, next, err := st.ListProbingJobs(t.Context(), "w1", exclusionNow.Add(time.Hour))
			if err != nil || len(probing) != 0 || next != nil {
				t.Fatalf("ListProbingJobs = (%+v, %v, %v), want none", probing, next, err)
			}
			if rows, err := st.ListJobExclusions(t.Context(), jobID); err != nil || len(rows) != 0 {
				t.Fatalf("ListJobExclusions = (%+v, %v), want none", rows, err)
			}
		})
	}
}

// TestListJobsWithExclusions_SkipsFinishedAndReleased: only unfinished jobs
// holding a row with an exclusion set are listed, each once, by ID.
func TestListJobsWithExclusions_SkipsFinishedAndReleased(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			excluding, _ := seedExclusionJob(t, st, 1)
			twice, _ := seedExclusionJob(t, st, 1)
			finished, _ := seedExclusionJob(t, st, 1)
			below, _ := seedExclusionJob(t, st, 1)
			released, _ := seedExclusionJob(t, st, 1)
			ended, _ := seedExclusionJob(t, st, 1)
			excludeAt(t, st, excluding, "w1", 0, now)
			excludeAt(t, st, twice, "w1", 0, now)
			excludeAt(t, st, twice, "w2", 1, now)
			// A row below the limit holds no exclusion, so its fewer failures
			// do not count toward MinFailures.
			recordFailure(t, st, twice, "w3", false, exclusionPolicy, now)
			excludeAt(t, st, finished, "w1", 0, now)
			if _, err := st.CancelJobExecution(t.Context(), finished, "test", now); err != nil {
				t.Fatalf("CancelJobExecution: %v", err)
			}
			recordFailure(t, st, below, "w1", false, exclusionPolicy, now)
			excludeAt(t, st, released, "w1", 0, now)
			releaseExclusions(t, st, released, 0)
			// An exclusion that has ended is still set: the policy may still
			// support it, and its worker is probing.
			excludeAt(t, st, ended, "w1", 0, now.Add(-time.Hour))

			// The retry overrides are read: the caller resolves the policy.
			j, err := st.GetJob(t.Context(), excluding)
			if err != nil {
				t.Fatal(err)
			}
			j.MaxAttempts, j.RetryDelaySeconds, j.FailureLimit = new(4), new(5), new(6)
			j.WorkerFailureLimit, j.WorkerFailureCooldownSeconds = new(7), new(8)
			if _, err := st.UpdateJob(t.Context(), j); err != nil {
				t.Fatalf("UpdateJob: %v", err)
			}

			jobs, err := st.ListJobsWithExclusions(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range jobs {
				if x.Job.ID != excluding {
					continue
				}
				o := []*int{
					x.Job.MaxAttempts, x.Job.RetryDelaySeconds, x.Job.FailureLimit,
					x.Job.WorkerFailureLimit, x.Job.WorkerFailureCooldownSeconds,
				}
				for i, want := range []int{4, 5, 6, 7, 8} {
					if o[i] == nil || *o[i] != want {
						t.Errorf("override %d = %v, want %d", i, o[i], want)
					}
				}
			}
			got := project(jobs, func(j store.ExcludingJob) string { return j.Job.ID })
			want := slices.Sorted(slices.Values([]string{excluding, twice, ended}))
			if !slices.Equal(got, want) {
				t.Fatalf("ListJobsWithExclusions = %v, want %v", got, want)
			}
			for _, j := range jobs {
				if j.Job.QueueID == "" || j.Job.FarmID == "" {
					t.Errorf("job %s read without its queue and farm: %+v", j.Job.ID, j)
				}
				// twice's w2 holds one failure more than w1 and its w3 is not
				// excluded: the fewest among excluded rows wins.
				if j.MinFailures != exclusionPolicy.Limit {
					t.Errorf("job %s MinFailures = %d, want %d", j.Job.ID, j.MinFailures, exclusionPolicy.Limit)
				}
			}
		})
	}
}
