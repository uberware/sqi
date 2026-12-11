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

// TestRetryTasks_RevivesReadyUnderAReadyStep pins that retrying a failed
// task while a sibling still runs (so its step is still ready) revives it
// ready, because nothing will release a pending task in a ready step.
// Under a terminal step the task is revived pending, and the step
// is reset for ResolveDependencies to release.
func TestRetryTasks_RevivesReadyUnderAReadyStep(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedGraph(
				t, st, graphOpts{jobStatus: store.JobStatusRunning},
				stepSpec{name: "live", status: store.StepStatusReady, tasks: []store.TaskStatus{store.TaskStatusFailed, store.TaskStatusRunning}},
				stepSpec{name: "over", status: store.StepStatusFailed, tasks: []store.TaskStatus{store.TaskStatusFailed}},
			)
			ids := []string{g.Tasks["live"][0].ID, g.Tasks["over"][0].ID}
			revived, err := st.RetryTasks(t.Context(), g.Job.ID, ids, time.Now().UTC())
			if err != nil || len(revived) != 2 {
				t.Fatalf("RetryTasks = (%d, %v), want (2, nil)", len(revived), err)
			}
			want := map[string]store.TaskStatus{ids[0]: store.TaskStatusReady, ids[1]: store.TaskStatusPending}
			for _, r := range revived {
				if r.Status != want[r.ID] {
					t.Errorf("returned task %s = %q, want %q", r.ID, r.Status, want[r.ID])
				}
				if got := mustTask(t, st, r.ID).Status; got != want[r.ID] {
					t.Errorf("stored task %s = %q, want %q", r.ID, got, want[r.ID])
				}
			}
			if got := mustStep(t, st, g.Steps["live"].ID).Status; got != store.StepStatusReady {
				t.Errorf("live step = %q, want ready (untouched)", got)
			}
			if got := mustStep(t, st, g.Steps["over"].ID).Status; got != store.StepStatusPending {
				t.Errorf("over step = %q, want pending (reset for release)", got)
			}
		})
	}
}

// cascadeGraph seeds a failed job whose step "a" failed (two failed tasks)
// and whose step "b", downstream of it, was cascade-canceled: two tasks
// canceled as upstream-failed and one canceled by hand. A second job holds an
// upstream-failed task of its own.
func cascadeGraph(t *testing.T, st store.Store) (g, other jobGraph) {
	t.Helper()
	up := store.FailureReasonUpstreamFailed
	g = seedGraph(
		t, st, graphOpts{jobStatus: store.JobStatusFailed},
		stepSpec{name: "a", status: store.StepStatusFailed, tasks: []store.TaskStatus{store.TaskStatusFailed, store.TaskStatusFailed}},
		stepSpec{
			name: "b", status: store.StepStatusCanceled, dependsOn: []string{"a"},
			tasks:   []store.TaskStatus{store.TaskStatusCanceled, store.TaskStatusCanceled, store.TaskStatusCanceled},
			reasons: []string{up, up, "canceled by alice"},
		},
	)
	other = seedGraph(
		t, st, graphOpts{jobStatus: store.JobStatusFailed, share: &g},
		stepSpec{name: "a", status: store.StepStatusFailed, tasks: []store.TaskStatus{store.TaskStatusFailed}},
		stepSpec{
			name: "b", status: store.StepStatusCanceled, dependsOn: []string{"a"},
			tasks: []store.TaskStatus{store.TaskStatusCanceled}, reasons: []string{up},
		},
	)
	return g, other
}

// TestRetryTasksAndDependents_RevivesTheCascade pins that a retry of some of
// a job's failed tasks that asks for dependents also revives every task of
// the job canceled because an upstream step failed, and resets their step,
// while a hand-canceled task, a failed task not asked for, and another job's
// tasks stay as they are. RetryTasks given the same IDs leaves the cascade
// canceled.
func TestRetryTasksAndDependents_RevivesTheCascade(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g, other := cascadeGraph(t, st)
			a, b := g.Tasks["a"], g.Tasks["b"]
			revived, err := st.RetryTasksAndDependents(t.Context(), g.Job.ID, []string{a[0].ID}, time.Now().UTC())
			if err != nil {
				t.Fatalf("RetryTasksAndDependents: %v", err)
			}
			got := map[string]store.TaskStatus{}
			for _, r := range revived {
				got[r.ID] = r.Status
			}
			want := map[string]store.TaskStatus{
				a[0].ID: store.TaskStatusPending, b[0].ID: store.TaskStatusPending, b[1].ID: store.TaskStatusPending,
			}
			if len(got) != len(want) || len(revived) != len(want) {
				t.Fatalf("revived = %v, want %v", got, want)
			}
			for id, status := range want {
				if got[id] != status {
					t.Errorf("returned task %s = %q, want %q", id, got[id], status)
				}
				stored := mustTask(t, st, id)
				if stored.Status != status || stored.FailureReason != "" {
					t.Errorf("stored task %s = %q (%q), want %q with no reason", id, stored.Status, stored.FailureReason, status)
				}
			}
			for _, id := range []string{a[1].ID, b[2].ID, other.Tasks["a"][0].ID, other.Tasks["b"][0].ID} {
				if r, ok := got[id]; ok {
					t.Errorf("task %s revived as %q, want untouched", id, r)
				}
			}
			if s := mustTask(t, st, b[2].ID); s.Status != store.TaskStatusCanceled || s.FailureReason != "canceled by alice" {
				t.Errorf("hand-canceled task = %q (%q), want canceled as it was", s.Status, s.FailureReason)
			}
			if s := mustTask(t, st, other.Tasks["b"][0].ID); s.Status != store.TaskStatusCanceled {
				t.Errorf("other job's cascade task = %q, want canceled", s.Status)
			}
			for _, step := range []string{"a", "b"} {
				if s := mustStep(t, st, g.Steps[step].ID).Status; s != store.StepStatusPending {
					t.Errorf("step %s = %q, want pending", step, s)
				}
			}
			if s := mustStep(t, st, other.Steps["b"].ID).Status; s != store.StepStatusCanceled {
				t.Errorf("other job's step b = %q, want canceled", s)
			}
			if s := mustJob(t, st, g.Job.ID).Status; s != store.JobStatusPending {
				t.Errorf("job = %q, want pending", s)
			}
		})
	}
}

// TestRetryTasksAndDependents_NoCascadeWithoutANamedRevive pins that the
// cascade is revived only alongside a named task: when none of the given IDs
// is a failed task of the job, nothing is revived and the cascade stays
// canceled.
func TestRetryTasksAndDependents_NoCascadeWithoutANamedRevive(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g, other := cascadeGraph(t, st)
			ids := []string{"no-such-task", other.Tasks["a"][0].ID}
			revived, err := st.RetryTasksAndDependents(t.Context(), g.Job.ID, ids, time.Now().UTC())
			if err != nil || len(revived) != 0 {
				t.Fatalf("RetryTasksAndDependents = (%d, %v), want (0, nil)", len(revived), err)
			}
			for _, task := range g.Tasks["b"][:2] {
				if s := mustTask(t, st, task.ID).Status; s != store.TaskStatusCanceled {
					t.Errorf("cascade task %s = %q, want canceled", task.ID, s)
				}
			}
			if s := mustStep(t, st, g.Steps["b"].ID).Status; s != store.StepStatusCanceled {
				t.Errorf("step b = %q, want canceled", s)
			}
			if s := mustJob(t, st, g.Job.ID).Status; s != store.JobStatusFailed {
				t.Errorf("job = %q, want failed", s)
			}
		})
	}
}

// TestRetryTasksAndDependents_RefusesACanceledJob pins that the worker
// retry's write revives nothing in a canceled job, read under the job's
// anchor, and says so with [store.ErrJobCanceled], while RetryTasks given the
// same job and IDs still revives its tasks.
func TestRetryTasksAndDependents_RefusesACanceledJob(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			up := store.FailureReasonUpstreamFailed
			g := seedGraph(
				t, st, graphOpts{jobStatus: store.JobStatusCanceled},
				stepSpec{name: "a", status: store.StepStatusFailed, tasks: []store.TaskStatus{store.TaskStatusFailed}},
				stepSpec{
					name: "b", status: store.StepStatusCanceled, dependsOn: []string{"a"},
					tasks: []store.TaskStatus{store.TaskStatusCanceled}, reasons: []string{up},
				},
			)
			ids := []string{g.Tasks["a"][0].ID}
			revived, err := st.RetryTasksAndDependents(t.Context(), g.Job.ID, ids, time.Now().UTC())
			if !errors.Is(err, store.ErrJobCanceled) || len(revived) != 0 {
				t.Fatalf("RetryTasksAndDependents = (%d, %v), want (0, ErrJobCanceled)", len(revived), err)
			}
			if s := mustTask(t, st, ids[0]).Status; s != store.TaskStatusFailed {
				t.Errorf("task = %q, want failed", s)
			}
			if s := mustTask(t, st, g.Tasks["b"][0].ID).Status; s != store.TaskStatusCanceled {
				t.Errorf("cascade task = %q, want canceled", s)
			}
			if s := mustJob(t, st, g.Job.ID).Status; s != store.JobStatusCanceled {
				t.Errorf("job = %q, want canceled", s)
			}
			if revived, err := st.RetryTasks(t.Context(), g.Job.ID, ids, time.Now().UTC()); err != nil || len(revived) != 1 {
				t.Errorf("RetryTasks = (%d, %v), want (1, nil): it does not check the job", len(revived), err)
			}
		})
	}
}

// TestRetryTasks_LeavesTheCascadeCanceled pins that the single-task and
// whole-job retry primitive, given only a failed task's ID, does not revive
// the tasks its failure cascade-canceled.
func TestRetryTasks_LeavesTheCascadeCanceled(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g, _ := cascadeGraph(t, st)
			revived, err := st.RetryTasks(t.Context(), g.Job.ID, []string{g.Tasks["a"][0].ID}, time.Now().UTC())
			if err != nil || len(revived) != 1 {
				t.Fatalf("RetryTasks = (%d, %v), want (1, nil)", len(revived), err)
			}
			for _, task := range g.Tasks["b"] {
				if s := mustTask(t, st, task.ID).Status; s != store.TaskStatusCanceled {
					t.Errorf("cascade task %s = %q, want canceled", task.ID, s)
				}
			}
			if s := mustStep(t, st, g.Steps["b"].ID).Status; s != store.StepStatusCanceled {
				t.Errorf("step b = %q, want canceled", s)
			}
		})
	}
}

// TestRetryTasksAndDependents_MoreIDsThanOneStatement pins that the worker
// retry's write, naming more task IDs than one statement binds at the default
// chunk size, revives every one of them. Smaller chunks are covered in
// package sqlstore for both retry methods.
func TestRetryTasksAndDependents_MoreIDsThanOneStatement(t *testing.T) {
	const n = 2500
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedGraph(
				t, st, graphOpts{jobStatus: store.JobStatusFailed},
				stepSpec{name: "a", status: store.StepStatusFailed, tasks: slices.Repeat([]store.TaskStatus{store.TaskStatusFailed}, n)},
			)
			ids := make([]string, 0, n)
			for _, task := range g.Tasks["a"] {
				ids = append(ids, task.ID)
			}
			revived, err := st.RetryTasksAndDependents(t.Context(), g.Job.ID, ids, time.Now().UTC())
			if err != nil || len(revived) != n {
				t.Fatalf("RetryTasksAndDependents = (%d, %v), want (%d, nil)", len(revived), err, n)
			}
			counts, err := st.CountTasksByJob(t.Context(), g.Job.ID)
			if err != nil {
				t.Fatalf("CountTasksByJob: %v", err)
			}
			if counts[store.TaskStatusPending] != n {
				t.Errorf("task counts = %v, want %d pending", counts, n)
			}
			if s := mustStep(t, st, g.Steps["a"].ID).Status; s != store.StepStatusPending {
				t.Errorf("step = %q, want pending", s)
			}
		})
	}
}

// failedAvoidingTask seeds a running job with one task that w1 failed and that
// w2 then failed for good: a failed task still avoiding w1 until until.
func failedAvoidingTask(t *testing.T, st store.Store, until time.Time) (jobID, taskID string) {
	t.Helper()
	farm := mustCreateFarm(t, st, "avoid-retry-"+uuid.NewString()[:8])
	q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
	_, ids := seedStepTasks(t, st, farm.ID, q, []int{0})
	storetest.Avoid(t, st, ids[0], "w1", until)
	storetest.Complete(t, st, storetest.Lease(t, st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w2"}), store.TaskStatusFailed)
	task := mustTask(t, st, ids[0])
	if task.Status != store.TaskStatusFailed || task.AvoidWorkerID != "w1" {
		t.Fatalf("seeded task = %q avoiding %q, want failed avoiding w1", task.Status, task.AvoidWorkerID)
	}
	return task.JobID, task.ID
}

// TestRetryTasks_ClearsAvoidance: an operator's retry gives the task a clean
// slate, so it no longer avoids the worker that failed it.
func TestRetryTasks_ClearsAvoidance(t *testing.T) {
	for name, st := range newStores(t) {
		for _, named := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/named=%v", name, named), func(t *testing.T) {
				now := time.Now().UTC()
				jobID, taskID := failedAvoidingTask(t, st, now.Add(time.Hour))
				var ids []string
				if named {
					ids = []string{taskID}
				}
				revived, err := st.RetryTasks(t.Context(), jobID, ids, now)
				if err != nil || len(revived) != 1 {
					t.Fatalf("RetryTasks = (%d, %v), want (1, nil)", len(revived), err)
				}
				for label, task := range map[string]store.Task{"returned": revived[0], "stored": mustTask(t, st, taskID)} {
					if task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
						t.Errorf("%s task avoidance = (%q, %v), want none", label, task.AvoidWorkerID, task.AvoidWorkerUntil)
					}
				}
			})
		}
	}
}

// TestRetryTasksAndDependents_KeepsAvoidance: the retry of what a worker
// failed keeps each task's avoidance, so the retried tasks still keep off the
// worker that failed them.
func TestRetryTasksAndDependents_KeepsAvoidance(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			until := now.Add(time.Hour)
			jobID, taskID := failedAvoidingTask(t, st, until)
			revived, err := st.RetryTasksAndDependents(t.Context(), jobID, []string{taskID}, now)
			if err != nil || len(revived) != 1 {
				t.Fatalf("RetryTasksAndDependents = (%d, %v), want (1, nil)", len(revived), err)
			}
			for label, task := range map[string]store.Task{"returned": revived[0], "stored": mustTask(t, st, taskID)} {
				if task.AvoidWorkerID != "w1" || task.AvoidWorkerUntil == nil || !task.AvoidWorkerUntil.Equal(until) {
					t.Errorf("%s task avoidance = (%q, %v), want (w1, %v)", label, task.AvoidWorkerID, task.AvoidWorkerUntil, until)
				}
			}
		})
	}
}
