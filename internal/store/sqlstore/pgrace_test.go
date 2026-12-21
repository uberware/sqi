// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/postgres"
	"github.com/uberware/sqi/internal/store/sqlstore"
	"github.com/uberware/sqi/internal/store/storetest"
)

// world is one farm, queue, pending job, ready step and n ready tasks, with
// the named workers registered online.
type world struct {
	FarmID, QueueID, JobID, StepID string
	Tasks, Workers                 []string
}

func seedWorld(t *testing.T, st store.Store, nTasks int, workers ...string) world {
	t.Helper()
	farmID, queueID := seedFarmQueueRace(t, st)
	w := world{FarmID: farmID, QueueID: queueID, JobID: "job-" + uuid.NewString()[:8], StepID: "step-" + uuid.NewString()[:8]}
	seed := storetest.NewJob(w.JobID, farmID, queueID).Step(w.StepID, store.StepStatusReady)
	for i := range nTasks {
		id := fmt.Sprintf("%s-t%d", w.JobID, i)
		seed.Task(id, w.StepID, store.TaskStatusReady)
		w.Tasks = append(w.Tasks, id)
	}
	seed.Submit(t, st)
	registerOnline(t, st, farmID, workers...)
	w.Workers = append(w.Workers, workers...)
	return w
}

// seedFarmQueueRace creates one farm and one queue in it, with unique names.
func seedFarmQueueRace(t *testing.T, st store.Store) (farmID, queueID string) {
	t.Helper()
	ctx := t.Context()
	farm, err := st.CreateFarm(ctx, store.Farm{ID: "farm-" + uuid.NewString()[:8], Name: "f-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	queue, err := st.CreateQueue(ctx, store.Queue{ID: "queue-" + uuid.NewString()[:8], FarmID: farm.ID, Name: "q"})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	return farm.ID, queue.ID
}

// registerOnline registers each named worker in the farm, online with a fresh
// heartbeat.
func registerOnline(t *testing.T, st store.Store, farmID string, ids ...string) {
	t.Helper()
	now := time.Now().UTC()
	for _, id := range ids {
		if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
			ID: id, FarmID: farmID, Hostname: id, Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
		}); err != nil {
			t.Fatalf("RegisterWorker %s: %v", id, err)
		}
	}
}

func leaseReq(taskID, workerID string) store.LeaseRequest {
	return store.LeaseRequest{TaskID: taskID, WorkerID: workerID, AttemptID: uuid.NewString(), Now: time.Now().UTC()}
}

// assertPausedAt fails unless the pause fired at a statement containing want.
func assertPausedAt(t *testing.T, p *pause, want string) {
	t.Helper()
	if got := p.matched(); !strings.Contains(got, want) {
		t.Fatalf("paused at %q, want the statement %q", got, want)
	}
}

// TestPGRace_CancelReportsALeaseThatRaced: a lease that lands while a job
// cancel is between reading the tasks it will report and canceling them must
// either be refused or be reported, so its worker is told to stop.
func TestPGRace_CancelReportsALeaseThatRaced(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	var reported []store.Task
	var lease store.LeaseResult
	p.atStatement(sqlstore.SQLCancelJobTasks)
	cerr, lerr, waited := interleave(t, p,
		func() (err error) {
			reported, err = st.CancelJobExecution(t.Context(), w.JobID, "user", time.Now())
			return
		},
		func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w1")); return })
	assertPausedAt(t, p, sqlstore.SQLCancelJobTasks)
	if cerr != nil || lerr != nil {
		t.Fatalf("cancel err %v, lease err %v", cerr, lerr)
	}
	if !waited {
		t.Errorf("the lease did not wait for the cancel's job-row lock")
	}
	if lease.Outcome == store.LeaseLeased && !slices.ContainsFunc(reported, func(x store.Task) bool { return x.ID == w.Tasks[0] }) {
		t.Fatalf("the lease landed, the cancel canceled it, and the cancel did not report it: worker w1 is never told to stop")
	}
	if got := mustTask(t, st, w.Tasks[0]); got.Status != store.TaskStatusCanceled {
		t.Fatalf("task status = %s, want canceled", got.Status)
	}
}

// TestPGRace_OfflineReclaimsEveryTaskALeaseCommitted races a lease against
// the heartbeat sweep taking its worker offline, in both orders. The worker
// row's shared lock serializes the two: an offline transition never commits
// while a lease to its worker is in flight, so it reclaims every task assigned
// to the worker when it commits. A lease that waits for the transition then
// lands on the offline worker: the lease refuses only a disabled worker (see
// "Known gaps" in docs/architecture.md).
func TestPGRace_OfflineReclaimsEveryTaskALeaseCommitted(t *testing.T) {
	t.Run("lease first", func(t *testing.T) {
		st, p := pgRace(t)
		w := seedWorld(t, st, 1, "w1")
		p.atStatement(sqlstore.SQLNextAttemptNumber) // the lease has moved the task, not committed
		lerr, oerr, waited := interleave(t, p,
			func() error { _, err := st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w1")); return err },
			func() error {
				_, _, err := st.OfflineStaleWorker(t.Context(), "w1", time.Now().Add(time.Hour), time.Now())
				return err
			})
		assertPausedAt(t, p, sqlstore.SQLNextAttemptNumber)
		if lerr != nil || oerr != nil {
			t.Fatalf("lease err %v, offline err %v", lerr, oerr)
		}
		if !waited {
			t.Errorf("the offline sweep did not wait for the lease's worker-row lock")
		}
		assertNoTaskWithOfflineWorker(t, st, w)
	})
	t.Run("offline first", func(t *testing.T) {
		st, p := pgRace(t)
		w := seedWorld(t, st, 2, "w1")
		storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1")) // in flight before the sweep
		p.atStatement(sqlstore.SQLWorkerInFlightJobIDs)    // the worker is marked offline, not committed
		var (
			reclaimed []store.Task
			lease     store.LeaseResult
		)
		oerr, lerr, waited := interleave(t, p,
			func() (err error) {
				reclaimed, _, err = st.OfflineStaleWorker(t.Context(), "w1", time.Now().Add(time.Hour), time.Now())
				return
			},
			func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[1], "w1")); return })
		assertPausedAt(t, p, sqlstore.SQLWorkerInFlightJobIDs)
		if lerr != nil || oerr != nil {
			t.Fatalf("lease err %v, offline err %v", lerr, oerr)
		}
		if !waited {
			t.Errorf("the lease did not wait for the offline sweep's worker-row lock")
		}
		if len(reclaimed) != 1 || reclaimed[0].ID != w.Tasks[0] {
			t.Fatalf("offline reclaimed %+v, want exactly task %s, the one assigned to w1 when it committed", reclaimed, w.Tasks[0])
		}
		if got := mustTask(t, st, w.Tasks[0]); got.Status != store.TaskStatusReady {
			t.Fatalf("reclaimed task status = %s, want ready", got.Status)
		}
		if lease.Outcome != store.LeaseLeased {
			t.Fatalf("lease outcome = %s, want leased: an offline worker is not refused", lease.Outcome)
		}
		if got := mustTask(t, st, w.Tasks[1]); got.Status != store.TaskStatusAssigned || got.AssignedWorkerID != "w1" {
			t.Fatalf("leased task = %s on %q, want assigned on w1", got.Status, got.AssignedWorkerID)
		}
	})
}

// TestPGRace_LateReportCannotEndATaskReLeasedMeanwhile: a superseded
// attempt's terminal report, held between its latest-attempt check and its
// task write, must not end the task under the attempt a concurrent lease
// creates.
func TestPGRace_LateReportCannotEndATaskReLeasedMeanwhile(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1", "w2")
	a1 := storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1"))
	if _, err := st.ReclaimStaleAssignedTasks(t.Context(), time.Now().Add(time.Hour), nil); err != nil {
		t.Fatalf("reap: %v", err) // a1 closed failed, task ready
	}
	p.atStatement(sqlstore.SQLSelectTaskStatus)
	var res store.CompletionResult
	var lease store.LeaseResult
	cerr, lerr, waited := interleave(t, p,
		func() (err error) {
			res, err = st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{
				AttemptID: a1.ID, TaskID: w.Tasks[0], TaskStatus: store.TaskStatusSucceeded,
				AttemptStatus: store.AttemptStatusSucceeded, EndedAt: time.Now(),
			})
			return
		},
		func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w2")); return })
	assertPausedAt(t, p, sqlstore.SQLSelectTaskStatus)
	if cerr != nil || lerr != nil {
		t.Fatalf("completion err %v, lease err %v", cerr, lerr)
	}
	if !waited {
		t.Errorf("the lease did not wait for the report's job-row lock")
	}
	task := mustTask(t, st, w.Tasks[0])
	if lease.Outcome == store.LeaseLeased && task.Status != store.TaskStatusAssigned {
		t.Fatalf("task re-leased to w2 but ended %s by w1's superseded report (completion %+v)", task.Status, res)
	}
	if v := storetest.ClaimViolations(t, st); len(v) != 0 {
		t.Fatalf("I3 violated: %v", v)
	}
}

// TestPGRace_LeaseEnforcesTheCapUnderTheLock: a queue cap lowered between the
// lease's scope read and its queue lock is the cap the lease enforces.
func TestPGRace_LeaseEnforcesTheCapUnderTheLock(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 2, "w1")
	q, err := st.GetQueue(t.Context(), w.QueueID)
	if err != nil {
		t.Fatal(err)
	}
	q.MaxConcurrentTasks = 5
	if _, err := st.UpdateQueue(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1")) // one active task in the queue
	p.atAnchor("queues", w.QueueID)                    // after the scope read (cap 5), before the lock
	var lease store.LeaseResult
	lerr, uerr, _ := interleave(t, p,
		func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[1], "w1")); return },
		func() error {
			q.MaxConcurrentTasks = 1
			_, err := st.UpdateQueue(t.Context(), q)
			return err
		})
	if got, want := p.matched(), "anchor queues/"+w.QueueID; got != want {
		t.Fatalf("paused at %q, want %q", got, want)
	}
	if lerr != nil || uerr != nil {
		t.Fatalf("lease err %v, queue update err %v", lerr, uerr)
	}
	if lease.Outcome != store.LeaseQueueFull {
		t.Fatalf("lease outcome = %s, want QueueFull under the cap of 1 set before the lease locked the queue", lease.Outcome)
	}
}

// TestPGRace_LeaseRefusesAJobMovedBeforeItsLock: a job moved to another queue
// between the lease's scope read and its job lock must not be leased against
// the old queue. The move here is from an uncapped queue to one whose cap is
// already full, so a lease that kept the queue it read first would anchor and
// count nothing and land past the new queue's cap.
func TestPGRace_LeaseRefusesAJobMovedBeforeItsLock(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	full, err := st.CreateQueue(t.Context(), store.Queue{
		ID: "queue-" + uuid.NewString()[:8], FarmID: w.FarmID, Name: "full", MaxConcurrentTasks: 1,
	})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	other := "job-" + uuid.NewString()[:8]
	storetest.NewJob(other, w.FarmID, full.ID).Step(other+"-s", store.StepStatusReady).
		Task(other+"-t0", other+"-s", store.TaskStatusReady).Submit(t, st)
	storetest.Lease(t, st, leaseReq(other+"-t0", "w1")) // the full queue's one slot
	job, err := st.GetJob(t.Context(), w.JobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	p.atAnchor("jobs", w.JobID) // after the scope read (the old queue), before the job lock
	var lease store.LeaseResult
	lerr, merr, _ := interleave(t, p,
		func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w1")); return },
		func() error {
			job.QueueID = full.ID
			_, err := st.UpdateJob(t.Context(), job)
			return err
		})
	if got, want := p.matched(), "anchor jobs/"+w.JobID; got != want {
		t.Fatalf("paused at %q, want %q", got, want)
	}
	if lerr != nil || merr != nil {
		t.Fatalf("lease err %v, move err %v", lerr, merr)
	}
	if lease.Outcome == store.LeaseLeased {
		t.Fatalf("lease landed in queue %s past its cap of 1: it was decided against the queue read before the job moved", full.ID)
	}
	if got := mustTask(t, st, w.Tasks[0]); got.Status != store.TaskStatusReady {
		t.Fatalf("task status = %s, want ready (the refused lease writes nothing)", got.Status)
	}
}

// TestPGRace_LeaseRefusesAWorkerDisabledBeforeItsLock: a worker disabled after
// the lease's scope read but before it locks the worker row is refused. The
// disabled check is part of the guarded task write, which runs under that
// lock, so it sees the committed disable rather than the row as it was.
func TestPGRace_LeaseRefusesAWorkerDisabledBeforeItsLock(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	p.atAnchor("workers", "w1") // after the scope read, before the worker lock
	var lease store.LeaseResult
	lerr, derr, _ := interleave(t, p,
		func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w1")); return },
		func() error {
			_, err := st.SetWorkerDisabled(t.Context(), "w1", true, "")
			return err
		})
	if got, want := p.matched(), "anchor workers/w1"; got != want {
		t.Fatalf("paused at %q, want %q", got, want)
	}
	if lerr != nil || derr != nil {
		t.Fatalf("lease err %v, disable err %v", lerr, derr)
	}
	if lease.Outcome != store.LeaseLost {
		t.Fatalf("lease outcome = %s, want lost: a worker disabled before the lock was leased to", lease.Outcome)
	}
	if got := mustTask(t, st, w.Tasks[0]); got.Status != store.TaskStatusReady {
		t.Fatalf("task status = %s, want ready (the refused lease writes nothing)", got.Status)
	}
}

// TestPGRace_LeaseRequiringOnlineRefusesAWorkerGoneBeforeItsLock: a lease that
// requires its worker online (the scheduler read it online) is refused when
// the worker is taken offline, or taken offline and deleted, after the
// lease's scope read but before it locks the worker row. The online check is
// part of the guarded task write, which runs under that lock.
func TestPGRace_LeaseRequiringOnlineRefusesAWorkerGoneBeforeItsLock(t *testing.T) {
	tests := []struct {
		name string
		gone func(ctx context.Context, st store.Store) error
	}{
		{"offline", func(ctx context.Context, st store.Store) error {
			_, _, err := st.OfflineWorker(ctx, "w1", "", time.Now().UTC())
			return err
		}},
		{"offline and deleted", func(ctx context.Context, st store.Store) error {
			if _, _, err := st.OfflineWorker(ctx, "w1", "", time.Now().UTC()); err != nil {
				return err
			}
			return st.DeleteWorkerIfRemovable(ctx, "w1")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, p := pgRace(t)
			w := seedWorld(t, st, 1, "w1")
			p.atAnchor("workers", "w1") // after the scope read, before the worker lock
			req := leaseReq(w.Tasks[0], "w1")
			req.RequireOnline = true
			var lease store.LeaseResult
			lerr, gerr, _ := interleave(t, p,
				func() (err error) { lease, err = st.LeaseTask(t.Context(), req); return },
				func() error { return tc.gone(t.Context(), st) })
			if got, want := p.matched(), "anchor workers/w1"; got != want {
				t.Fatalf("paused at %q, want %q", got, want)
			}
			if lerr != nil || gerr != nil {
				t.Fatalf("lease err %v, %s err %v", lerr, tc.name, gerr)
			}
			if lease.Outcome != store.LeaseLost {
				t.Fatalf("lease outcome = %s, want lost: a worker gone before the lock was leased to", lease.Outcome)
			}
			if got := mustTask(t, st, w.Tasks[0]); got.Status != store.TaskStatusReady {
				t.Fatalf("task status = %s, want ready (the refused lease writes nothing)", got.Status)
			}
		})
	}
}

// TestPGRace_NoDemotionUnderALease: the stall sweep must not demote a
// running job while a lease of one of its tasks is in flight.
func TestPGRace_NoDemotionUnderALease(t *testing.T) {
	st, p := pgRace(t)
	farm, queue := seedFarmQueueRace(t, st)
	storetest.NewJob("job-g8", farm, queue).As(store.JobStatusRunning).
		Step("step-g8", store.StepStatusReady).
		Task("job-g8-done", "step-g8", store.TaskStatusSucceeded).
		Task("job-g8-next", "step-g8", store.TaskStatusReady).
		Submit(t, st)
	registerOnline(t, st, farm, "w1")
	p.atStatement(sqlstore.SQLNextAttemptNumber) // the lease has moved the task, not committed
	var demoted []string
	lerr, derr, waited := interleave(t, p,
		func() error { _, err := st.LeaseTask(t.Context(), leaseReq("job-g8-next", "w1")); return err },
		func() (err error) { demoted, err = st.DemoteStalledJobs(t.Context(), time.Now()); return })
	assertPausedAt(t, p, sqlstore.SQLNextAttemptNumber)
	if lerr != nil || derr != nil {
		t.Fatalf("lease err %v, demote err %v", lerr, derr)
	}
	if !waited {
		t.Errorf("the sweep did not wait for the lease's job-row lock")
	}
	job, err := st.GetJob(t.Context(), "job-g8")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != store.JobStatusRunning || len(demoted) != 0 {
		t.Fatalf("job %s demoted to %s (sweep returned %v) while its lease was in flight", job.ID, job.Status, demoted)
	}
}

// TestPGRace_ReaperAndCompletionDoNotDeadlock: the reaper writes a task
// then its attempt; a completion writes the attempt then the task. Without the
// reaper taking the job row first they deadlock, and PostgreSQL aborts one,
// which the store then retries. With it, neither waits on the other's row.
func TestPGRace_ReaperAndCompletionDoNotDeadlock(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	a1 := storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1"))
	p.atStatement(sqlstore.SQLIsLatestAttempt) // the completion has closed a1, holds its row
	before := st.TxRetries()
	cerr, rerr, _ := interleave(t, p,
		func() error {
			_, err := st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{
				AttemptID: a1.ID, TaskID: w.Tasks[0], TaskStatus: store.TaskStatusSucceeded,
				AttemptStatus: store.AttemptStatusSucceeded, EndedAt: time.Now(),
			})
			return err
		},
		func() error {
			_, err := st.ReclaimStaleAssignedTasks(t.Context(), time.Now().Add(time.Hour), nil)
			return err
		})
	assertPausedAt(t, p, sqlstore.SQLIsLatestAttempt)
	if cerr != nil || rerr != nil {
		t.Fatalf("completion err %v, reap err %v", cerr, rerr)
	}
	if n := st.TxRetries() - before; n != 0 {
		t.Fatalf("%d transaction retries: the reaper and the completion deadlocked", n)
	}
	if got := mustTask(t, st, w.Tasks[0]); got.Status != store.TaskStatusSucceeded {
		t.Fatalf("task = %s, want succeeded: the reaper must skip a task its worker completed", got.Status)
	}
}

// TestPGRace_AReportedTaskIsNeverReaped hammers the reaper against running
// reports: a task its worker reported running is never returned to ready.
func TestPGRace_AReportedTaskIsNeverReaped(t *testing.T) {
	st := storetest.Postgres(t)
	for i := range 50 {
		w := seedWorld(t, st, 1, fmt.Sprintf("w%d", i))
		a := storetest.Lease(t, st, leaseReq(w.Tasks[0], w.Workers[0]))
		var started bool
		var startErr error
		var reaped []store.Task
		var reapErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			started, startErr = st.StartTaskAttempt(t.Context(), a.ID, w.Tasks[0], "sess", time.Now())
		})
		wg.Go(func() {
			reaped, reapErr = st.ReclaimStaleAssignedTasks(t.Context(), time.Now().Add(time.Hour), nil)
		})
		wg.Wait()
		if startErr != nil {
			t.Fatalf("iteration %d: the start failed, so the iteration checked nothing: %v", i, startErr)
		}
		if reapErr != nil {
			t.Fatalf("iteration %d: the reaper failed, so the test checked nothing: %v", i, reapErr)
		}
		if started && slices.ContainsFunc(reaped, func(x store.Task) bool { return x.ID == w.Tasks[0] }) {
			t.Fatalf("iteration %d: the task was reported running and also reaped", i)
		}
	}
}

// TestPGRace_ReaperReturnsExactlyWhatItReset: under concurrent completions,
// every task the reaper returns is one it reset (ready, its attempt failed),
// and none it returns was completed.
func TestPGRace_ReaperReturnsExactlyWhatItReset(t *testing.T) {
	st := storetest.Postgres(t)
	w := seedWorld(t, st, 20, "w1")
	attempts := map[string]store.TaskAttempt{}
	for _, id := range w.Tasks {
		attempts[id] = storetest.Lease(t, st, leaseReq(id, "w1"))
	}
	var reaped []store.Task
	var reapErr error
	var wg sync.WaitGroup
	for i, id := range w.Tasks {
		if i%2 == 0 {
			continue
		}
		wg.Go(func() {
			_, _ = st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{ //nolint:errcheck // outcome checked below
				AttemptID: attempts[id].ID, TaskID: id, TaskStatus: store.TaskStatusSucceeded,
				AttemptStatus: store.AttemptStatusSucceeded, EndedAt: time.Now(),
			})
		})
	}
	wg.Go(func() {
		reaped, reapErr = st.ReclaimStaleAssignedTasks(t.Context(), time.Now().Add(time.Hour), nil)
	})
	wg.Wait()
	if reapErr != nil {
		t.Fatalf("the reaper failed, so the test checked nothing: %v", reapErr)
	}
	// The even-numbered tasks are never completed, so the reaper must return
	// at least those; an empty result would pass the loop below vacuously.
	if len(reaped) < len(w.Tasks)/2 {
		t.Fatalf("the reaper returned %d tasks, want at least %d (the ones nobody completed)", len(reaped), len(w.Tasks)/2)
	}
	for _, r := range reaped {
		if got := mustTask(t, st, r.ID); got.Status != store.TaskStatusReady {
			t.Errorf("reaper returned %s, which is %s now; it returned a task it did not reset", r.ID, got.Status)
		}
		at, err := st.GetTaskAttempt(t.Context(), attempts[r.ID].ID)
		if err != nil {
			t.Fatalf("GetTaskAttempt for %s: %v", r.ID, err)
		}
		if at.Status != store.AttemptStatusFailed {
			t.Errorf("reaper returned %s, but its attempt is %s, not failed: the task was reset without failing its attempt", r.ID, at.Status)
		}
	}
}

// TestPGRace_FinalizeJobReportsTheStatusUnderTheLock: a FinalizeJob that waits
// for another finalize of the same job reports the job's status as the other
// left it (already terminal), not as it read it before waiting.
func TestPGRace_FinalizeJobReportsTheStatusUnderTheLock(t *testing.T) {
	st, p := pgRace(t)
	farm, queue := seedFarmQueueRace(t, st)
	storetest.NewJob("job-fin", farm, queue).As(store.JobStatusRunning).
		Step("step-fin", store.StepStatusCompleted).
		Task("job-fin-t", "step-fin", store.TaskStatusSucceeded).
		Submit(t, st)
	p.atStatement(sqlstore.SQLFinalizeJob)
	var status store.JobStatus
	var finalized bool
	pausedErr, competitorErr, waited := interleave(t, p,
		func() error { _, _, err := st.FinalizeJob(t.Context(), "job-fin", time.Now()); return err },
		func() (err error) {
			status, finalized, err = st.FinalizeJob(t.Context(), "job-fin", time.Now())
			return
		})
	assertPausedAt(t, p, sqlstore.SQLFinalizeJob)
	if pausedErr != nil || competitorErr != nil {
		t.Fatalf("finalize errors: paused %v, competitor %v", pausedErr, competitorErr)
	}
	if !waited {
		t.Error("the second finalize did not wait for the first's job-row lock")
	}
	if finalized || status != store.JobStatusCompleted {
		t.Fatalf("second FinalizeJob = (%s, %v), want (completed, false): it must report the status it found under the lock", status, finalized)
	}
}

func mustTask(t *testing.T, st store.Store, id string) store.Task {
	t.Helper()
	task, err := st.GetTask(t.Context(), id)
	if err != nil {
		t.Fatalf("GetTask %s: %v", id, err)
	}
	return task
}

// assertNoTaskWithOfflineWorker fails if any task is assigned or running on a
// worker whose row says offline.
func assertNoTaskWithOfflineWorker(t *testing.T, st store.Store, w world) {
	t.Helper()
	for _, id := range w.Tasks {
		task := mustTask(t, st, id)
		if task.Status != store.TaskStatusAssigned && task.Status != store.TaskStatusRunning {
			continue
		}
		wk, err := st.GetWorker(t.Context(), task.AssignedWorkerID)
		if err != nil {
			t.Fatalf("GetWorker: %v", err)
		}
		if wk.Status == store.WorkerStatusOffline {
			t.Fatalf("task %s is %s on worker %s, which is offline", id, task.Status, wk.ID)
		}
	}
}

// TestPGRace_RetentionSparesAJobRetriedMeanwhile: a job revived between the
// retention sweep's candidate read and its lock is not purged.
func TestPGRace_RetentionSparesAJobRetriedMeanwhile(t *testing.T) {
	st, p := pgRace(t)
	farm, queue := seedFarmQueueRace(t, st)
	storetest.NewJob("job-g6", farm, queue).As(store.JobStatusCanceled).
		Step("step-g6", store.StepStatusCanceled).
		Task("job-g6-t", "step-g6", store.TaskStatusCanceled).
		Submit(t, st)
	p.atAnchor("jobs", "job-g6")
	var deleted []store.DeletedJob
	var revived []store.Task
	sweepErr, retryErr, waited := interleave(t, p,
		func() (err error) {
			deleted, err = st.DeleteTerminalJobsBefore(t.Context(), time.Now().Add(time.Hour), true)
			return
		},
		func() (err error) { revived, err = st.RetryTasks(t.Context(), "job-g6", nil, time.Now()); return })
	assertPausedAt(t, p, "anchor jobs/job-g6")
	if sweepErr != nil || retryErr != nil {
		t.Fatalf("errors: sweep %v, retry %v", sweepErr, retryErr)
	}
	if waited {
		t.Fatal("the retry waited: the sweep held the job before its anchor, so nothing raced it")
	}
	if len(revived) != 1 {
		t.Fatalf("the retry revived %d tasks, want 1: the race did not happen", len(revived))
	}
	if len(deleted) != 0 {
		t.Fatalf("retention purged %v, a job retried before the sweep locked it", deleted)
	}
	job, err := st.GetJob(t.Context(), "job-g6")
	if err != nil {
		t.Fatalf("job gone: %v", err)
	}
	if job.Status == store.JobStatusCanceled {
		t.Fatalf("job status = %s, want it revived by the retry", job.Status)
	}
	if got := mustTask(t, st, "job-g6-t").Status; got == store.TaskStatusCanceled {
		t.Fatalf("task status = %s, want it revived by the retry", got)
	}
}

// TestPGRace_DeleteJobHoldsOffALogThatRaced: a log line appended while a
// delete is mid-cascade (its logs cleared, its attempts not yet) waits for the
// delete, which locked the job's logged tasks, and then fails on its foreign
// key. The delete commits on its first run: no log row landed mid-cascade, so
// the cascade's retry backstop is not needed.
func TestPGRace_DeleteJobHoldsOffALogThatRaced(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	a := storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1"))
	p.atStatement(sqlstore.SQLDeleteJobAttempts) // logs cleared, attempts not yet
	before := st.TxRetries()
	derr, lerr, waited := interleave(t, p,
		func() error { return st.DeleteJob(t.Context(), w.JobID) },
		func() error { return appendLateLog(t, st, w.Tasks[0], a.ID) })
	assertPausedAt(t, p, sqlstore.SQLDeleteJobAttempts)
	if derr != nil {
		t.Fatalf("DeleteJob failed on a log line that raced it: %v", derr)
	}
	assertLogHeldOff(t, st, before, waited, lerr, a.ID)
	if _, err := st.GetJob(t.Context(), w.JobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("job still present after DeleteJob: %v", err)
	}
}

// TestPGRace_RetentionHoldsOffALogThatRaced: the retention sweep's cascade
// locks the job's logged tasks as DeleteJob's does. A log line appended after
// it cleared the logs waits for the sweep and fails on its foreign key, and
// the sweep purges the job on its first run.
func TestPGRace_RetentionHoldsOffALogThatRaced(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	a := storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1"))
	if _, err := st.CancelJobExecution(t.Context(), w.JobID, "retire", time.Now()); err != nil {
		t.Fatalf("CancelJobExecution: %v", err)
	}
	p.atStatement(sqlstore.SQLDeleteJobAttempts) // logs cleared, attempts not yet
	before := st.TxRetries()
	var deleted []store.DeletedJob
	serr, lerr, waited := interleave(t, p,
		func() (err error) {
			deleted, err = st.DeleteTerminalJobsBefore(t.Context(), time.Now().Add(time.Hour), true)
			return
		},
		func() error { return appendLateLog(t, st, w.Tasks[0], a.ID) })
	assertPausedAt(t, p, sqlstore.SQLDeleteJobAttempts)
	if serr != nil {
		t.Fatalf("the retention sweep failed on a log line that raced it: %v", serr)
	}
	assertLogHeldOff(t, st, before, waited, lerr, a.ID)
	if len(deleted) != 1 || deleted[0].ID != w.JobID {
		t.Fatalf("retention purged %v, want exactly %s", deleted, w.JobID)
	}
	if _, err := st.GetJob(t.Context(), w.JobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("job still present after the sweep: %v", err)
	}
}

// appendLateLog appends one log line for attempt of task, as the log ingest
// consumer does.
func appendLateLog(t *testing.T, st *postgres.Store, task, attempt string) error {
	_, err := st.CreateTaskLog(t.Context(), store.TaskLog{
		ID: uuid.NewString(), TaskID: task, AttemptID: attempt, SeqNum: 1, NATSSeq: 1,
		At: time.Now(), Stream: store.LogStreamStdout, Data: "late line",
	})
	return err
}

// assertLogHeldOff checks how a log append that raced a job's delete cascade
// ended: it waited on a lock, failed on its foreign key once the delete
// committed, left no line behind, and the delete ran only once (the store's
// transaction retry count is unchanged).
func assertLogHeldOff(t *testing.T, st *postgres.Store, before int64, waited bool, lerr error, attempt string) {
	t.Helper()
	if !waited {
		t.Fatalf("the log append did not wait for the delete (err %v): the delete did not lock the job's logged tasks", lerr)
	}
	if !errors.Is(lerr, store.ErrConflict) {
		t.Fatalf("log append = %v, want a foreign-key conflict once the delete committed", lerr)
	}
	if n := st.TxRetries() - before; n != 0 {
		t.Errorf("%d transaction retries: the cascade ran again, so a log row landed mid-cascade", n)
	}
	logs, err := st.ListTaskLogs(t.Context(), attempt, 0, 10)
	if err != nil {
		t.Fatalf("ListTaskLogs: %v", err)
	}
	if len(logs) != 0 {
		t.Fatalf("%d log lines survive the deleted job", len(logs))
	}
}

// anchorRecorder is the PostgreSQL dialect with the job anchors each
// transaction takes recorded, keyed by transaction, and every job anchor in
// the order it was taken.
type anchorRecorder struct {
	sqlstore.Dialect

	mu    *sync.Mutex
	jobs  map[*sql.Tx][]string
	order *[]string
}

func (d anchorRecorder) LockAnchors(ctx context.Context, tx *sql.Tx, anchors ...sqlstore.Anchor) error {
	d.mu.Lock()
	for _, a := range anchors {
		if a.Table == "jobs" {
			d.jobs[tx] = append(d.jobs[tx], a.ID)
			*d.order = append(*d.order, a.ID)
		}
	}
	d.mu.Unlock()
	return d.Dialect.LockAnchors(ctx, tx, anchors...)
}

// TestPGRace_RetentionLocksOneJobPerTransaction: the sweep deletes each job in
// its own transaction, so no transaction holds more than one job's lock, and
// it takes the jobs in id order whatever order its SELECT returned them in
// (heap order here, with no ORDER BY), so its reported result is in id order.
//
// Under SQI_TEST_PG_FORCE_TX_RETRY=1 each job's transaction runs twice, the
// rehearsal rolled back: each still locks one job.
func TestPGRace_RetentionLocksOneJobPerTransaction(t *testing.T) {
	var (
		mu    sync.Mutex
		order []string
	)
	locked := map[*sql.Tx][]string{}
	opts := postgres.DefaultOptions()
	opts.WrapDialect = func(d sqlstore.Dialect) sqlstore.Dialect {
		return anchorRecorder{Dialect: d, mu: &mu, jobs: locked, order: &order}
	}
	st := storetest.PostgresWith(t, opts)
	farm, queue := seedFarmQueueRace(t, st)
	ids := []string{"job-c", "job-a", "job-d", "job-b"}
	for _, id := range ids {
		storetest.NewJob(id, farm, queue).As(store.JobStatusCompleted).
			Step("step-"+id, store.StepStatusCompleted).
			Task(id+"-t", "step-"+id, store.TaskStatusSucceeded).
			Submit(t, st)
	}
	// The sort is exercised only if the sweep's SELECT, which has no ORDER BY,
	// would hand the jobs back unsorted without it.
	if heap := heapOrderOfJobs(t, st); slices.IsSorted(heap) {
		t.Fatalf("a SELECT without ORDER BY returned %v, already in id order: this test would pass without the sort", heap)
	}
	mu.Lock()
	clear(locked)
	order = nil
	mu.Unlock()
	deleted, err := st.DeleteTerminalJobsBefore(t.Context(), time.Now().Add(time.Hour), true)
	if err != nil {
		t.Fatalf("DeleteTerminalJobsBefore: %v", err)
	}
	if len(deleted) != len(ids) {
		t.Fatalf("purged %d jobs, want %d: %v", len(deleted), len(ids), deleted)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(locked) == 0 {
		t.Fatal("no transaction took a job anchor: the recorder saw nothing")
	}
	for _, got := range locked {
		if len(got) != 1 {
			t.Errorf("a sweep transaction took the job anchors %v, want exactly one", got)
		}
	}
	if !slices.IsSorted(order) {
		t.Errorf("the sweep took the job anchors in the order %v, want id order", order)
	}
	if got := idsOf(deleted); !slices.IsSorted(got) {
		t.Fatalf("purged jobs reported in the order %v, want id order", got)
	}
}

// heapOrderOfJobs returns the job ids of the terminal jobs as a plain SELECT
// without ORDER BY yields them, on a separate connection.
func heapOrderOfJobs(t *testing.T, st *postgres.Store) []string {
	t.Helper()
	raw, err := sql.Open("pgx", st.DSNForTest())
	if err != nil {
		t.Fatalf("open a separate connection: %v", err)
	}
	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close the separate connection: %v", err)
		}
	})
	rows, err := raw.QueryContext(t.Context(), `SELECT id FROM jobs WHERE status IN ('completed', 'canceled', 'failed')`)
	if err != nil {
		t.Fatalf("select job ids: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan job id: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read job ids: %v", err)
	}
	return ids
}

func idsOf(ds []store.DeletedJob) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.ID
	}
	return out
}

// TestPGRace_PoolCapHoldsUnderConcurrentLeases: a lease held between its
// claim count and its claim insert keeps a second lease from taking the last
// slot too.
func TestPGRace_PoolCapHoldsUnderConcurrentLeases(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 2, "w1")
	pool, err := st.CreateUsagePool(t.Context(), store.UsagePool{ID: "pool-g2", Name: "lic-g2", MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	claim := func(task string) store.LeaseRequest {
		r := leaseReq(task, "w1")
		r.Claims = []store.UsagePoolClaim{{ClaimID: uuid.NewString(), PoolID: pool.ID, PoolName: pool.Name}}
		return r
	}
	p.atStatement(sqlstore.SQLInsertClaim) // the first lease has counted 0 claims, not inserted its own
	var first, second store.LeaseResult
	ferr, serr, waited := interleave(t, p,
		func() (err error) { first, err = st.LeaseTask(t.Context(), claim(w.Tasks[0])); return },
		func() (err error) { second, err = st.LeaseTask(t.Context(), claim(w.Tasks[1])); return })
	assertPausedAt(t, p, sqlstore.SQLInsertClaim)
	if ferr != nil || serr != nil {
		t.Fatalf("first lease err %v, second lease err %v", ferr, serr)
	}
	if n, err := st.ActiveClaimCount(t.Context(), pool.ID); err != nil || n != 1 {
		t.Fatalf("active claims = %d (err %v), want exactly 1 under the cap of 1", n, err)
	}
	if !waited {
		t.Error("the second lease did not wait for the first's pool-row lock")
	}
	if first.Outcome != store.LeaseLeased || second.Outcome != store.LeasePoolFull || second.FullPool != pool.Name {
		t.Fatalf("outcomes: first %s, second %s (full pool %q); want leased and pool_full on %q",
			first.Outcome, second.Outcome, second.FullPool, pool.Name)
	}
	if got := mustTask(t, st, w.Tasks[1]); got.Status != store.TaskStatusReady || got.AssignedWorkerID != "" {
		t.Fatalf("a pool_full lease left its task %s assigned to %q; want it ready and unassigned", got.Status, got.AssignedWorkerID)
	}
}

// TestPGRace_LostLeaseDoesNotWaitOnThePool: a lease whose task another lease
// already took is refused at the task row, without queueing on a usage-pool
// row that a lease of a different task holds.
func TestPGRace_LostLeaseDoesNotWaitOnThePool(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 2, "w1", "w2")
	pool, err := st.CreateUsagePool(t.Context(), store.UsagePool{ID: "pool-lost", Name: "lic-lost", MaxConcurrent: 10})
	if err != nil {
		t.Fatal(err)
	}
	claim := func(task, worker string) store.LeaseRequest {
		r := leaseReq(task, worker)
		r.Claims = []store.UsagePoolClaim{{ClaimID: uuid.NewString(), PoolID: pool.ID, PoolName: pool.Name}}
		return r
	}
	storetest.Lease(t, st, claim(w.Tasks[1], "w1")) // task 1 is taken and committed
	p.atStatement(sqlstore.SQLInsertClaim)          // a lease of task 0 holds the pool row
	var first, stale store.LeaseResult
	ferr, serr, waited := interleave(t, p,
		func() (err error) { first, err = st.LeaseTask(t.Context(), claim(w.Tasks[0], "w1")); return },
		func() (err error) { stale, err = st.LeaseTask(t.Context(), claim(w.Tasks[1], "w2")); return })
	assertPausedAt(t, p, sqlstore.SQLInsertClaim)
	if ferr != nil || serr != nil {
		t.Fatalf("first lease err %v, stale lease err %v", ferr, serr)
	}
	if waited {
		t.Error("the stale lease waited on a lock; it must be refused at its task row without touching the pool")
	}
	if first.Outcome != store.LeaseLeased || stale.Outcome != store.LeaseLost {
		t.Fatalf("outcomes: first %s, stale %s; want leased and lost", first.Outcome, stale.Outcome)
	}
	if n, err := st.ActiveClaimCount(t.Context(), pool.ID); err != nil || n != 2 {
		t.Fatalf("active claims = %d (err %v), want 2 (task 1's and task 0's)", n, err)
	}
}

// TestPGRace_RetryAndCancelSerialize: a single-task cancel that arrives
// while a retry is reviving the task waits for the retry and then cancels
// the revived task.
func TestPGRace_RetryAndCancelSerialize(t *testing.T) {
	st, p := pgRace(t)
	farm, queue := seedFarmQueueRace(t, st)
	storetest.NewJob("job-g5", farm, queue).As(store.JobStatusFailed).
		Step("step-g5", store.StepStatusFailed).
		Task("job-g5-t", "step-g5", store.TaskStatusFailed).
		Submit(t, st)
	p.atStatement(sqlstore.SQLRetryTasksPrefix) // the retry holds the job row, has not revived the task
	var (
		revived  []store.Task
		prior    store.Task
		canceled bool
	)
	rerr, cerr, waited := interleave(t, p,
		func() (err error) { revived, err = st.RetryTasks(t.Context(), "job-g5", nil, time.Now()); return },
		func() (err error) {
			prior, canceled, err = st.CancelTaskExecution(t.Context(), "job-g5-t", "user", time.Now())
			return
		})
	assertPausedAt(t, p, sqlstore.SQLRetryTasksPrefix)
	if rerr != nil || cerr != nil {
		t.Fatalf("retry err %v, cancel err %v", rerr, cerr)
	}
	if len(revived) != 1 {
		t.Fatalf("the retry revived %d tasks, want 1", len(revived))
	}
	if !canceled || prior.Status != revived[0].Status {
		t.Fatalf("cancel = (canceled %v, found the task %s); want it to cancel the task as the retry left it (%s), not read it %s before the retry",
			canceled, prior.Status, revived[0].Status, store.TaskStatusFailed)
	}
	if !waited {
		t.Error("the cancel did not wait for the retry's job-row lock")
	}
	if got := mustTask(t, st, "job-g5-t"); got.Status != store.TaskStatusCanceled {
		t.Fatalf("task status = %s, want canceled", got.Status)
	}
}

// TestPGRace_TwoAdminDeletionsLeaveOneAdmin: deleting the only two
// enabled admins at once refuses one of them.
//
// The guard counts the other enabled admins inside the DELETE, and under READ
// COMMITTED a statement takes its snapshot when it starts, so the race needs
// both deletes to take their snapshots before either commits. Admin-a's delete
// is parked before its DELETE; admin-b has a session whose row a separate
// connection holds, so admin-b's delete stalls in its cascade after its guard
// has counted two admins. Without the admin anchors both deletes then succeed
// and no admin is left. With them admin-b's delete waits for admin-a's locks,
// counts one admin and is refused.
func TestPGRace_TwoAdminDeletionsLeaveOneAdmin(t *testing.T) {
	st, p := pgRace(t)
	for _, id := range []string{"admin-a", "admin-b"} {
		if _, err := st.CreateUser(t.Context(), store.User{ID: id, Username: id, PasswordHash: "x", Role: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	if _, err := st.CreateSession(t.Context(), store.Session{
		ID: "sess-b", TokenHash: "tok-b", UserID: "admin-b", ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("pgx", st.DSNForTest())
	if err != nil {
		t.Fatalf("open a separate connection: %v", err)
	}
	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close the separate connection: %v", err)
		}
	})
	hold, err := raw.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin the holding transaction: %v", err)
	}
	t.Cleanup(func() {
		if err := hold.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("roll back the holding transaction: %v", err)
		}
	})
	var one int
	if err := hold.QueryRowContext(t.Context(), `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`, "sess-b").Scan(&one); err != nil {
		t.Fatalf("hold admin-b's session row: %v", err)
	}

	p.atStatement(sqlstore.SQLDeleteUserKeepingAdmin) // admin-a's delete, before its statement reads a snapshot
	errA, errB, waited := interleave(t, p,
		func() error {
			err := st.DeleteUser(t.Context(), "admin-a")
			// Let admin-b's delete finish its cascade once admin-a's has committed.
			if rerr := hold.Rollback(); rerr != nil {
				t.Errorf("release admin-b's session row: %v", rerr)
			}
			return err
		},
		func() error { return st.DeleteUser(t.Context(), "admin-b") })
	assertPausedAt(t, p, sqlstore.SQLDeleteUserKeepingAdmin)
	users, err := st.ListUsers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 {
		t.Fatalf("users left = %d (errs %v, %v); the last enabled admin must never be deleted", len(users), errA, errB)
	}
	if errA != nil || !errors.Is(errB, store.ErrLastAdmin) {
		t.Fatalf("delete admin-a err %v, delete admin-b err %v; want nil and ErrLastAdmin", errA, errB)
	}
	if !waited {
		t.Error("the second delete did not wait for the first's admin-row locks")
	}
}

// TestPGRace_SubmissionDoesNotHoldItsUpstreamWhileInserting: a submission with
// depends_on takes its upstream job rows FOR SHARE only for the dependency
// re-check at the end of its transaction. While it is still inserting its
// tasks, a writer that locks an upstream job exclusively (here a worker's
// completion of an upstream task) must not wait for it, since a large
// submission can spend a long time inserting.
func TestPGRace_SubmissionDoesNotHoldItsUpstreamWhileInserting(t *testing.T) {
	st, p := pgRace(t)
	up := seedWorld(t, st, 1, "w1")
	attempt := storetest.Running(t, st, leaseReq(up.Tasks[0], "w1"))

	downID, downStep := "job-"+uuid.NewString()[:8], "step-"+uuid.NewString()[:8]
	seed := storetest.NewJob(downID, up.FarmID, up.QueueID).As(store.JobStatusBlocked).Step(downStep, store.StepStatusPending)
	for i := range 10 {
		seed.Task(fmt.Sprintf("%s-t%d", downID, i), downStep, store.TaskStatusPending)
	}
	seed.Sub.DependsOn = []string{up.JobID}

	var done store.CompletionResult
	p.atStatement(sqlstore.SQLInsertTasksHead)
	serr, cerr, waited := interleave(t, p,
		func() error { _, err := st.CreateJobSubmission(t.Context(), seed.Sub); return err },
		func() (err error) {
			done, err = st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{
				AttemptID: attempt.ID, TaskID: attempt.TaskID, TaskStatus: store.TaskStatusSucceeded,
				AttemptStatus: store.AttemptStatusSucceeded, EndedAt: time.Now().UTC(),
			})
			return err
		})
	assertPausedAt(t, p, sqlstore.SQLInsertTasksHead)
	if serr != nil || cerr != nil {
		t.Fatalf("submission err %v, completion err %v", serr, cerr)
	}
	if !done.Applied {
		t.Fatalf("completion not applied: %+v", done)
	}
	if waited {
		t.Error("a completion on the upstream job waited for a submission still inserting its tasks: " +
			"the submission locked its upstream before its inserts, not just for the re-check before commit")
	}
	job, err := st.GetJob(t.Context(), downID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != store.JobStatusBlocked {
		t.Fatalf("submitted job status = %s, want blocked", job.Status)
	}
	if got := mustTask(t, st, downID+"-t9"); got.Status != store.TaskStatusPending {
		t.Fatalf("last submitted task status = %s, want pending", got.Status)
	}
}

// TestPGRace_SubmissionDoesNotBlockLeasesOnItsQueue: a submission's new job row
// references its queue and farm, so PostgreSQL holds FOR KEY SHARE on both rows
// from the job's insert to the submission's commit. A lease anchors a capped
// queue and farm; it must use a lock that does not conflict with that, or every
// lease on a capped queue or farm waits for the whole of a large submission
// into it.
func TestPGRace_SubmissionDoesNotBlockLeasesOnItsQueue(t *testing.T) {
	st, p := pgRace(t)
	w := seedWorld(t, st, 1, "w1")
	ctx := t.Context()
	q, err := st.GetQueue(ctx, w.QueueID)
	if err != nil {
		t.Fatalf("GetQueue: %v", err)
	}
	q.MaxConcurrentTasks = 5
	if _, err := st.UpdateQueue(ctx, q); err != nil {
		t.Fatalf("UpdateQueue: %v", err)
	}
	f, err := st.GetFarm(ctx, w.FarmID)
	if err != nil {
		t.Fatalf("GetFarm: %v", err)
	}
	f.MaxConcurrentTasks = 5
	if _, err := st.UpdateFarm(ctx, f); err != nil {
		t.Fatalf("UpdateFarm: %v", err)
	}

	subID, subStep := "job-"+uuid.NewString()[:8], "step-"+uuid.NewString()[:8]
	seed := storetest.NewJob(subID, w.FarmID, w.QueueID).Step(subStep, store.StepStatusReady)
	for i := range 10 {
		seed.Task(fmt.Sprintf("%s-t%d", subID, i), subStep, store.TaskStatusReady)
	}

	var lease store.LeaseResult
	p.atStatement(sqlstore.SQLInsertTasksHead)
	serr, lerr, waited := interleave(t, p,
		func() error { _, err := st.CreateJobSubmission(ctx, seed.Sub); return err },
		func() (err error) { lease, err = st.LeaseTask(ctx, leaseReq(w.Tasks[0], "w1")); return err })
	assertPausedAt(t, p, sqlstore.SQLInsertTasksHead)
	if serr != nil || lerr != nil {
		t.Fatalf("submission err %v, lease err %v", serr, lerr)
	}
	if lease.Outcome != store.LeaseLeased {
		t.Fatalf("lease outcome = %s, want leased", lease.Outcome)
	}
	if waited {
		t.Error("a lease on a capped queue and farm waited for a submission into them: " +
			"its queue or farm anchor conflicts with the submission's foreign-key locks")
	}
}

// joinRaceGroup creates a capacity group in farmID and makes workerID a named
// member of it.
func joinRaceGroup(t *testing.T, st store.Store, farmID, workerID string) store.CapacityGroup {
	t.Helper()
	g, err := st.CreateCapacityGroup(t.Context(), store.CapacityGroup{
		ID: "cg-" + uuid.NewString()[:8], FarmID: farmID, Name: "g-" + uuid.NewString()[:8],
		Kind: store.CapacityGroupNamed, Provider: store.CapacityProviderWakeOnLAN, Enabled: true,
		MaxMachines: 1, MaxStepUp: 1, IdleTimeout: time.Minute, BootTimeout: time.Minute,
		RetireAction: store.CapacityRetireSleep,
	})
	if err != nil {
		t.Fatalf("CreateCapacityGroup: %v", err)
	}
	if _, err := st.SetWorkerCapacityGroup(t.Context(), workerID, g.ID, false); err != nil {
		t.Fatalf("SetWorkerCapacityGroup: %v", err)
	}
	return g
}

// TestPGRace_LeaseVersusBeginRetirement races a lease to an idle group member
// against the capacity sweep beginning its retirement, in both orders. The
// worker row orders the two (the lease holds it shared, BeginRetirement
// exclusive, and each decides under it), so exactly one wins: a lease that
// holds the row first lands and the retirement, waiting for it, sees the task
// and refuses; a retirement that holds it first lands and the lease, waiting
// for it, sees the member retiring and is lost. Neither order may leave a
// retiring member holding a task. TestSQLiteRace_LeaseVersusBeginRetirement
// runs the same race on SQLite.
func TestPGRace_LeaseVersusBeginRetirement(t *testing.T) {
	leaseVersusBeginRetirement(t, func(t *testing.T) (store.Store, *pause) { return pgRace(t) })
}

// TestSQLiteRace_LeaseVersusBeginRetirement is
// TestPGRace_LeaseVersusBeginRetirement on SQLite, where the single write
// connection, not a row lock, makes the second operation wait.
func TestSQLiteRace_LeaseVersusBeginRetirement(t *testing.T) {
	leaseVersusBeginRetirement(t, func(t *testing.T) (store.Store, *pause) { return sqliteRace(t) })
}

// leaseVersusBeginRetirement runs the lease-versus-retirement race in both
// orders on the stores open returns.
func leaseVersusBeginRetirement(t *testing.T, open func(t *testing.T) (store.Store, *pause)) {
	t.Run("lease first", func(t *testing.T) {
		st, p := open(t)
		w := seedWorld(t, st, 1, "w1")
		g := joinRaceGroup(t, st, w.FarmID, "w1")
		p.atStatement(sqlstore.SQLNextAttemptNumber) // the task is moved, the worker row held, nothing committed
		var (
			lease   store.LeaseResult
			retired bool
		)
		lerr, rerr, waited := interleave(t, p,
			func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w1")); return },
			func() (err error) {
				_, retired, err = st.BeginRetirement(t.Context(), g.ID, "w1", time.Now().UTC())
				return
			})
		assertPausedAt(t, p, sqlstore.SQLNextAttemptNumber)
		if lerr != nil || rerr != nil {
			t.Fatalf("lease err %v, retirement err %v", lerr, rerr)
		}
		if !waited {
			t.Error("the retirement did not wait for the lease's hold on the worker")
		}
		if lease.Outcome != store.LeaseLeased || retired {
			t.Fatalf("lease %s, retirement began %v; want the lease alone to win", lease.Outcome, retired)
		}
		assertOneWinner(t, st, w.Tasks[0], "w1")
	})
	t.Run("retirement first", func(t *testing.T) {
		st, p := open(t)
		w := seedWorld(t, st, 1, "w1")
		g := joinRaceGroup(t, st, w.FarmID, "w1")
		p.atStatement(sqlstore.SQLBeginRetirement) // the worker row held, its state not yet written
		var (
			lease   store.LeaseResult
			retired bool
		)
		rerr, lerr, waited := interleave(t, p,
			func() (err error) {
				_, retired, err = st.BeginRetirement(t.Context(), g.ID, "w1", time.Now().UTC())
				return
			},
			func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "w1")); return })
		assertPausedAt(t, p, sqlstore.SQLBeginRetirement)
		if lerr != nil || rerr != nil {
			t.Fatalf("lease err %v, retirement err %v", lerr, rerr)
		}
		if !waited {
			t.Error("the lease did not wait for the retirement's hold on the worker")
		}
		if !retired || lease.Outcome != store.LeaseLost {
			t.Fatalf("retirement began %v, lease %s; want the retirement alone to win", retired, lease.Outcome)
		}
		assertOneWinner(t, st, w.Tasks[0], "w1")
	})
}

// assertOneWinner fails unless exactly one of a lease and a retirement of
// workerID took effect: the task assigned to an awake worker, or the task ready
// and the worker retiring.
func assertOneWinner(t *testing.T, st store.Store, taskID, workerID string) {
	t.Helper()
	task := mustTask(t, st, taskID)
	wk, err := st.GetWorker(t.Context(), workerID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	leased := task.Status == store.TaskStatusAssigned && task.AssignedWorkerID == workerID
	retiring := wk.PowerState == store.PowerRetiring
	switch {
	case leased && retiring:
		t.Fatalf("task %s is assigned to %s, which is retiring: both writes landed", taskID, workerID)
	case leased && wk.PowerState != store.PowerAwake:
		t.Fatalf("task %s is assigned to %s, which is %s", taskID, workerID, wk.PowerState)
	case !leased && !retiring:
		t.Fatalf("task %s is %s and %s is %s: neither write landed", taskID, task.Status, workerID, wk.PowerState)
	case !leased && task.Status != store.TaskStatusReady:
		t.Fatalf("task %s is %s, want ready after the lost lease", taskID, task.Status)
	}
}

// TestPGRace_PutCapacityGroupStateForAGroupDeletedMeanwhile: a group deleted
// between the state write's check that it exists and the write itself makes
// the foreign key refuse the write, which reads as the group not existing,
// the answer the check would have given a moment later.
func TestPGRace_PutCapacityGroupStateForAGroupDeletedMeanwhile(t *testing.T) {
	st, p := pgRace(t)
	farmID, _ := seedFarmQueueRace(t, st)
	g, err := st.CreateCapacityGroup(t.Context(), store.CapacityGroup{
		ID: "cg-" + uuid.NewString()[:8], FarmID: farmID, Name: "g-" + uuid.NewString()[:8],
		Kind: store.CapacityGroupNamed, Provider: store.CapacityProviderWakeOnLAN, Enabled: true,
		MaxMachines: 1, MaxStepUp: 1, IdleTimeout: time.Minute, BootTimeout: time.Minute,
		RetireAction: store.CapacityRetireSleep,
	})
	if err != nil {
		t.Fatalf("CreateCapacityGroup: %v", err)
	}
	p.atStatement(sqlstore.SQLPutCapacityGroupState) // the group was found, nothing written yet

	errc := make(chan error, 1)
	go func() {
		errc <- st.PutCapacityGroupState(t.Context(), store.CapacityGroupState{GroupID: g.ID, Requested: 2, UpdatedAt: time.Now().UTC()})
	}()
	select {
	case <-p.hit:
	case <-time.After(10 * time.Second):
		t.Fatal("the state write never reached its upsert")
	}
	if err := st.DeleteCapacityGroup(t.Context(), g.ID); err != nil {
		t.Fatalf("DeleteCapacityGroup: %v", err)
	}
	p.resume()
	if err := <-errc; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("PutCapacityGroupState = %v, want ErrNotFound", err)
	}
	assertPausedAt(t, p, sqlstore.SQLPutCapacityGroupState)
}

// TestPGRace_ExclusionFailureAndSuccess races a recorded failure of a job's
// task on a worker against that worker's success at another task of the job,
// each paused after it took the job anchor, at its write to the exclusion row,
// while the other runs. Both take the job row, so the other must wait for it and
// they serialize: the success's delete either removes the row the failure counted
// into, or comes first and the failure starts a new row. The row is absent or
// holds the one failure recorded after the delete, never the two a lost
// delete would leave.
func TestPGRace_ExclusionFailureAndSuccess(t *testing.T) {
	policy := store.ExclusionPolicy{Limit: 3, Cooldown: time.Minute, MaxCooldown: time.Hour}
	for _, pauseFailure := range []bool{true, false} {
		t.Run(fmt.Sprintf("pause failure=%v", pauseFailure), func(t *testing.T) {
			st, p := pgRace(t)
			w := seedWorld(t, st, 3, "w1")
			earlier := storetest.Lease(t, st, leaseReq(w.Tasks[2], "w1"))
			if _, err := st.RecordTaskFailure(t.Context(), earlier.ID, earlier.TaskID, nil, "", "boom", false, policy, time.Now().UTC()); err != nil {
				t.Fatalf("RecordTaskFailure: %v", err)
			}
			a := storetest.Lease(t, st, leaseReq(w.Tasks[0], "w1"))
			failing := storetest.Lease(t, st, leaseReq(w.Tasks[1], "w1"))
			record := func() error {
				res, err := st.RecordTaskFailure(t.Context(), failing.ID, failing.TaskID, nil, "", "boom", false, policy, time.Now().UTC())
				if err == nil && !res.FirstClose {
					err = fmt.Errorf("failure not the first close: %+v", res)
				}
				return err
			}
			succeed := func() error {
				res, err := st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{
					AttemptID: a.ID, TaskID: a.TaskID, TaskStatus: store.TaskStatusSucceeded,
					AttemptStatus: store.AttemptStatusSucceeded, EndedAt: time.Now().UTC(),
				})
				if err == nil && !res.Applied {
					err = fmt.Errorf("completion not applied: %+v", res)
				}
				return err
			}
			paused, competitor := record, succeed
			p.atStatement("INSERT INTO job_worker_exclusions")
			if !pauseFailure {
				paused, competitor = succeed, record
				p.atStatement("DELETE FROM job_worker_exclusions")
			}
			perr, cerr, waited := interleave(t, p, paused, competitor)
			if perr != nil || cerr != nil {
				t.Fatalf("paused err %v, competitor err %v", perr, cerr)
			}
			if !waited {
				t.Error("the competitor did not wait for the paused operation: the job row was not held")
			}
			rows, err := st.ExclusionRows(t.Context(), w.JobID, "w1")
			if err != nil {
				t.Fatalf("ExclusionRows: %v", err)
			}
			if len(rows) > 1 || len(rows) == 1 && rows[0].Failures != 1 {
				t.Fatalf("rows = %+v, want none or one holding a single failure", rows)
			}
		})
	}
}

// TestRace_AutoDisableHoldsTheFarmCap: two quarantines in one farm with a cap of
// one disable exactly one worker. The first is paused after it counted the
// farm's auto-disabled workers (zero) and before it writes, holding the worker
// and farm rows; the second must wait on the farm row, and then count the
// first's write and refuse. Without the farm lock it would not wait, and would
// disable a second worker on the stale count.
func TestRace_AutoDisableHoldsTheFarmCap(t *testing.T) {
	for name, open := range raceBackends() {
		t.Run(name, func(t *testing.T) {
			st, p := open(t)
			farmID, _ := seedFarmQueueRace(t, st)
			registerOnline(t, st, farmID, "w1", "w2")
			p.atStatement("SET disabled = ?, disabled_auto")
			var first, second bool
			ferr, serr, waited := interleave(t, p,
				func() (err error) {
					first, err = st.AutoDisableWorker(t.Context(), "w1", farmID, "r", 1, time.Now().UTC().Add(-time.Hour), time.Now().UTC())
					return
				},
				func() (err error) {
					second, err = st.AutoDisableWorker(t.Context(), "w2", farmID, "r", 1, time.Now().UTC().Add(-time.Hour), time.Now().UTC())
					return
				})
			if ferr != nil || serr != nil {
				t.Fatalf("errors: first %v, second %v", ferr, serr)
			}
			if !waited {
				t.Error("the competitor did not wait for the paused quarantine: the farm row was not held")
			}
			if !first || second {
				t.Errorf("first disabled = %v, second = %v, want true and false", first, second)
			}
		})
	}
}

// TestPGRace_AutoDisableSameFarmCap: two quarantines of workers with no farm,
// both charged to farm A with a cap of one, disable exactly one. The first is
// paused after it counted the disables charged to A (zero) and before it
// writes its own; the second holds no worker row in common with it, so only
// farm A's row can make it wait, and it must then count the first's charge
// and refuse. Were the charge not taken under the farm row, both would read
// zero and A would end one over its cap.
func TestPGRace_AutoDisableSameFarmCap(t *testing.T) {
	st, p := pgRace(t)
	farmID, _ := seedFarmQueueRace(t, st)
	registerOnline(t, st, "", "u1", "u2")
	now := time.Now().UTC()
	since := now.Add(-30 * time.Minute)
	p.atStatement("SET disabled = ?, disabled_auto")
	var first, second bool
	ferr, serr, waited := interleave(t, p,
		func() (err error) {
			first, err = st.AutoDisableWorker(t.Context(), "u1", farmID, "r", 1, since, now)
			return
		},
		func() (err error) {
			second, err = st.AutoDisableWorker(t.Context(), "u2", farmID, "r", 1, since, now)
			return
		})
	assertPausedAt(t, p, "SET disabled = ?, disabled_auto")
	if ferr != nil || serr != nil {
		t.Fatalf("errors: first %v, second %v", ferr, serr)
	}
	if !waited {
		t.Error("the competitor did not wait for the paused quarantine: farm A's row was not held")
	}
	if !first || second {
		t.Errorf("first disabled = %v, second = %v, want true and false", first, second)
	}
	var charged int
	for _, id := range []string{"u1", "u2"} {
		w, err := st.GetWorker(t.Context(), id)
		if err != nil {
			t.Fatalf("GetWorker %s: %v", id, err)
		}
		if w.Disabled && w.DisabledAuto && w.DisabledFarmID == farmID {
			charged++
		}
	}
	if charged != 1 {
		t.Errorf("%d workers charged to farm A, want 1: its cap", charged)
	}
}

// TestPGRace_EnableClearsOnlyTheAvoidanceOfJobsItLocked: re-enabling a worker
// clears the exclusion rows and avoidance of the jobs whose rows it locked. A
// task of another job that the worker held from before its disable, failed and
// requeued while the enable is between its lock and its clear, takes no lock
// the enable holds and keeps its exclusion row and its avoidance: the enable
// does not write a job's rows without its anchor.
func TestPGRace_EnableClearsOnlyTheAvoidanceOfJobsItLocked(t *testing.T) {
	st, p := pgRace(t)
	farmID, queueID := seedFarmQueueRace(t, st)
	registerOnline(t, st, farmID, "w1")
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	storetest.NewJob("job-ea", farmID, queueID).As(store.JobStatusRunning).
		Step("step-ea", store.StepStatusReady).Task("job-ea-t", "step-ea", store.TaskStatusReady).Submit(t, st)
	storetest.NewJob("job-eb", farmID, queueID).As(store.JobStatusRunning).
		Step("step-eb", store.StepStatusReady).Task("job-eb-t", "step-eb", store.TaskStatusReady).Submit(t, st)
	failed := storetest.Lease(t, st, store.LeaseRequest{TaskID: "job-ea-t", WorkerID: "w1"})
	if _, err := st.RecordTaskFailure(t.Context(), failed.ID, "job-ea-t", nil, "", "boom", false, store.ExclusionPolicy{}, now); err != nil {
		t.Fatalf("RecordTaskFailure: %v", err)
	}
	if ok, err := st.RequeueTaskForRetry(t.Context(), "job-ea-t", failed.ID, now.Add(-time.Minute), until, now); err != nil || !ok {
		t.Fatalf("RequeueTaskForRetry = (%v, %v), want requeued", ok, err)
	}
	held := storetest.Lease(t, st, store.LeaseRequest{TaskID: "job-eb-t", WorkerID: "w1"})
	if _, err := st.SetWorkerDisabled(t.Context(), "w1", true, "operator"); err != nil {
		t.Fatal(err)
	}

	p.atStatement(sqlstore.SQLClearWorkerAvoidanceIn) // the enable holds w1's row and job-ea's, has not cleared
	eerr, ferr, waited := interleave(t, p,
		func() error { _, err := st.SetWorkerDisabled(t.Context(), "w1", false, ""); return err },
		func() error {
			if _, err := st.RecordTaskFailure(t.Context(), held.ID, "job-eb-t", nil, "", "boom", false, store.ExclusionPolicy{}, now); err != nil {
				return err
			}
			_, err := st.RequeueTaskForRetry(t.Context(), "job-eb-t", held.ID, now.Add(-time.Minute), until, now)
			return err
		})
	assertPausedAt(t, p, sqlstore.SQLClearWorkerAvoidanceIn)
	if eerr != nil || ferr != nil {
		t.Fatalf("enable err %v, failure err %v", eerr, ferr)
	}
	if waited {
		t.Error("the failure of job-eb's task waited on a lock the enable held")
	}
	for id, want := range map[string]string{"job-ea-t": "", "job-eb-t": "w1"} {
		task, err := st.GetTask(t.Context(), id)
		if err != nil {
			t.Fatalf("GetTask %s: %v", id, err)
		}
		if task.AvoidWorkerID != want {
			t.Errorf("task %s avoids %q after the enable, want %q", id, task.AvoidWorkerID, want)
		}
	}
	for job, want := range map[string]int{"job-ea": 0, "job-eb": 1} {
		if rows := storetest.ExclusionRows(t, st, job, "w1"); len(rows) != want {
			t.Errorf("exclusion rows of w1 at %s after the enable = %+v, want %d", job, rows, want)
		}
	}
}

// TestPGRace_EnableDoesNotDeadlockWithAReportOfTheWorker: re-enabling a
// worker deletes its exclusion rows only under the anchors of their jobs. A
// failure or success the worker reports at a task of such a job, run while the
// enable is parked before it locks the job's row, takes that row and writes
// the job's exclusion row with no wait on the enable; the resumed enable then
// takes the job's row after it. Were the rows deleted under the worker's
// anchor alone, the report would wait on the deleted row while holding the
// job's row, which the enable then waits for: a deadlock.
func TestPGRace_EnableDoesNotDeadlockWithAReportOfTheWorker(t *testing.T) {
	for _, report := range []string{"failure", "success"} {
		t.Run(report, func(t *testing.T) {
			st, p := pgRace(t)
			farmID, queueID := seedFarmQueueRace(t, st)
			registerOnline(t, st, farmID, "w1")
			job := "job-" + uuid.NewString()[:8]
			storetest.NewJob(job, farmID, queueID).As(store.JobStatusRunning).Step(job+"-s", store.StepStatusReady).
				Task(job+"-avoid", job+"-s", store.TaskStatusReady).Task(job+"-held", job+"-s", store.TaskStatusReady).Submit(t, st)
			now := time.Now().UTC()
			storetest.Avoid(t, st, job+"-avoid", "w1", now.Add(time.Hour)) // an exclusion row and an avoidance of w1
			held := storetest.Lease(t, st, store.LeaseRequest{TaskID: job + "-held", WorkerID: "w1"})
			if _, err := st.SetWorkerDisabled(t.Context(), "w1", true, "operator"); err != nil {
				t.Fatal(err)
			}
			reportHeld := func() error {
				if report == "failure" {
					res, err := st.RecordTaskFailure(t.Context(), held.ID, held.TaskID, nil, "", "boom", false, store.ExclusionPolicy{}, now)
					if err == nil && !res.FirstClose {
						err = fmt.Errorf("failure not the first close: %+v", res)
					}
					return err
				}
				res, err := st.CompleteTaskAttempt(t.Context(), store.AttemptCompletion{
					AttemptID: held.ID, TaskID: held.TaskID, TaskStatus: store.TaskStatusSucceeded,
					AttemptStatus: store.AttemptStatusSucceeded, EndedAt: now,
				})
				if err == nil && !res.Applied {
					err = fmt.Errorf("completion not applied: %+v", res)
				}
				return err
			}

			p.atAnchor("jobs", job)
			eerr, rerr, waited := interleave(t, p,
				func() error { _, err := st.SetWorkerDisabled(t.Context(), "w1", false, ""); return err },
				reportHeld)
			if got, want := p.matched(), "anchor jobs/"+job; got != want {
				t.Fatalf("paused at %q, want %q", got, want)
			}
			if eerr != nil || rerr != nil {
				t.Fatalf("enable err %v, %s err %v", eerr, report, rerr)
			}
			if waited {
				t.Errorf("the %s waited on a lock the enable took before the job's row", report)
			}
			if rows := storetest.ExclusionRows(t, st, job, "w1"); len(rows) != 0 {
				t.Errorf("exclusion rows of w1 after the enable = %+v, want none", rows)
			}
			if task := mustTask(t, st, job+"-avoid"); task.AvoidWorkerID != "" {
				t.Errorf("task avoids %q after the enable, want none", task.AvoidWorkerID)
			}
		})
	}
}

// TestRace_OfflineWorkerDeleteIsAtomic: retention deletes an offline worker
// and its job exclusions in one transaction. Paused between the two deletes,
// the worker must still read as present: a delete committed on its own would
// leave its exclusion rows behind if the second delete failed.
func TestRace_OfflineWorkerDeleteIsAtomic(t *testing.T) {
	for name, open := range raceBackends() {
		t.Run(name, func(t *testing.T) {
			st, p := open(t)
			farmID, _ := seedFarmQueueRace(t, st)
			old := time.Now().UTC().Add(-time.Hour)
			if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
				ID: "off", FarmID: farmID, Hostname: "off", Status: store.WorkerStatusOffline, LastHeartbeatAt: &old,
			}); err != nil {
				t.Fatalf("RegisterWorker: %v", err)
			}
			p.atStatement("DELETE FROM job_worker_exclusions WHERE worker_id IN (")
			var removed []store.Worker
			perr, cerr, _ := interleave(t, p,
				func() (err error) {
					removed, err = st.DeleteOfflineWorkersBefore(t.Context(), time.Now().UTC())
					return
				},
				func() error {
					_, err := st.GetWorker(t.Context(), "off")
					return err
				})
			if perr != nil {
				t.Fatalf("DeleteOfflineWorkersBefore: %v", perr)
			}
			if cerr != nil {
				t.Fatalf("GetWorker between the two deletes = %v, want the worker still there: the worker delete committed alone", cerr)
			}
			if len(removed) != 1 || removed[0].ID != "off" {
				t.Fatalf("removed = %+v, want the offline worker", removed)
			}
			if _, err := st.GetWorker(t.Context(), "off"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetWorker after the delete = %v, want ErrNotFound", err)
			}
		})
	}
}

// raceBackends opens a store with a pause hook on each backend a forced
// interleaving can run on: SQLite always, and PostgreSQL when it is
// configured and SQI_TEST_PG_FORCE_TX_RETRY is off (see pgRace).
// TestRace_OfflineWorkerDeleteKeepsAWorkerALeaseIsWriting: a lease to an
// offline worker, paused after it has assigned the task and before it commits,
// holds the worker's row; offline retention running then waits for it and
// keeps the worker, which holds the leased task.
func TestRace_OfflineWorkerDeleteKeepsAWorkerALeaseIsWriting(t *testing.T) {
	for name, open := range raceBackends() {
		t.Run(name, func(t *testing.T) {
			st, p := open(t)
			w := seedWorld(t, st, 1)
			old := time.Now().UTC().Add(-time.Hour)
			if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
				ID: "off", FarmID: w.FarmID, Hostname: "off", Status: store.WorkerStatusOffline, LastHeartbeatAt: &old,
			}); err != nil {
				t.Fatalf("RegisterWorker: %v", err)
			}
			p.atStatement(sqlstore.SQLNextAttemptNumber) // the task is assigned, the worker row held, nothing committed
			var (
				lease   store.LeaseResult
				removed []store.Worker
			)
			lerr, derr, waited := interleave(t, p,
				func() (err error) { lease, err = st.LeaseTask(t.Context(), leaseReq(w.Tasks[0], "off")); return },
				func() (err error) {
					removed, err = st.DeleteOfflineWorkersBefore(t.Context(), time.Now().UTC())
					return
				})
			assertPausedAt(t, p, sqlstore.SQLNextAttemptNumber)
			if lerr != nil || derr != nil {
				t.Fatalf("lease err %v, retention err %v", lerr, derr)
			}
			if !waited {
				t.Error("retention did not wait for the lease's hold on the worker")
			}
			if lease.Outcome != store.LeaseLeased {
				t.Fatalf("lease outcome = %s, want leased", lease.Outcome)
			}
			if len(removed) != 0 {
				t.Fatalf("retention removed %+v, want the worker kept: it holds the task the lease assigned", removed)
			}
			if _, err := st.GetWorker(t.Context(), "off"); err != nil {
				t.Fatalf("GetWorker after retention = %v, want the worker kept", err)
			}
		})
	}
}

func raceBackends() map[string]func(*testing.T) (store.Store, *pause) {
	backends := map[string]func(*testing.T) (store.Store, *pause){
		"sqlite": func(t *testing.T) (store.Store, *pause) { st, p := sqliteRace(t); return st, p },
	}
	if storetest.PostgresEnabled() && os.Getenv("SQI_TEST_PG_FORCE_TX_RETRY") != "1" {
		backends["postgres"] = func(t *testing.T) (store.Store, *pause) { st, p := pgRace(t); return st, p }
	}
	return backends
}

// TestPGRace_ProductLabelReplacesSerialize: two replaces of one product's
// default labels with disjoint sets, the first paused at its insert (after its
// delete), leave exactly one of the two sets, never their union. The second
// waits for the first's lock on the product's key: there is no product row to
// lock (a built-in product has none), and without that lock neither DELETE
// sees the rows the other inserts.
func TestPGRace_ProductLabelReplacesSerialize(t *testing.T) {
	st, p := pgRace(t)
	for _, n := range []string{"comp", "lighting", "maya", "nuke"} {
		if _, err := st.CreateLabel(t.Context(), store.Label{Name: n, Color: "teal"}); err != nil {
			t.Fatalf("CreateLabel(%s): %v", n, err)
		}
	}
	first, second := []string{"lighting", "maya"}, []string{"comp", "nuke"}
	p.atStatement(sqlstore.SQLInsertProductLabel)
	errFirst, errSecond, waited := interleave(t, p,
		func() error { _, err := st.SetProductLabels(t.Context(), "maya-render", first); return err },
		func() error { _, err := st.SetProductLabels(t.Context(), "Maya-Render", second); return err })
	assertPausedAt(t, p, sqlstore.SQLInsertProductLabel)
	if errFirst != nil || errSecond != nil {
		t.Fatalf("SetProductLabels errors: paused %v, competitor %v", errFirst, errSecond)
	}
	byProduct, err := st.ListProductLabels(t.Context(), []string{"maya-render"})
	if err != nil {
		t.Fatalf("ListProductLabels: %v", err)
	}
	var got []string
	for _, l := range byProduct["maya-render"] {
		got = append(got, l.Name)
	}
	if !slices.Equal(got, first) && !slices.Equal(got, second) {
		t.Fatalf("defaults after two concurrent replaces = %v, want exactly %v or %v", got, first, second)
	}
	if !waited {
		t.Error("the second replace did not wait for the first's lock on the product key")
	}
}

// TestPGRace_LabelDeletedDuringSubmission: a label deleted while a submission
// that names it is between resolving it and linking it to the new job never
// leaves the job linked to a label that does not exist. The submission locks
// the labels it resolves FOR SHARE, so the delete waits for it: the submission
// commits its link and the delete then removes it with the label. (A
// submission that lost the label first would instead fail with
// [store.ErrUnknownLabel].)
func TestPGRace_LabelDeletedDuringSubmission(t *testing.T) {
	st, p := pgRace(t)
	ctx := t.Context()
	farmID, queueID := seedFarmQueueRace(t, st)
	maya, err := st.CreateLabel(ctx, store.Label{Name: "maya", Color: "teal"})
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	if _, err := st.CreateLabel(ctx, store.Label{Name: "lighting", Color: "teal"}); err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	jobID, stepID := "job-"+uuid.NewString()[:8], "step-"+uuid.NewString()[:8]
	seed := storetest.NewJob(jobID, farmID, queueID).Step(stepID, store.StepStatusReady)
	seed.Task(jobID+"-t0", stepID, store.TaskStatusReady)
	seed.Sub.Labels = []string{"maya", "lighting"}

	p.atStatement(sqlstore.SQLInsertJobLabel)
	serr, derr, waited := interleave(t, p,
		func() error { _, err := st.CreateJobSubmission(ctx, seed.Sub); return err },
		func() error { return st.DeleteLabel(ctx, maya.ID) })
	assertPausedAt(t, p, sqlstore.SQLInsertJobLabel)
	if derr != nil {
		t.Fatalf("DeleteLabel: %v", derr)
	}
	switch {
	case serr == nil:
		byJob, err := st.ListJobLabels(ctx, []string{jobID})
		if err != nil {
			t.Fatalf("ListJobLabels: %v", err)
		}
		var names []string
		for _, l := range byJob[jobID] {
			if l.ID == maya.ID {
				t.Fatalf("job labels after the delete = %+v, still carrying the deleted label", byJob[jobID])
			}
			names = append(names, l.Name)
		}
		if !slices.Equal(names, []string{"lighting"}) {
			t.Fatalf("job labels after the delete = %v, want [lighting]", names)
		}
	case errors.Is(serr, store.ErrUnknownLabel):
	default:
		t.Fatalf("submission: %v, want success or ErrUnknownLabel", serr)
	}
	raw, err := sql.Open("pgx", st.DSNForTest())
	if err != nil {
		t.Fatalf("open a separate connection: %v", err)
	}
	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close the separate connection: %v", err)
		}
	})
	var dangling int
	if err := raw.QueryRowContext(ctx, `
SELECT COUNT(*) FROM job_labels jl WHERE NOT EXISTS (SELECT 1 FROM labels l WHERE l.id = jl.label_id)`).Scan(&dangling); err != nil {
		t.Fatalf("count dangling job labels: %v", err)
	}
	if dangling != 0 {
		t.Fatalf("%d job_labels rows name a label that does not exist", dangling)
	}
	if !waited {
		t.Error("the label delete did not wait for the submission that resolved the label: " +
			"the submission does not lock the labels it links FOR SHARE")
	}
}
