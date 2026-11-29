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
