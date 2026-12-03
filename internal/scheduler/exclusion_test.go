// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for per-job worker exclusion: the failure count handleTaskFailed keeps
// per (job, worker), the exclusion and probe the lease walk applies, a retried
// task's avoidance of the worker that failed it, and the unschedulable sweep's
// reason when every worker is excluded.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// exclusionLog is the message of the log line a new exclusion writes.
const exclusionLog = "scheduler: worker excluded from job"

// exclusionFixture is farm f1 and queue q1 with workers w1 and w2, and a
// scheduler over a counted fake store with no retry delay, so a retried task
// is ready again at once. The worker-failure policy is the default: two
// failures exclude for ten minutes.
type exclusionFixture struct {
	st     *fake.Store
	calls  *leaseCallCounter
	s      *Scheduler
	w1, w2 store.Worker
	logs   *lockedBuffer
}

// newExclusionFixture builds the fixture, with mutate (nil for none) applied
// to w1 before it registers.
func newExclusionFixture(t *testing.T, mutate func(*store.Worker)) *exclusionFixture {
	t.Helper()
	f := &exclusionFixture{st: newCheckedFake(t), logs: &lockedBuffer{}}
	f.calls = newLeaseCallCounter(f.st)
	f.s = newMetricsScheduler(f.calls, &recordBus{}, "f1")
	f.s.logger = slog.New(slog.NewTextHandler(f.logs, nil))
	f.s.cfg.RetryDelay = 0
	// Every trip refreshes the farm failure alert; the throttle has its own
	// test.
	f.s.farmAlertRefresh = 0
	f.w1 = seedWalkFarm(t, f.st, mutate)
	now := time.Now().UTC()
	w2, _, err := f.st.RegisterWorker(t.Context(), store.Worker{
		ID: "w2", FarmID: "f1", Hostname: "h2", Status: store.WorkerStatusOnline,
		CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.w2 = w2
	return f
}

// submit submits a job of n ready 1-core tasks in q1, with mutate (nil for
// none) applied, and returns the job's ID and the task IDs.
func (f *exclusionFixture) submit(t *testing.T, n int, mutate func(*store.JobSubmission)) (string, []string) {
	t.Helper()
	one := 1
	cores := make([]*int, n)
	for i := range cores {
		cores[i] = &one
	}
	ids := submitReadyWith(t, f.st, "q1", cores, nil, mutate)
	return mustTask(t, f.st, ids[0]).JobID, ids
}

// fail leases taskID to workerID, starts it and reports it failed through
// handleTaskFailed, returning the attempt.
func (f *exclusionFixture) fail(t *testing.T, taskID, workerID string) store.TaskAttempt {
	t.Helper()
	a := storetest.Running(t, f.st, store.LeaseRequest{TaskID: taskID, WorkerID: workerID})
	f.report(t, a, "boom")
	return a
}

// report hands handleTaskFailed a "failed" report of attempt a with message.
func (f *exclusionFixture) report(t *testing.T, a store.TaskAttempt, message string) {
	t.Helper()
	exit := 1
	now := time.Now().UTC()
	m := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, TaskID: a.TaskID, AttemptID: a.ID,
		Status: "failed", ExitCode: &exit, Message: message, At: now,
	}
	if err := f.s.handleTaskFailed(t.Context(), a, m, now); err != nil {
		t.Fatalf("handleTaskFailed(%s): %v", a.TaskID, err)
	}
}

// lease runs one lease request for w and returns the leased task IDs.
func (f *exclusionFixture) lease(t *testing.T, w store.Worker) []string {
	t.Helper()
	batch, err := f.s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch(%s): %v", w.ID, err)
	}
	return leasedTaskIDs(t, batch)
}

// leaseAt runs one walk for w as if at now, and returns the leased task IDs.
func (f *exclusionFixture) leaseAt(t *testing.T, w store.Worker, now time.Time) []string {
	t.Helper()
	walk := f.s.newLeaseWalk(w, w.CPUCount)
	walk.now = now
	if err := walk.walk(t.Context(), "f1"); err != nil {
		t.Fatalf("walk: %v", err)
	}
	return leasedTaskIDs(t, walk.batch)
}

// row returns jobID's exclusion row for workerID, and whether there is one.
func (f *exclusionFixture) row(t *testing.T, jobID, workerID string) (store.WorkerJobExclusion, bool) {
	t.Helper()
	rows, err := f.st.ExclusionRows(t.Context(), jobID, workerID)
	if err != nil {
		t.Fatalf("ExclusionRows: %v", err)
	}
	if len(rows) == 0 {
		return store.WorkerJobExclusion{}, false
	}
	return rows[0], true
}

// mustRow is row, failing the test when there is none.
func (f *exclusionFixture) mustRow(t *testing.T, jobID, workerID string) store.WorkerJobExclusion {
	t.Helper()
	r, ok := f.row(t, jobID, workerID)
	if !ok {
		t.Fatalf("no exclusion row for job %s, worker %s", jobID, workerID)
	}
	return r
}

// exclude records limit failures of jobID on workerID at at, under a cooldown
// of cooldown, straight to the store.
func (f *exclusionFixture) exclude(t *testing.T, jobID, workerID string, cooldown time.Duration, at time.Time) {
	t.Helper()
	p := store.ExclusionPolicy{Limit: 2, Cooldown: cooldown, MaxCooldown: 4 * time.Hour}
	for range p.Limit {
		if _, err := f.st.RecordWorkerJobFailure(t.Context(), jobID, workerID, false, p, at); err != nil {
			t.Fatalf("RecordWorkerJobFailure: %v", err)
		}
	}
}

// exclusionsLogged counts the exclusion log lines so far.
func (f *exclusionFixture) exclusionsLogged() int {
	return strings.Count(f.logs.String(), exclusionLog)
}

// exclusionsCounted is sqi_scheduler_worker_exclusions_total for q1.
func (f *exclusionFixture) exclusionsCounted() float64 {
	return testutil.ToFloat64(f.s.metrics.WorkerExclusionsTotal.WithLabelValues("q1"))
}

// sameIDs reports whether got and want hold the same IDs in any order.
func sameIDs(got, want []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want)))
}

// roughly reports whether got is within a few seconds of want.
func roughly(got *time.Time, want time.Time) bool {
	return got != nil && got.Sub(want).Abs() < 5*time.Second
}

func TestExclusion_FailsTwiceThenExcluded(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, ids := f.submit(t, 3, nil)
	f.fail(t, ids[0], "w1")
	if r := f.mustRow(t, job, "w1"); r.Failures != 1 || r.ExcludedUntil != nil {
		t.Fatalf("after one failure: row = %+v, want one failure and no exclusion", r)
	}
	f.fail(t, ids[1], "w1")
	if r := f.mustRow(t, job, "w1"); r.Failures != 2 || !roughly(r.ExcludedUntil, time.Now().Add(10*time.Minute)) {
		t.Fatalf("after two failures: row = %+v, want two failures, excluded for 10m", r)
	}
	_, other := f.submit(t, 1, nil)

	if got := f.lease(t, f.w1); !slices.Equal(got, other) {
		t.Fatalf("w1 leased %v, want only the other job's %v", got, other)
	}
	if got := f.lease(t, f.w2); !sameIDs(got, ids) {
		t.Fatalf("w2 leased %v, want the excluding job's %v", got, ids)
	}
}

func TestExclusion_ShutdownAndCancelDoNotCount(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, ids := f.submit(t, 3, nil)

	shut := storetest.Running(t, f.st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w1"})
	f.report(t, shut, protocol.MessageWorkerShutdown)
	if r, ok := f.row(t, job, "w1"); ok {
		t.Fatalf("a shutdown report counted: row = %+v", r)
	}

	canceled := storetest.Running(t, f.st, store.LeaseRequest{TaskID: ids[1], WorkerID: "w1"})
	if err := f.s.CancelTask(t.Context(), ids[1]); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	f.report(t, canceled, "boom")
	if r, ok := f.row(t, job, "w1"); ok {
		t.Fatalf("a failure after a cancel counted: row = %+v", r)
	}

	failed := storetest.Running(t, f.st, store.LeaseRequest{TaskID: ids[2], WorkerID: "w1"})
	f.report(t, failed, "boom")
	f.report(t, failed, "boom") // redelivered
	if r := f.mustRow(t, job, "w1"); r.Failures != 1 {
		t.Fatalf("a redelivered failure: failures = %d, want 1", r.Failures)
	}
}

func TestExclusion_RetryAvoidsFailingWorker(t *testing.T) {
	// seed fails one job's only task on w1 and submits another job's task.
	seed := func(t *testing.T) (f *exclusionFixture, retried, other string) {
		t.Helper()
		f = newExclusionFixture(t, nil)
		_, ids := f.submit(t, 1, nil)
		f.fail(t, ids[0], "w1")
		_, others := f.submit(t, 1, nil)
		return f, ids[0], others[0]
	}

	t.Run("the failing worker skips it until the instant", func(t *testing.T) {
		f, retried, other := seed(t)
		task := mustTask(t, f.st, retried)
		if task.AvoidWorkerID != "w1" || task.RetryAfter == nil || task.AvoidWorkerUntil == nil ||
			!task.AvoidWorkerUntil.Equal(task.RetryAfter.Add(10*time.Minute)) {
			t.Fatalf("avoidance = (%q, %v), want (w1, retry_after %v + 10m)", task.AvoidWorkerID, task.AvoidWorkerUntil, task.RetryAfter)
		}
		if got := f.lease(t, f.w1); !slices.Equal(got, []string{other}) {
			t.Fatalf("w1 leased %v, want only the other job's [%s]", got, other)
		}
		if got := f.leaseAt(t, f.w1, task.AvoidWorkerUntil.Add(time.Second)); !slices.Equal(got, []string{retried}) {
			t.Fatalf("w1 after the avoidance leased %v, want [%s]", got, retried)
		}
	})
	t.Run("another worker takes it", func(t *testing.T) {
		f, retried, _ := seed(t)
		if got := f.lease(t, f.w2); !slices.Contains(got, retried) {
			t.Fatalf("w2 leased %v, want it to include %s", got, retried)
		}
	})
}

// newProbeFixture seeds a job of ten ready 1-core tasks whose exclusion of w1
// (10 cores) ended a minute ago: two failures recorded eleven minutes ago under
// a ten-minute cooldown. It returns the job's ID and task IDs.
func newProbeFixture(t *testing.T) (*exclusionFixture, string, []string) {
	t.Helper()
	f := newExclusionFixture(t, func(w *store.Worker) { w.CPUCount = 10 })
	job, ids := f.submit(t, 10, nil)
	f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC().Add(-11*time.Minute))
	return f, job, ids
}

// leaseProbe runs w1's lease, which must take exactly one task of ids, and
// returns that task's attempt.
func leaseProbe(t *testing.T, f *exclusionFixture, ids []string) store.TaskAttempt {
	t.Helper()
	got := f.lease(t, f.w1)
	if len(got) != 1 || !slices.Contains(ids, got[0]) {
		t.Fatalf("probing w1 leased %v, want exactly one task of the job", got)
	}
	a, err := f.st.LatestTaskAttempt(t.Context(), got[0])
	if err != nil {
		t.Fatalf("LatestTaskAttempt: %v", err)
	}
	return a
}

func TestExclusion_ProbeTakesOne(t *testing.T) {
	f, _, ids := newProbeFixture(t)
	leaseProbe(t, f, ids)
}

func TestExclusion_ProbeInFlightTakesNone(t *testing.T) {
	f, _, ids := newProbeFixture(t)
	leaseProbe(t, f, ids)
	_, other := f.submit(t, 1, nil)
	if got := f.lease(t, f.w1); !slices.Equal(got, other) {
		t.Fatalf("w1 with its probe in flight leased %v, want only the other job's %v", got, other)
	}
}

func TestExclusion_ProbeSuccessClears(t *testing.T) {
	f, job, ids := newProbeFixture(t)
	probe := leaseProbe(t, f, ids)
	storetest.Complete(t, f.st, probe, store.TaskStatusSucceeded)
	if r, ok := f.row(t, job, "w1"); ok {
		t.Fatalf("a successful probe left the row: %+v", r)
	}
	if got := f.lease(t, f.w1); len(got) != len(ids)-1 {
		t.Fatalf("w1 after a successful probe leased %d tasks, want the remaining %d", len(got), len(ids)-1)
	}
}

func TestExclusion_FailedProbeReexcludes(t *testing.T) {
	f, job, ids := newProbeFixture(t)
	probe := leaseProbe(t, f, ids)
	f.report(t, probe, "boom")
	r := f.mustRow(t, job, "w1")
	if r.Cooldown != 20*time.Minute || !roughly(r.ExcludedUntil, time.Now().Add(20*time.Minute)) {
		t.Fatalf("after a failed probe: row = %+v, want excluded again for 20m", r)
	}
	if n, c := f.exclusionsLogged(), f.exclusionsCounted(); n != 0 || c != 0 {
		t.Fatalf("a failed probe logged %d exclusions and counted %v, want neither", n, c)
	}
	if got := f.lease(t, f.w1); len(got) != 0 {
		t.Fatalf("w1 re-excluded leased %v, want none", got)
	}
}

// TestExclusion_CooldownClampedToMax pins that a cooldown resolved above the
// farm maximum is held to it, so a failed probe does not shorten it.
func TestExclusion_CooldownClampedToMax(t *testing.T) {
	f := newExclusionFixture(t, nil)
	shifted := &shiftedFailureClock{Store: f.calls}
	f.s.store = shifted
	job, ids := f.submit(t, 3, func(sub *store.JobSubmission) {
		sub.Job.WorkerFailureCooldownSeconds = new(int((8 * time.Hour).Seconds()))
	})
	f.fail(t, ids[0], "w1")
	f.fail(t, ids[1], "w1")
	r := f.mustRow(t, job, "w1")
	if r.Cooldown != 4*time.Hour || !roughly(r.ExcludedUntil, time.Now().Add(4*time.Hour)) {
		t.Fatalf("first exclusion = %+v, want 4h (the maximum), not the 8h override", r)
	}
	task := mustTask(t, f.st, ids[1])
	if task.RetryAfter == nil || task.AvoidWorkerUntil == nil || !task.AvoidWorkerUntil.Equal(task.RetryAfter.Add(4*time.Hour)) {
		t.Fatalf("avoidance until %v, want retry_after %v + 4h", task.AvoidWorkerUntil, task.RetryAfter)
	}

	// The probe fails once the exclusion has ended.
	shifted.offset = 4*time.Hour + time.Minute
	f.fail(t, ids[2], "w1")
	if r := f.mustRow(t, job, "w1"); r.Cooldown != 4*time.Hour {
		t.Fatalf("after a failed probe: cooldown = %v, want it to stay 4h", r.Cooldown)
	}
}

// shiftedFailureClock moves the time RecordWorkerJobFailure is told by offset,
// so a test can record a failure after an exclusion has ended.
type shiftedFailureClock struct {
	store.Store

	offset time.Duration
}

func (s *shiftedFailureClock) RecordWorkerJobFailure(
	ctx context.Context, jobID, workerID string, workerFault bool, p store.ExclusionPolicy, now time.Time,
) (store.ExclusionUpdate, error) {
	return s.Store.RecordWorkerJobFailure(ctx, jobID, workerID, workerFault, p, now.Add(s.offset))
}

// manySteps returns a submission mutator adding n more ready steps of one
// ready 1-core task each to the job, with a template naming every step, so
// each task's assignment builds.
func manySteps(n int) func(*store.JobSubmission) {
	return func(sub *store.JobSubmission) {
		one := 1
		names := []string{sub.Steps[0].Name}
		for i := range n {
			step := store.Step{
				ID: uuid.NewString(), JobID: sub.Job.ID, Name: fmt.Sprintf("render-%d", i), Status: store.StepStatusReady,
			}
			names = append(names, step.Name)
			sub.Steps = append(sub.Steps, step)
			sub.Tasks = append(sub.Tasks, store.Task{
				ID: uuid.NewString(), JobID: sub.Job.ID, StepID: step.ID, Name: "t",
				Status: store.TaskStatusReady, Parameters: map[string]string{}, RequiredCores: &one,
			})
		}
		steps := make([]string, len(names))
		for i, name := range names {
			steps[i] = fmt.Sprintf(`{"name": %q, "script": {"actions": {"onRun": {"command": "render"}}}}`, name)
		}
		sub.Job.RawTemplate = `{"specificationVersion": "jobtemplate-2023-09", "name": "j", "steps": [` +
			strings.Join(steps, ", ") + `]}`
	}
}

func TestExclusion_StarvationAcrossStepPages(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, _ := f.submit(t, 1, atPriority(100, manySteps(firstReadyStepPage+5)))
	f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC())
	_, own := f.submit(t, 1, atPriority(0, nil))

	before := f.calls.snapshot()
	if got := f.lease(t, f.w1); !slices.Equal(got, own) {
		t.Fatalf("w1 leased %v, want %v behind %d steps of a job excluding it", got, own, firstReadyStepPage+6)
	}
	after := f.calls.snapshot()
	if s, k := after["ListReadySteps"]-before["ListReadySteps"], after["ListReadyTasksInStep"]-before["ListReadyTasksInStep"]; s != 1 || k != 1 {
		t.Fatalf("ListReadySteps called %d times and ListReadyTasksInStep %d, want 1 and 1", s, k)
	}
}

// avoid fails taskID's attempt on w1 and requeues it avoiding w1 until until,
// straight to the store.
func avoid(t *testing.T, st store.Store, taskID string, until time.Time) {
	t.Helper()
	a := storetest.Lease(t, st, store.LeaseRequest{TaskID: taskID, WorkerID: "w1"})
	now := time.Now().UTC()
	if _, _, _, err := st.RecordTaskFailure(t.Context(), a.ID, a.TaskID, nil, "", "boom", now); err != nil {
		t.Fatalf("RecordTaskFailure: %v", err)
	}
	if ok, err := st.RequeueTaskForRetry(t.Context(), a.TaskID, a.ID, now, until, now); err != nil || !ok {
		t.Fatalf("RequeueTaskForRetry = (%v, %v), want requeued", ok, err)
	}
}

func TestExclusion_AvoidanceStarvationWithinStep(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plain bool // the avoided step also holds one task w1 may take
	}{
		{name: "one plain task among avoided ones", plain: true},
		{name: "only avoided tasks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExclusionFixture(t, func(w *store.Worker) { w.CPUCount = 2 })
			n := 60
			if tc.plain {
				n++
			}
			_, ids := f.submit(t, n, atPriority(100, nil))
			until := time.Now().UTC().Add(10 * time.Minute)
			for _, id := range ids[:60] {
				avoid(t, f.st, id, until)
			}
			_, other := f.submit(t, 1, atPriority(0, nil))
			want := other
			if tc.plain {
				want = append([]string{ids[60]}, other...)
			}

			before := f.calls.snapshot()
			if got := f.lease(t, f.w1); !slices.Equal(got, want) {
				t.Fatalf("w1 leased %v, want %v", got, want)
			}
			after := f.calls.snapshot()
			wantPages := 1 // the other job's step only: the avoided step is not listed
			if tc.plain {
				wantPages = 2
			}
			if k := after["ListReadyTasksInStep"] - before["ListReadyTasksInStep"]; k != wantPages {
				t.Fatalf("ListReadyTasksInStep called %d times, want %d", k, wantPages)
			}
		})
	}
}

func TestExclusion_LimitZero(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.s.cfg.DefaultWorkerFailureLimit = 0
	f.s.cfg.DefaultMaxAttempts = 20
	job, ids := f.submit(t, 1, nil)
	for i := range 10 {
		f.fail(t, ids[0], "w1")
		if task := mustTask(t, f.st, ids[0]); task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
			t.Fatalf("retry %d carries avoidance (%q, %v), want none", i+1, task.AvoidWorkerID, task.AvoidWorkerUntil)
		}
	}
	if r := f.mustRow(t, job, "w1"); r.Failures != 10 || r.ExcludedUntil != nil {
		t.Fatalf("row = %+v, want ten failures and no exclusion", r)
	}
	if got := f.lease(t, f.w1); !slices.Equal(got, ids) {
		t.Fatalf("w1 leased %v, want %v", got, ids)
	}
}

func TestExclusion_NewExclusionObserved(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, ids := f.submit(t, 3, nil)
	var attempts []store.TaskAttempt
	for _, id := range ids {
		attempts = append(attempts, storetest.Running(t, f.st, store.LeaseRequest{TaskID: id, WorkerID: "w1"}))
	}

	f.report(t, attempts[0], "boom")
	if n, c := f.exclusionsLogged(), f.exclusionsCounted(); n != 0 || c != 0 {
		t.Fatalf("after one failure: %d logged, %v counted, want none", n, c)
	}
	f.report(t, attempts[1], "boom")
	if n, c := f.exclusionsLogged(), f.exclusionsCounted(); n != 1 || c != 1 {
		t.Fatalf("after the second failure: %d logged, %v counted, want 1 and 1", n, c)
	}
	logs := f.logs.String()
	for _, attr := range []string{"job_id=" + job, "worker_id=w1", "failures=2", "until="} {
		if !strings.Contains(logs, attr) {
			t.Errorf("exclusion log lacks %q:\n%s", attr, logs)
		}
	}
	f.report(t, attempts[2], "boom") // leased before the exclusion
	if n, c := f.exclusionsLogged(), f.exclusionsCounted(); n != 1 || c != 1 {
		t.Fatalf("after a late failure: %d logged, %v counted, want them to stay 1", n, c)
	}
}

func TestExclusion_UnschedulableReason(t *testing.T) {
	// seed submits one task, ready for a minute so it is past the sweep's
	// grace, and returns its fixture. A task stamped at submission can share
	// the sweep's instant where the wall clock is coarse (Windows), and the
	// sweep then leaves it alone as within grace.
	seed := func(t *testing.T) (*exclusionFixture, string, string) {
		t.Helper()
		f := newExclusionFixture(t, nil)
		f.s.cfg.UnschedulableGrace = time.Millisecond
		job, ids := f.submit(t, 1, nil)
		backdateTaskReady(t, f.st, ids[0], -time.Minute)
		return f, job, ids[0]
	}
	reason := func(t *testing.T, f *exclusionFixture, id string) string {
		t.Helper()
		f.s.sweepUnschedulable(t.Context())
		return mustTask(t, f.st, id).UnschedulableReason
	}

	t.Run("names the earliest probe", func(t *testing.T) {
		f, job, id := seed(t)
		now := time.Now().UTC()
		f.exclude(t, job, "w1", 3*time.Hour, now)
		f.exclude(t, job, "w2", time.Hour, now)
		next := *f.mustRow(t, job, "w2").ExcludedUntil
		want := fmt.Sprintf("every eligible worker is excluded after repeated failures (next probe %s UTC)", next.UTC().Format("15:04"))
		if got := reason(t, f, id); got != want {
			t.Fatalf("reason = %q, want %q", got, want)
		}
	})
	t.Run("clears once the rows are probing", func(t *testing.T) {
		f, job, id := seed(t)
		at := time.Now().UTC().Add(-10*time.Minute + 1500*time.Millisecond)
		f.exclude(t, job, "w1", 10*time.Minute, at)
		f.exclude(t, job, "w2", 10*time.Minute, at)
		if got := reason(t, f, id); !strings.HasPrefix(got, "every eligible worker is excluded") {
			t.Fatalf("reason while excluded = %q, want the exclusion reason", got)
		}
		time.Sleep(time.Until(at.Add(10*time.Minute + 50*time.Millisecond)))
		if got := reason(t, f, id); got != "" {
			t.Fatalf("reason once probing = %q, want none", got)
		}
	})
}

// TestJobExclusions_UsesTheSweepsNow: an exclusion is current until the
// instant the sweep evaluates at, not the wall clock.
func TestJobExclusions_UsesTheSweepsNow(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, _ := f.submit(t, 1, nil)
	at := time.Now().UTC().Add(-time.Hour)
	f.exclude(t, job, "w1", 10*time.Minute, at)
	for _, tc := range []struct {
		now  time.Time
		want int
	}{{at.Add(5 * time.Minute), 1}, {at.Add(11 * time.Minute), 0}} {
		got, err := f.s.jobExclusions(t.Context(), job, tc.now)
		if err != nil || len(got) != tc.want {
			t.Errorf("jobExclusions(now %v) = (%v, %v), want %d", tc.now, got, err, tc.want)
		}
	}
}

// TestCountWorkerJobFailure_DeletedJobIsQuiet: a failure report for a job
// deleted meanwhile has nothing to count. That is expected, not a fault, so
// it logs no warning.
func TestCountWorkerJobFailure_DeletedJobIsQuiet(t *testing.T) {
	f := newExclusionFixture(t, nil)
	_, ids := f.submit(t, 1, nil)
	_, j, policy, err := f.s.failurePolicy(t.Context(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.DeleteJob(t.Context(), j.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if err := f.s.countWorkerJobFailure(t.Context(), j, "w1", false, false, policy, "boom"); err != nil {
		t.Fatalf("countWorkerJobFailure = %v, want nil", err)
	}
	if logs := f.logs.String(); strings.Contains(logs, "level=WARN") {
		t.Fatalf("a deleted job logged a warning: %s", logs)
	}
}
