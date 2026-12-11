// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/sqlstore"
	"github.com/uberware/sqi/internal/store/storetest"
)

// TestRetryTasks_RevivesEveryChunk pins that a retry naming more task IDs
// than one statement binds revives every named task, a chunk per statement
// with an uneven last chunk, and (asking for dependents) the cascade as well,
// in one write that resets the steps and the job.
func TestRetryTasks_RevivesEveryChunk(t *testing.T) {
	sqlstore.SetRetryChunkSize(t, 3)
	const n = 8
	retries := map[string]struct {
		call func(store.Store, context.Context, string, []string, time.Time) ([]store.Task, error)
		want int
	}{
		"RetryTasks":              {store.Store.RetryTasks, n},
		"RetryTasksAndDependents": {store.Store.RetryTasksAndDependents, n + 1},
	}
	stores := map[string]store.Store{"sqlite": openTestStoreWB(t)}
	if storetest.PostgresEnabled() {
		stores["postgres"] = storetest.Postgres(t)
	}
	for name, st := range stores {
		for method, r := range retries {
			t.Run(name+"/"+method, func(t *testing.T) {
				ctx := t.Context()
				farm, queue, job := "chunk-farm-"+method, "chunk-queue-"+method, "chunk-job-"+method
				if _, err := st.CreateFarm(ctx, store.Farm{ID: farm, Name: farm}); err != nil {
					t.Fatalf("CreateFarm: %v", err)
				}
				if _, err := st.CreateQueue(ctx, store.Queue{ID: queue, FarmID: farm, Name: queue}); err != nil {
					t.Fatalf("CreateQueue: %v", err)
				}
				seed := storetest.NewJob(job, farm, queue).As(store.JobStatusFailed).
					Step(job+"-a", store.StepStatusFailed).
					StepRow(store.Step{ID: job + "-b", Name: "b", StepOrder: 1, DependsOn: []string{job + "-a"}, Status: store.StepStatusCanceled})
				ids := make([]string, n)
				for i := range ids {
					ids[i] = fmt.Sprintf("%s-t%d", job, i)
					seed.Task(ids[i], job+"-a", store.TaskStatusFailed)
				}
				seed.TaskRow(store.Task{
					ID: job + "-down", StepID: job + "-b", Status: store.TaskStatusCanceled,
					FailureReason: store.FailureReasonUpstreamFailed,
				})
				seed.Submit(t, st)

				revived, err := r.call(st, ctx, job, ids, time.Now().UTC())
				if err != nil || len(revived) != r.want {
					t.Fatalf("%s = (%d, %v), want (%d, nil)", method, len(revived), err, r.want)
				}
				counts, err := st.CountTasksByJob(ctx, job)
				if err != nil {
					t.Fatalf("CountTasksByJob: %v", err)
				}
				if counts[store.TaskStatusPending] != r.want {
					t.Errorf("task counts = %v, want %d pending", counts, r.want)
				}
				if got, err := st.GetJob(ctx, job); err != nil || got.Status != store.JobStatusPending {
					t.Errorf("job = (%q, %v), want pending", got.Status, err)
				}
			})
		}
	}
}

// TestSetWorkerDisabled_EnableClearsEveryChunk pins that a re-enable whose
// jobs span more than one statement's binds deletes the worker's exclusion
// rows and clears its avoidance in every job, a chunk per statement: jobs
// holding only an exclusion row, only an avoidance, or both. Another worker's
// row and avoidance are kept.
func TestSetWorkerDisabled_EnableClearsEveryChunk(t *testing.T) {
	sqlstore.SetRetryChunkSize(t, 1)
	stores := map[string]store.Store{"sqlite": openTestStoreWB(t)}
	if storetest.PostgresEnabled() {
		stores["postgres"] = storetest.Postgres(t)
	}
	for name, st := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmID, queueID := seedFarmQueueRace(t, st)
			registerOnline(t, st, farmID, "w1", "w2")
			now := time.Now().UTC()
			until := now.Add(time.Hour)
			jobs := make([]string, 4)
			for i := range jobs {
				jobs[i] = fmt.Sprintf("chunk-enable-%s-%d", name, i)
				storetest.NewJob(jobs[i], farmID, queueID).As(store.JobStatusRunning).Step(jobs[i]+"-s", store.StepStatusReady).
					Task(jobs[i]+"-t0", jobs[i]+"-s", store.TaskStatusReady).
					Task(jobs[i]+"-t1", jobs[i]+"-s", store.TaskStatusReady).Submit(t, st)
			}
			// jobs[0]: an exclusion row of w1 only, and one of w2.
			storetest.InjectWorkerJobFailure(t, st, jobs[0], "w1", false, store.ExclusionPolicy{}, now)
			storetest.InjectWorkerJobFailure(t, st, jobs[0], "w2", false, store.ExclusionPolicy{}, now)
			// jobs[1] and jobs[2]: an exclusion row and an avoidance of w1.
			storetest.Avoid(t, st, jobs[1]+"-t0", "w1", until)
			storetest.Avoid(t, st, jobs[2]+"-t0", "w1", until)
			// jobs[3]: an avoidance of w1 only (its success at the other task
			// deleted the row), and an avoidance of w2.
			storetest.Avoid(t, st, jobs[3]+"-t0", "w1", until)
			storetest.Complete(t, st, storetest.Lease(t, st, store.LeaseRequest{TaskID: jobs[3] + "-t1", WorkerID: "w1"}), store.TaskStatusSucceeded)
			if rows := storetest.ExclusionRows(t, st, jobs[3], "w1"); len(rows) != 0 {
				t.Fatalf("exclusion rows of w1 on %s before the enable = %+v, want none", jobs[3], rows)
			}
			storetest.Avoid(t, st, jobs[2]+"-t1", "w2", until)

			if _, err := st.SetWorkerDisabled(ctx, "w1", true, "operator"); err != nil {
				t.Fatal(err)
			}
			if _, err := st.SetWorkerDisabled(ctx, "w1", false, ""); err != nil {
				t.Fatal(err)
			}
			if rows := storetest.ExclusionRows(t, st, "", "w1"); len(rows) != 0 {
				t.Errorf("exclusion rows of w1 after the enable = %+v, want none", rows)
			}
			for _, id := range []string{jobs[1] + "-t0", jobs[2] + "-t0", jobs[3] + "-t0"} {
				if task := mustTask(t, st, id); task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
					t.Errorf("task %s avoidance after the enable = (%q, %v), want none", id, task.AvoidWorkerID, task.AvoidWorkerUntil)
				}
			}
			if rows := storetest.ExclusionRows(t, st, "", "w2"); len(rows) != 2 {
				t.Errorf("exclusion rows of w2 after the enable = %+v, want its two kept", rows)
			}
			if task := mustTask(t, st, jobs[2]+"-t1"); task.AvoidWorkerID != "w2" {
				t.Errorf("task avoiding w2 = %q after the enable, want kept", task.AvoidWorkerID)
			}
		})
	}
}
