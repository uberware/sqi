// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

func intsEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// TestParity_WorkerFailureOverrides round-trips the nullable worker-failure
// overrides through create and update on farms, queues and jobs: set, then
// cleared back to inherit.
func TestParity_WorkerFailureOverrides(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			limit, cooldown := 3, 120

			farm, err := st.CreateFarm(ctx, store.Farm{
				ID: uuid.NewString(), Name: "f", WorkerFailureLimit: &limit, WorkerFailureCooldownSeconds: &cooldown,
			})
			if err != nil {
				t.Fatalf("CreateFarm: %v", err)
			}
			got := mustGetFarm(t, st, farm.ID)
			if !intsEqual(got.WorkerFailureLimit, &limit) || !intsEqual(got.WorkerFailureCooldownSeconds, &cooldown) {
				t.Errorf("farm overrides = (%v, %v), want (3, 120)", got.WorkerFailureLimit, got.WorkerFailureCooldownSeconds)
			}
			if got.FailureAlertReason != "" || got.FailureAlertAt != nil {
				t.Errorf("farm alert = (%q, %v), want none", got.FailureAlertReason, got.FailureAlertAt)
			}
			farm.WorkerFailureLimit, farm.WorkerFailureCooldownSeconds = nil, nil
			if got, err = st.UpdateFarm(ctx, farm); err != nil {
				t.Fatalf("UpdateFarm: %v", err)
			}
			if got.WorkerFailureLimit != nil || got.WorkerFailureCooldownSeconds != nil {
				t.Errorf("farm overrides after clearing = (%v, %v), want nil", got.WorkerFailureLimit, got.WorkerFailureCooldownSeconds)
			}

			queue := mustCreateQueue(t, st, store.Queue{
				FarmID: farm.ID, Name: "q", WorkerFailureLimit: &limit, WorkerFailureCooldownSeconds: &cooldown,
			})
			gq, err := st.GetQueue(ctx, queue.ID)
			if err != nil {
				t.Fatalf("GetQueue: %v", err)
			}
			if !intsEqual(gq.WorkerFailureLimit, &limit) || !intsEqual(gq.WorkerFailureCooldownSeconds, &cooldown) {
				t.Errorf("queue overrides = (%v, %v), want (3, 120)", gq.WorkerFailureLimit, gq.WorkerFailureCooldownSeconds)
			}
			queue.WorkerFailureLimit, queue.WorkerFailureCooldownSeconds = nil, nil
			if gq, err = st.UpdateQueue(ctx, queue); err != nil {
				t.Fatalf("UpdateQueue: %v", err)
			}
			if gq.WorkerFailureLimit != nil || gq.WorkerFailureCooldownSeconds != nil {
				t.Errorf("queue overrides after clearing = (%v, %v), want nil", gq.WorkerFailureLimit, gq.WorkerFailureCooldownSeconds)
			}

			seed := storetest.NewJob(uuid.NewString(), farm.ID, queue.ID)
			seed.Sub.Job.WorkerFailureLimit, seed.Sub.Job.WorkerFailureCooldownSeconds = &limit, &cooldown
			sub := seed.Submit(t, st)
			gj, err := st.GetJob(ctx, sub.Job.ID)
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			if !intsEqual(gj.WorkerFailureLimit, &limit) || !intsEqual(gj.WorkerFailureCooldownSeconds, &cooldown) {
				t.Errorf("job overrides = (%v, %v), want (3, 120)", gj.WorkerFailureLimit, gj.WorkerFailureCooldownSeconds)
			}
			newLimit := 0
			gj.WorkerFailureLimit, gj.WorkerFailureCooldownSeconds = &newLimit, nil
			if gj, err = st.UpdateJob(ctx, gj); err != nil {
				t.Fatalf("UpdateJob: %v", err)
			}
			if !intsEqual(gj.WorkerFailureLimit, &newLimit) || gj.WorkerFailureCooldownSeconds != nil {
				t.Errorf("job overrides after update = (%v, %v), want (0, nil)", gj.WorkerFailureLimit, gj.WorkerFailureCooldownSeconds)
			}
		})
	}
}

// TestParity_BadWorkerDefaults reads the worker health, quarantine and task
// avoidance columns back from rows no write path has touched.
func TestParity_BadWorkerDefaults(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "f")
			queue := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: "q"})
			now := time.Now().UTC()
			if _, _, err := st.RegisterWorker(ctx, store.Worker{
				ID: "w1", FarmID: farm.ID, Hostname: "node", Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
			}); err != nil {
				t.Fatalf("RegisterWorker: %v", err)
			}
			w, err := st.GetWorker(ctx, "w1")
			if err != nil {
				t.Fatalf("GetWorker: %v", err)
			}
			if w.HealthReason != "" || w.DisabledReason != "" || w.DisabledAuto || w.DisabledAt != nil {
				t.Errorf("worker = (%q, %q, %v, %v), want healthy and enabled", w.HealthReason, w.DisabledReason, w.DisabledAuto, w.DisabledAt)
			}
			sub := storetest.NewJob(uuid.NewString(), farm.ID, queue.ID).Step("s1", store.StepStatusReady).
				Task("t1", "s1", store.TaskStatusReady).Submit(t, st)
			task, err := st.GetTask(ctx, sub.Tasks[0].ID)
			if err != nil {
				t.Fatalf("GetTask: %v", err)
			}
			if task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
				t.Errorf("task avoid = (%q, %v), want none", task.AvoidWorkerID, task.AvoidWorkerUntil)
			}
		})
	}
}
