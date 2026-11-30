// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for failures a worker reports as its own fault: they use up no task
// or job attempt, count toward the worker's exclusion from the job, and are
// charged to the job once two distinct workers have reported one.

import (
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// reportFault hands handleTaskFailed a worker-fault report of attempt a.
func (f *exclusionFixture) reportFault(t *testing.T, a store.TaskAttempt, message string) {
	t.Helper()
	exit := 1
	now := time.Now().UTC()
	m := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, TaskID: a.TaskID, AttemptID: a.ID,
		Status: "failed", ExitCode: &exit, Message: message, Fault: protocol.FaultWorker, At: now,
	}
	if err := f.s.handleTaskFailed(t.Context(), a, m, now); err != nil {
		t.Fatalf("handleTaskFailed(%s): %v", a.TaskID, err)
	}
}

// faultOn leases taskID to workerID, starts it and reports a worker fault.
func (f *exclusionFixture) faultOn(t *testing.T, taskID, workerID string) store.TaskAttempt {
	t.Helper()
	a := storetest.Running(t, f.st, store.LeaseRequest{TaskID: taskID, WorkerID: workerID})
	f.reportFault(t, a, "tool missing")
	return a
}

// addWorker registers another online worker in f1.
func (f *exclusionFixture) addWorker(t *testing.T, id string) {
	t.Helper()
	now := time.Now().UTC()
	if _, _, err := f.st.RegisterWorker(t.Context(), store.Worker{
		ID: id, FarmID: "f1", Hostname: "h-" + id, Status: store.WorkerStatusOnline,
		CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerFault_IsFree(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.s.cfg.DefaultMaxAttempts = 1
	f.s.cfg.DefaultFailureLimit = 1
	job, ids := f.submit(t, 1, nil)

	for range 3 {
		f.faultOn(t, ids[0], "w1")
		task := mustTask(t, f.st, ids[0])
		if task.Status != store.TaskStatusReady || task.FailedAttempts != 0 {
			t.Fatalf("task = %s with %d failed attempts, want ready with none", task.Status, task.FailedAttempts)
		}
		if task.RetryAfter != nil {
			t.Fatalf("retry_after = %v, want none", task.RetryAfter)
		}
	}
	j, err := f.st.GetJob(t.Context(), job)
	if err != nil || j.FailedAttempts != 0 || j.Status == store.JobStatusPaused {
		t.Fatalf("job = %s with %d failed attempts (%v), want not parked and none", j.Status, j.FailedAttempts, err)
	}
	if r := f.mustRow(t, job, "w1"); r.Failures != 3 || r.WorkerFaults != 3 || r.ExcludedUntil == nil {
		t.Fatalf("row = %+v, want three worker faults and the worker excluded", r)
	}
}

func TestWorkerFault_SecondWorkerReclassifies(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.s.cfg.DefaultMaxAttempts = 5
	job, ids := f.submit(t, 1, nil)

	f.faultOn(t, ids[0], "w1")
	if task := mustTask(t, f.st, ids[0]); task.FailedAttempts != 0 {
		t.Fatalf("the first worker's fault charged the task: %d", task.FailedAttempts)
	}
	a := f.faultOn(t, ids[0], "w2")

	task := mustTask(t, f.st, ids[0])
	if task.FailedAttempts != 1 {
		t.Fatalf("failed_attempts = %d, want the second worker's fault charged", task.FailedAttempts)
	}
	got, err := f.st.GetTaskAttempt(t.Context(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "tool missing (reported by 2 workers, counted against the job)"; got.Message != want {
		t.Fatalf("attempt message = %q, want %q", got.Message, want)
	}
	if j, err := f.st.GetJob(t.Context(), job); err != nil || j.FailedAttempts != 1 {
		t.Fatalf("job failed_attempts = %d (%v), want 1", j.FailedAttempts, err)
	}
	if r := f.mustRow(t, job, "w2"); r.Failures != 1 || r.WorkerFaults != 1 {
		t.Fatalf("w2 row = %+v, want its failure counted as a worker fault", r)
	}
}

func TestWorkerFault_TypoJobEnds(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.addWorker(t, "w3")
	f.s.cfg.DefaultMaxAttempts = 3
	_, ids := f.submit(t, 1, nil)

	for _, w := range []string{"w1", "w2", "w3", "w1"} {
		f.faultOn(t, ids[0], w)
	}
	task := mustTask(t, f.st, ids[0])
	if task.Status != store.TaskStatusFailed || task.FailedAttempts != 3 {
		t.Fatalf("task = %s with %d failed attempts, want failed after 3 charged faults", task.Status, task.FailedAttempts)
	}
	if !strings.Contains(task.FailureReason, "counted against the job") {
		t.Fatalf("failure reason = %q, want the job-wide suffix", task.FailureReason)
	}
	for _, id := range []string{"w1", "w2", "w3"} {
		w, err := f.st.GetWorker(t.Context(), id)
		if err != nil || w.Disabled {
			t.Fatalf("worker %s = (%+v, %v), want it left enabled: the job is at fault", id, w, err)
		}
	}
}

func TestWorkerFault_RedeliveryCountsOnce(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, ids := f.submit(t, 1, nil)
	a := f.faultOn(t, ids[0], "w1")
	f.reportFault(t, a, "tool missing") // redelivered

	if r := f.mustRow(t, job, "w1"); r.Failures != 1 || r.WorkerFaults != 1 {
		t.Fatalf("row = %+v, want the duplicated report counted once", r)
	}
	if task := mustTask(t, f.st, ids[0]); task.Status != store.TaskStatusReady || task.FailedAttempts != 0 {
		t.Fatalf("task = %s with %d failed attempts, want ready with none", task.Status, task.FailedAttempts)
	}
}

func TestWorkerFault_ReclassifiedFaultsStillExclude(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.s.cfg.DefaultMaxAttempts = 9
	job, ids := f.submit(t, 2, nil)
	f.faultOn(t, ids[0], "w1")
	f.faultOn(t, ids[1], "w2") // reclassified: w2's row records a worker fault
	f.faultOn(t, ids[0], "w2") // second failure excludes w2 from the job
	if r := f.mustRow(t, job, "w2"); r.ExcludedUntil == nil || r.WorkerFaults != 2 {
		t.Fatalf("w2 row = %+v, want excluded with two worker faults", r)
	}
}

// TestWorkerFault_ExcludedBeforeTheTaskIsReady pins that the fault reaching
// the exclusion limit leaves the task ready only with the exclusion already
// recorded: the faulting worker's next lease does not take it, and another
// worker's does.
func TestWorkerFault_ExcludedBeforeTheTaskIsReady(t *testing.T) {
	f := newExclusionFixture(t, nil)
	job, ids := f.submit(t, 1, nil)

	f.faultOn(t, ids[0], "w1")
	if got := f.lease(t, f.w1); len(got) != 1 {
		t.Fatalf("w1 below the limit leased %v, want the task", got)
	}
	// That lease is the next attempt; w1 faults on it too and reaches the limit.
	a, err := f.st.LatestTaskAttempt(t.Context(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	storetest.Start(t, f.st, a)
	f.reportFault(t, a, "tool missing")

	if r := f.mustRow(t, job, "w1"); r.ExcludedUntil == nil {
		t.Fatalf("w1 row = %+v, want it excluded", r)
	}
	if got := f.lease(t, f.w1); len(got) != 0 {
		t.Fatalf("w1 at the limit leased %v, want none", got)
	}
	if got := f.lease(t, f.w2); !sameIDs(got, ids) {
		t.Fatalf("w2 leased %v, want %v", got, ids)
	}
	if n := f.exclusionsLogged(); n != 1 {
		t.Fatalf("exclusion log lines = %d, want 1", n)
	}
}
