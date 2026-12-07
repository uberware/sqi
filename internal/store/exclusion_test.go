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

// recordFailure records one failure of jobID on workerID, failing the test on
// error.
func recordFailure(t *testing.T, st store.Store, jobID, workerID string, fault bool, p store.ExclusionPolicy, at time.Time) store.ExclusionUpdate {
	t.Helper()
	up, err := st.RecordWorkerJobFailure(t.Context(), jobID, workerID, fault, p, at)
	if err != nil {
		t.Fatalf("RecordWorkerJobFailure(%s, %s): %v", jobID, workerID, err)
	}
	return up
}

func exclusionRows(t *testing.T, st store.Store, jobID, workerID string) []store.WorkerJobExclusion {
	t.Helper()
	return storetest.ExclusionRows(t, st, jobID, workerID)
}

func timeEq(a, b *time.Time) bool {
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
		!timeEq(got.ExcludedUntil, want.ExcludedUntil) || !timeEq(got.FirstExcludedAt, want.FirstExcludedAt) ||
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

func TestRecordWorkerJobFailure(t *testing.T) {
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
			_, err := st.RecordWorkerJobFailure(t.Context(), uuid.NewString(), "w1", false, exclusionPolicy, exclusionNow)
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("RecordWorkerJobFailure on a missing job = %v, want ErrNotFound", err)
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
				got, err := st.ListProbingJobs(t.Context(), "w1", at)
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
			if got, err := st.ListProbingJobs(t.Context(), "w2", after); err != nil || !slices.Equal(got, []store.ProbingJob{{JobID: jobB}}) {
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
			got, err := st.ListProbingJobs(t.Context(), "w1", now.Add(11*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if want := []store.ProbingJob{{JobID: live}}; !slices.Equal(got, want) {
				t.Errorf("ListProbingJobs = %+v, want only the live job %+v", got, want)
			}
		})
	}
}

// TestRecordWorkerJobFailure_OneFaultStrikePerWindow: worker faults that come
// within the policy's FaultWindow of the row's last counted failure add to
// WorkerFaults but not to Failures, so one momentary fault on a batch of the
// job's tasks is one strike, not one per task. The window is anchored at the
// last counted failure, not the last fault, so a worker that keeps faulting is
// still excluded after Limit windows; a genuine failure is always counted.
func TestRecordWorkerJobFailure_OneFaultStrikePerWindow(t *testing.T) {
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
			{31 * time.Second, true, 2, 4, true}, // the window runs from the first, not the last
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
						up, err := st.RecordWorkerJobFailure(t.Context(), job, "w1", s.fault, tc.policy, start.Add(s.after))
						if err != nil {
							t.Fatalf("step %d: RecordWorkerJobFailure: %v", i, err)
						}
						r := up.Row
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
