// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// failureFixture seeds jobs of ready tasks in one queue and records failures
// on them through the real lifecycle.
type failureFixture struct {
	t     *testing.T
	st    store.Store
	farm  string
	queue string
}

func newFailureFixture(t *testing.T, st store.Store) *failureFixture {
	t.Helper()
	farm := mustCreateFarm(t, st, "failures-farm")
	q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()})
	return &failureFixture{t: t, st: st, farm: farm.ID, queue: q.ID}
}

// job submits a running job of n ready tasks with the given ID and returns the
// task IDs.
func (f *failureFixture) job(id string, n int) []string {
	f.t.Helper()
	stepID := uuid.NewString()
	seed := storetest.NewJob(id, f.farm, f.queue).As(store.JobStatusRunning).Step(stepID, store.StepStatusReady)
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.NewString()
		seed.Task(ids[i], stepID, store.TaskStatusReady)
	}
	seed.Submit(f.t, f.st)
	return ids
}

// failTerminally leases taskID to worker and fails it for good.
func (f *failureFixture) failTerminally(taskID, worker string) {
	f.t.Helper()
	a := storetest.Lease(f.t, f.st, store.LeaseRequest{TaskID: taskID, WorkerID: worker})
	storetest.Complete(f.t, f.st, a, store.TaskStatusFailed)
}

// failRetried fails taskID on worker and requeues it to run again at once.
func (f *failureFixture) failRetried(taskID, worker string) {
	f.t.Helper()
	storetest.FailAndRequeue(f.t, f.st, store.LeaseRequest{TaskID: taskID, WorkerID: worker}, time.Now().UTC())
}

// tick returns the current time after letting the clock move past the last
// write, so the time sits strictly between the writes around it.
func tick() time.Time {
	time.Sleep(5 * time.Millisecond)
	now := time.Now().UTC()
	time.Sleep(5 * time.Millisecond)
	return now
}

func TestListTasksFailedOnWorker(t *testing.T) {
	cases := []struct {
		name string
		// run seeds the failures and returns the since cutoff and the wanted result.
		run func(f *failureFixture) (since time.Time, want []store.FailedOnWorker)
	}{
		{"failed here", func(f *failureFixture) (time.Time, []store.FailedOnWorker) {
			ids := f.job("job-a", 1)
			since := tick()
			f.failTerminally(ids[0], "w1")
			return since, []store.FailedOnWorker{{TaskID: ids[0], JobID: "job-a"}}
		}},
		{"latest attempt elsewhere", func(f *failureFixture) (time.Time, []store.FailedOnWorker) {
			ids := f.job("job-a", 1)
			since := tick()
			f.failRetried(ids[0], "w1")
			f.failTerminally(ids[0], "w2")
			return since, nil
		}},
		{"before since", func(f *failureFixture) (time.Time, []store.FailedOnWorker) {
			ids := f.job("job-a", 1)
			f.failTerminally(ids[0], "w1")
			return tick(), nil
		}},
		{"succeeded", func(f *failureFixture) (time.Time, []store.FailedOnWorker) {
			ids := f.job("job-a", 1)
			since := tick()
			a := storetest.Lease(f.t, f.st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w1"})
			storetest.Complete(f.t, f.st, a, store.TaskStatusSucceeded)
			return since, nil
		}},
		{"canceled", func(f *failureFixture) (time.Time, []store.FailedOnWorker) {
			ids := f.job("job-a", 1)
			since := tick()
			f.failRetried(ids[0], "w1")
			if _, _, err := f.st.CancelTaskExecution(f.t.Context(), ids[0], "canceled", time.Now().UTC()); err != nil {
				f.t.Fatalf("CancelTaskExecution: %v", err)
			}
			return since, nil
		}},
		{"two jobs", func(f *failureFixture) (time.Time, []store.FailedOnWorker) {
			b := f.job("job-b", 2)
			a := f.job("job-a", 2)
			since := tick()
			for _, id := range []string{b[1], a[1], b[0], a[0]} {
				f.failTerminally(id, "w1")
			}
			want := []store.FailedOnWorker{}
			for _, j := range []struct {
				job string
				ids []string
			}{{"job-a", a}, {"job-b", b}} {
				ids := slices.Sorted(slices.Values(j.ids))
				for _, id := range ids {
					want = append(want, store.FailedOnWorker{TaskID: id, JobID: j.job})
				}
			}
			return since, want
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, st := range newStores(t) {
				t.Run(name, func(t *testing.T) {
					f := newFailureFixture(t, st)
					since, want := tc.run(f)
					got, err := st.ListTasksFailedOnWorker(t.Context(), "w1", since, store.FailedOnWorker{}, 100)
					if err != nil {
						t.Fatalf("ListTasksFailedOnWorker: %v", err)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("ListTasksFailedOnWorker = %+v, want %+v", got, want)
					}
				})
			}
		})
	}
}

func TestListTasksFailedOnWorker_Limit(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newFailureFixture(t, st)
			ids := f.job("job-a", 3)
			since := tick()
			for _, id := range ids {
				f.failTerminally(id, "w1")
			}
			got, err := st.ListTasksFailedOnWorker(t.Context(), "w1", since, store.FailedOnWorker{}, 2)
			if err != nil {
				t.Fatalf("ListTasksFailedOnWorker: %v", err)
			}
			if len(got) != 2 {
				t.Fatalf("got %d tasks, want the limit of 2", len(got))
			}
		})
	}
}

func TestListTasksFailedOnWorker_CursorPages(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newFailureFixture(t, st)
			a := f.job("job-a", 3)
			b := f.job("job-b", 2)
			since := tick()
			var want []store.FailedOnWorker
			for _, j := range []struct {
				job string
				ids []string
			}{{"job-a", a}, {"job-b", b}} {
				for _, id := range slices.Sorted(slices.Values(j.ids)) {
					f.failTerminally(id, "w1")
					want = append(want, store.FailedOnWorker{TaskID: id, JobID: j.job})
				}
			}
			var got []store.FailedOnWorker
			var after store.FailedOnWorker
			pages := 0
			for {
				page, err := st.ListTasksFailedOnWorker(t.Context(), "w1", since, after, 2)
				if err != nil {
					t.Fatalf("ListTasksFailedOnWorker: %v", err)
				}
				if len(page) == 0 {
					break
				}
				pages++
				got = append(got, page...)
				after = page[len(page)-1]
			}
			if pages != 3 || !slices.Equal(got, want) {
				t.Fatalf("pages = %d, got %+v, want %+v", pages, got, want)
			}
		})
	}
}

func TestListParkedJobsFailedOnWorker(t *testing.T) {
	// threeFailures records two failures on w1 and one on w2 after since, in a
	// job of three tasks, and returns the job's ID and since.
	threeFailures := func(f *failureFixture) (string, time.Time) {
		ids := f.job("job-a", 3)
		since := tick()
		f.failRetried(ids[0], "w1")
		f.failRetried(ids[1], "w1")
		f.failRetried(ids[2], "w2")
		return "job-a", since
	}
	cases := []struct {
		name string
		run  func(f *failureFixture) (since time.Time, want []store.ParkedJobFailureShare)
	}{
		{"auto-parked", func(f *failureFixture) (time.Time, []store.ParkedJobFailureShare) {
			job, since := threeFailures(f)
			if err := f.st.ParkJob(f.t.Context(), job, "failure limit reached (3)", time.Now().UTC()); err != nil {
				f.t.Fatalf("ParkJob: %v", err)
			}
			return since, []store.ParkedJobFailureShare{{JobID: job, WorkerFailures: 2, TotalFailures: 3}}
		}},
		{"manual pause", func(f *failureFixture) (time.Time, []store.ParkedJobFailureShare) {
			job, since := threeFailures(f)
			if err := f.st.PauseJob(f.t.Context(), job, time.Now().UTC()); err != nil {
				f.t.Fatalf("PauseJob: %v", err)
			}
			return since, nil
		}},
		{"not paused", func(f *failureFixture) (time.Time, []store.ParkedJobFailureShare) {
			_, since := threeFailures(f)
			return since, nil
		}},
		{"since window", func(f *failureFixture) (time.Time, []store.ParkedJobFailureShare) {
			ids := f.job("job-a", 3)
			f.failRetried(ids[0], "w1")
			since := tick()
			f.failRetried(ids[1], "w1")
			f.failRetried(ids[2], "w2")
			if err := f.st.ParkJob(f.t.Context(), "job-a", "failure limit reached (3)", time.Now().UTC()); err != nil {
				f.t.Fatalf("ParkJob: %v", err)
			}
			return since, []store.ParkedJobFailureShare{{JobID: "job-a", WorkerFailures: 1, TotalFailures: 2}}
		}},
		{"other worker only", func(f *failureFixture) (time.Time, []store.ParkedJobFailureShare) {
			ids := f.job("job-a", 1)
			since := tick()
			f.failRetried(ids[0], "w2")
			if err := f.st.ParkJob(f.t.Context(), "job-a", "failure limit reached (1)", time.Now().UTC()); err != nil {
				f.t.Fatalf("ParkJob: %v", err)
			}
			return since, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, st := range newStores(t) {
				t.Run(name, func(t *testing.T) {
					f := newFailureFixture(t, st)
					since, want := tc.run(f)
					got, err := st.ListParkedJobsFailedOnWorker(t.Context(), "w1", since)
					if err != nil {
						t.Fatalf("ListParkedJobsFailedOnWorker: %v", err)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("ListParkedJobsFailedOnWorker = %+v, want %+v", got, want)
					}
				})
			}
		})
	}
}
