// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for policy.go.
//
// queueAtCapacity and farmAtCapacity are unexported so these tests live in
// package scheduler (white-box).
// All tests use the fake store (newCheckedFake) — no NATS or real SQLite needed.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

// ── helpers ───────────────────────────────────────────────────────────────────

// seedPolicy creates a farm and queue with the given concurrency limits, and
// active running tasks of one job in them, each leased and started through
// production writes in the job's one step. The leases count against the caps,
// so active must not exceed them.
func seedPolicy(
	t *testing.T,
	st *fake.Store,
	farmMax, queueMax, active int,
) (farm store.Farm, queue store.Queue) {
	t.Helper()
	ctx := t.Context()

	farm, err := st.CreateFarm(ctx, store.Farm{
		ID:                 uuid.NewString(),
		Name:               "farm",
		MaxConcurrentTasks: farmMax,
	})
	if err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	queue, err = st.CreateQueue(ctx, store.Queue{
		ID:                 uuid.NewString(),
		FarmID:             farm.ID,
		Name:               "queue",
		MaxConcurrentTasks: queueMax,
	})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	sub := store.JobSubmission{Job: store.Job{
		ID:             uuid.NewString(),
		FarmID:         farm.ID,
		QueueID:        queue.ID,
		Name:           "job",
		Priority:       50,
		Status:         store.JobStatusRunning,
		TemplateFormat: store.TemplateFormatJSON,
	}}
	sub.Steps = []store.Step{{ID: uuid.NewString(), JobID: sub.Job.ID, Name: "step", Status: store.StepStatusRunning}}
	for i := range active {
		sub.Tasks = append(sub.Tasks, store.Task{
			ID: uuid.NewString(), JobID: sub.Job.ID, StepID: sub.Steps[0].ID,
			Name: fmt.Sprintf("t%d", i), Status: store.TaskStatusReady,
		})
	}
	storetest.Submit(t, st, sub)
	for _, task := range sub.Tasks {
		storetest.Running(t, st, store.LeaseRequest{TaskID: task.ID, WorkerID: "w-policy"})
	}
	return farm, queue
}

// ── Queue and farm limits over a store ───────────────────────────────────────

func TestQueueFarmAtCapacity_CountsActiveTasks(t *testing.T) {
	tests := []struct {
		name                        string
		farmMax, queueMax, active   int
		wantQueueFull, wantFarmFull bool
	}{
		{name: "both unlimited", farmMax: 0, queueMax: 0, active: 5},
		{name: "queue under limit", farmMax: 0, queueMax: 2, active: 1},
		{name: "queue at capacity", farmMax: 0, queueMax: 2, active: 2, wantQueueFull: true},
		{name: "farm at capacity", farmMax: 1, queueMax: 0, active: 1, wantFarmFull: true},
		{name: "queue passes, farm blocks", farmMax: 1, queueMax: 10, active: 1, wantFarmFull: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			farm, queue := seedPolicy(t, st, tc.farmMax, tc.queueMax, tc.active)
			queueFull, err := queueAtCapacity(t.Context(), st, queue)
			if err != nil {
				t.Fatalf("queueAtCapacity: %v", err)
			}
			farmFull, err := farmAtCapacity(t.Context(), st, farm)
			if err != nil {
				t.Fatalf("farmAtCapacity: %v", err)
			}
			if queueFull != tc.wantQueueFull || farmFull != tc.wantFarmFull {
				t.Errorf("queue full %v, farm full %v; want %v, %v", queueFull, farmFull, tc.wantQueueFull, tc.wantFarmFull)
			}
		})
	}
}

// ── Store error paths ──────────────────────────────────────────────────────────

func TestQueueFarmAtCapacity_CountErrorPropagates(t *testing.T) {
	errDB := errors.New("db error")
	st := newCheckedFake(t)
	farm, queue := seedPolicy(t, st, 5, 5, 0) // non-zero limits trigger the counts
	if _, err := queueAtCapacity(t.Context(), &policyErrSt{Store: st, queueErr: errDB}, queue); !errors.Is(err, errDB) {
		t.Errorf("queueAtCapacity err = %v, want it to wrap the store error", err)
	}
	if _, err := farmAtCapacity(t.Context(), &policyErrSt{Store: st, farmErr: errDB}, farm); !errors.Is(err, errDB) {
		t.Errorf("farmAtCapacity err = %v, want it to wrap the store error", err)
	}
}

// ── Keyed capacity checks ─────────────────────────────────────────────────────

// countingSt answers the two active-task counts and records how often each was
// read. The embedded Store is nil, so any other call panics.
type countingSt struct {
	store.Store

	queueActive, farmActive int
	queueReads, farmReads   int
}

func (c *countingSt) CountActiveTasksInQueue(_ context.Context, _ string) (int, error) {
	c.queueReads++
	return c.queueActive, nil
}

func (c *countingSt) CountActiveTasksInFarm(_ context.Context, _ string) (int, error) {
	c.farmReads++
	return c.farmActive, nil
}

func TestQueueFarmAtCapacity(t *testing.T) {
	tests := []struct {
		name      string
		max       int
		active    int
		want      bool
		wantReads int
	}{
		{name: "no limit reads no count", max: 0, active: 99, want: false, wantReads: 0},
		{name: "active equals max", max: 3, active: 3, want: true, wantReads: 1},
		{name: "active above max", max: 3, active: 4, want: true, wantReads: 1},
		{name: "active below max", max: 3, active: 2, want: false, wantReads: 1},
	}
	for _, tc := range tests {
		t.Run("queue/"+tc.name, func(t *testing.T) {
			st := &countingSt{queueActive: tc.active}
			got, err := queueAtCapacity(t.Context(), st, store.Queue{ID: "q", MaxConcurrentTasks: tc.max})
			if err != nil {
				t.Fatalf("queueAtCapacity: %v", err)
			}
			if got != tc.want || st.queueReads != tc.wantReads {
				t.Errorf("got (%v, %d reads), want (%v, %d reads)", got, st.queueReads, tc.want, tc.wantReads)
			}
		})
		t.Run("farm/"+tc.name, func(t *testing.T) {
			st := &countingSt{farmActive: tc.active}
			got, err := farmAtCapacity(t.Context(), st, store.Farm{ID: "f", MaxConcurrentTasks: tc.max})
			if err != nil {
				t.Fatalf("farmAtCapacity: %v", err)
			}
			if got != tc.want || st.farmReads != tc.wantReads {
				t.Errorf("got (%v, %d reads), want (%v, %d reads)", got, st.farmReads, tc.want, tc.wantReads)
			}
		})
	}
}

// ── policyErrSt wraps fake.Store to inject count errors ──────────────────────

type policyErrSt struct {
	store.Store

	queueErr error
	farmErr  error
}

func (e *policyErrSt) CountActiveTasksInQueue(_ context.Context, _ string) (int, error) {
	if e.queueErr != nil {
		return 0, e.queueErr
	}
	return 0, nil
}

func (e *policyErrSt) CountActiveTasksInFarm(_ context.Context, _ string) (int, error) {
	if e.farmErr != nil {
		return 0, e.farmErr
	}
	return 0, nil
}
