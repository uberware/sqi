// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// leaseCallCounter counts the store calls a lease walk makes, by method name.
type leaseCallCounter struct {
	store.Store

	mu    sync.Mutex
	calls map[string]int
}

func newLeaseCallCounter(st store.Store) *leaseCallCounter {
	return &leaseCallCounter{Store: st, calls: map[string]int{}}
}

func (c *leaseCallCounter) count(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[name]++
}

// snapshot returns a copy of the counts so far.
func (c *leaseCallCounter) snapshot() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.calls)
}

func (c *leaseCallCounter) ReleaseJobExclusions(ctx context.Context, jobID string, limit int) (int, error) {
	c.count("ReleaseJobExclusions")
	return c.Store.ReleaseJobExclusions(ctx, jobID, limit)
}

func (c *leaseCallCounter) ListReadySteps(
	ctx context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	c.count("ListReadySteps")
	return c.Store.ListReadySteps(ctx, farmID, queueIDs, workerID, now, after, limit)
}

func (c *leaseCallCounter) ListReadyTasksInStep(
	ctx context.Context, stepID string, requiredCores int, workerID string, now time.Time, after store.TaskCursor, limit int,
) ([]store.Task, error) {
	c.count("ListReadyTasksInStep")
	return c.Store.ListReadyTasksInStep(ctx, stepID, requiredCores, workerID, now, after, limit)
}

func (c *leaseCallCounter) GetJob(ctx context.Context, id string) (store.Job, error) {
	c.count("GetJob")
	return c.Store.GetJob(ctx, id)
}

func (c *leaseCallCounter) GetQueue(ctx context.Context, id string) (store.Queue, error) {
	c.count("GetQueue")
	return c.Store.GetQueue(ctx, id)
}

func (c *leaseCallCounter) GetFarm(ctx context.Context, id string) (store.Farm, error) {
	c.count("GetFarm")
	return c.Store.GetFarm(ctx, id)
}

func (c *leaseCallCounter) ListUsagePools(ctx context.Context) ([]store.UsagePool, error) {
	c.count("ListUsagePools")
	return c.Store.ListUsagePools(ctx)
}

func (c *leaseCallCounter) ActiveClaimCount(ctx context.Context, poolID string) (int, error) {
	c.count("ActiveClaimCount")
	return c.Store.ActiveClaimCount(ctx, poolID)
}

func (c *leaseCallCounter) CountActiveTasksInQueue(ctx context.Context, id string) (int, error) {
	c.count("CountActiveTasksInQueue")
	return c.Store.CountActiveTasksInQueue(ctx, id)
}

func (c *leaseCallCounter) CountActiveTasksInFarm(ctx context.Context, id string) (int, error) {
	c.count("CountActiveTasksInFarm")
	return c.Store.CountActiveTasksInFarm(ctx, id)
}

func (c *leaseCallCounter) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	c.count("LeaseTask")
	return c.Store.LeaseTask(ctx, req)
}

// seedWalkFarm creates farm f1 and queue q1 and registers worker w1 (4 cores,
// linux, in f1), with mutate (nil for none) applied before it registers.
func seedWalkFarm(t *testing.T, st store.Store, mutate func(*store.Worker)) store.Worker {
	t.Helper()
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "f1", Name: "F1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: "f1", Name: "Q1"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	w := store.Worker{
		ID: "w1", FarmID: "f1", Hostname: "h1", Status: store.WorkerStatusOnline,
		CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
	}
	if mutate != nil {
		mutate(&w)
	}
	reg, _, err := st.RegisterWorker(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// atPriority returns a submission mutator setting the job's priority and then
// applying more (nil for none).
func atPriority(priority int, more func(*store.JobSubmission)) func(*store.JobSubmission) {
	return func(sub *store.JobSubmission) {
		sub.Job.Priority = priority
		if more != nil {
			more(sub)
		}
	}
}

// holdOne submits a one-task 1-core job into queueID (farm f1 unless mutate
// moves it) and leases its task with req, started when running is set, so it
// counts against the queue, farm and any pool the request claims.
func holdOne(
	t *testing.T, st store.Store, queueID string, mutate func(*store.JobSubmission), req store.LeaseRequest, running bool,
) {
	t.Helper()
	one := 1
	req.TaskID = submitReadyWith(t, st, queueID, []*int{&one}, nil, mutate)[0]
	if running {
		storetest.Running(t, st, req)
		return
	}
	storetest.Lease(t, st, req)
}

// createPool creates a usage pool named name with room for maxConcurrent.
func createPool(t *testing.T, st store.Store, name string, maxConcurrent int) store.UsagePool {
	t.Helper()
	p, err := st.CreateUsagePool(t.Context(), store.UsagePool{ID: uuid.NewString(), Name: name, MaxConcurrent: maxConcurrent})
	if err != nil {
		t.Fatalf("CreateUsagePool: %v", err)
	}
	return p
}

// fillPool creates the pool name with room for one and holds that one claim
// with a task leased to another worker.
func fillPool(t *testing.T, st store.Store, name string) {
	t.Helper()
	p := createPool(t, st, name, 1)
	holdOne(t, st, "q1", nil, store.LeaseRequest{
		WorkerID: "w-other",
		Claims:   []store.UsagePoolClaim{{ClaimID: uuid.NewString(), PoolID: p.ID, PoolName: p.Name}},
	}, false)
}

// tightExprCaps are the lowest EXPR caps a worker may advertise, below the
// server limits withRaisedExprLimits configures.
var tightExprCaps = store.WorkerExprLimits{
	OperationLimit:          fmtres.MinExprOperationLimit,
	MemoryLimit:             fmtres.MinExprMemoryLimit,
	AssignmentPositions:     fmtres.MinExprAssignmentPositions,
	AssignmentRetainedBytes: fmtres.MinExprAssignmentRetainedBytes,
}

// ampleExprCaps are the highest EXPR caps a worker may advertise, short of no
// server limit.
var ampleExprCaps = store.WorkerExprLimits{
	OperationLimit:          fmtres.MaxExprOperationLimit,
	MemoryLimit:             fmtres.MaxExprMemoryLimit,
	AssignmentPositions:     fmtres.MaxExprAssignmentPositions,
	AssignmentRetainedBytes: fmtres.MaxExprAssignmentRetainedBytes,
}

// withRaisedExprLimits raises the scheduler's template-position limit to its
// maximum, so a worker advertising tightExprCaps falls short of it.
func withRaisedExprLimits(s *Scheduler) {
	s.cfg.ExprLimits = withPositions(openjd.DefaultExprLimits(), openjd.MaxExprTemplatePositions).Normalized()
}

func TestLeaseWalk_ReachesWorkBehindBlockedSteps(t *testing.T) {
	one, eight := 1, 8
	cases := []struct {
		name      string
		anyFarm   bool // the scheduler manages every farm, not just f1
		worker    func(*store.Worker)
		scheduler func(*Scheduler)
		// setup seeds what refuses the blocker, after the worker registers.
		setup        func(t *testing.T, st store.Store)
		blockerQueue string // "q1" unless set
		blockerCores []*int // one 1-core task per slot unless set
		hostReqs     *store.StepHostRequirements
		blocker      func(*store.JobSubmission)
	}{
		{
			name:     "license pool at capacity",
			setup:    func(t *testing.T, st store.Store) { t.Helper(); fillPool(t, st, "license") },
			hostReqs: &store.StepHostRequirements{UsagePools: []string{"license"}},
		},
		{
			name:     "pool not configured",
			hostReqs: &store.StepHostRequirements{UsagePools: []string{"nosuch"}},
		},
		{
			name: "queue cap",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				if _, err := st.CreateQueue(t.Context(), store.Queue{ID: "qCap", FarmID: "f1", Name: "qCap", MaxConcurrentTasks: 1}); err != nil {
					t.Fatal(err)
				}
				holdOne(t, st, "qCap", nil, store.LeaseRequest{WorkerID: "w-other"}, true)
			},
			blockerQueue: "qCap",
		},
		{
			name:    "farm cap",
			anyFarm: true,
			worker:  func(w *store.Worker) { w.FarmID = "" },
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				if _, err := st.CreateFarm(t.Context(), store.Farm{ID: "f2", Name: "F2", MaxConcurrentTasks: 1}); err != nil {
					t.Fatal(err)
				}
				if _, err := st.CreateQueue(t.Context(), store.Queue{ID: "q2", FarmID: "f2", Name: "q2"}); err != nil {
					t.Fatal(err)
				}
				inF2 := func(sub *store.JobSubmission) { sub.Job.FarmID = "f2" }
				holdOne(t, st, "q2", inF2, store.LeaseRequest{WorkerID: "w-other"}, true)
			},
			blockerQueue: "q2",
			blocker:      func(sub *store.JobSubmission) { sub.Job.FarmID = "f2" },
		},
		{
			name:   "os.family",
			worker: func(w *store.Worker) { w.OS = "windows" },
			hostReqs: &store.StepHostRequirements{Attributes: []store.StepAttributeRequirement{
				{Name: "attr.worker.os.family", AnyOf: []string{"linux"}},
			}},
		},
		{
			name:    "compute location",
			blocker: func(sub *store.JobSubmission) { sub.Steps[0].ComputeLocation = "studioB" },
		},
		{
			name:      "EXPR shortfall",
			worker:    func(w *store.Worker) { w.ExprLimits = tightExprCaps },
			scheduler: withRaisedExprLimits,
			blocker: func(sub *store.JobSubmission) {
				sub.Job.RawTemplate = exprTemplateJSON
				sub.Job.DeclaredExtensions, sub.Job.ExtensionsRecorded = []string{openjd.ExtensionEXPR}, true
			},
		},
		{
			name: "worker-enforced extension",
			blocker: func(sub *store.JobSubmission) {
				sub.Job.DeclaredExtensions, sub.Job.ExtensionsRecorded = []string{protocol.ExtensionLogChecks}, true
			},
		},
		{
			name:         "oversized",
			blockerCores: []*int{&eight, &eight, &eight},
		},
		{
			name: "undeclared on a partly busy worker",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				holdOne(t, st, "q1", nil, store.LeaseRequest{WorkerID: "w1"}, false)
			},
			blockerCores: []*int{nil, nil, nil},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			schedFarm := "f1"
			if tc.anyFarm {
				schedFarm = ""
			}
			counted := newLeaseCallCounter(st)
			s := newMetricsScheduler(counted, &recordBus{}, schedFarm)
			s.cfg.AssignBatchSize = 2
			if tc.scheduler != nil {
				tc.scheduler(s)
			}
			w := seedWalkFarm(t, st, tc.worker)
			if tc.setup != nil {
				tc.setup(t, st)
			}
			queue := tc.blockerQueue
			if queue == "" {
				queue = "q1"
			}
			cores := tc.blockerCores
			if cores == nil {
				cores = []*int{&one, &one, &one} // AssignBatchSize + 1
			}
			blocked := submitReadyWith(t, st, queue, cores, tc.hostReqs, atPriority(100, tc.blocker))
			own := submitReadyWith(t, st, "q1", []*int{&one}, nil, atPriority(0, nil))[0]

			batch, err := s.selectLeaseBatch(t.Context(), w)
			if err != nil {
				t.Fatalf("selectLeaseBatch: %v", err)
			}
			if got := mustTask(t, st, own); len(batch) != 1 || got.Status != store.TaskStatusAssigned || got.AssignedWorkerID != w.ID {
				t.Fatalf("leased %d; own task = %q on %q, want the one task assigned to %s", len(batch), got.Status, got.AssignedWorkerID, w.ID)
			}
			for _, id := range blocked {
				if got := mustTask(t, st, id); got.Status != store.TaskStatusReady {
					t.Errorf("blocked task %s = %q, want ready", id, got.Status)
				}
			}
			assertRefusedBeforeTasksRead(t, counted.snapshot())
		})
	}
}

// TestLeaseWalk_PagesPastBlockedSteps pins the walk's paging: behind more
// blocked steps than one page holds, it reads the next page and reaches the
// work it can take, and a walk that is full within the first page reads no
// other.
func TestLeaseWalk_PagesPastBlockedSteps(t *testing.T) {
	st := newCheckedFake(t)
	counted := newLeaseCallCounter(st)
	s := newMetricsScheduler(counted, &recordBus{}, "f1")
	w := seedWalkFarm(t, st, nil)
	one := 1
	elsewhere := atPriority(100, func(sub *store.JobSubmission) { sub.Steps[0].ComputeLocation = "studioB" })
	for range firstReadyStepPage + 5 {
		submitReadyWith(t, st, "q1", []*int{&one}, nil, elsewhere)
	}
	own := submitReadyWith(t, st, "q1", []*int{&one}, nil, atPriority(0, nil))[0]

	batch, err := s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	if ids := leasedTaskIDs(t, batch); !slices.Equal(ids, []string{own}) {
		t.Fatalf("leased %v, want [%s] behind %d blocked steps", ids, own, firstReadyStepPage+5)
	}
	if n := counted.snapshot()["ListReadySteps"]; n != 2 {
		t.Fatalf("ListReadySteps called %d times, want 2 (the blocked first page, then the rest)", n)
	}

	for range 4 {
		submitReadyWith(t, st, "q1", []*int{&one}, nil, atPriority(200, nil))
	}
	before := counted.snapshot()["ListReadySteps"]
	batch, err = s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	if n := counted.snapshot()["ListReadySteps"] - before; len(batch) != w.CPUCount-1 || n != 1 {
		t.Fatalf("leased %d with %d page reads; want %d leased from one page", len(batch), n, w.CPUCount-1)
	}
}

// assertRefusedBeforeTasksRead fails unless a walk that leased one task behind
// blocked steps read one page of tasks and made one lease: the leased task's.
// A step the worker cannot take is refused when it is judged, before any of
// its tasks is read; one refused only by the lease would read its tasks and
// attempt a lease first.
func assertRefusedBeforeTasksRead(t *testing.T, calls map[string]int) {
	t.Helper()
	if calls["ListReadyTasksInStep"] != 1 || calls["LeaseTask"] != 1 {
		t.Errorf("task page reads = %d, leases = %d; want 1 and 1 (the leased task's only): "+
			"a blocked step must be refused before its tasks are read", calls["ListReadyTasksInStep"], calls["LeaseTask"])
	}
}

// poolWalkCalls seeds a full pool "license", one blocker job per entry of
// poolNames (each requesting that spelling, with tasksEach ready tasks, at
// priority 100) and one priority-0 task with no pool, runs one lease and
// returns the store calls it made. It fails unless exactly that task was leased.
func poolWalkCalls(t *testing.T, poolNames []string, tasksEach int) map[string]int {
	t.Helper()
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	fillPool(t, inner, "license")
	one := 1
	var blocked []string
	for _, name := range poolNames {
		cores := make([]*int, tasksEach)
		for i := range cores {
			cores[i] = &one
		}
		blocked = append(blocked, submitReadyWith(t, inner, "q1", cores,
			&store.StepHostRequirements{UsagePools: []string{name}}, atPriority(100, nil))...)
	}
	own := submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(0, nil))[0]
	st := newLeaseCallCounter(inner)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.cfg.AssignBatchSize = 2

	batch, err := s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	if got := mustTask(t, inner, own); len(batch) != 1 || got.Status != store.TaskStatusAssigned {
		t.Fatalf("leased %d; own task = %q, want the one task assigned", len(batch), got.Status)
	}
	for _, id := range blocked {
		if got := mustTask(t, inner, id); got.Status != store.TaskStatusReady {
			t.Fatalf("blocked task %s = %q, want ready", id, got.Status)
		}
	}
	calls := st.snapshot()
	assertRefusedBeforeTasksRead(t, calls)
	return calls
}

// TestLeaseWalk_PoolRefusalSpansSteps pins that a pool refusal, keyed by the
// lowercased pool name, refuses a later step requesting the same pool in
// another spelling without a single further store read.
func TestLeaseWalk_PoolRefusalSpansSteps(t *testing.T) {
	alone := poolWalkCalls(t, []string{"license"}, 3)
	both := poolWalkCalls(t, []string{"license", "License"}, 3)
	if !maps.Equal(alone, both) {
		t.Fatalf("store calls with one blocked step = %v, with a second step on the same full pool = %v; "+
			"want the second step to add none", alone, both)
	}
	for _, name := range []string{"ListUsagePools", "ActiveClaimCount"} {
		if both[name] != 1 {
			t.Errorf("%s called %d times, want once per walk", name, both[name])
		}
	}
}

// TestLeaseWalk_ReadBudgetIndependentOfTaskCount pins that a step refused by a
// full pool costs the same reads whatever its number of ready tasks.
func TestLeaseWalk_ReadBudgetIndependentOfTaskCount(t *testing.T) {
	var first map[string]int
	for _, n := range []int{10, 1000} {
		calls := poolWalkCalls(t, []string{"license"}, n)
		if first == nil {
			first = calls
			continue
		}
		if !maps.Equal(first, calls) {
			t.Fatalf("store calls behind 10 blocked tasks = %v, behind %d = %v; want equal", first, n, calls)
		}
	}
}

// leasedTaskIDs decodes the task IDs of a lease batch, in payload order.
func leasedTaskIDs(t *testing.T, batch [][]byte) []string {
	t.Helper()
	ids := make([]string, 0, len(batch))
	for _, b := range batch {
		var msg protocol.AssignMsg
		if err := json.Unmarshal(b, &msg); err != nil {
			t.Fatalf("unmarshal assignment: %v", err)
		}
		ids = append(ids, msg.TaskID)
	}
	return ids
}

// twoStepJSON is a minimal template with two steps, "first" and "later".
const twoStepJSON = `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "j",
  "steps": [
    {"name": "first", "script": {"actions": {"onRun": {"command": "render"}}}},
    {"name": "later", "script": {"actions": {"onRun": {"command": "render"}}}}
  ]
}`

// TestLeaseWalk_OrderUnchanged pins the lease order when nothing is refused:
// job priority descending, then job submission, then step order, then task
// creation. Each job's step 1 is submitted, and its tasks created, before its
// step 0, and the later of the two equal-priority jobs has the smaller ID, so
// an order by creation or ID alone gives a different answer.
func TestLeaseWalk_OrderUnchanged(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, func(w *store.Worker) { w.CPUCount = 8 })
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	one := 1
	// submit adds a job whose step 1 holds step1 tasks and step 0 holds step0
	// tasks, and returns the task IDs in the expected lease order: step 0's,
	// then step 1's, each in creation order.
	submit := func(jobID string, priority, step0, step1 int) []string {
		sub := store.JobSubmission{Job: store.Job{
			ID: jobID, FarmID: "f1", QueueID: "q1", Name: jobID, Priority: priority,
			Status: store.JobStatusRunning, TemplateFormat: store.TemplateFormatJSON, RawTemplate: twoStepJSON,
		}}
		later := store.Step{ID: uuid.NewString(), JobID: jobID, Name: "later", Status: store.StepStatusReady, StepOrder: 1}
		first := store.Step{ID: uuid.NewString(), JobID: jobID, Name: "first", Status: store.StepStatusReady, StepOrder: 0}
		sub.Steps = []store.Step{later, first}
		var order0, order1 []string
		add := func(stepID string, ids *[]string) {
			tk := store.Task{
				ID: uuid.NewString(), JobID: jobID, StepID: stepID, Name: "t",
				Status: store.TaskStatusReady, Parameters: map[string]string{}, RequiredCores: &one,
			}
			sub.Tasks = append(sub.Tasks, tk)
			*ids = append(*ids, tk.ID)
		}
		for range step1 {
			add(later.ID, &order1)
		}
		for range step0 {
			add(first.ID, &order0)
		}
		storetest.Submit(t, st, sub)
		// The store stamps a job's submission time with the wall clock, which
		// can return the same instant for two quick submissions; the wait makes
		// the submission order observable.
		time.Sleep(20 * time.Millisecond)
		return append(order0, order1...)
	}
	var want []string
	want = append(want, submit("job-z", 10, 2, 1)...)
	want = append(want, submit("job-a", 10, 1, 2)...)
	want = append(want, submit("job-m", 0, 1, 1)...)

	batch, err := s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	if got := leasedTaskIDs(t, batch); !slices.Equal(got, want) {
		t.Fatalf("leased order = %v\nwant           %v", got, want)
	}
}

// TestLeaseWalk_ReplyCapMidStep pins that AssignBatchSize ends a reply part
// way through a step, and the next request carries on from there.
func TestLeaseWalk_ReplyCapMidStep(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, func(w *store.Worker) { w.CPUCount = 8 })
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.cfg.AssignBatchSize = 2
	one := 1
	ids := submitReadyWith(t, st, "q1", []*int{&one, &one, &one, &one, &one}, nil, nil)

	for i, want := range [][]string{ids[0:2], ids[2:4]} {
		batch, err := s.selectLeaseBatch(t.Context(), w)
		if err != nil {
			t.Fatalf("request %d: selectLeaseBatch: %v", i+1, err)
		}
		if got := leasedTaskIDs(t, batch); !slices.Equal(got, want) {
			t.Fatalf("request %d leased %v, want %v", i+1, got, want)
		}
	}
	if got := mustTask(t, st, ids[4]); got.Status != store.TaskStatusReady {
		t.Fatalf("fifth task = %q, want ready", got.Status)
	}
}

// TestLeaseWalk_UnrecordedExtensionsReadTheTemplate pins that a job row that
// records no declared extensions is judged on its template: an EXPR template
// is withheld from a worker short of the server's EXPR limits and leased to
// one that is not.
func TestLeaseWalk_UnrecordedExtensionsReadTheTemplate(t *testing.T) {
	st := newCheckedFake(t)
	short := seedWalkFarm(t, st, func(w *store.Worker) { w.ExprLimits = tightExprCaps })
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	withRaisedExprLimits(s)
	one := 1
	id := submitReadyWith(t, st, "q1", []*int{&one}, nil, func(sub *store.JobSubmission) {
		sub.Job.RawTemplate = exprTemplateJSON
		sub.Job.ExtensionsRecorded = false
	})[0]

	if batch, err := s.selectLeaseBatch(t.Context(), short); err != nil || len(batch) != 0 {
		t.Fatalf("short worker: %d leased, err %v; want none", len(batch), err)
	}
	now := time.Now().UTC()
	capable, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: "w2", FarmID: "f1", Hostname: "h2", Status: store.WorkerStatusOnline,
		CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{}, ExprLimits: ampleExprCaps,
	})
	if err != nil {
		t.Fatal(err)
	}
	if batch, err := s.selectLeaseBatch(t.Context(), capable); err != nil || len(batch) != 1 {
		t.Fatalf("capable worker: %d leased, err %v; want the task", len(batch), err)
	}
	if got := mustTask(t, st, id); got.AssignedWorkerID != capable.ID {
		t.Fatalf("task assigned to %q, want %s", got.AssignedWorkerID, capable.ID)
	}
}

// poolFullAtLeaseStore answers every lease that claims a usage pool with
// LeasePoolFull naming pool, as a pool another worker filled after the walk
// judged it does, and counts those leases.
type poolFullAtLeaseStore struct {
	store.Store

	pool   string
	refuse int
}

func (s *poolFullAtLeaseStore) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	if len(req.Claims) > 0 {
		s.refuse++
		return store.LeaseResult{Outcome: store.LeasePoolFull, FullPool: s.pool}, nil
	}
	return s.Store.LeaseTask(ctx, req)
}

// TestLeaseWalk_StaleCapRefusesAtLease pins that a pool with room when the walk
// judged its step, but full by the lease, refuses that lease, ends the row,
// and refuses a later step naming the pool without another lease attempt.
func TestLeaseWalk_StaleCapRefusesAtLease(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	createPool(t, inner, "license", 1)
	one := 1
	three := []*int{&one, &one, &one}
	first := submitReadyWith(t, inner, "q1", three, &store.StepHostRequirements{UsagePools: []string{"license"}}, atPriority(100, nil))
	later := submitReadyWith(t, inner, "q1", three, &store.StepHostRequirements{UsagePools: []string{"LICENSE"}}, atPriority(50, nil))
	own := submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(0, nil))[0]
	st := &poolFullAtLeaseStore{Store: inner, pool: "License"}
	s := newMetricsScheduler(st, &recordBus{}, "f1")

	batch, err := s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	if st.refuse != 1 {
		t.Errorf("pool leases attempted = %d, want 1: the refusal ends the row and refuses the later step", st.refuse)
	}
	if got := mustTask(t, inner, own); len(batch) != 1 || got.Status != store.TaskStatusAssigned {
		t.Fatalf("leased %d; own task = %q, want the one task assigned", len(batch), got.Status)
	}
	for _, id := range append(first, later...) {
		if got := mustTask(t, inner, id); got.Status != store.TaskStatusReady {
			t.Errorf("pool task %s = %q, want ready", id, got.Status)
		}
	}
}

// TestLeaseWalk_PausedJobDrainsNothing pins the walk's defense of the window
// between listing the ready steps and leasing: a row whose job was paused after
// the list drains nothing, reading none of its tasks and leasing none, so a
// paused job's leftover work is never dispatched.
func TestLeaseWalk_PausedJobDrainsNothing(t *testing.T) {
	inner := newCheckedFake(t)
	st := newLeaseCallCounter(inner)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	one := 1
	w, ids := seedLeaseFixture(t, inner, []*int{&one})
	ctx := t.Context()
	now := time.Now().UTC()
	rows, err := inner.ListReadySteps(ctx, "f1", nil, "", now, store.ReadyStepCursor{}, firstReadyStepPage)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListReadySteps = %d rows, err %v; want 1", len(rows), err)
	}
	if err := inner.PauseJob(ctx, rows[0].Step.JobID, now); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}

	walk := s.newLeaseWalk(w, w.Resources())
	if _, err := walk.drainRow(ctx, rows[0]); err != nil {
		t.Fatalf("drainRow: %v", err)
	}
	calls := st.snapshot()
	if len(walk.batch) != 0 || calls["ListReadyTasksInStep"] != 0 || calls["LeaseTask"] != 0 {
		t.Fatalf("drainRow on a paused job's row leased %d tasks, store calls %v; want no task read or lease",
			len(walk.batch), calls)
	}
	if got := mustTask(t, inner, ids[0]); got.Status != store.TaskStatusReady {
		t.Fatalf("task = %q, want ready", got.Status)
	}
}

// seedProjectsLocation creates a storage location "projects" rooted only at
// compute location studioA, so a worker in any other one has no root for it.
func seedProjectsLocation(t *testing.T, st store.Store) {
	t.Helper()
	if _, err := st.CreateStorageLocation(t.Context(), store.StorageLocation{
		ID: uuid.NewString(), Name: "projects", Type: store.StorageLocationTypeFilesystem,
		Roots: map[string]string{"studioA": "/mnt/projects"},
	}); err != nil {
		t.Fatalf("CreateStorageLocation: %v", err)
	}
}

// inStudioB puts a seeded worker in a compute location "projects" has no root for.
func inStudioB(w *store.Worker) { w.ComputeLocation = "studioB" }

// tasksNameProjects has every task of a submission name location "projects"
// in its own parameters.
func tasksNameProjects(sub *store.JobSubmission) {
	for i := range sub.Tasks {
		sub.Tasks[i].Parameters = map[string]string{"Scene": "loc://projects/shot.ma"}
	}
}

// jobNamesProjects has a submission's job name location "projects" in its
// parameters.
func jobNamesProjects(sub *store.JobSubmission) {
	sub.Job.Parameters = map[string]string{"Scene": "loc://projects/shot.ma"}
}

// runWalk runs one walk for w over the farm's ready steps, as selectLeaseBatch
// does, and returns it.
func runWalk(t *testing.T, s *Scheduler, w store.Worker) *leaseWalk {
	t.Helper()
	walk := s.newLeaseWalk(w, w.Resources())
	if err := walk.walk(t.Context(), "f1"); err != nil {
		t.Fatalf("walk: %v", err)
	}
	return walk
}

// attemptsOf returns the attempts of each task, by task ID.
func attemptsOf(t *testing.T, st store.Store, ids []string) map[string][]store.TaskAttempt {
	t.Helper()
	out := map[string][]store.TaskAttempt{}
	for _, id := range ids {
		a, err := st.ListTaskAttempts(t.Context(), id)
		if err != nil {
			t.Fatalf("ListTaskAttempts %s: %v", id, err)
		}
		out[id] = a
	}
	return out
}

// TestLeaseWalk_StepWideNoRoot pins that an assignment failing for this worker
// on something no task of the step owns (here, a job parameter naming a
// location with no root for the worker's compute location) refuses the whole
// step after its first task, so its other tasks are not built or paged.
func TestLeaseWalk_StepWideNoRoot(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, inStudioB)
	seedProjectsLocation(t, inner)
	one := 1
	a := submitReadyWith(t, inner, "q1", []*int{&one, &one, &one}, nil, atPriority(100, jobNamesProjects))
	b := submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(0, nil))[0]
	st := newLeaseCallCounter(inner)
	s := newMetricsScheduler(st, &recordBus{}, "f1")

	walk := runWalk(t, s, w)

	stepA := mustTask(t, inner, a[0]).StepID
	if !walk.refused[refusalKey{refuseStep, stepA}] {
		t.Errorf("refusals = %v, want one for step %s", walk.refused, stepA)
	}
	for _, id := range a {
		if got := mustTask(t, inner, id); got.Status != store.TaskStatusReady || got.FailedAttempts != 0 {
			t.Errorf("task %s = %q (failed attempts %d), want ready and uncharged", id, got.Status, got.FailedAttempts)
		}
	}
	if got := mustTask(t, inner, b); got.Status != store.TaskStatusAssigned || len(walk.batch) != 1 {
		t.Errorf("task B = %q, batch %d; want it assigned and alone in the batch", got.Status, len(walk.batch))
	}
	if n := st.snapshot()["LeaseTask"]; n != 1 {
		t.Errorf("LeaseTask calls = %d, want 1 (B's)", n)
	}
}

// TestLeaseWalk_PerTaskNoRoot pins that tasks whose own parameters name the
// unrooted location are skipped alone: the location is refused, not the step,
// and the step's task naming no location is leased.
func TestLeaseWalk_PerTaskNoRoot(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, inStudioB)
	seedProjectsLocation(t, inner)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one, &one, &one}, nil, func(sub *store.JobSubmission) {
		for i := range 2 {
			sub.Tasks[i].Parameters = map[string]string{"Scene": "loc://projects/shot.ma"}
		}
	})
	s := newMetricsScheduler(inner, &recordBus{}, "f1")

	walk := runWalk(t, s, w)

	if !walk.refusedLocs["projects"] || len(walk.refusedLocs) != 1 || len(walk.refused) != 0 {
		t.Errorf("refused locations = %v, refusals = %v; want only location projects: the failure belongs to those tasks' location, not the step",
			walk.refusedLocs, walk.refused)
	}
	if walk.built != 2 {
		t.Errorf("assignments built = %d, want 2: the second task naming the refused location is not built", walk.built)
	}
	for i, want := range []store.TaskStatus{store.TaskStatusReady, store.TaskStatusReady, store.TaskStatusAssigned} {
		if got := mustTask(t, inner, ids[i]); got.Status != want {
			t.Errorf("task %d = %q, want %q", i, got.Status, want)
		}
	}
}

// goneJobStore reports one job as not found, as if it were deleted after its
// steps were listed.
type goneJobStore struct {
	store.Store

	gone string
}

func (s goneJobStore) GetJob(ctx context.Context, id string) (store.Job, error) {
	if id == s.gone {
		return store.Job{}, store.ErrNotFound
	}
	return s.Store.GetJob(ctx, id)
}

// TestLeaseWalk_DeletedJobIsRefused pins that a job deleted between the step
// listing and the walk's read of it refuses its steps instead of failing the
// lease, so the work behind it is still leased.
func TestLeaseWalk_DeletedJobIsRefused(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	gone := submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(100, nil))[0]
	own := submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(0, nil))[0]
	goneJob := mustTask(t, inner, gone).JobID
	s := newMetricsScheduler(goneJobStore{Store: inner, gone: goneJob}, &recordBus{}, "f1")

	walk := runWalk(t, s, w)

	if !walk.refused[refusalKey{refuseJob, goneJob}] {
		t.Errorf("refusals = %v, want the deleted job %s refused", walk.refused, goneJob)
	}
	if ids := leasedTaskIDs(t, walk.batch); !slices.Equal(ids, []string{own}) {
		t.Errorf("leased %v, want [%s] behind the deleted job", ids, own)
	}
}

// TestLeaseWalk_SkippedTasksPageGrows pins that a step's task pages double
// while its tasks are skipped: a worker with room for one task, behind 200
// tasks naming a refused location, reaches the step's one leasable task in a
// few reads, not one read per skipped task.
func TestLeaseWalk_SkippedTasksPageGrows(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, inStudioB)
	seedProjectsLocation(t, inner)
	whole := w.CPUCount
	const skipped = 200
	cores := make([]*int, skipped+1)
	for i := range cores {
		cores[i] = &whole
	}
	ids := submitReadyWith(t, inner, "q1", cores, nil, func(sub *store.JobSubmission) {
		for i := range skipped {
			sub.Tasks[i].Parameters = map[string]string{"Scene": "loc://projects/shot.ma"}
		}
	})
	st := newLeaseCallCounter(inner)
	s := newMetricsScheduler(st, &recordBus{}, "f1")

	walk := runWalk(t, s, w)

	if got := mustTask(t, inner, ids[skipped]); got.Status != store.TaskStatusAssigned || len(walk.batch) != 1 {
		t.Fatalf("leasable task = %q, batch %d; want it assigned and alone in the batch", got.Status, len(walk.batch))
	}
	// Pages of 1, 2, 4, ... 128 hold 255 tasks, so 8 reads reach the last of 201.
	if n := st.snapshot()["ListReadyTasksInStep"]; n > 8 {
		t.Errorf("task page reads = %d, want at most 8: a page of skipped tasks must double the next", n)
	}
}

// TestLeaseWalk_UnrootedLocationBuiltOnce pins that a location this worker has
// no root for is refused for the rest of the walk once one task's build names
// it: a later task whose parameters reference it is skipped without being
// built, and so without its template being parsed again. A failure naming a
// location the task's own parameters do not reference is the step's, and
// refuses the step.
func TestLeaseWalk_UnrootedLocationBuiltOnce(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*store.JobSubmission)
		// wantLoc is the location refused, or "" when the step is.
		wantLoc string
	}{
		{
			name: "every task names the location",
			mutate: func(sub *store.JobSubmission) {
				for i := range sub.Tasks {
					sub.Tasks[i].Parameters = map[string]string{"Scene": fmt.Sprintf("loc://projects/shot_%d.ma", i)}
				}
			},
			wantLoc: "projects",
		},
		{
			name: "the job names the location, each task another one",
			mutate: func(sub *store.JobSubmission) {
				sub.Job.Parameters = map[string]string{"Show": "loc://projects/show"}
				for i := range sub.Tasks {
					sub.Tasks[i].Parameters = map[string]string{"Plate": fmt.Sprintf("loc://plates/p_%d.exr", i)}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newCheckedFake(t)
			w := seedWalkFarm(t, inner, inStudioB)
			seedProjectsLocation(t, inner)
			if _, err := inner.CreateStorageLocation(t.Context(), store.StorageLocation{
				ID: uuid.NewString(), Name: "plates", Type: store.StorageLocationTypeFilesystem,
				Roots: map[string]string{"studioB": "/mnt/plates"},
			}); err != nil {
				t.Fatalf("CreateStorageLocation: %v", err)
			}
			one := 1
			ids := submitReadyWith(t, inner, "q1", slices.Repeat([]*int{&one}, 20), nil, tc.mutate)
			st := newLeaseCallCounter(inner)
			s := newMetricsScheduler(st, &recordBus{}, "f1")

			walk := runWalk(t, s, w)

			if walk.built != 1 {
				t.Errorf("assignments built = %d, want 1: a refused location is not built again", walk.built)
			}
			stepID := mustTask(t, inner, ids[0]).StepID
			wantRefused, wantLocs := map[refusalKey]bool{}, map[string]bool{}
			if tc.wantLoc != "" {
				wantLocs[tc.wantLoc] = true
			} else {
				wantRefused[refusalKey{refuseStep, stepID}] = true
			}
			if !maps.Equal(walk.refused, wantRefused) || !maps.Equal(walk.refusedLocs, wantLocs) {
				t.Errorf("refusals = %v, refused locations = %v; want %v, %v", walk.refused, walk.refusedLocs, wantRefused, wantLocs)
			}
			if n := st.snapshot()["LeaseTask"]; n != 0 || len(walk.batch) != 0 {
				t.Errorf("LeaseTask calls = %d, batch %d; want neither", n, len(walk.batch))
			}
			for _, id := range ids {
				if got := mustTask(t, inner, id); got.Status != store.TaskStatusReady || got.FailedAttempts != 0 {
					t.Errorf("task %s = %q (failed attempts %d), want ready and uncharged", id, got.Status, got.FailedAttempts)
				}
			}
		})
	}
}

// TestLeaseWalk_BrokenTemplateFailsOneTaskPerWalk pins that a step whose
// assignment can never be built is charged one task per request, not paged to
// its end, and that the walk goes on to the next job.
func TestLeaseWalk_BrokenTemplateFailsOneTaskPerWalk(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, nil)
	one := 1
	broken := submitReadyWith(t, st, "q1", []*int{&one, &one, &one, &one, &one}, nil, atPriority(100, func(sub *store.JobSubmission) {
		sub.Job.RawTemplate = "{ not a template"
	}))
	good := submitReadyWith(t, st, "q1", []*int{&one}, nil, atPriority(0, nil))[0]
	s := newUndeliverableScheduler(st, 3)
	s.cfg.AssignBatchSize = 50

	batch, err := s.selectLeaseBatch(t.Context(), w)
	if err != nil {
		t.Fatalf("selectLeaseBatch: %v", err)
	}
	if got := mustTask(t, st, good); len(batch) != 1 || got.Status != store.TaskStatusAssigned {
		t.Fatalf("batch %d, good task = %q; want it assigned alone", len(batch), got.Status)
	}
	charged := 0
	for id, attempts := range attemptsOf(t, st, broken) {
		switch len(attempts) {
		case 0:
		case 1:
			charged++
			if attempts[0].Status != store.AttemptStatusFailed || !strings.HasPrefix(attempts[0].Message, undeliverableReasonPrefix) {
				t.Errorf("task %s attempt = %q %q, want failed with the undeliverable reason", id, attempts[0].Status, attempts[0].Message)
			}
		default:
			t.Errorf("task %s has %d attempts, want at most 1", id, len(attempts))
		}
	}
	if charged != 1 {
		t.Errorf("%d of the broken step's tasks were charged, want exactly 1", charged)
	}
}

// TestLeaseWalk_UndeliverableCountsTowardReplyCap pins that a task leased only
// to be failed counts against AssignBatchSize, so a step whose tasks each fail
// to build settles at most one reply's worth per request.
func TestLeaseWalk_UndeliverableCountsTowardReplyCap(t *testing.T) {
	st := newCheckedFake(t)
	w := seedWalkFarm(t, st, nil)
	one := 1
	ids := submitReadyWith(t, st, "q1", []*int{&one, &one, &one, &one, &one}, nil, func(sub *store.JobSubmission) {
		for i := range sub.Tasks {
			sub.Tasks[i].Parameters = map[string]string{"Scene": "loc://gone/shot.ma"} // no such location
		}
	})
	s := newUndeliverableScheduler(st, 3)
	s.cfg.AssignBatchSize = 2

	walk := runWalk(t, s, w)

	settled := 0
	for _, attempts := range attemptsOf(t, st, ids) {
		settled += len(attempts)
	}
	if settled != 2 || walk.settled != 2 || len(walk.batch) != 0 {
		t.Errorf("settled %d attempts (walk counted %d), batch %d; want 2, 2, 0", settled, walk.settled, len(walk.batch))
	}
}

// lostLeaseStore answers LeaseTask call n (1-based) with LeaseLost, without
// leasing, when lose(n), and otherwise leases for real. It counts the calls.
type lostLeaseStore struct {
	store.Store

	lose  func(n int) bool
	calls int
}

func (s *lostLeaseStore) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	s.calls++
	if s.lose(s.calls) {
		return store.LeaseResult{Outcome: store.LeaseLost}, nil
	}
	return s.Store.LeaseTask(ctx, req)
}

// TestLeaseWalk_LostRaceSkipsOneTask pins that a lost lease skips that task
// alone: the step's next task is leased.
func TestLeaseWalk_LostRaceSkipsOneTask(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	one := 1
	ids := submitReadyWith(t, inner, "q1", []*int{&one, &one}, nil, nil)
	st := &lostLeaseStore{Store: inner, lose: func(n int) bool { return n == 1 }}
	s := newMetricsScheduler(st, &recordBus{}, "f1")

	walk := runWalk(t, s, w)

	if len(walk.batch) != 1 || st.calls != 2 {
		t.Fatalf("batch %d, LeaseTask calls %d; want 1 and 2", len(walk.batch), st.calls)
	}
	if got := mustTask(t, inner, ids[1]); got.Status != store.TaskStatusAssigned {
		t.Errorf("second task = %q, want assigned", got.Status)
	}
}

// TestLeaseWalk_LostLeasesRereadTheWorker pins what maxConsecutiveLostLeases
// lost leases in a row, across rows, mean: the walk re-reads the worker and ends
// only when the worker may no longer be leased work; otherwise it goes on. A
// lease that is not lost starts the count again.
func TestLeaseWalk_LostLeasesRereadTheWorker(t *testing.T) {
	cases := []struct {
		name      string
		lose      func(n int) bool
		change    func(t *testing.T, st *fake.Store) // the worker's row after the walk read it; nil for none
		wantCalls int
		wantBatch int
	}{
		{"the worker can still take work: the walk goes on", func(int) bool { return true }, nil, 8, 0},
		{"a lease in between resets the count", func(n int) bool { return n != 3 }, nil, 8, 1},
		{
			"the worker was disabled: the walk ends", func(int) bool { return true },
			func(t *testing.T, st *fake.Store) {
				t.Helper()
				if _, err := st.SetWorkerDisabled(t.Context(), "w1", true, ""); err != nil {
					t.Fatalf("SetWorkerDisabled: %v", err)
				}
			},
			maxConsecutiveLostLeases, 0,
		},
		{
			"the worker is retiring: the walk ends", func(int) bool { return true },
			func(t *testing.T, st *fake.Store) {
				t.Helper()
				storetest.InjectWorkerPower(t, st, "w1", store.PowerRetiring, "")
			},
			maxConsecutiveLostLeases, 0,
		},
		{
			"the worker read online went offline: the walk ends", func(int) bool { return true },
			func(t *testing.T, st *fake.Store) {
				t.Helper()
				if _, _, err := st.OfflineWorker(t.Context(), "w1", "", time.Now()); err != nil {
					t.Fatalf("OfflineWorker: %v", err)
				}
			},
			maxConsecutiveLostLeases, 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newCheckedFake(t)
			w := seedWalkFarm(t, inner, func(w *store.Worker) { w.CPUCount = 16 })
			one := 1
			for range 8 { // one step per job, so the lost leases span rows
				submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
			}
			if tc.change != nil {
				tc.change(t, inner)
			}
			st := &lostLeaseStore{Store: inner, lose: tc.lose}
			s := newMetricsScheduler(st, &recordBus{}, "f1")

			walk := runWalk(t, s, w)

			if st.calls != tc.wantCalls || len(walk.batch) != tc.wantBatch {
				t.Errorf("LeaseTask calls %d, batch %d; want %d and %d", st.calls, len(walk.batch), tc.wantCalls, tc.wantBatch)
			}
		})
	}
}

// rowLostStore answers every lease of one of tasks with LeaseLost, after
// running change once, just before the first of them: the job or queue stops
// being leasable while the walk drains its row. Other leases go through. It
// counts the leases of tasks.
type rowLostStore struct {
	store.Store

	tasks  map[string]bool
	change func()
	once   sync.Once
	calls  int
}

func (s *rowLostStore) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	if !s.tasks[req.TaskID] {
		return s.Store.LeaseTask(ctx, req)
	}
	s.once.Do(s.change)
	s.calls++
	return store.LeaseResult{Outcome: store.LeaseLost}, nil
}

// TestLeaseWalk_LostLeasesRereadTheRow pins that maxConsecutiveLostLeases lost
// leases in a row inside one row re-read that row's job and queue, past the
// walk's memo: a job or queue no longer leasable is refused for the rest of the
// walk, its row ends, and a later row is still leased.
func TestLeaseWalk_LostLeasesRereadTheRow(t *testing.T) {
	cases := []struct {
		name   string
		later  string // the later job's queue
		change func(t *testing.T, st *fake.Store, jobID string)
		want   func(jobID string) refusalKey
	}{
		{
			name: "job paused", later: "q1",
			change: func(t *testing.T, st *fake.Store, jobID string) {
				t.Helper()
				if err := st.PauseJob(t.Context(), jobID, time.Now().UTC()); err != nil {
					t.Fatalf("PauseJob: %v", err)
				}
			},
			want: func(jobID string) refusalKey { return refusalKey{refuseJob, jobID} },
		},
		{
			name: "job deleted", later: "q1",
			change: func(t *testing.T, st *fake.Store, jobID string) {
				t.Helper()
				if err := st.DeleteJob(t.Context(), jobID); err != nil {
					t.Fatalf("DeleteJob: %v", err)
				}
			},
			want: func(jobID string) refusalKey { return refusalKey{refuseJob, jobID} },
		},
		{
			name: "job moved to another queue", later: "q1",
			change: func(t *testing.T, st *fake.Store, jobID string) {
				t.Helper()
				job := mustJob(t, st, jobID)
				job.QueueID = "q2"
				if _, err := st.UpdateJob(t.Context(), job); err != nil {
					t.Fatalf("UpdateJob: %v", err)
				}
			},
			want: func(jobID string) refusalKey { return refusalKey{refuseJob, jobID} },
		},
		{
			name: "queue paused", later: "q2",
			change: func(t *testing.T, st *fake.Store, _ string) {
				t.Helper()
				q, err := st.GetQueue(t.Context(), "q1")
				if err != nil {
					t.Fatalf("GetQueue: %v", err)
				}
				q.Paused = true
				if _, err := st.UpdateQueue(t.Context(), q); err != nil {
					t.Fatalf("UpdateQueue: %v", err)
				}
			},
			want: func(string) refusalKey { return refusalKey{refuseQueue, "q1"} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newCheckedFake(t)
			w := seedWalkFarm(t, inner, func(w *store.Worker) { w.CPUCount = 16 })
			if _, err := inner.CreateQueue(t.Context(), store.Queue{ID: "q2", FarmID: "f1", Name: "Q2"}); err != nil {
				t.Fatal(err)
			}
			one := 1
			first := submitReadyWith(t, inner, "q1", slices.Repeat([]*int{&one}, 8), nil, atPriority(100, nil))
			later := submitReadyWith(t, inner, tc.later, []*int{&one}, nil, atPriority(0, nil))[0]
			jobID := mustTask(t, inner, first[0]).JobID
			st := &rowLostStore{Store: inner, tasks: map[string]bool{}}
			for _, id := range first {
				st.tasks[id] = true
			}
			st.change = func() { tc.change(t, inner, jobID) }
			s := newMetricsScheduler(st, &recordBus{}, "f1")

			walk := runWalk(t, s, w)

			if st.calls != maxConsecutiveLostLeases {
				t.Errorf("leases of the first job = %d, want %d: the row ends once the re-read refuses it",
					st.calls, maxConsecutiveLostLeases)
			}
			if key := tc.want(jobID); !walk.refused[key] {
				t.Errorf("refusals = %v, want %v", walk.refused, key)
			}
			if got := mustTask(t, inner, later); got.Status != store.TaskStatusAssigned || len(walk.batch) != 1 {
				t.Errorf("later task = %q, batch %d; want it assigned alone", got.Status, len(walk.batch))
			}
		})
	}
}
