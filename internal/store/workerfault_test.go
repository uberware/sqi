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

			requeued, first, err := st.RecordWorkerFault(t.Context(), a.ID, a.TaskID, &exit, "sess", "tool missing", now)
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

			// A redelivery finds the attempt closed and the task ready.
			requeued, first, err = st.RecordWorkerFault(t.Context(), a.ID, a.TaskID, &exit, "sess", "tool missing", now)
			if err != nil || requeued || first {
				t.Fatalf("redelivery = (requeued %v, first %v, %v), want both false", requeued, first, err)
			}
		})
	}
}

func TestRecordWorkerFault_StaleAttemptLeavesNewLease(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			_, tasks := seedExclusionJob(t, st, 1)
			old := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w1"})
			if ok, err := st.ReclaimTaskAttempt(t.Context(), old.ID, old.TaskID, time.Now().UTC()); err != nil || !ok {
				t.Fatalf("ReclaimTaskAttempt = (%v, %v)", ok, err)
			}
			fresh := storetest.Running(t, st, store.LeaseRequest{TaskID: tasks[0], WorkerID: "w2"})

			requeued, first, err := st.RecordWorkerFault(t.Context(), old.ID, old.TaskID, nil, "", "late", time.Now().UTC())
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
			if _, _, err := st.RecordWorkerFault(t.Context(), "nope", "nope", nil, "", "x", time.Now().UTC()); err == nil {
				t.Fatal("RecordWorkerFault of an unknown task succeeded")
			}
		})
	}
}
