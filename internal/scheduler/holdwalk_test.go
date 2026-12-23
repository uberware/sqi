// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
)

// holdWait is the scheduler.hold_worker_after of the walk tests.
const holdWait = 10 * time.Minute

// holdOutcomes is every way a hold ends.
var holdOutcomes = []string{"leased", "blocked", "unbuildable", "gone", "taken_over", "worker", "expired"}

var errHoldStore = errors.New("store unavailable")

// holdStore counts the store calls of a lease walk and records whose walks they
// are. It can also fail one method, lose the leases of one task, and run a
// function after a read of the ready steps, of a step's ready tasks or of the
// workers, before the caller uses the result.
type holdStore struct {
	*leaseCallCounter

	walkers []string // the worker of each read of the ready steps, in order; guarded by mu

	afterList    func()
	afterWorkers func()
	afterTasks   func() // after the next read of a step's ready tasks
	fail         string // the method that fails
	lose         string // the task whose leases are lost
}

func (h *holdStore) failing(method string) error {
	if h.fail == method {
		return errHoldStore
	}
	return nil
}

func (h *holdStore) ListReadySteps(
	ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	if err := h.failing("ListReadySteps"); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.walkers = append(h.walkers, workerID)
	h.mu.Unlock()
	rows, err := h.leaseCallCounter.ListReadySteps(ctx, farmID, queueIDs, workerID, now, after, limit)
	if f := h.afterList; f != nil {
		h.afterList = nil
		f()
	}
	return rows, err
}

func (h *holdStore) ListWorkers(ctx context.Context, opts store.ListWorkersOptions) (store.Page[store.Worker], error) {
	if err := h.failing("ListWorkers"); err != nil {
		return store.Page[store.Worker]{}, err
	}
	page, err := h.leaseCallCounter.ListWorkers(ctx, opts)
	if f := h.afterWorkers; f != nil {
		h.afterWorkers = nil
		f()
	}
	return page, err
}

func (h *holdStore) ListReadyTasksInStep(
	ctx context.Context, stepID string, requiredCores int, workerID string, now time.Time, after store.TaskCursor, limit int,
) ([]store.Task, error) {
	if err := h.failing("ListReadyTasksInStep"); err != nil {
		return nil, err
	}
	tasks, err := h.leaseCallCounter.ListReadyTasksInStep(ctx, stepID, requiredCores, workerID, now, after, limit)
	if f := h.afterTasks; f != nil {
		h.afterTasks = nil
		f()
	}
	return tasks, err
}

func (h *holdStore) GetJob(ctx context.Context, id string) (store.Job, error) {
	if err := h.failing("GetJob"); err != nil {
		return store.Job{}, err
	}
	return h.leaseCallCounter.GetJob(ctx, id)
}

func (h *holdStore) GetWorkerCommitment(ctx context.Context, id string) (store.WorkerCommitment, error) {
	h.count("GetWorkerCommitment")
	return h.leaseCallCounter.GetWorkerCommitment(ctx, id)
}

func (h *holdStore) ListProbingJobs(
	ctx context.Context, workerID string, now time.Time,
) ([]store.ProbingJob, *time.Time, error) {
	h.count("ListProbingJobs")
	return h.leaseCallCounter.ListProbingJobs(ctx, workerID, now)
}

func (h *holdStore) ListTasks(ctx context.Context, opts store.ListTasksOptions) (store.Page[store.Task], error) {
	if err := h.failing("ListTasks"); err != nil {
		return store.Page[store.Task]{}, err
	}
	h.count("ListTasks")
	return h.leaseCallCounter.ListTasks(ctx, opts)
}

func (h *holdStore) ListStorageLocations(ctx context.Context) ([]store.StorageLocation, error) {
	if err := h.failing("ListStorageLocations"); err != nil {
		return nil, err
	}
	h.count("ListStorageLocations")
	return h.leaseCallCounter.ListStorageLocations(ctx)
}

func (h *holdStore) SetTaskUnschedulableReason(ctx context.Context, id, reason string) (bool, error) {
	h.count("SetTaskUnschedulableReason")
	return h.leaseCallCounter.SetTaskUnschedulableReason(ctx, id, reason)
}

func (h *holdStore) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	if err := h.failing("LeaseTask"); err != nil {
		return store.LeaseResult{}, err
	}
	if req.TaskID == h.lose {
		return store.LeaseResult{Outcome: store.LeaseLost}, nil
	}
	return h.leaseCallCounter.LeaseTask(ctx, req)
}

// holdFixture is farm f1 with queue q1 and worker w1 (8 cores unless changed),
// and a scheduler that holds workers after its wait on a clock the test moves.
type holdFixture struct {
	st     *fake.Store
	walked *holdStore // st, as the scheduler reads it
	s      *Scheduler
	w      store.Worker
	offset atomic.Int64
}

// newHoldFixture builds the fixture for a hold_worker_after of wait, with
// mutate (nil for none) applied to w1 before it registers.
func newHoldFixture(t *testing.T, wait time.Duration, mutate func(*store.Worker)) *holdFixture {
	t.Helper()
	f := &holdFixture{st: newCheckedFake(t)}
	f.walked = &holdStore{leaseCallCounter: newLeaseCallCounter(f.st)}
	f.s = newMetricsScheduler(f.walked, &recordBus{}, "")
	f.s.holds = newWorkerHolds(wait, f.s.metrics.SchedulerWorkerHolds.Set)
	f.s.now = func() time.Time { return holdT0.Add(time.Duration(f.offset.Load())) }
	f.w = seedWalkFarm(t, f.st, func(w *store.Worker) {
		w.CPUCount = 8
		if mutate != nil {
			mutate(w)
		}
	})
	return f
}

func (f *holdFixture) advance(d time.Duration) { f.offset.Add(int64(d)) }

// submit submits one job of priority to q1 whose step has a ready task of each
// of cores (0 states none), and returns the task IDs.
func (f *holdFixture) submit(t *testing.T, priority int, req *store.StepHostRequirements, cores ...int) []string {
	t.Helper()
	return f.submitTo(t, "q1", atPriority(priority, nil), req, cores...)
}

func (f *holdFixture) submitTo(
	t *testing.T, queueID string, mutate func(*store.JobSubmission), req *store.StepHostRequirements, cores ...int,
) []string {
	t.Helper()
	declared := make([]*int, len(cores))
	for i, c := range cores {
		if c > 0 {
			declared[i] = &c
		}
	}
	return submitReadyWith(t, f.st, queueID, declared, req, mutate)
}

// small submits a job of priority 10 with n 1-core tasks.
func (f *holdFixture) small(t *testing.T, n int) {
	t.Helper()
	f.submit(t, 10, nil, slices.Repeat([]int{1}, n)...)
}

// busy starts n 1-core tasks on workerID.
func (f *holdFixture) busy(t *testing.T, workerID string, n int) []store.TaskAttempt {
	t.Helper()
	out := make([]store.TaskAttempt, n)
	for i := range out {
		out[i] = runOn(t, f.st, workerID, nil)
	}
	return out
}

func (f *holdFixture) finish(t *testing.T, attempts []store.TaskAttempt) {
	t.Helper()
	for _, a := range attempts {
		storetest.Complete(t, f.st, a, store.TaskStatusSucceeded)
	}
}

// lease runs one lease for w and returns the tasks it took.
func (f *holdFixture) lease(t *testing.T, w store.Worker) []string {
	t.Helper()
	batch, err := f.s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	return leasedTaskIDs(t, batch)
}

// rowOf is the row of task id.
func (f *holdFixture) rowOf(t *testing.T, id string) rowKey {
	t.Helper()
	task := mustTask(t, f.st, id)
	return rowKey{stepID: task.StepID, cores: requiredCores(task)}
}

// mustHold passes the row of task id over on w, waits and passes it over
// again, after which w must be held for it.
func (f *holdFixture) mustHold(t *testing.T, w store.Worker, id string) {
	t.Helper()
	f.lease(t, w)
	f.advance(holdWait)
	f.lease(t, w)
	f.wantHolds(t, w.ID, id)
}

// holdFor starts busy 1-core tasks on w1 and has it held for the one task, of
// cores (0 states none), of a job of priority. It returns that task and the
// attempts of the others.
func (f *holdFixture) holdFor(t *testing.T, busy, priority, cores int) (large string, running []store.TaskAttempt) {
	t.Helper()
	running = f.busy(t, f.w.ID, busy)
	large = f.submit(t, priority, nil, cores)[0]
	f.mustHold(t, f.w, large)
	return large, running
}

// Where a row may not be checked for a hold again for a while.
const (
	checkFailedEverywhere = "every worker"
	checkFailedHere       = "this worker"
	checkFailedNowhere    = "no worker"
)

// wantCheckFailed checks where a failed check of the overdue row of task id is
// remembered, w1 being this worker.
func (f *holdFixture) wantCheckFailed(t *testing.T, id, where string) {
	t.Helper()
	may := func(workerID string) bool {
		return f.s.holds.mayTake(workerHold{row: f.rowOf(t, id), workerID: workerID, farmID: "f1"}, f.s.now())
	}
	if got, want := may("w1"), where == checkFailedNowhere; got != want {
		t.Errorf("w1 may try the row again = %v, want %v", got, want)
	}
	if got, want := may("w2"), where != checkFailedEverywhere; got != want {
		t.Errorf("another worker may try the row = %v, want %v", got, want)
	}
}

// wantHolds checks that workerID is held for the row of task id, or for nothing
// when id is "".
func (f *holdFixture) wantHolds(t *testing.T, workerID, id string) {
	t.Helper()
	h, ok := f.s.holds.held(workerID)
	switch {
	case id == "" && ok:
		t.Fatalf("%s is held for %+v, want no hold", workerID, h.row)
	case id != "" && (!ok || h.row != f.rowOf(t, id)):
		t.Fatalf("%s is held = %v for %+v, want held for %+v", workerID, ok, h.row, f.rowOf(t, id))
	}
}

// wantEnded checks how many holds have ended each way (0 for an outcome want
// leaves out), and that the gauge is the number of holds left.
func (f *holdFixture) wantEnded(t *testing.T, want map[string]float64) {
	t.Helper()
	for _, o := range holdOutcomes {
		if got := testutil.ToFloat64(f.s.metrics.SchedulerWorkerHoldsEnded.WithLabelValues(o)); got != want[o] {
			t.Errorf("sqi_scheduler_worker_holds_ended_total{outcome=%q} = %v, want %v", o, got, want[o])
		}
	}
	if got, n := testutil.ToFloat64(f.s.metrics.SchedulerWorkerHolds), len(f.s.holds.list()); got != float64(n) {
		t.Errorf("sqi_scheduler_worker_holds = %v, want %d", got, n)
	}
}

// wantLeased checks which tasks a lease took, in order.
func wantLeased(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("leased %v, want %v", got, want)
	}
}

// updateQueue applies mutate to queue id.
func (f *holdFixture) updateQueue(t *testing.T, id string, mutate func(*store.Queue)) {
	t.Helper()
	q, err := f.st.GetQueue(t.Context(), id)
	if err != nil {
		t.Fatalf("GetQueue: %v", err)
	}
	mutate(&q)
	if _, err := f.st.UpdateQueue(t.Context(), q); err != nil {
		t.Fatalf("UpdateQueue: %v", err)
	}
}

func (f *holdFixture) createQueue(t *testing.T, q store.Queue) {
	t.Helper()
	if _, err := f.st.CreateQueue(t.Context(), q); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
}

func (f *holdFixture) pauseJobOf(t *testing.T, id string) {
	t.Helper()
	if err := f.st.PauseJob(t.Context(), jobOf(t, f.st, id), time.Now().UTC()); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}
}

// setPriority changes the priority of task id's job.
func (f *holdFixture) setPriority(t *testing.T, id string, priority int) {
	t.Helper()
	job, err := f.st.GetJob(t.Context(), jobOf(t, f.st, id))
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	job.Priority = priority
	if _, err := f.st.UpdateJob(t.Context(), job); err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}
}

// fillLicense takes the pool's one place for another worker.
func (f *holdFixture) fillLicense(t *testing.T, p store.UsagePool) {
	t.Helper()
	holdOne(t, f.st, "q1", nil, store.LeaseRequest{
		WorkerID: "w-other",
		Claims:   []store.UsagePoolClaim{{ClaimID: uuid.NewString(), PoolID: p.ID, PoolName: p.Name}},
	}, false)
}

var needsLicense = &store.StepHostRequirements{UsagePools: []string{"license"}}

// starvation is what [runStarvation] saw. Round 0 starts the large tasks'
// clock, and they are overdue from round 1.
type starvation struct {
	started  []int // when each large task started, in order
	smallAt  int   // small tasks still ready when the first large one started
	idle     int   // idle cores after each round, added up
	mostIdle int   // workers with idle cores after one round, at most
}

// runStarvation fills workers 8-core machines with 1-core tasks of priority 10,
// submits large whole-machine tasks of priority 90, and then has each worker
// finish its oldest task and lease again, round after round, until every large
// task has started.
func runStarvation(t *testing.T, wait time.Duration, workers, large, small int) starvation {
	t.Helper()
	f := newHoldFixture(t, wait, nil)
	farm := []store.Worker{f.w}
	for i := 1; i < workers; i++ {
		farm = append(farm, registerWalkWorker(t, f.st, "w"+strconv.Itoa(i+1), func(w *store.Worker) { w.CPUCount = 8 }))
	}
	f.small(t, small)
	smallReady := small
	running := map[string][]string{} // task IDs by worker, oldest first
	for _, w := range farm {
		running[w.ID] = f.lease(t, w)
		smallReady -= len(running[w.ID])
	}
	isLarge := map[string]bool{}
	for _, id := range f.submit(t, 90, nil, make([]int, large)...) {
		isLarge[id] = true
	}

	var out starvation
	round := func(n int) {
		idleWorkers := 0
		for _, w := range farm {
			if q := running[w.ID]; len(q) > 0 {
				a, err := f.st.LatestTaskAttempt(t.Context(), q[0])
				if err != nil {
					t.Fatalf("LatestTaskAttempt: %v", err)
				}
				f.finish(t, []store.TaskAttempt{a})
				running[w.ID] = q[1:]
			}
			for _, id := range f.lease(t, w) {
				running[w.ID] = append(running[w.ID], id)
				if !isLarge[id] {
					smallReady--
					continue
				}
				if len(out.started) == 0 {
					out.smallAt = smallReady
				}
				out.started = append(out.started, n)
			}
			c, err := f.st.GetWorkerCommitment(t.Context(), w.ID)
			if err != nil {
				t.Fatalf("GetWorkerCommitment: %v", err)
			}
			if free := 8 - c.Held(8).Cores; free > 0 {
				idleWorkers++
				out.idle += free
			}
		}
		out.mostIdle = max(out.mostIdle, idleWorkers)
	}
	round(0) // starts the clock
	f.advance(holdWait)
	for n := 1; len(out.started) < large; n++ {
		if n > small+large {
			t.Fatalf("%d of %d large tasks started after %d rounds", len(out.started), large, n)
		}
		round(n)
	}
	return out
}

func TestHold_LargeTaskStarts(t *testing.T) {
	for _, tc := range []struct{ workers, large, small int }{{1, 1, 200}, {5, 1, 1000}, {5, 6, 1000}} {
		name := strconv.Itoa(tc.workers) + " workers " + strconv.Itoa(tc.large) + " large"
		t.Run(name+" off", func(t *testing.T) {
			got := runStarvation(t, 0, tc.workers, tc.large, tc.small)
			t.Logf("started in rounds %v, %d idle core-rounds", got.started, got.idle)
			if got.smallAt != 0 {
				t.Errorf("the first large task started with %d small ones still ready, want none", got.smallAt)
			}
		})
		t.Run(name+" on", func(t *testing.T) {
			got := runStarvation(t, holdWait, tc.workers, tc.large, tc.small)
			t.Logf("started in rounds %v, %d idle core-rounds, %d small ready at the first",
				got.started, got.idle, got.smallAt)
			if first := got.started[0]; first > 8 {
				t.Errorf("the first large task started in round %d, want within 8", first)
			}
			if last := got.started[len(got.started)-1]; last > 13 {
				t.Errorf("the last large task started in round %d, want within 13", last)
			}
			if got.mostIdle > 1 {
				t.Errorf("%d workers had idle cores at once, want at most one", got.mostIdle)
			}
		})
	}
}

// TestHold_KeepsOrder pins that a held worker still leases the work ahead of
// the held row, and none behind it. The jobs' IDs are in submission order, which
// keeps them in that order when the clock cannot tell two submissions apart.
func TestHold_KeepsOrder(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.busy(t, "w1", 3)
	named := func(id string, priority int, status store.JobStatus) func(*store.JobSubmission) {
		return atPriority(priority, func(sub *store.JobSubmission) {
			sub.Job.ID, sub.Job.Status = id, status
			sub.Steps[0].JobID, sub.Tasks[0].JobID = id, id
		})
	}
	older := f.submitTo(t, "q1", named("a", 90, store.JobStatusPaused), nil, 1)[0]
	large := f.submitTo(t, "q1", named("b", 90, store.JobStatusRunning), nil, 6)[0]
	f.mustHold(t, f.w, large)

	younger := f.submitTo(t, "q1", named("c", 90, store.JobStatusRunning), nil, 1)[0]
	urgent := f.submit(t, 95, nil, 1)[0]
	if err := f.st.ResumeJob(t.Context(), "a", time.Now().UTC()); err != nil {
		t.Fatalf("ResumeJob: %v", err)
	}
	wantLeased(t, f.lease(t, f.w), urgent, older)
	if got := mustTask(t, f.st, younger); got.Status != store.TaskStatusReady {
		t.Errorf("the younger task is %s, want ready", got.Status)
	}
	f.wantHolds(t, "w1", large)
}

// TestHold_LaterLargeTaskTakesNone pins that a row behind enough work to fill
// the worker is not passed over, so it waits its turn without a clock.
func TestHold_LaterLargeTaskTakesNone(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.submit(t, 90, nil, slices.Repeat([]int{1}, 20)...)
	large := f.submit(t, 10, nil, 0)[0]
	if got := f.lease(t, f.w); len(got) != 8 {
		t.Fatalf("leased %d tasks, want 8", len(got))
	}
	if f.s.holds.waiting(f.rowOf(t, large)) {
		t.Error("the large task's row has a clock, want none")
	}
}

// TestHold_SubtractsWhatIsShort pins that a held worker still leases later work
// that needs none of what the held task is short of, but only in what is left
// once everything the held task needs is set aside.
func TestHold_SubtractsWhatIsShort(t *testing.T) {
	type size struct{ cores, memoryMB, gpus int }
	for _, tc := range []struct {
		name               string
		worker, busy, held size
		wide               *size // behind the held row, more cores than are left; not leased
		fits               *size // behind that, and leased
		refused            size  // behind that, and not
	}{
		{
			name:   "cores",
			worker: size{8, 100, 2}, busy: size{cores: 3}, held: size{cores: 6},
			refused: size{cores: 1},
		},
		{
			name:   "memory",
			worker: size{21, 100, 0}, busy: size{1, 90, 0}, held: size{4, 50, 0},
			wide: &size{cores: 17}, fits: &size{cores: 15}, refused: size{1, 5, 0},
		},
		{
			name:   "gpus",
			worker: size{21, 0, 2}, busy: size{1, 0, 1}, held: size{4, 0, 2},
			wide: &size{cores: 17}, fits: &size{cores: 15}, refused: size{1, 0, 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, withResources(tc.worker.cores, tc.worker.memoryMB, tc.worker.gpus))
			submit := func(priority int, z size) string {
				return f.submit(t, priority, needs(z.memoryMB, z.gpus), z.cores)[0]
			}
			storetest.Lease(t, f.st, store.LeaseRequest{TaskID: submit(0, tc.busy), WorkerID: "w1"})
			large := submit(90, tc.held)
			f.mustHold(t, f.w, large)

			var want []string
			if tc.wide != nil {
				submit(30, *tc.wide)
			}
			if tc.fits != nil {
				want = append(want, submit(20, *tc.fits))
			}
			refused := submit(10, tc.refused)
			wantLeased(t, f.lease(t, f.w), want...)
			f.wantHolds(t, "w1", large)

			// It is the hold that keeps the last task waiting.
			f.s.endHold(t.Context(), "w1", f.rowOf(t, large), "gone", false)
			f.pauseJobOf(t, large)
			wantLeased(t, f.lease(t, f.w), refused)
		})
	}
}

// TestHold_NoClockPastHeldRow pins that a row passed over behind the held one
// gets no clock, since only the hold may keep it waiting, while one ahead does.
func TestHold_NoClockPastHeldRow(t *testing.T) {
	f := newHoldFixture(t, holdWait, withResources(21, 100, 0))
	storetest.Lease(t, f.st, store.LeaseRequest{TaskID: f.submit(t, 0, needs(90, 0), 1)[0], WorkerID: "w1"})
	large := f.submit(t, 90, needs(50, 0), 4)[0]
	f.mustHold(t, f.w, large)

	ahead := f.submit(t, 95, needs(20, 0), 1)[0]
	behind := f.submit(t, 50, needs(20, 0), 1)[0]
	wantLeased(t, f.lease(t, f.w))
	if !f.s.holds.waiting(f.rowOf(t, ahead)) {
		t.Error("the row ahead of the held one has no clock, want one")
	}
	if f.s.holds.waiting(f.rowOf(t, behind)) {
		t.Error("the row behind the held one has a clock, want none")
	}
}

// TestHold_Ends pins each way a walk ends its own worker's hold, and that the
// same walk leases what the hold kept free. w1 has 5 of its 8 cores free and is
// held for a 6-core task.
func TestHold_Ends(t *testing.T) {
	for _, tc := range []struct {
		name   string
		worker func(*store.Worker)
		large  func(t *testing.T, f *holdFixture) string // nil for one 6-core task in q1
		// then is what happens after the hold is taken. busy is w1's three tasks.
		then    func(t *testing.T, f *holdFixture, large string, busy []store.TaskAttempt)
		outcome string
		started bool // the large task is leased
		small   int  // small tasks the same walk leases
		noSmall bool // no small task is submitted
		// failed is where a failed check of the row is remembered, nowhere when
		// empty.
		failed string
	}{
		{
			name: "leased",
			then: func(t *testing.T, f *holdFixture, _ string, busy []store.TaskAttempt) {
				t.Helper()
				f.finish(t, busy)
			},
			outcome: "leased", started: true, small: 2,
		},
		{
			name: "leased although undeliverable",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				return f.submitTo(t, "q1", atPriority(90, func(sub *store.JobSubmission) {
					sub.Job.RawTemplate = "{"
				}), nil, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, busy []store.TaskAttempt) {
				t.Helper()
				f.finish(t, busy)
			},
			outcome: "leased", small: 8,
		},
		{
			name: "blocked by a full pool",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				createPool(t, f.st, "license", 1)
				return f.submit(t, 90, needsLicense, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, _ []store.TaskAttempt) {
				t.Helper()
				f.fillLicense(t, mustPool(t, f.st, "license"))
			},
			outcome: "blocked", small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "blocked by a full pool although it fits",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				createPool(t, f.st, "license", 1)
				return f.submit(t, 90, needsLicense, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, busy []store.TaskAttempt) {
				t.Helper()
				f.fillLicense(t, mustPool(t, f.st, "license"))
				f.finish(t, busy)
			},
			outcome: "blocked", small: 8, failed: checkFailedEverywhere,
		},
		{
			name: "blocked by a queue paused under the walk",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				f.createQueue(t, store.Queue{ID: "q2", FarmID: "f1", Name: "Q2"})
				return f.submitTo(t, "q2", atPriority(90, nil), nil, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, _ []store.TaskAttempt) {
				t.Helper()
				f.walked.afterList = func() { f.updateQueue(t, "q2", func(q *store.Queue) { q.Paused = true }) }
			},
			outcome: "blocked", small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "blocked by a job paused under the walk although it fits",
			then: func(t *testing.T, f *holdFixture, large string, busy []store.TaskAttempt) {
				t.Helper()
				f.finish(t, busy)
				f.walked.afterList = func() { f.pauseJobOf(t, large) }
			},
			outcome: "blocked", small: 8, failed: checkFailedEverywhere,
		},
		{
			// The row ahead has no storage root here, which says nothing
			// about the held one.
			name:   "blocked by a job paused under the walk, behind a row with no root",
			worker: inStudioB,
			then: func(t *testing.T, f *holdFixture, large string, busy []store.TaskAttempt) {
				t.Helper()
				f.finish(t, busy)
				seedProjectsLocation(t, f.st)
				f.submitTo(t, "q1", atPriority(95, tasksNameProjects), nil, 1)
				f.walked.afterList = func() { f.pauseJobOf(t, large) }
			},
			outcome: "blocked", small: 8, failed: checkFailedEverywhere,
		},
		{
			name: "blocked by the job probing the worker",
			then: func(t *testing.T, f *holdFixture, large string, _ []store.TaskAttempt) {
				t.Helper()
				excludeW1(t, f.st, jobOf(t, f.st, large), 10*time.Minute, time.Now().UTC().Add(-11*time.Minute))
				f.s.probeTimes.set("w1", time.Time{}, f.s.probeTimes.generation())
			},
			outcome: "blocked", small: 5, failed: checkFailedHere,
		},
		{
			name: "blocked by a host requirement the worker lost",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				return f.submit(t, 90, onLinuxOnly, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, _ []store.TaskAttempt) {
				t.Helper()
				f.w.OS = "windows"
			},
			outcome: "blocked", small: 5, failed: checkFailedHere,
		},
		{
			name: "blocked by a full queue",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				f.createQueue(t, store.Queue{ID: "q2", FarmID: "f1", Name: "Q2", MaxConcurrentTasks: 1})
				return f.submitTo(t, "q2", atPriority(90, nil), nil, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, _ []store.TaskAttempt) {
				t.Helper()
				holdOne(t, f.st, "q2", nil, store.LeaseRequest{WorkerID: "w-other"}, true)
			},
			outcome: "blocked", small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "blocked by EXPR caps the worker lowered",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				withRaisedExprLimits(f.s)
				return f.submitTo(t, "q1", atPriority(90, func(sub *store.JobSubmission) {
					sub.Job.RawTemplate = exprTemplateJSON
					sub.Job.ExtensionsRecorded = false
				}), nil, 6)[0]
			},
			worker: func(w *store.Worker) { w.ExprLimits = ampleExprCaps },
			then: func(t *testing.T, f *holdFixture, _ string, _ []store.TaskAttempt) {
				t.Helper()
				f.w.ExprLimits = tightExprCaps
			},
			outcome: "blocked", small: 5, failed: checkFailedHere,
		},
		{
			name:   "unbuildable",
			worker: func(w *store.Worker) { w.ComputeLocation = "studioA" },
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				seedProjectsLocation(t, f.st)
				return f.submitTo(t, "q1", atPriority(90, tasksNameProjects), nil, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, busy []store.TaskAttempt) {
				t.Helper()
				f.w.ComputeLocation = "studioB"
				f.finish(t, busy)
			},
			outcome: "unbuildable", small: 8,
		},
		{
			name:   "unbuildable step-wide",
			worker: func(w *store.Worker) { w.ComputeLocation = "studioA" },
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				seedProjectsLocation(t, f.st)
				return f.submitTo(t, "q1", atPriority(90, jobNamesProjects), nil, 6)[0]
			},
			then: func(t *testing.T, f *holdFixture, _ string, busy []store.TaskAttempt) {
				t.Helper()
				f.w.ComputeLocation = "studioB"
				f.finish(t, busy)
			},
			outcome: "unbuildable", small: 8,
		},
		{
			name: "gone, job canceled",
			then: func(t *testing.T, f *holdFixture, large string, _ []store.TaskAttempt) {
				t.Helper()
				if _, err := f.st.CancelJobExecution(t.Context(), jobOf(t, f.st, large), "canceled", time.Now().UTC()); err != nil {
					t.Fatalf("CancelJobExecution: %v", err)
				}
			},
			outcome: "gone", small: 5,
		},
		{
			name: "gone, job paused",
			then: func(t *testing.T, f *holdFixture, large string, _ []store.TaskAttempt) {
				t.Helper()
				f.pauseJobOf(t, large)
			},
			outcome: "gone", small: 5,
		},
		{
			name: "gone, taken by another worker",
			then: func(t *testing.T, f *holdFixture, large string, _ []store.TaskAttempt) {
				t.Helper()
				storetest.Lease(t, f.st, store.LeaseRequest{TaskID: large, WorkerID: "w-other"})
			},
			outcome: "gone", small: 5,
		},
		{
			name: "gone, with nothing else ready",
			then: func(t *testing.T, f *holdFixture, large string, _ []store.TaskAttempt) {
				t.Helper()
				f.pauseJobOf(t, large)
			},
			outcome: "gone", noSmall: true,
		},
		{
			// The step's other row needs more cores than w1 has, so it takes
			// no hold in its turn.
			name: "gone, with the step's larger row left",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				return f.submit(t, 90, nil, 6, 9)[0]
			},
			then: func(t *testing.T, f *holdFixture, large string, _ []store.TaskAttempt) {
				t.Helper()
				storetest.Lease(t, f.st, store.LeaseRequest{TaskID: large, WorkerID: "w-other"})
			},
			outcome: "gone", small: 5,
		},
		{
			name: "worker registered again with fewer cores",
			then: func(t *testing.T, f *holdFixture, _ string, _ []store.TaskAttempt) {
				t.Helper()
				f.w.CPUCount = 5
			},
			outcome: "worker", small: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, tc.worker)
			busy := f.busy(t, "w1", 3)
			var large string
			if tc.large != nil {
				large = tc.large(t, f)
			} else {
				large = f.submit(t, 90, nil, 6)[0]
			}
			f.mustHold(t, f.w, large)
			f.wantEnded(t, nil)

			if !tc.noSmall {
				f.small(t, 20)
			}
			tc.then(t, f, large, busy)
			f.reregister(t)
			got := f.lease(t, f.w)

			f.wantEnded(t, map[string]float64{tc.outcome: 1})
			f.wantHolds(t, "w1", "")
			if !f.s.holds.waiting(f.rowOf(t, large)) {
				t.Error("the row has no clock left, want it kept")
			}
			if started := slices.Contains(got, large); started != tc.started {
				t.Errorf("large task leased = %v, want %v", started, tc.started)
			}
			small := len(got)
			if tc.started {
				small--
			}
			if small != tc.small {
				t.Errorf("leased %d small tasks, want %d", small, tc.small)
			}
			f.wantCheckFailed(t, large, cmp.Or(tc.failed, checkFailedNowhere))
		})
	}
}

// reregister registers f.w as the test has changed it.
func (f *holdFixture) reregister(t *testing.T) {
	t.Helper()
	w, _, err := f.st.RegisterWorker(t.Context(), f.w)
	if err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	f.w = w
}

// mustPool returns the usage pool named name.
func mustPool(t *testing.T, st store.Store, name string) store.UsagePool {
	t.Helper()
	all, err := st.ListUsagePools(t.Context())
	if err != nil {
		t.Fatalf("ListUsagePools: %v", err)
	}
	p, ok := poolsByName(all)[name]
	if !ok {
		t.Fatalf("no pool %q", name)
	}
	return p
}

// TestHold_StepRowsAreSeparate pins that a step's rows of different sizes have
// their own holds: passing one over does not end the other's.
func TestHold_StepRowsAreSeparate(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.s.holds.setCaps(map[string]int{"f1": 2})
	w2 := registerWalkWorker(t, f.st, "w2", func(w *store.Worker) { w.CPUCount = 8 })
	f.busy(t, "w1", 3)
	f.busy(t, "w2", 3)
	ids := f.submit(t, 90, nil, 6, 7)
	f.mustHold(t, f.w, ids[0])
	f.lease(t, w2)
	f.wantHolds(t, "w2", ids[1])

	f.lease(t, f.w)
	f.lease(t, w2)
	f.wantHolds(t, "w1", ids[0])
	f.wantHolds(t, "w2", ids[1])
	f.wantEnded(t, nil)
}

// TestHold_GoneAtTheStepsNextRow pins that a held row is gone once the walk
// meets a larger row of its own step, which can then take the hold itself.
func TestHold_GoneAtTheStepsNextRow(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.busy(t, "w1", 3)
	ids := f.submit(t, 90, nil, 6, 7)
	f.mustHold(t, f.w, ids[0])
	f.small(t, 5)
	storetest.Lease(t, f.st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w-other"})

	wantLeased(t, f.lease(t, f.w))
	f.wantHolds(t, "w1", ids[1])
	f.wantEnded(t, map[string]float64{"gone": 1})
}

// TestHold_FullBeforeHeldRowKeepsHold pins that a walk that work ahead of the
// held row fills says nothing about the row.
func TestHold_FullBeforeHeldRowKeepsHold(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	large, _ := f.holdFor(t, 3, 90, 6)
	f.submit(t, 95, nil, 1, 1, 1, 1, 1, 1)
	if got := f.lease(t, f.w); len(got) != 5 {
		t.Fatalf("leased %d tasks, want the 5 that fit ahead of the held row", len(got))
	}
	f.wantHolds(t, "w1", large)
	f.wantEnded(t, nil)
}

// TestHold_FollowsPriority pins that a hold follows a row moved ahead. A row
// moved back ends the hold at its old place and can take a new one where the
// walk then meets it.
func TestHold_FollowsPriority(t *testing.T) {
	for _, tc := range []struct {
		name     string
		priority int
		ended    map[string]float64
	}{
		{"raised", 99, nil},
		{"lowered", 5, map[string]float64{"gone": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			large, _ := f.holdFor(t, 3, 90, 6)
			between := f.submit(t, 50, nil, 1)[0]
			f.setPriority(t, large, tc.priority)
			var want []string
			if tc.priority < 50 {
				want = []string{between}
			}
			wantLeased(t, f.lease(t, f.w), want...)
			f.wantEnded(t, tc.ended)
			f.wantHolds(t, "w1", large)
			if h, _ := f.s.holds.held("w1"); h.place.JobPriority != tc.priority {
				t.Errorf("the hold's place has priority %d, want %d", h.place.JobPriority, tc.priority)
			}
		})
	}
}

// TestHold_NotTaken pins what keeps an overdue row from a hold, and where a
// failed check is remembered. w1 has 5 of 8 cores free, except where a case
// runs more on it.
func TestHold_NotTaken(t *testing.T) {
	for _, tc := range []struct {
		name   string
		worker func(*store.Worker)
		large  func(t *testing.T, f *holdFixture) string
		// under runs between the overdue walk's read of the steps and its use.
		under  func(t *testing.T, f *holdFixture, large string)
		small  int
		failed string // where the row may not be checked again for a while
	}{
		{
			name:  "job paused",
			under: func(t *testing.T, f *holdFixture, large string) { t.Helper(); f.pauseJobOf(t, large) },
			small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "queue paused",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				f.createQueue(t, store.Queue{ID: "q2", FarmID: "f1", Name: "Q2"})
				return f.submitTo(t, "q2", atPriority(90, nil), nil, 6)[0]
			},
			under: func(t *testing.T, f *holdFixture, _ string) {
				t.Helper()
				f.updateQueue(t, "q2", func(q *store.Queue) { q.Paused = true })
			},
			small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "pool full",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				fillPool(t, f.st, "license")
				return f.submit(t, 90, needsLicense, 6)[0]
			},
			small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "queue full",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				f.createQueue(t, store.Queue{ID: "q2", FarmID: "f1", Name: "Q2", MaxConcurrentTasks: 1})
				holdOne(t, f.st, "q2", nil, store.LeaseRequest{WorkerID: "w-other"}, true)
				return f.submitTo(t, "q2", atPriority(90, nil), nil, 6)[0]
			},
			small: 5, failed: checkFailedEverywhere,
		},
		{
			name:   "farm full",
			worker: func(w *store.Worker) { w.FarmID = "" },
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				if _, err := f.st.CreateFarm(t.Context(), store.Farm{ID: "f2", Name: "F2", MaxConcurrentTasks: 1}); err != nil {
					t.Fatal(err)
				}
				f.createQueue(t, store.Queue{ID: "q2", FarmID: "f2", Name: "Q2"})
				inF2 := func(sub *store.JobSubmission) { sub.Job.FarmID = "f2" }
				holdOne(t, f.st, "q2", inF2, store.LeaseRequest{WorkerID: "w-other"}, true)
				return f.submitTo(t, "q2", atPriority(90, inF2), nil, 6)[0]
			},
			small: 5, failed: checkFailedEverywhere,
		},
		{
			name: "job probing the worker",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				id := f.submit(t, 90, nil, 6)[0]
				excludeW1(t, f.st, jobOf(t, f.st, id), 10*time.Minute, time.Now().UTC().Add(-11*time.Minute))
				return id
			},
			small: 5, failed: checkFailedNowhere,
		},
		{
			name:   "no storage root",
			worker: inStudioB,
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				seedProjectsLocation(t, f.st)
				return f.submitTo(t, "q1", atPriority(90, tasksNameProjects), nil, 6)[0]
			},
			small: 5, failed: checkFailedHere,
		},
		{
			name:   "EXPR caps short on a job recording no extensions",
			worker: func(w *store.Worker) { w.ExprLimits = tightExprCaps },
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				withRaisedExprLimits(f.s)
				return f.submitTo(t, "q1", atPriority(90, func(sub *store.JobSubmission) {
					sub.Job.RawTemplate = exprTemplateJSON
					sub.Job.ExtensionsRecorded = false
				}), nil, 6)[0]
			},
			small: 5, failed: checkFailedHere,
		},
		{
			name: "worker running a task of the row",
			large: func(t *testing.T, f *holdFixture) string {
				t.Helper()
				ids := f.submit(t, 90, nil, 4, 4, 4)
				storetest.Running(t, f.st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w1"})
				return ids[1]
			},
			small: 1, failed: checkFailedHere,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, tc.worker)
			f.busy(t, "w1", 3)
			large := ""
			if tc.large != nil {
				large = tc.large(t, f)
			} else {
				large = f.submit(t, 90, nil, 6)[0]
			}
			f.lease(t, f.w)
			if !f.s.holds.waiting(f.rowOf(t, large)) {
				t.Fatal("the row has no clock")
			}
			f.advance(holdWait)
			f.small(t, 20)
			if tc.under != nil {
				f.walked.afterList = func() { tc.under(t, f, large) }
			}
			if got := f.lease(t, f.w); len(got) != tc.small || slices.Contains(got, large) {
				t.Errorf("leased %v, want %d small tasks", got, tc.small)
			}
			f.wantHolds(t, "w1", "")

			f.wantCheckFailed(t, large, tc.failed)
		})
	}
}

// TestHold_NoClockForUnsuitableWorker pins that a row starts no clock on a
// worker that could not run it with nothing else running.
func TestHold_NoClockForUnsuitableWorker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		large func(t *testing.T, f *holdFixture) string
	}{
		{"too large", func(t *testing.T, f *holdFixture) string { t.Helper(); return f.submit(t, 90, nil, 9)[0] }},
		{"host requirement", func(t *testing.T, f *holdFixture) string {
			t.Helper()
			return f.submit(t, 90, onLinuxOnly, 6)[0]
		}},
		{"recorded extension", func(t *testing.T, f *holdFixture) string {
			t.Helper()
			return f.submitTo(t, "q1", atPriority(90, func(sub *store.JobSubmission) {
				sub.Job.DeclaredExtensions, sub.Job.ExtensionsRecorded = []string{"SQI_LOG_CHECKS"}, true
			}), nil, 6)[0]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, func(w *store.Worker) { w.OS = "windows" })
			f.busy(t, "w1", 3)
			large := tc.large(t, f)
			f.lease(t, f.w)
			if f.s.holds.waiting(f.rowOf(t, large)) {
				t.Error("the row has a clock, want none")
			}
		})
	}
}

// TestHold_BlockedRowDoesNotHideNext pins that an overdue row that cannot take
// a hold gives the overdue row behind it a turn on the next walk.
func TestHold_BlockedRowDoesNotHideNext(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.busy(t, "w1", 3)
	fillPool(t, f.st, "license")
	f.submit(t, 95, needsLicense, 6)
	next := f.submit(t, 90, nil, 6)[0]
	f.lease(t, f.w)
	f.advance(holdWait)
	f.lease(t, f.w)
	f.wantHolds(t, "w1", "")
	f.lease(t, f.w)
	f.wantHolds(t, "w1", next)
}

// TestHold_LostLeaseKeepsHold pins that a held row whose lease is lost keeps
// its hold, and its room, for the next walk.
func TestHold_LostLeaseKeepsHold(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	large, busy := f.holdFor(t, 3, 90, 6)
	f.small(t, 20)
	f.finish(t, busy)
	f.advance(time.Minute)

	f.walked.lose = large
	if got := f.lease(t, f.w); len(got) != 2 {
		t.Errorf("leased %d tasks, want the 2 the held task leaves room for", len(got))
	}
	f.wantHolds(t, "w1", large)
	f.wantEnded(t, nil)
	if h, _ := f.s.holds.held("w1"); !h.met.Equal(f.s.now()) {
		t.Errorf("the row was last met at %v, want now (%v)", h.met, f.s.now())
	}

	f.walked.lose = ""
	wantLeased(t, f.lease(t, f.w), large)
	f.wantEnded(t, map[string]float64{"leased": 1})
}

// TestHold_StoreErrorKeepsHold pins that a walk that fails at or before the
// held row says nothing about it.
func TestHold_StoreErrorKeepsHold(t *testing.T) {
	for _, tc := range []struct {
		fail string
		fits bool // the held task fits by then
	}{{"ListReadySteps", false}, {"GetJob", false}, {"GetJob", true}, {"ListReadyTasksInStep", true}, {"LeaseTask", true}} {
		t.Run(tc.fail+" fits "+strconv.FormatBool(tc.fits), func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			large, busy := f.holdFor(t, 3, 90, 6)
			f.small(t, 20)
			if tc.fits {
				f.finish(t, busy)
			}
			f.walked.fail = tc.fail
			batch, err := f.s.selectLeaseBatch(t.Context(), f.w)
			if !errors.Is(err, errHoldStore) || len(batch) != 0 {
				t.Fatalf("selectLeaseBatch = %d tasks, %v; want none and the store's error", len(batch), err)
			}
			f.wantHolds(t, "w1", large)
			f.wantEnded(t, nil)
		})
	}
}

// TestHold_StoreErrorTakesNone pins that a check for a hold that cannot read
// the store ends the walk, takes no hold and is not remembered as failed.
func TestHold_StoreErrorTakesNone(t *testing.T) {
	for _, method := range []string{"GetJob", "ListReadyTasksInStep", "ListStorageLocations", "ListTasks"} {
		t.Run(method, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, func(w *store.Worker) { w.ComputeLocation = "studioA" })
			f.busy(t, "w1", 3)
			seedProjectsLocation(t, f.st)
			large := f.submitTo(t, "q1", atPriority(90, tasksNameProjects), nil, 6)[0]
			f.lease(t, f.w)
			f.advance(holdWait)
			f.walked.fail = method
			if _, err := f.s.selectLeaseBatch(t.Context(), f.w); !errors.Is(err, errHoldStore) {
				t.Fatalf("selectLeaseBatch error = %v, want the store's", err)
			}
			f.wantHolds(t, "w1", "")
			f.walked.fail = ""
			f.lease(t, f.w)
			f.wantHolds(t, "w1", large)
		})
	}
}

// TestHold_TakeoverRecomputesNeed pins that a hold for a row stating no cores
// needs all the cores of the worker that takes it over, and that the worker it
// leaves is woken to lease the work the hold kept from it.
func TestHold_TakeoverRecomputesNeed(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.s.leaseHoldTimeout = 5 * time.Second
	w2 := registerWalkWorker(t, f.st, "w2", func(w *store.Worker) { w.CPUCount = 16 })
	f.busy(t, "w1", 3)
	f.busy(t, "w2", 1)
	large := f.submit(t, 90, nil, 0)[0]
	f.mustHold(t, f.w, large)
	if h, _ := f.s.holds.held("w1"); h.need.Cores != 8 {
		t.Errorf("w1's hold needs %d cores, want 8", h.need.Cores)
	}
	f.small(t, 20)

	parked := parkAll(t, f.s, "w1")
	f.advance(time.Hour)
	wantLeased(t, f.lease(t, w2))
	f.wantHolds(t, "w2", large)
	if h, _ := f.s.holds.held("w2"); h.need.Cores != 16 {
		t.Errorf("w2's hold needs %d cores, want 16", h.need.Cores)
	}
	if got := awaitLease(t, parked["w1"], 3*time.Second); len(got.ids) != 5 {
		t.Errorf("w1's parked request leased %d tasks, want the 5 its free cores take", len(got.ids))
	}
	f.wantEnded(t, map[string]float64{"taken_over": 1})
}

// TestHold_ReregisterRecomputesNeed pins that a hold for a row stating no cores
// needs all the cores its worker has now, not those it had when it was taken.
func TestHold_ReregisterRecomputesNeed(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.busy(t, "w1", 3)
	large := f.submit(t, 90, nil, 0)[0]
	f.mustHold(t, f.w, large)
	f.w.CPUCount = 16
	f.reregister(t)
	wantLeased(t, f.lease(t, f.w))
	f.wantHolds(t, "w1", large)
	if h, _ := f.s.holds.held("w1"); h.need.Cores != 16 {
		t.Errorf("the hold needs %d cores, want 16", h.need.Cores)
	}
}

// TestHold_HeldRowOnALaterPage pins that the end of a page before the held row's
// says nothing about the row.
func TestHold_HeldRowOnALaterPage(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	f.busy(t, "w1", 3)
	elsewhere := atPriority(95, func(sub *store.JobSubmission) { sub.Steps[0].ComputeLocation = "studioB" })
	for range firstReadyStepPage + 5 {
		f.submitTo(t, "q1", elsewhere, nil, 1)
	}
	large := f.submit(t, 90, nil, 6)[0]
	f.mustHold(t, f.w, large)
	f.small(t, 5)
	f.advance(time.Minute)

	wantLeased(t, f.lease(t, f.w))
	f.wantHolds(t, "w1", large)
	f.wantEnded(t, nil)
	if h, _ := f.s.holds.held("w1"); !h.since.Equal(f.s.now().Add(-time.Minute)) {
		t.Errorf("the hold was taken at %v, want it unchanged from a minute ago", h.since)
	}
}

// TestHold_LaterTaskWithRoots pins that a row takes a hold when a ready task
// behind its first is one the worker has a storage root for.
func TestHold_LaterTaskWithRoots(t *testing.T) {
	f := newHoldFixture(t, holdWait, inStudioB)
	f.busy(t, "w1", 3)
	seedProjectsLocation(t, f.st)
	f.submitTo(t, "q1", atPriority(90, func(sub *store.JobSubmission) {
		// IDs sort in creation order, which orders the tasks when the clock
		// cannot tell them apart.
		sub.Tasks[0].ID, sub.Tasks[1].ID = "a-no-root", "b-no-location"
		sub.Tasks[0].Parameters = map[string]string{"Scene": "loc://projects/shot.ma"}
	}), nil, 6, 6)
	f.mustHold(t, f.w, "b-no-location")
}

// TestHold_TakenOverUnderTheWalk pins that a walk whose hold another worker
// took over after it began sets nothing aside for the row.
func TestHold_TakenOverUnderTheWalk(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	w2 := registerWalkWorker(t, f.st, "w2", func(w *store.Worker) { w.CPUCount = 8 })
	f.busy(t, "w1", 3)
	f.busy(t, "w2", 7)
	large := f.submit(t, 90, nil, 6)[0]
	f.mustHold(t, f.w, large)
	f.small(t, 5)
	f.advance(time.Hour)
	f.walked.afterList = func() { wantLeased(t, f.lease(t, w2)) }
	if got := f.lease(t, f.w); len(got) != 5 {
		t.Errorf("leased %d tasks, want 5: the hold is w2's by then", len(got))
	}
	f.wantHolds(t, "w1", "")
	f.wantHolds(t, "w2", large)
	f.wantEnded(t, map[string]float64{"taken_over": 1})
}

// TestHold_StoreCalls pins that passing rows over costs no store call, with
// holds off, and with them on while no row is overdue.
func TestHold_StoreCalls(t *testing.T) {
	want := map[string]int{
		"GetWorkerCommitment": 1, "ListProbingJobs": 1, "ListReadySteps": 1,
		"GetJob": 1, "GetQueue": 1, "GetFarm": 1, "ListReadyTasksInStep": 1, "ListStorageLocations": 1, "LeaseTask": 1,
	}
	for _, wait := range []time.Duration{0, holdWait} {
		for _, rows := range []int{0, 6} {
			t.Run(wait.String()+" "+strconv.Itoa(rows)+" rows", func(t *testing.T) {
				f := newHoldFixture(t, wait, nil)
				f.busy(t, "w1", 3)
				for range rows {
					f.submit(t, 90, nil, 6)
				}
				f.small(t, 1)
				if got := f.lease(t, f.w); len(got) != 1 {
					t.Fatalf("leased %d tasks, want 1", len(got))
				}
				if got := f.walked.snapshot(); !maps.Equal(got, want) {
					t.Errorf("store calls = %v\nwant          %v", got, want)
				}
			})
		}
	}
}

// TestHold_OneCheckPerWalk pins that a walk checks one overdue row for a hold
// at most, however many it passes over.
func TestHold_OneCheckPerWalk(t *testing.T) {
	calls := map[int]map[string]int{}
	for _, rows := range []int{1, 6} {
		f := newHoldFixture(t, holdWait, inStudioB)
		f.busy(t, "w1", 3)
		seedProjectsLocation(t, f.st)
		for range rows {
			f.submitTo(t, "q1", atPriority(90, tasksNameProjects), nil, 6)
		}
		f.lease(t, f.w)
		f.advance(holdWait)
		before := f.walked.snapshot()
		f.lease(t, f.w)
		calls[rows] = f.walked.snapshot()
		for k, n := range before {
			calls[rows][k] -= n
		}
	}
	if calls[1]["ListReadyTasksInStep"] != 1 {
		t.Errorf("one overdue row: store calls %v, want its ready tasks read once", calls[1])
	}
	if !maps.Equal(calls[1], calls[6]) {
		t.Errorf("store calls with 6 overdue rows = %v, want those with one: %v", calls[6], calls[1])
	}
}

// TestHold_Verdict pins that a walk a hold cut short skipped work another
// worker may take, and does not make its worker busy.
func TestHold_Verdict(t *testing.T) {
	f := newHoldFixture(t, holdWait, nil)
	large, busy := f.holdFor(t, 3, 90, 6)
	f.small(t, 5)
	check := func(what string) {
		t.Helper()
		_, v, err := f.s.leaseBatch(t.Context(), f.w)
		if err != nil {
			t.Fatalf("leaseBatch: %v", err)
		}
		if !v.specific || v.busy || v.leased != 0 || v.handoffs() != 1 {
			t.Errorf("%s: verdict = %+v passing %d hand-offs, want specific, not busy, passing 1", what, v, v.handoffs())
		}
	}
	check("the held task does not fit")

	// A held task that fits but whose lease is lost, with the rest of the
	// worker taken.
	f.finish(t, busy)
	f.busy(t, "w1", 2)
	f.walked.lose = large
	check("the held task's lease is lost")
}

// TestHold_NotTakenByUnleasableWorker pins that a walk for a worker that is not
// online, or may not take new work, holds it for nothing, since the sweep would
// end the hold, but still starts clocks.
func TestHold_NotTakenByUnleasableWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*store.Worker)
		held   bool
	}{
		{"online", func(*store.Worker) {}, true},
		{"offline", func(w *store.Worker) { w.Status = store.WorkerStatusOffline }, false},
		{"disabled", func(w *store.Worker) { w.Disabled = true }, false},
		{"unhealthy", func(w *store.Worker) { w.HealthReason = "disk full" }, false},
		{"retiring", func(w *store.Worker) { w.PowerState = store.PowerRetiring }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			f.busy(t, "w1", 3)
			large := f.submit(t, 90, nil, 6)[0]
			tc.mutate(&f.w)
			f.lease(t, f.w)
			if !f.s.holds.waiting(f.rowOf(t, large)) {
				t.Error("the row has no clock, want one")
			}
			f.advance(holdWait)
			f.lease(t, f.w)
			if _, held := f.s.holds.held("w1"); held != tc.held {
				t.Errorf("w1 is held = %v, want %v", held, tc.held)
			}
		})
	}
}

// TestHold_HeldRowWithNothingReady pins what a walk does when other workers have
// leased the held row's tasks by the time it drains the row: it leases later
// rows as if the row were not there, takes no other hold, and leaves the hold
// unmet for the next walk to end.
func TestHold_HeldRowWithNothingReady(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   func(f *holdFixture) *func() // when the other worker leases the task
	}{
		{"leased before its tasks are read", func(f *holdFixture) *func() { return &f.walked.afterList }},
		{"leased after its tasks are read", func(f *holdFixture) *func() { return &f.walked.afterTasks }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			w2 := registerWalkWorker(t, f.st, "w2", func(w *store.Worker) { w.CPUCount = 6 })
			large, busy := f.holdFor(t, 3, 90, 6)
			met := f.s.now()
			f.finish(t, busy)
			first := f.submit(t, 60, nil, 1, 1, 1)
			next := f.submit(t, 50, nil, 7)[0] // too large for w2, and for w1 behind first
			last := f.submit(t, 40, nil, 1)
			makeOverdue(f.s.holds, f.rowOf(t, next), f.s.now())
			f.advance(time.Minute)

			*tc.at(f) = func() { wantLeased(t, f.lease(t, w2), large) }
			wantLeased(t, f.lease(t, f.w), append(first, last...)...)

			f.wantHolds(t, "w1", large)
			f.wantEnded(t, nil)
			if h, _ := f.s.holds.held("w1"); !h.met.Equal(met) {
				t.Errorf("the row was last met at %v, want %v: nothing waits there", h.met, met)
			}

			f.lease(t, f.w)
			f.wantHolds(t, "w1", next)
			f.wantEnded(t, map[string]float64{"gone": 1})
		})
	}
}

// meetingStore makes the readers of a worker's tasks, the last read of a check
// for a hold, wait until as many as absent started at are there. A read fails
// when the others have not come within 10 seconds.
type meetingStore struct {
	*holdStore

	absent atomic.Int32
	met    chan struct{} // closed once absent is 0
}

func (m *meetingStore) ListTasks(ctx context.Context, opts store.ListTasksOptions) (store.Page[store.Task], error) {
	if m.absent.Add(-1) == 0 {
		close(m.met)
	}
	select {
	case <-m.met:
		return m.holdStore.ListTasks(ctx, opts)
	case <-time.After(10 * time.Second):
		return store.Page[store.Task]{}, errors.New("the other walks did not reach this read")
	}
}

// TestHold_ConcurrentWalksOneRow pins that of several workers' walks that have
// all found one overdue row fit to hold for, exactly one takes the hold.
func TestHold_ConcurrentWalksOneRow(t *testing.T) {
	const walks = 8
	f := newHoldFixture(t, holdWait, nil)
	f.s.holds.setCaps(map[string]int{"f1": walks})
	workers := []store.Worker{f.w}
	for i := 1; i < walks; i++ {
		workers = append(workers, registerWalkWorker(t, f.st, "w"+strconv.Itoa(i+1), func(w *store.Worker) { w.CPUCount = 8 }))
	}
	for _, w := range workers {
		f.busy(t, w.ID, 3)
	}
	large := f.submit(t, 90, nil, 6)[0]
	makeOverdue(f.s.holds, f.rowOf(t, large), f.s.now())
	st := &meetingStore{holdStore: f.walked, met: make(chan struct{})}
	st.absent.Store(walks)
	f.s.store = st

	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Go(func() {
			if batch, err := f.s.selectLeaseBatch(t.Context(), w); err != nil || len(batch) != 0 {
				t.Errorf("%s leased %d tasks, %v, want none", w.ID, len(batch), err)
			}
		})
	}
	wg.Wait()

	if got := f.s.holds.list(); len(got) != 1 || got[0].row != f.rowOf(t, large) {
		t.Errorf("holds = %+v, want one for the large task's row", got)
	}
	f.wantEnded(t, nil)
}
