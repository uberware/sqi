// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for sweepUnschedulable in unschedulable.go: the heartbeat-sweep pass
// that flags ready tasks no online worker can satisfy (and clears the flag
// once a matching worker appears). White-box tests in package scheduler,
// driven by a fake store; mirrors the fixture style used by
// heartbeat_sweep_test.go and assignment_test.go (newMetricsScheduler,
// recordBus) rather than inventing a parallel harness.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

// seedReadyTaskRequiringTag creates a farm/queue/job/step/ready-task in
// "farm-1" whose step requires the worker tag attr.worker.tag.<tag>="true".
// Returns the created job, step, and task.
func seedReadyTaskRequiringTag(t *testing.T, st *fake.Store, tag string) (store.Job, store.Step, store.Task) {
	t.Helper()
	ctx := t.Context()

	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "queue"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}

	jobID, stepID := uuid.NewString(), uuid.NewString()
	sub := storetest.Submit(t, st, store.JobSubmission{
		Job: store.Job{
			ID: jobID, FarmID: "farm-1", QueueID: "queue-1", Name: "j",
			Status: store.JobStatusRunning, TemplateFormat: store.TemplateFormatJSON,
		},
		Steps: []store.Step{{
			ID: stepID, JobID: jobID, Name: "s",
			Status: store.StepStatusRunning,
			HostRequirements: &store.StepHostRequirements{
				Attributes: []store.StepAttributeRequirement{
					{Name: "attr.worker.tag." + tag, AnyOf: []string{"true"}},
				},
			},
		}},
		Tasks: []store.Task{{
			ID: uuid.NewString(), JobID: jobID, StepID: stepID, Name: "t",
			Status: store.TaskStatusReady,
		}},
	})

	return sub.Job, sub.Steps[0], sub.Tasks[0]
}

// unschedulableWorkerSeq gives each seedOnlineWorker call a unique worker ID
// within a test.
var unschedulableWorkerSeq int

// seedOnlineWorker registers a fresh online worker in "farm-1" carrying the
// given capability tags.
func seedOnlineWorker(t *testing.T, st *fake.Store, tags map[string]string) store.Worker {
	t.Helper()
	unschedulableWorkerSeq++
	id := fmt.Sprintf("w-unsched-%d", unschedulableWorkerSeq)
	w, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: id, FarmID: "farm-1", Hostname: id, Tags: tags,
		Status: store.WorkerStatusOnline,
	})
	if err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	return w
}

// backdateTaskReady ages taskID's UpdatedAt by delta (negative to move it into
// the past). It does so through the writes a worker that took the task and
// then shut down makes: the task is leased with the lease's Now delta from
// now, and that attempt is reclaimed at the same instant, which returns the
// task to ready stamped with that time — a task that has been waiting since.
func backdateTaskReady(t *testing.T, st *fake.Store, taskID string, delta time.Duration) {
	t.Helper()
	at := time.Now().UTC().Add(delta)
	attempt := storetest.Lease(t, st, store.LeaseRequest{TaskID: taskID, WorkerID: "w-gone", Now: at})
	if reclaimed, err := st.ReclaimTaskAttempt(t.Context(), attempt.ID, taskID, store.FailureReasonWorkerShutdown, at); err != nil || !reclaimed {
		t.Fatalf("ReclaimTaskAttempt = (%v, %v), want reclaimed", reclaimed, err)
	}
	task, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Status != store.TaskStatusReady || !task.UpdatedAt.Equal(at) {
		t.Fatalf("backdated task = %q updated %v, want ready updated %v", task.Status, task.UpdatedAt, at)
	}
}

// TestSweepUnschedulable_FlagsAndClears verifies that a ready task past grace
// with no eligible online worker gets flagged, and that the flag clears on the
// next sweep once a matching worker registers.
func TestSweepUnschedulable_FlagsAndClears(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	_, _, task := seedReadyTaskRequiringTag(t, st, "maya")
	seedOnlineWorker(t, st, map[string]string{}) // no maya tag
	backdateTaskReady(t, st, task.ID, -time.Minute)

	s.sweepUnschedulable(t.Context())

	got, err := st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.UnschedulableReason == "" {
		t.Fatalf("expected unschedulable reason, got empty")
	}

	// Now add a matching worker — next sweep clears it.
	seedOnlineWorker(t, st, map[string]string{"maya": "true"})
	s.sweepUnschedulable(t.Context())

	got, err = st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.UnschedulableReason != "" {
		t.Errorf("expected cleared reason, got %q", got.UnschedulableReason)
	}
}

// TestSweepUnschedulable_DisabledWhenGraceZero verifies that UnschedulableGrace
// <= 0 disables the sweep entirely — an unschedulable task past any age is left
// untouched.
func TestSweepUnschedulable_DisabledWhenGraceZero(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = 0

	_, _, task := seedReadyTaskRequiringTag(t, st, "maya")
	seedOnlineWorker(t, st, map[string]string{})
	backdateTaskReady(t, st, task.ID, -time.Minute)

	s.sweepUnschedulable(t.Context())

	got, err := st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.UnschedulableReason != "" {
		t.Errorf("grace=0 must disable sweep, got %q", got.UnschedulableReason)
	}
}

// TestSweepUnschedulable_WithinGrace_NotYetFlagged verifies that a ready task
// still within the grace window is left alone even though no worker is
// eligible yet — avoids flapping the flag on freshly-submitted work.
func TestSweepUnschedulable_WithinGrace_NotYetFlagged(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Hour

	_, _, task := seedReadyTaskRequiringTag(t, st, "maya")
	seedOnlineWorker(t, st, map[string]string{})
	// No backdating: task.UpdatedAt is "now", well within the 1h grace window.

	s.sweepUnschedulable(t.Context())

	got, err := st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.UnschedulableReason != "" {
		t.Errorf("task within grace window should not be flagged, got %q", got.UnschedulableReason)
	}
}

// TestSweepUnschedulable_NoOnlineWorkers verifies the "no online workers"
// reason is used when the farm has no online workers at all.
func TestSweepUnschedulable_NoOnlineWorkers(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	_, _, task := seedReadyTaskRequiringTag(t, st, "maya")
	backdateTaskReady(t, st, task.ID, -time.Minute)

	s.sweepUnschedulable(t.Context())

	got, err := st.GetTask(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.UnschedulableReason != "no online workers" {
		t.Errorf("reason = %q, want %q", got.UnschedulableReason, "no online workers")
	}
}

// TestSweepUnschedulable_NoStorageRootForAnyWorker pins that a task whose
// loc:// storage location has no root for any online worker's compute location
// is flagged with a reason naming both, as the lease skips it on every such
// worker, and that the flag clears once a worker in a location with a root
// joins. A sibling task of the same step with no loc:// reference is not
// flagged.
func TestSweepUnschedulable_NoStorageRootForAnyWorker(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "queue"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	if _, err := st.CreateStorageLocation(ctx, store.StorageLocation{
		ID: uuid.NewString(), Name: "projects", Type: store.StorageLocationTypeFilesystem,
		Roots: map[string]string{"studioA": "/mnt/projects"},
	}); err != nil {
		t.Fatalf("CreateStorageLocation: %v", err)
	}
	jobID, stepID := uuid.NewString(), uuid.NewString()
	sub := storetest.Submit(t, st, store.JobSubmission{
		Job: store.Job{
			ID: jobID, FarmID: "farm-1", QueueID: "queue-1", Name: "j", Status: store.JobStatusRunning,
			TemplateFormat: store.TemplateFormatJSON, RawTemplate: minimalRenderJSON,
		},
		Steps: []store.Step{{ID: stepID, JobID: jobID, Name: "render", Status: store.StepStatusRunning}},
		Tasks: []store.Task{
			{
				ID: uuid.NewString(), JobID: jobID, StepID: stepID, Name: "loc", Status: store.TaskStatusReady,
				Parameters: map[string]string{"Scene": "loc://projects/shot.ma"},
			},
			{ID: uuid.NewString(), JobID: jobID, StepID: stepID, Name: "plain", Status: store.TaskStatusReady},
		},
	})
	withLoc, plain := sub.Tasks[0], sub.Tasks[1]
	register := func(id, location string) {
		if _, _, err := st.RegisterWorker(ctx, store.Worker{
			ID: id, FarmID: "farm-1", Hostname: id, Status: store.WorkerStatusOnline,
			Tags: map[string]string{}, ComputeLocation: location,
		}); err != nil {
			t.Fatalf("RegisterWorker %s: %v", id, err)
		}
	}
	register("wB", "studioB")
	backdateTaskReady(t, st, withLoc.ID, -time.Minute)
	backdateTaskReady(t, st, plain.ID, -time.Minute)

	s.sweepUnschedulable(ctx)

	want := `storage location "projects" has no root for compute location "studioB"`
	if got := mustTask(t, st, withLoc.ID).UnschedulableReason; !strings.Contains(got, want) {
		t.Errorf("loc task reason = %q, want it to contain %q", got, want)
	}
	if got := mustTask(t, st, plain.ID).UnschedulableReason; got != "" {
		t.Errorf("plain task reason = %q, want none", got)
	}

	register("wA", "studioA")
	s.sweepUnschedulable(ctx)

	if got := mustTask(t, st, withLoc.ID).UnschedulableReason; got != "" {
		t.Errorf("loc task reason after a studioA worker joined = %q, want none", got)
	}
}

// seedReadyTasks creates a farm, queue, job and one step holding n ready tasks
// with no host requirements, and returns the task IDs.
func seedReadyTasks(t *testing.T, st *fake.Store, n int) []string {
	t.Helper()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "farm-1", Name: "farm"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "queue-1", FarmID: "farm-1", Name: "queue"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	jobID, stepID := uuid.NewString(), uuid.NewString()
	tasks := make([]store.Task, n)
	for i := range tasks {
		tasks[i] = store.Task{
			ID: uuid.NewString(), JobID: jobID, StepID: stepID, Name: fmt.Sprintf("t%d", i),
			Status: store.TaskStatusReady,
		}
	}
	sub := storetest.Submit(t, st, store.JobSubmission{
		Job: store.Job{
			ID: jobID, FarmID: "farm-1", QueueID: "queue-1", Name: "j",
			Status: store.JobStatusRunning, TemplateFormat: store.TemplateFormatJSON,
		},
		Steps: []store.Step{{ID: stepID, JobID: jobID, Name: "s", Status: store.StepStatusRunning}},
		Tasks: tasks,
	})
	ids := make([]string, len(sub.Tasks))
	for i, task := range sub.Tasks {
		ids[i] = task.ID
	}
	return ids
}

// avoidWorker fails taskID's attempt on workerID and requeues it, ready for a
// minute already, avoiding workerID until until.
func avoidWorker(t *testing.T, st *fake.Store, taskID, workerID string, until time.Time) {
	t.Helper()
	storetest.AvoidAt(t, st, taskID, workerID, until, time.Now().UTC().Add(-time.Minute))
}

func TestUnschedulable_AvoidedOnlyWorker(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	ids := seedReadyTasks(t, st, 1)
	w := seedOnlineWorker(t, st, nil)
	until := time.Now().UTC().Add(10 * time.Minute)
	avoidWorker(t, st, ids[0], w.ID, until)

	s.sweepUnschedulable(t.Context())

	want := fmt.Sprintf("waiting for a worker other than %s (until %s UTC)", w.ID, until.Format("15:04"))
	if got := mustTask(t, st, ids[0]).UnschedulableReason; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
}

func TestUnschedulable_AvoidanceCachePerTask(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	ids := seedReadyTasks(t, st, 2)
	w := seedOnlineWorker(t, st, nil)
	avoidWorker(t, st, ids[0], w.ID, time.Now().UTC().Add(10*time.Minute))
	backdateTaskReady(t, st, ids[1], -time.Minute)

	s.sweepUnschedulable(t.Context())

	if got := mustTask(t, st, ids[0]).UnschedulableReason; !strings.HasPrefix(got, "waiting for a worker other than") {
		t.Errorf("avoiding task reason = %q, want a waiting reason", got)
	}
	if got := mustTask(t, st, ids[1]).UnschedulableReason; got != "" {
		t.Errorf("sibling task reason = %q, want none", got)
	}
}

// TestUnschedulable_AvoidanceSharesVerdict pins that tasks of one step
// avoiding the same worker until the same minute share one evaluation, so a
// big step retried off a bad worker costs one job read per sweep.
func TestUnschedulable_AvoidanceSharesVerdict(t *testing.T) {
	st := newCheckedFake(t)
	calls := newLeaseCallCounter(st)
	s := newMetricsScheduler(calls, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	ids := seedReadyTasks(t, st, 3)
	w := seedOnlineWorker(t, st, nil)
	until := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Minute).Add(30 * time.Second)
	for i, id := range ids {
		avoidWorker(t, st, id, w.ID, until.Add(time.Duration(i)*time.Second))
	}
	before := calls.snapshot()

	s.sweepUnschedulable(t.Context())

	if n := calls.snapshot()["GetJob"] - before["GetJob"]; n != 1 {
		t.Errorf("GetJob x%d, want one evaluation for the three tasks", n)
	}
	want := fmt.Sprintf("waiting for a worker other than %s (until %s UTC)", w.ID, until.Format("15:04"))
	for _, id := range ids {
		if got := mustTask(t, st, id).UnschedulableReason; got != want {
			t.Errorf("task %s reason = %q, want %q", id, got, want)
		}
	}
}

func TestUnschedulable_AvoidanceExpired(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	s.cfg.UnschedulableGrace = time.Millisecond

	ids := seedReadyTasks(t, st, 1)
	w := seedOnlineWorker(t, st, nil)
	avoidWorker(t, st, ids[0], w.ID, time.Now().UTC().Add(-time.Second))

	s.sweepUnschedulable(t.Context())

	if got := mustTask(t, st, ids[0]).UnschedulableReason; got != "" {
		t.Fatalf("reason = %q, want none", got)
	}
}
