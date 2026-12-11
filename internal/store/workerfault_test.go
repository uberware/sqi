// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

func TestRecordWorkerFault(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			job, tasks := seedExclusionJob(t, st, 1)
			a := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w1"})
			exit := 3
			now := time.Now().UTC()

			requeued, first, ex, err := st.RecordWorkerFault(t.Context(), a.ID, a.TaskID, &exit, "sess", "tool missing", exclusionPolicy, time.Time{}, now)
			if err != nil || !requeued || !first {
				t.Fatalf("RecordWorkerFault = (requeued %v, first %v, %v), want both true", requeued, first, err)
			}
			task, err := st.GetTask(t.Context(), a.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != store.TaskStatusReady || task.FailedAttempts != 0 || task.AssignedWorkerID != "" ||
				task.RetryAfter != nil || task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
				t.Fatalf("task = %+v, want ready, no failed attempts, no assignment, no retry_after, no avoidance", task)
			}
			j, err := st.GetJob(t.Context(), job)
			if err != nil || j.FailedAttempts != 0 {
				t.Fatalf("job failed_attempts = %d (%v), want 0", j.FailedAttempts, err)
			}
			got, err := st.GetTaskAttempt(t.Context(), a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != store.AttemptStatusFailed || got.Message != "tool missing" || got.ExitCode == nil || *got.ExitCode != 3 ||
				got.SessionID != "sess" || got.EndedAt == nil {
				t.Fatalf("attempt = %+v, want failed with the message, exit code and session", got)
			}

			// The failure was counted, as a worker fault, in the same call.
			if ex.Row.Failures != 1 || ex.Row.WorkerFaults != 1 || ex.NewlyExcluded {
				t.Fatalf("exclusion update = %+v, want one failure, one worker fault, not yet excluded", ex)
			}
			if rows := exclusionRows(t, st, job, "w1"); len(rows) != 1 || rows[0].Failures != 1 || rows[0].WorkerFaults != 1 {
				t.Fatalf("exclusion rows = %+v, want w1's one worker fault", rows)
			}
			// A redelivery finds the attempt closed and the task ready.
			requeued, first, ex, err = st.RecordWorkerFault(t.Context(), a.ID, a.TaskID, &exit, "sess", "tool missing", exclusionPolicy, time.Time{}, now)
			if err != nil || requeued || first {
				t.Fatalf("redelivery = (requeued %v, first %v, %v), want both false", requeued, first, err)
			}
			if ex.Row.Failures != 0 {
				t.Fatalf("redelivery returned an exclusion update %+v, want none", ex)
			}
			if rows := exclusionRows(t, st, job, "w1"); len(rows) != 1 || rows[0].Failures != 1 {
				t.Fatalf("exclusion rows after a redelivery = %+v, want the count unchanged", rows)
			}
		})
	}
}

func TestRecordWorkerFault_StaleAttemptLeavesNewLease(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			_, tasks := seedExclusionJob(t, st, 1)
			old := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w1"})
			if ok, err := st.ReclaimTaskAttempt(t.Context(), old.ID, old.TaskID, store.FailureReasonWorkerShutdown, time.Now().UTC()); err != nil || !ok {
				t.Fatalf("ReclaimTaskAttempt = (%v, %v)", ok, err)
			}
			fresh := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w2"})

			requeued, first, _, err := st.RecordWorkerFault(t.Context(), old.ID, old.TaskID, nil, "", "late", exclusionPolicy, time.Time{}, time.Now().UTC())
			if err != nil || requeued || first {
				t.Fatalf("stale RecordWorkerFault = (requeued %v, first %v, %v), want both false", requeued, first, err)
			}
			task, err := st.GetTask(t.Context(), tasks[0])
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != store.TaskStatusRunning || task.AssignedWorkerID != "w2" {
				t.Fatalf("task = %s on %q, want the new lease (running on w2, attempt %s)", task.Status, task.AssignedWorkerID, fresh.ID)
			}
		})
	}
}

func TestRecordWorkerFault_UnknownTask(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := st.RecordWorkerFault(t.Context(), "nope", "nope", nil, "", "x", exclusionPolicy, time.Time{}, time.Now().UTC()); err == nil {
				t.Fatal("RecordWorkerFault of an unknown task succeeded")
			}
		})
	}
}

func TestRecordWorkerFault_ExcludesAtTheLimitBeforeReady(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			job, tasks := seedExclusionJob(t, st, 2)
			for i := range 2 {
				a := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[i], WorkerID: "w1"})
				_, first, ex, err := st.RecordWorkerFault(t.Context(), a.ID, a.TaskID, nil, "", "boom", exclusionPolicy, time.Time{}, time.Now().UTC())
				if err != nil || !first {
					t.Fatalf("RecordWorkerFault = (first %v, %v)", first, err)
				}
				if want := i == 1; ex.NewlyExcluded != want {
					t.Fatalf("fault %d: NewlyExcluded = %v, want %v", i+1, ex.NewlyExcluded, want)
				}
			}
			rows := exclusionRows(t, st, job, "w1")
			if len(rows) != 1 || rows[0].ExcludedUntil == nil || rows[0].WorkerFaults != 2 {
				t.Fatalf("rows = %+v, want w1 excluded with two worker faults", rows)
			}
		})
	}
}

// TestRecordWorkerFault_Avoidance: a worker fault on w2 makes the task avoid
// w2 until the given instant, unless the task already avoids a worker (w1,
// after a job failure) until later; a zero instant leaves the avoidance as it
// is.
func TestRecordWorkerFault_Avoidance(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	cases := []struct {
		name       string
		prior      time.Time // w1's avoidance before the fault; zero for none
		fault      time.Time // the fault's avoidUntil
		wantWorker string
		wantUntil  time.Time
	}{
		{"sets the faulting worker's", time.Time{}, now.Add(30 * time.Second), "w2", now.Add(30 * time.Second)},
		{"none keeps another worker's", now.Add(time.Hour), time.Time{}, "w1", now.Add(time.Hour)},
		{"keeps a longer one", now.Add(time.Hour), now.Add(30 * time.Second), "w1", now.Add(time.Hour)},
		{"replaces a shorter one", now.Add(10 * time.Second), now.Add(30 * time.Second), "w2", now.Add(30 * time.Second)},
		{"replaces an ended one", now.Add(-time.Minute), now.Add(30 * time.Second), "w2", now.Add(30 * time.Second)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, st := range newStores(t) {
				t.Run(name, func(t *testing.T) {
					_, tasks := seedExclusionJob(t, st, 1)
					if !tc.prior.IsZero() {
						storetest.Avoid(t, st, tasks[0], "w1", tc.prior)
					}
					a := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w2"})
					requeued, _, _, err := st.RecordWorkerFault(t.Context(), a.ID, a.TaskID, nil, "", "disk full", exclusionPolicy, tc.fault, now)
					if err != nil || !requeued {
						t.Fatalf("RecordWorkerFault = (requeued %v, %v), want requeued", requeued, err)
					}
					task := mustTask(t, st, tasks[0])
					if task.Status != store.TaskStatusReady || task.RetryAfter != nil {
						t.Fatalf("task = %s, retry_after %v, want ready with no backoff", task.Status, task.RetryAfter)
					}
					if task.AvoidWorkerID != tc.wantWorker || task.AvoidWorkerUntil == nil || !task.AvoidWorkerUntil.Equal(tc.wantUntil) {
						t.Fatalf("avoidance = (%q, %v), want (%s, %v)", task.AvoidWorkerID, task.AvoidWorkerUntil, tc.wantWorker, tc.wantUntil)
					}
				})
			}
		})
	}
}
