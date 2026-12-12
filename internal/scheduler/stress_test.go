// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// The concurrent store stress test. Racers run the store's atomic task and
// worker operations concurrently against one job whose tasks claim capped
// usage pools, on a real store, and a monitor racing alongside them checks the
// invariants on the snapshots it reads. It runs on both backends. SQLite
// serializes writers, so TestConcurrentStress_SQLite cannot exercise races that
// only concurrent writers could produce; what it catches, non-deterministically,
// is an operation whose own transaction leaves the database in a state the
// invariants forbid, or two operations whose composition does.
// TestConcurrentStress_Postgres runs the same schedule where writers are
// concurrent, so the races SQLite's single writer hides are live there.
//
// The run is a sequence of rounds. In each round every racer due that round
// makes one call, all of them started together so they race, and the next round
// starts when the last of them returns. How much a run does, and what each
// racer is offered to work on, is therefore a function of the round count and
// not of how fast the host is: a run on a fast host does the same work, faster.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" driver for the history connection

	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/sqlite"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/ws"
)

const (
	// stressTasks is the number of tasks in the stressed job.
	stressTasks = 24
	// stressSilentEvery makes every stressSilentEvery-th task silent: no
	// reporter ever reports on it (see [stressRun.silent]).
	stressSilentEvery = 6
	// stressMinRounds is how many rounds every run makes. It sets the run's
	// volume, not its duration: about 8 s under -race on a slow Windows host,
	// under a second without -race.
	stressMinRounds = 200
	// stressMaxRounds bounds a run in which some racer has not yet taken effect
	// by stressMinRounds (see [stressRun.missing]). Reaching it fails the test.
	stressMaxRounds = 3000
)

// stressPoolCaps are the caps of the two usage pools. Every lease claims the
// first; leases of odd-numbered tasks claim the second as well, so a lease
// takes one or two pools in one transaction.
var stressPoolCaps = []int{3, 2}

// stressHistoryDDL records every committed change of a task's status, in
// commit order, so the test can replay each task's whole history afterwards.
// It is test-local: the triggers are installed on the test's own database and
// only append to their own table.
var stressHistoryDDL = []string{
	`CREATE TABLE stress_task_history (
		seq         INTEGER PRIMARY KEY AUTOINCREMENT,
		task_id     TEXT NOT NULL,
		from_status TEXT,
		to_status   TEXT NOT NULL)`,
	`CREATE TRIGGER stress_task_inserted AFTER INSERT ON tasks BEGIN
		INSERT INTO stress_task_history (task_id, from_status, to_status) VALUES (NEW.id, NULL, NEW.status);
	END`,
	`CREATE TRIGGER stress_task_moved AFTER UPDATE OF status ON tasks
	WHEN OLD.status IS NOT NEW.status BEGIN
		INSERT INTO stress_task_history (task_id, from_status, to_status) VALUES (NEW.id, OLD.status, NEW.status);
	END`,
}

// stressHistoryDDLPostgres is stressHistoryDDL for PostgreSQL. A row's history
// stays in commit order per task: two writers of one task row serialize on its
// lock, so the second's trigger fires after the first committed.
var stressHistoryDDLPostgres = []string{
	`CREATE TABLE stress_task_history (
		seq         BIGSERIAL PRIMARY KEY,
		task_id     TEXT NOT NULL,
		from_status TEXT,
		to_status   TEXT NOT NULL)`,
	`CREATE FUNCTION stress_task_history_fn() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF TG_OP = 'INSERT' THEN
			INSERT INTO stress_task_history (task_id, from_status, to_status) VALUES (NEW.id, NULL, NEW.status);
		ELSE
			INSERT INTO stress_task_history (task_id, from_status, to_status) VALUES (NEW.id, OLD.status, NEW.status);
		END IF;
		RETURN NEW;
	END $$`,
	`CREATE TRIGGER stress_task_inserted AFTER INSERT ON tasks FOR EACH ROW EXECUTE FUNCTION stress_task_history_fn()`,
	`CREATE TRIGGER stress_task_moved AFTER UPDATE OF status ON tasks FOR EACH ROW
		WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION stress_task_history_fn()`,
}

// stressRetryArrows are the task arrows the history may contain beyond
// [store.ValidateTaskTransition]'s table. The table is the arrow set a
// single-task status write is checked against (CompleteTaskAttempt's), which
// never revives a terminal task ("terminal states have no outgoing
// transitions"). RetryTasks is the one bulk path that does, by
// design: it revives failed and canceled tasks, pending under a step that
// ResolveDependencies will release and ready under a step that is already ready
// ([store.TaskStore.RetryTasks]). Every other bulk path (reclaim,
// offline reclaim, requeue, cancel, step release) writes an arrow the table
// lists.
var stressRetryArrows = map[[2]store.TaskStatus]bool{
	{store.TaskStatusFailed, store.TaskStatusPending}:   true,
	{store.TaskStatusCanceled, store.TaskStatusPending}: true,
	{store.TaskStatusFailed, store.TaskStatusReady}:     true,
	{store.TaskStatusCanceled, store.TaskStatusReady}:   true,
}

// stressFixture is the seeded world the stress test races over.
type stressFixture struct {
	jobID   string
	stepID  string
	farmID  string
	taskIDs []string
	pools   []store.UsagePool
	workers []string
}

// stressCounts tallies what each racer achieved, so the test can show it
// actually raced rather than passing on an idle database.
type stressCounts struct {
	leased, leaseLost, leasePoolFull, leaseOther atomic.Int64
	reportsRejected                              atomic.Int64
	taskCancels, jobCancels                      atomic.Int64
	reaped, offlined, offlineReclaimed           atomic.Int64
	retries, revived                             atomic.Int64
	snapshots                                    atomic.Int64

	// The report and reclaim paths: reports on an attempt already closed,
	// worker-shutdown reclaims, graceful deregisters (applied, and ignored
	// because they name a process a later registration replaced), and restart
	// reclaims.
	staleReports, shutdownReclaims         atomic.Int64
	deregisterReclaims, deregistersIgnored atomic.Int64
	restartReclaims                        atomic.Int64

	// reconcileReclaims counts open attempts reclaimed by the reconciliation
	// racer (ListOpenAttempts, then ReclaimTaskAttempt).
	reconcileReclaims atomic.Int64

	// reports counts applied reports by status; its keys are fixed up front,
	// so concurrent readers of the map itself need no lock.
	reports map[string]*atomic.Int64
}

// stressRacer is one entry of the round schedule: fn runs, with the round
// number, in every round where round%every == offset.
type stressRacer struct {
	every, offset int
	fn            func(round int)
}

// stressStore is the store the stress run races: any backend with the I3
// diagnostic.
type stressStore interface {
	store.Store
	storetest.InvariantChecker
}

// stressRun is one run of the stress test.
type stressRun struct {
	t      *testing.T
	st     stressStore
	db     *sql.DB             // a second connection to the same database: history and diagnostics
	rebind func(string) string // rewrites a query's single "?" into the history connection's placeholder form
	s      *Scheduler
	fx     stressFixture
	// reportedBy[g] is reporter g's scheduler. Two schedulers share the store as
	// two server processes on one database would (handlers inside one server
	// share one *Scheduler): reporter 0's lets every failure go terminal and
	// reporter 1's requeues a task until its third failure, so both arms of the
	// failure fork race (a cancel and the retry after it reset a task's failure
	// count too often for one policy to reach both).
	reportedBy [2]*Scheduler
	counts     stressCounts

	// failed is set by the first failure, which alone is reported (what fails
	// after it is usually its consequence); the run stops after that round.
	failed atomic.Bool

	// instances[w] lists the instance IDs the restart racer registered worker w
	// with, oldest first; the deregister racer names the latest or the one
	// before it. Guarded by instancesMu.
	instancesMu sync.Mutex
	instances   map[string][]string
}

// TestConcurrentStress_SQLite races leases, CancelJob, CancelTask, the
// reaper, OfflineStaleWorker, RetryTasks (through RetryJob), worker reports,
// and the report and reclaim paths (a report on an attempt already closed, a
// worker-shutdown report, a graceful deregister from the current or a replaced
// process, a restart's re-registration, and reconciliation's reclaim of a
// listed open attempt) against one job with capped usage
// pools, on the real SQLite store. While they run, a monitor racing alongside
// asserts on every snapshot it reads that invariant I3 holds, no pool is over
// its cap, no task has two open attempts and no task out of flight has an open
// one; afterwards the test asserts the same again and that every task's whole
// status history is made of legal arrows, and fails a run in which any racer
// never took effect. It cannot exercise races that need concurrent writers,
// because SQLite serializes writes; it catches regressions inside one
// operation or a composition of them non-deterministically.
//
// TestConcurrentStress_SQLite runs in make test, with or without -race.
// TestConcurrentStress_Postgres runs the same schedule where writers are
// concurrent, when PostgreSQL is configured.
func TestConcurrentStress_SQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test: races the store's atomic operations on SQLite")
	}
	path := t.TempDir() + "/test.db"
	st, err := sqlite.Open(t.Context(), path, sqlite.DefaultOptions())
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})
	runStress(t, st, openStressHistory(t, path), func(q string) string { return q })
}

// TestConcurrentStress_Postgres is the stress run on PostgreSQL, where writers
// are concurrent: the races SQLite's single writer hides are live here.
//
// It skips under SQI_TEST_PG_FORCE_TX_RETRY=1: with every transaction
// rehearsed once, the restart-reclaim liveness check can starve and hit its
// 3000-round cap.
func TestConcurrentStress_Postgres(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test")
	}
	if os.Getenv("SQI_TEST_PG_FORCE_TX_RETRY") == "1" {
		t.Skip("under rehearsal the restart-reclaim liveness check can starve and hit its 3000-round cap")
	}
	st := storetest.Postgres(t)
	db, err := sql.Open("pgx", st.DSNForTest())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close history connection: %v", err)
		}
	})
	for _, ddl := range stressHistoryDDLPostgres {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatalf("install task history: %v", err)
		}
	}
	// rebind rewrites only the first "?": every history query has exactly one.
	runStress(t, st, db, func(q string) string { return strings.Replace(q, "?", "$1", 1) })
	t.Logf("transaction retries: %d", st.TxRetries())
}

// runStress races the schedule on st, whose task history db records (its
// triggers installed before this seeds the fixture); rebind turns a query's
// single "?" placeholder into db's form.
func runStress(t *testing.T, st stressStore, db *sql.DB, rebind func(string) string) {
	t.Helper()
	r := &stressRun{
		t:      t,
		st:     st,
		db:     db,
		rebind: rebind,
		s:      newStressScheduler(t, st, 1),
		fx:     seedStressJob(t, st, stressTasks),
	}
	r.reportedBy = [2]*Scheduler{r.s, newStressScheduler(t, st, 3)}
	r.instances = map[string][]string{}
	r.counts.reports = map[string]*atomic.Int64{}
	for _, s := range []string{"running", "succeeded", "failed", "canceled"} {
		r.counts.reports[s] = &atomic.Int64{}
	}

	start := time.Now()
	rounds := r.run()
	r.logCounts(rounds, time.Since(start))
	if t.Failed() {
		return
	}
	r.checkSnapshot("after the run")
	assertAtMostOneOpenAttempt(t, st, r.fx.taskIDs)
	r.assertLegalHistory()
}

// ── the round schedule ───────────────────────────────────────────────────────

// schedule is who races in which rounds. Leases, reports and the monitor run
// every round; the rest run often enough to give every other racer work and
// rarely enough that work stays in flight (a job cancel cancels every task).
//
// CancelJob runs in an even round, where no retry runs, and never in round 0.
// Once it commits nothing in its round can revive a task (only a retry does),
// and the cancel has already finalized the job's steps in its own transaction,
// so the next round's retry returns every task to ready (see
// [stressRun.retry]). The schedule keeps a retry out of the cancel's round so
// that the two never interleave.
func (r *stressRun) schedule() []stressRacer {
	return []stressRacer{
		{1, 0, func(n int) { r.leaseOne(0, n) }},
		{1, 0, func(n int) { r.leaseOne(1, n) }},
		{1, 0, func(n int) { r.reportOne(0, n) }},
		{1, 0, func(n int) { r.reportOne(1, n) }},
		{1, 0, func(int) { r.checkSnapshot("during the run") }},
		{3, 0, r.cancelTask},
		{30, 28, r.cancelJob},
		{3, 1, r.reap},
		{2, 0, r.offline},
		{2, 1, r.retry},
		{3, 2, r.staleReport},
		{4, 1, r.shutdownOne},
		{4, 3, r.deregister},
		{6, 5, r.restart},
		{4, 2, r.reconcile},
	}
}

// run makes the rounds and returns how many it made. It stops after
// stressMinRounds once every racer has taken effect, and fails the test if one
// still has not by stressMaxRounds.
func (r *stressRun) run() int {
	racers := r.schedule()
	for round := range stressMaxRounds {
		var wg sync.WaitGroup
		for _, rc := range racers {
			if round%rc.every == rc.offset {
				wg.Go(func() { rc.fn(round) })
			}
		}
		wg.Wait()
		if r.failed.Load() {
			return round + 1
		}
		if round+1 >= stressMinRounds && len(r.missing()) == 0 {
			return round + 1
		}
	}
	r.failf("after %d rounds the stress run had made no %s: it did not race what it claims to",
		stressMaxRounds, strings.Join(r.missing(), ", "))
	return stressMaxRounds
}

// missing names the racers that have not taken effect yet. Each is offered
// work by construction every few rounds, whatever the host's speed, so a run
// reaching stressMaxRounds with one missing means it is broken, not slow:
//   - leases: the job starts with every task ready and both pools empty, and
//     retry returns canceled and failed tasks to ready all through the run;
//   - pool-full refusals: the silent tasks are all odd, so each claims both
//     pools, and they stay assigned until something reclaims them (the reaper
//     runs every third round); two of them fill the second pool;
//   - running and terminal reports: two reporters every round, each looking
//     for a task in flight that is not silent;
//   - reaper reclaims: a silent task's assignment is never reported, so it
//     stays assigned until the reaper (every third round, cutoff "now", so
//     every assignment committed before its call is eligible with no clock
//     aging), an offline sweep of its worker or a cancel takes it;
//   - offline reclaims: every second round one worker, in turn, is swept, and
//     leases go to the workers in turn, silent tasks included;
//   - retry revivals: every third round CancelTask cancels a task in turn, and
//     reporter 0 lets a failure go terminal;
//   - stale reports: every reclaim, cancel and failure closes an attempt, and
//     every third round a report is sent on the latest attempt already closed;
//   - shutdown, deregister and restart reclaims: leases keep putting tasks on
//     every worker, and each racer looks for one in flight (shutdown) or takes
//     a worker in turn (deregister, restart);
//   - ignored deregisters: the restart racer gives each worker a new instance
//     ID in turn, and every other deregister names the one before it;
//   - reconciliation reclaims: the silent tasks hold their assignments until
//     something takes them back, so an open attempt is nearly always listed.
//
// Not listed, because their counts are fixed by the schedule and so prove
// nothing: the CancelTask, CancelJob and RetryJob calls (their effect is the
// revivals above and the arrows in the history), and the offline sweeps
// marked, since each sweep re-arms its worker as stale immediately before.
// Rejected reports are not listed either: they need a racer to move a task
// between the reporter's read and its write, which is a timing, not a schedule.
func (r *stressRun) missing() []string {
	c := &r.counts
	var out []string
	for _, k := range []struct {
		name string
		n    int64
	}{
		{"leases", c.leased.Load()},
		{"pool-full lease refusals", c.leasePoolFull.Load()},
		{"running reports applied", c.reports["running"].Load()},
		{"terminal reports applied", c.reports["succeeded"].Load() + c.reports["failed"].Load() + c.reports["canceled"].Load()},
		{"tasks reclaimed by the reaper", c.reaped.Load()},
		{"tasks reclaimed by an offline sweep", c.offlineReclaimed.Load()},
		{"tasks revived by retry", c.revived.Load()},
		{"reports on a closed attempt", c.staleReports.Load()},
		{"tasks reclaimed by a shutdown report", c.shutdownReclaims.Load()},
		{"tasks reclaimed by a deregister", c.deregisterReclaims.Load()},
		{"deregisters from a replaced process ignored", c.deregistersIgnored.Load()},
		{"tasks reclaimed by a restart", c.restartReclaims.Load()},
		{"tasks reclaimed by reconciliation", c.reconcileReclaims.Load()},
	} {
		if k.n == 0 {
			out = append(out, k.name)
		}
	}
	return out
}

// ── racers ───────────────────────────────────────────────────────────────────

// silent reports whether task idx is one no reporter ever reports on, as if
// its worker died without a word: only the reaper, an offline sweep or a
// cancel can take its assignment back.
func silent(idx int) bool { return idx%stressSilentEvery == stressSilentEvery-1 }

// leaseOne is leaser g's lease in round n: it leases a task it last saw ready
// to the fixture's workers in turn, claiming one or two pools. Aiming at a
// ready task makes most leases contend for real work rather than bounce off a
// task in flight; the task may still be gone by the time the lease runs.
func (r *stressRun) leaseOne(g, n int) {
	if idx, ok := r.find((n*5+g*11)%stressTasks, false, store.TaskStatusReady); ok {
		r.lease(idx, r.fx.workers[(n+g)%len(r.fx.workers)])
	}
}

// find returns the first task, scanning from start and passing over the silent
// tasks when skipSilent, whose status is one of want when read. The read is
// unlocked and only a hint.
func (r *stressRun) find(start int, skipSilent bool, want ...store.TaskStatus) (int, bool) {
	for k := range stressTasks {
		idx := (start + k) % stressTasks
		if skipSilent && silent(idx) {
			continue
		}
		task, err := r.st.GetTask(r.t.Context(), r.fx.taskIDs[idx])
		if !r.expect("GetTask", err) {
			return 0, false
		}
		if slices.Contains(want, task.Status) {
			return idx, true
		}
	}
	return 0, false
}

// lease leases task idx to workerID. Every lease outcome is legitimate under
// contention and is counted; only an error fails the test.
func (r *stressRun) lease(idx int, workerID string) {
	claims := []store.UsagePoolClaim{{ClaimID: uuid.NewString(), PoolID: r.fx.pools[0].ID, PoolName: r.fx.pools[0].Name}}
	if idx%2 == 1 {
		claims = append(claims, store.UsagePoolClaim{ClaimID: uuid.NewString(), PoolID: r.fx.pools[1].ID, PoolName: r.fx.pools[1].Name})
	}
	res, err := r.st.LeaseTask(r.t.Context(), store.LeaseRequest{
		TaskID: r.fx.taskIDs[idx], WorkerID: workerID, AttemptID: uuid.NewString(), Now: time.Now().UTC(), Claims: claims,
	})
	if !r.expect("LeaseTask", err) {
		return
	}
	switch res.Outcome {
	case store.LeaseLeased:
		r.counts.leased.Add(1)
	case store.LeaseLost:
		r.counts.leaseLost.Add(1)
	case store.LeasePoolFull:
		r.counts.leasePoolFull.Add(1)
	default:
		r.counts.leaseOther.Add(1)
	}
}

// reportOne is reporter g's report in round n. The reporters play the workers:
// for a task in flight that is not silent they report on the task's latest
// attempt, "running" for half the assigned ones and otherwise a terminal
// status, through the scheduler's own report handler (so a failure runs the
// auto-retry fork and a terminal report finalizes the step and job).
func (r *stressRun) reportOne(g, n int) {
	if idx, ok := r.find((n*7+g*13)%stressTasks, true, store.TaskStatusAssigned, store.TaskStatusRunning); ok {
		r.report(g, idx, n)
	}
}

// report has reporter g report on task idx's latest attempt; i picks the status
// (see [stressReport]). Nothing serializes it against a lease or another
// report, as nothing does between real workers: between the read of the latest
// attempt and the report, the reaper or an offline sweep may close that attempt
// and a lease may replace it, so the report arrives late from a superseded
// attempt, as an old worker's would. A terminal report from it is refused by
// the store (CompleteTaskAttempt checks that the attempt is the task's latest),
// and a failure report whose attempt was already closed is discarded by the
// failure fork (failureReportStillCurrent). The requeue is guarded on the
// attempt, so a reclaim and a new lease landing between
// RecordTaskFailure and RequeueTaskForRetry leave the new lease alone.
func (r *stressRun) report(g, idx, i int) {
	ctx := r.t.Context()
	task, err := r.st.GetTask(ctx, r.fx.taskIDs[idx])
	if !r.expect("GetTask", err) {
		return
	}
	if task.Status != store.TaskStatusAssigned && task.Status != store.TaskStatusRunning {
		return
	}
	// A task in flight always has an attempt, so ErrNotFound is a failure here.
	attempt, err := r.st.LatestTaskAttempt(ctx, task.ID)
	if !r.expect("LatestTaskAttempt", err) || attempt.Status != store.AttemptStatusRunning {
		return
	}
	m := stressReport(task, attempt, i)
	err = r.reportedBy[g].processTaskStatus(ctx, attempt.WorkerID, m, time.Now().UTC(), time.Now().UTC())
	if errors.Is(err, store.ErrInvalidTransition) {
		// The task moved on first (reclaimed, canceled, or already terminal):
		// the scheduler refuses the report and the consumer would ack it.
		r.counts.reportsRejected.Add(1)
		return
	}
	if r.expect("processTaskStatus "+m.Status, err) {
		r.counts.reports[m.Status].Add(1)
	}
}

// stressReport builds report number i on attempt: "running" for every other
// assigned task, otherwise succeeded, failed, failed or canceled in turn
// (failures weighted up so the auto-retry fork runs, and succeeded kept rare
// because it is the one status nothing revives).
func stressReport(task store.Task, attempt store.TaskAttempt, i int) protocol.TaskStatusMsg {
	m := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, Type: protocol.TypeTaskStatus,
		TaskID: task.ID, AttemptID: attempt.ID, JobID: task.JobID, At: time.Now().UTC(),
	}
	if task.Status == store.TaskStatusAssigned && i%2 == 0 {
		m.Status = "running"
		return m
	}
	m.Status = []string{"succeeded", "failed", "failed", "canceled"}[(i/2)%4]
	switch m.Status {
	case "succeeded":
		zero := 0
		m.ExitCode = &zero
	case "failed":
		one := 1
		m.ExitCode = &one
		m.Message = "stress failure"
	}
	return m
}

func (r *stressRun) cancelTask(n int) {
	r.counts.taskCancels.Add(1)
	r.expect("CancelTask", r.s.CancelTask(r.t.Context(), r.fx.taskIDs[(n*3)%stressTasks]))
}

func (r *stressRun) cancelJob(int) {
	r.counts.jobCancels.Add(1)
	r.expect("CancelJob", r.s.CancelJob(r.t.Context(), r.fx.jobID))
}

// reap runs the reaper with a cutoff of now, so every assignment committed
// before the call is stale: what it is offered depends on the schedule, not on
// how long an assignment has been waiting by the clock.
func (r *stressRun) reap(int) {
	reclaimed, err := r.st.ReclaimStaleAssignedTasks(r.t.Context(), time.Now().UTC(), nil)
	if r.expect("ReclaimStaleAssignedTasks", err) {
		r.counts.reaped.Add(int64(len(reclaimed)))
	}
}

// offline re-arms one worker as online with a heartbeat a minute old, then
// sweeps it, so the offline reclaim races leases and reports on that worker.
func (r *stressRun) offline(n int) {
	ctx := r.t.Context()
	id := r.fx.workers[n%len(r.fx.workers)]
	old := time.Now().UTC().Add(-time.Minute)
	if _, _, err := r.st.RegisterWorker(ctx, store.Worker{
		ID: id, FarmID: r.fx.farmID, Hostname: id, Status: store.WorkerStatusOnline, LastHeartbeatAt: &old,
	}); !r.expect("RegisterWorker", err) {
		return
	}
	now := time.Now().UTC()
	reclaimed, marked, err := r.st.OfflineStaleWorker(ctx, id, now, now)
	if !r.expect("OfflineStaleWorker", err) {
		return
	}
	if marked {
		r.counts.offlined.Add(1)
	}
	r.counts.offlineReclaimed.Add(int64(len(reclaimed)))
}

// retry retries the job (RetryJob, which calls the store's RetryTasks). A job
// cancel finalizes the job's steps and a single-task cancel drives step
// completion, so nothing is needed between a cancel and this retry.
func (r *stressRun) retry(int) {
	n, err := r.s.RetryJob(r.t.Context(), r.fx.jobID)
	if r.expect("RetryJob", err) {
		r.counts.retries.Add(1)
		r.counts.revived.Add(int64(n))
	}
}

// staleReport sends a report on task idx's latest attempt that is already
// closed, as a worker whose attempt was reaped, reclaimed, canceled or failed
// would send late: "running", then a terminal status, in turn. The store must
// refuse it, so the closed attempt must come out of the call exactly as it went
// in (a closed attempt is never rewritten); the invariants and the history
// check the rest.
func (r *stressRun) staleReport(n int) {
	ctx := r.t.Context()
	for k := range stressTasks {
		idx := (n*5 + k) % stressTasks
		attempts, err := r.st.ListTaskAttempts(ctx, r.fx.taskIDs[idx])
		if !r.expect("ListTaskAttempts", err) {
			return
		}
		for _, a := range slices.Backward(attempts) {
			if a.Status != store.AttemptStatusRunning {
				r.sendStaleReport(a, n)
				return
			}
		}
	}
}

// sendStaleReport sends report number n on closed attempt a and checks the
// attempt was left as it was.
func (r *stressRun) sendStaleReport(a store.TaskAttempt, n int) {
	ctx := r.t.Context()
	task, err := r.st.GetTask(ctx, a.TaskID)
	if !r.expect("GetTask", err) {
		return
	}
	m := stressReport(task, a, n)
	if n%2 == 0 {
		m.Status, m.ExitCode, m.Message = "running", nil, ""
	}
	err = r.s.processTaskStatus(ctx, a.WorkerID, m, time.Now().UTC(), time.Now().UTC())
	if err != nil && !errors.Is(err, store.ErrInvalidTransition) {
		r.expect("processTaskStatus (stale) "+m.Status, err)
		return
	}
	after, err := r.st.GetTaskAttempt(ctx, a.ID)
	if !r.expect("GetTaskAttempt", err) {
		return
	}
	if after.Status != a.Status || after.Message != a.Message {
		r.failf("a stale %q report rewrote closed attempt %s of task %s: %s/%q became %s/%q",
			m.Status, a.ID, a.TaskID, a.Status, a.Message, after.Status, after.Message)
		return
	}
	r.counts.staleReports.Add(1)
}

// shutdownOne has the worker holding a task in flight report it "failed" with
// the worker_shutdown message, through the scheduler's own report handler, as
// a worker stopping mid-task does: the task goes back to ready with no retry
// consumed (ReclaimTaskAttempt). It is counted when the attempt was closed with
// the shutdown message, which only this racer's report writes.
func (r *stressRun) shutdownOne(n int) {
	ctx := r.t.Context()
	idx, ok := r.find((n*3)%stressTasks, false, store.TaskStatusAssigned, store.TaskStatusRunning)
	if !ok {
		return
	}
	attempt, err := r.st.LatestTaskAttempt(ctx, r.fx.taskIDs[idx])
	if !r.expect("LatestTaskAttempt", err) || attempt.Status != store.AttemptStatusRunning {
		return
	}
	one := 1
	m := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, Type: protocol.TypeTaskStatus,
		TaskID: attempt.TaskID, AttemptID: attempt.ID, JobID: r.fx.jobID, At: time.Now().UTC(),
		Status: "failed", ExitCode: &one, HandBack: protocol.MessageWorkerShutdown,
	}
	if err := r.s.processTaskStatus(ctx, attempt.WorkerID, m, time.Now().UTC(), time.Now().UTC()); err != nil && !errors.Is(err, store.ErrInvalidTransition) {
		r.expect("processTaskStatus (shutdown)", err)
		return
	}
	after, err := r.st.GetTaskAttempt(ctx, attempt.ID)
	if r.expect("GetTaskAttempt", err) && after.Message == store.FailureReasonWorkerShutdown {
		r.counts.shutdownReclaims.Add(1)
	}
}

// deregister takes one worker, in turn, through a graceful deregister
// (OfflineWorker), naming the worker's latest instance ID in even rounds and
// the one before it in odd rounds, so a deregister from a process a later
// registration replaced races the rest: it must be ignored. The offline racer
// brings the worker back online.
func (r *stressRun) deregister(n int) {
	id := r.fx.workers[(n/4)%len(r.fx.workers)]
	r.instancesMu.Lock()
	ids := r.instances[id]
	instance := ""
	switch {
	case (n/4)%2 == 0 && len(ids) > 0:
		instance = ids[len(ids)-1]
	case (n/4)%2 == 1 && len(ids) > 1:
		instance = ids[len(ids)-2]
	}
	r.instancesMu.Unlock()
	reclaimed, offlined, err := r.st.OfflineWorker(r.t.Context(), id, instance, time.Now().UTC())
	if !r.expect("OfflineWorker", err) {
		return
	}
	if !offlined {
		r.counts.deregistersIgnored.Add(1)
	}
	r.counts.deregisterReclaims.Add(int64(len(reclaimed)))
}

// restart re-registers one worker, in turn, with a fresh instance ID, as a
// restarted worker process does: the registration reclaims whatever the
// previous process held (RegisterWorker's restart reclaim).
func (r *stressRun) restart(n int) {
	id := r.fx.workers[(n/6)%len(r.fx.workers)]
	instance := uuid.NewString()
	now := time.Now().UTC()
	// Registered under the lock, so the deregister racer never names as the
	// latest an instance ID the store has not stored yet.
	r.instancesMu.Lock()
	defer r.instancesMu.Unlock()
	_, reg, err := r.st.RegisterWorker(r.t.Context(), store.Worker{
		ID: id, FarmID: r.fx.farmID, Hostname: id, Status: store.WorkerStatusOnline,
		LastHeartbeatAt: &now, InstanceID: instance,
	})
	if !r.expect("RegisterWorker (restart)", err) {
		return
	}
	r.instances[id] = append(r.instances[id], instance)
	r.counts.restartReclaims.Add(int64(len(reg.Reclaimed)))
}

// reconcile is the server's reconciliation write racing the rest: it lists the
// open attempts, as the heartbeat sweep's reconcileAttempts does, and reclaims
// one of them, picked by the round, as it does an attempt whose live worker has
// stopped reporting it. Between the list and the reclaim the attempt may be
// completed, failed, canceled, reaped or swept; ReclaimTaskAttempt re-checks
// that it is still open under the job's anchor and reports false if not.
func (r *stressRun) reconcile(n int) {
	ctx := r.t.Context()
	open, err := r.st.ListOpenAttempts(ctx)
	if !r.expect("ListOpenAttempts", err) || len(open) == 0 {
		return
	}
	a := open[n%len(open)]
	reclaimed, err := r.st.ReclaimTaskAttempt(ctx, a.AttemptID, a.TaskID, store.FailureReasonWorkerShutdown, time.Now().UTC())
	if r.expect("ReclaimTaskAttempt", err) && reclaimed {
		r.counts.reconcileReclaims.Add(1)
	}
}

// ── control ──────────────────────────────────────────────────────────────────

// expect reports whether err is nil. Any error is unexpected: every outcome a
// race can legitimately produce is a typed result, not an error (a lease that
// loses is LeaseLost, a cancel that loses to completion returns nil, a sweep
// that finds a fresh heartbeat returns marked=false), and the one typed error
// a racer tolerates, a refused report, is handled by its caller. It fails the
// test, and the run stops after the current round, otherwise.
func (r *stressRun) expect(op string, err error) bool {
	if err == nil {
		return true
	}
	r.failf("%s: unexpected error under contention: %v", op, err)
	return false
}

// ── invariants ───────────────────────────────────────────────────────────────

// checkSnapshot asserts the invariants on the committed state it reads: I3, no
// pool over its cap, no task with two open attempts, and no open attempt on a
// task that is not in flight. Each check is one statement, so it sees one
// consistent snapshot, and every committed state must satisfy them because each
// store operation keeps them inside its transaction.
//
// The last check is the other half of "a task is held by at most one attempt":
// an operation that returns a task to ready, or ends it, without closing its
// attempt leaves an attempt open on a task nothing holds. I3 cannot see that
// (the attempt is open, so its claims are legitimately active), and the
// two-attempts check sees it only if the task is leased again while the stale
// attempt still holds its pool slots, which those slots usually prevent.
func (r *stressRun) checkSnapshot(when string) {
	if r.failed.Load() {
		return
	}
	r.counts.snapshots.Add(1)
	ctx := r.t.Context()
	v, err := r.st.ClaimInvariantViolations(ctx)
	if !r.expect("ClaimInvariantViolations", err) {
		return
	}
	if len(v) != 0 {
		r.failf("%s: invariant I3 violated (an active claim on a closed attempt or a terminal task):\n%s", when, r.describeClaims(v))
		return
	}
	for i, pool := range r.fx.pools {
		n, err := r.st.ActiveClaimCount(ctx, pool.ID)
		if !r.expect("ActiveClaimCount", err) {
			return
		}
		if n > stressPoolCaps[i] {
			r.failf("%s: pool %s has %d active claims, cap %d", when, pool.Name, n, stressPoolCaps[i])
			return
		}
	}
	held, err := r.taskIDs(ctx, sqlStressTasksHeldTwice)
	if !r.expect("held-twice query", err) {
		return
	}
	if len(held) != 0 {
		r.failf("%s: tasks held twice (two running attempts): %v", when, held)
		return
	}
	stray, err := r.taskIDs(ctx, sqlStressOpenAttemptOffFlight)
	if !r.expect("stray-attempt query", err) {
		return
	}
	if len(stray) != 0 {
		r.failf("%s: tasks neither assigned nor running that still have a running attempt: %v", when, stray)
	}
}

// failf fails the test with the run's first failure; the run stops after the
// current round.
func (r *stressRun) failf(format string, args ...any) {
	if r.failed.CompareAndSwap(false, true) {
		r.t.Errorf(format, args...)
	}
}

const (
	// sqlStressTasksHeldTwice lists the tasks with more than one running attempt.
	sqlStressTasksHeldTwice = `SELECT task_id FROM task_attempts WHERE status = 'running'
		GROUP BY task_id HAVING COUNT(*) > 1 ORDER BY task_id`
	// sqlStressOpenAttemptOffFlight lists the tasks that are neither assigned nor
	// running but still have a running attempt.
	sqlStressOpenAttemptOffFlight = `SELECT DISTINCT a.task_id FROM task_attempts a JOIN tasks t ON t.id = a.task_id
		WHERE a.status = 'running' AND t.status NOT IN ('assigned', 'running') ORDER BY a.task_id`
)

// taskIDs runs query, which selects one task ID per row, on the history
// connection.
func (r *stressRun) taskIDs(ctx context.Context, query string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// describeClaims renders each violating claim with its attempt, its task, the
// task's attempts and the task's status history, which is what deciding the
// shape of a violation needs.
func (r *stressRun) describeClaims(ids []string) string {
	ctx := context.WithoutCancel(r.t.Context())
	hist, err := r.history(ctx)
	if err != nil {
		return fmt.Sprintf("  (task history unreadable: %v) claims %v", err, ids)
	}
	var b strings.Builder
	for _, id := range ids {
		var poolID, attemptID, attemptStatus, taskID, taskStatus sql.NullString
		err := r.db.QueryRowContext(ctx, r.rebind(`SELECT c.pool_id, c.task_attempt_id, a.status, a.task_id, t.status
			FROM usage_claims c LEFT JOIN task_attempts a ON a.id = c.task_attempt_id LEFT JOIN tasks t ON t.id = a.task_id
			WHERE c.id = ?`), id).Scan(&poolID, &attemptID, &attemptStatus, &taskID, &taskStatus)
		if err != nil {
			fmt.Fprintf(&b, "  claim %s: %v\n", id, err)
			continue
		}
		fmt.Fprintf(&b, "  claim %s pool %s: attempt %s (%s) of task %s (%s)\n",
			id, poolID.String, attemptID.String, attemptStatus.String, taskID.String, taskStatus.String)
		if !taskID.Valid {
			continue
		}
		attempts, err := r.st.ListTaskAttempts(ctx, taskID.String)
		if err != nil {
			fmt.Fprintf(&b, "    attempts: %v\n", err)
		}
		for _, a := range attempts {
			fmt.Fprintf(&b, "    attempt #%d %s on %s: %s\n", a.AttemptNumber, a.ID, a.WorkerID, a.Status)
		}
		fmt.Fprintf(&b, "    history: %s\n", strings.Join(hist[taskID.String], " "))
	}
	return b.String()
}

// history returns every task's status history as "from>to" steps in commit
// order, the first step of each being the seeding insert (">ready").
func (r *stressRun) history(ctx context.Context) (map[string][]string, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT task_id, COALESCE(from_status, ''), to_status FROM stress_task_history ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var id, from, to string
		if err := rows.Scan(&id, &from, &to); err != nil {
			return nil, err
		}
		out[id] = append(out[id], from+">"+to)
	}
	return out, rows.Err()
}

// assertLegalHistory replays each task's committed history (see
// [historyProblem]) and checks it ends in the task's current status. It
// reports the first problem of each task, with that task's whole history.
func (r *stressRun) assertLegalHistory() {
	t := r.t
	hist, err := r.history(t.Context())
	if err != nil {
		t.Fatalf("read task history: %v", err)
	}
	used := map[string]int{}
	for _, id := range r.fx.taskIDs {
		steps := hist[id]
		if problem := historyProblem(steps); problem != "" {
			t.Errorf("task %s: %s; history: %s", id, problem, strings.Join(steps, " "))
			continue
		}
		for _, s := range steps[1:] {
			used[s]++
		}
		_, last, _ := strings.Cut(steps[len(steps)-1], ">")
		if task := mustTaskOf(t, r.st, id); string(task.Status) != last {
			t.Errorf("task %s is %q but its history ends in %q: the history missed a write", id, task.Status, last)
		}
	}
	arrows := make([]string, 0, len(used))
	for a, n := range used {
		arrows = append(arrows, fmt.Sprintf("%s=%d", a, n))
	}
	sort.Strings(arrows)
	t.Logf("arrows exercised: %s", strings.Join(arrows, " "))
}

// historyProblem returns the first thing wrong with one task's history, or ""
// when it is legal: it must start with the seeding insert of a ready task,
// chain (each step leaves the status the previous step entered), and use only
// arrows the task table or [stressRetryArrows] allows.
func historyProblem(steps []string) string {
	if len(steps) == 0 || steps[0] != ">"+string(store.TaskStatusReady) {
		return "history does not start with the seeded insert >ready"
	}
	cur := string(store.TaskStatusReady)
	for i, s := range steps[1:] {
		from, to, _ := strings.Cut(s, ">")
		if from != cur {
			return fmt.Sprintf("step %d %q does not leave %q, the status the previous step entered", i+1, s, cur)
		}
		if !legalStressArrow(store.TaskStatus(from), store.TaskStatus(to)) {
			return fmt.Sprintf("step %d %q is not a legal arrow", i+1, s)
		}
		cur = to
	}
	return ""
}

func legalStressArrow(from, to store.TaskStatus) bool {
	return store.ValidateTaskTransition(from, to) == nil || stressRetryArrows[[2]store.TaskStatus{from, to}]
}

func (r *stressRun) logCounts(rounds int, elapsed time.Duration) {
	c := &r.counts
	r.t.Logf("stress run: %d rounds in %v: leases leased=%d lost=%d pool_full=%d other=%d; "+
		"reports running=%d succeeded=%d failed=%d canceled=%d rejected=%d; "+
		"cancels task=%d job=%d; reaped=%d; offline marked=%d reclaimed=%d; retries=%d revived=%d; "+
		"stale reports=%d; reclaimed by shutdown=%d deregister=%d restart=%d reconcile=%d; deregisters ignored=%d; snapshots=%d",
		rounds, elapsed.Round(time.Millisecond), c.leased.Load(), c.leaseLost.Load(), c.leasePoolFull.Load(), c.leaseOther.Load(),
		c.reports["running"].Load(), c.reports["succeeded"].Load(), c.reports["failed"].Load(), c.reports["canceled"].Load(),
		c.reportsRejected.Load(), c.taskCancels.Load(), c.jobCancels.Load(), c.reaped.Load(),
		c.offlined.Load(), c.offlineReclaimed.Load(), c.retries.Load(), c.revived.Load(),
		c.staleReports.Load(), c.shutdownReclaims.Load(), c.deregisterReclaims.Load(), c.restartReclaims.Load(), c.reconcileReclaims.Load(),
		c.deregistersIgnored.Load(), c.snapshots.Load())
}

// ── fixtures ─────────────────────────────────────────────────────────────────

// newStressScheduler builds a scheduler that lets a task fail maxAttempts
// times before its failure goes terminal, and requeues the earlier failures
// with no backoff, so the task is leasable again at once.
func newStressScheduler(t *testing.T, st store.Store, maxAttempts int) *Scheduler {
	t.Helper()
	cfg := DefaultConfig()
	cfg.RetryDelay = 0
	cfg.DefaultMaxAttempts = maxAttempts
	s := New(cfg, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), ws.NoopNotifier{}, nil)
	s.ctx = t.Context()
	return s
}

// openStressHistory opens a second connection to the database at path and
// installs the task-history triggers. It must run before the fixture is
// seeded, so every task's history starts with its insert.
func openStressHistory(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatalf("open history connection: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close history connection: %v", err)
		}
	})
	for _, ddl := range stressHistoryDDL {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatalf("install task history: %v", err)
		}
	}
	return db
}

// seedStressJob seeds one farm, queue, job and step with n ready tasks, the
// usage pools and four online workers.
func seedStressJob(t *testing.T, st store.Store, n int) stressFixture {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	farm, err := st.CreateFarm(ctx, store.Farm{ID: uuid.NewString(), Name: "stress"})
	if err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	queue, err := st.CreateQueue(ctx, store.Queue{ID: uuid.NewString(), FarmID: farm.ID, Name: "stress"})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	fx := stressFixture{farmID: farm.ID}
	for i, limit := range stressPoolCaps {
		pool, err := st.CreateUsagePool(ctx, store.UsagePool{ID: uuid.NewString(), Name: fmt.Sprintf("lic-%d", i), MaxConcurrent: limit})
		if err != nil {
			t.Fatalf("CreateUsagePool: %v", err)
		}
		fx.pools = append(fx.pools, pool)
	}
	sub := store.JobSubmission{Job: store.Job{
		ID: uuid.NewString(), FarmID: farm.ID, QueueID: queue.ID, Name: "stress",
		Status: store.JobStatusPending, TemplateFormat: store.TemplateFormatJSON,
	}}
	sub.Steps = []store.Step{{ID: uuid.NewString(), JobID: sub.Job.ID, Name: "s", Status: store.StepStatusReady}}
	fx.jobID, fx.stepID = sub.Job.ID, sub.Steps[0].ID
	for i := range n {
		task := store.Task{
			ID: uuid.NewString(), JobID: sub.Job.ID, StepID: fx.stepID, Name: fmt.Sprintf("t%d", i),
			Status: store.TaskStatusReady,
		}
		sub.Tasks = append(sub.Tasks, task)
		fx.taskIDs = append(fx.taskIDs, task.ID)
	}
	storetest.Submit(t, st, sub)
	for i := range 4 {
		id := fmt.Sprintf("stress-w%d", i)
		if _, _, err := st.RegisterWorker(ctx, store.Worker{
			ID: id, FarmID: farm.ID, Hostname: id, Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
		}); err != nil {
			t.Fatalf("RegisterWorker: %v", err)
		}
		fx.workers = append(fx.workers, id)
	}
	return fx
}

// assertAtMostOneOpenAttempt fails if any of taskIDs has more than one running
// attempt: a task must never be held twice.
func assertAtMostOneOpenAttempt(t *testing.T, st store.Store, taskIDs []string) {
	t.Helper()
	for _, id := range taskIDs {
		attempts, err := st.ListTaskAttempts(t.Context(), id)
		if err != nil {
			t.Fatalf("ListTaskAttempts: %v", err)
		}
		open := 0
		for _, a := range attempts {
			if a.Status == store.AttemptStatusRunning {
				open++
			}
		}
		if open > 1 {
			t.Fatalf("task %s has %d running attempts; a task must never be held twice", id, open)
		}
	}
}
