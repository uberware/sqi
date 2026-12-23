// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// leasewalk.go selects a lease batch by walking the farm's ready steps in the
// lease's priority order ([store.TaskStore.ListReadySteps]), so a worker
// behind any amount of work it cannot take still reaches work it can.
//
// Every refusal the walk can find before the lease is a function of the step
// and its declared cores, the worker and live counts, never of one task, so the
// walk judges a step once and refuses all its tasks together. The exception is
// a storage location a task's own parameters name with no root for the worker,
// found by building that task, which is refused by name for every later task
// that names it ([leaseWalk.afterNoRoot]). Within one walk a refusal never
// wears off (the walk's own leases only add to the counts, and what the worker
// has free only falls), so each is recorded and refuses every later step it
// covers without another store read. A pass is remembered too, which is safe
// only because [store.TaskStore.LeaseTask] re-checks every cap and is the
// decision.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
)

// refusalKind is what a recorded refusal is keyed on.
type refusalKind int

const (
	refuseFarm  refusalKind = iota // the farm's concurrency cap is reached
	refuseQueue                    // the queue is paused, gone or at its concurrency cap
	refusePool                     // a usage pool (lowercased name) is full or not configured
	refuseJob                      // the job is paused, terminal, moved or gone (blocked for every worker), or this worker's binary cannot run it or it is probing this worker and its one task is taken or in flight (specific to this worker)
	refuseStep                     // the step's assignment cannot be built for this worker
)

// refusalKey names one recorded refusal.
type refusalKey struct {
	kind refusalKind
	id   string
}

// leaseStep is what leasing one task means for the rest of the walk.
type leaseStep int

const (
	leaseNext        leaseStep = iota // the row goes on to its next task
	leaseRowRefused                   // a refusal now covers the row: end it
	leaseWalkStopped                  // end the whole walk
)

// leaseVerdict is why a lease walk ended, for passing a hand-off on.
type leaseVerdict struct {
	leased   int  // tasks leased into the batch
	full     bool // ended with no free cores or no reply room
	specific bool // skipped work for a reason specific to this worker, or exclusions/probes in play
	busy     bool // the worker had no free cores before the walk
	failed   bool // a store error, a fence, or leaseWalkStopped
}

// handoffs is how many more waiters a walk with this verdict wakes: two after
// a walk that leased and ended full, since more work may be ready; one when the
// walk failed, found the worker busy, or skipped work another worker may take;
// none when every skip was blocked for every worker.
func (v leaseVerdict) handoffs() int {
	switch {
	case v.failed, v.busy:
		return 1
	case v.leased > 0 && v.full:
		return 2
	case v.specific:
		return 1
	default:
		return 0
	}
}

// outcome is the verdict's metric label.
func (v leaseVerdict) outcome() string {
	switch {
	case v.failed:
		return "error"
	case v.busy:
		return "busy"
	case v.leased > 0:
		return "leased"
	case v.specific:
		return "worker_specific"
	default:
		return "blocked"
	}
}

// maxConsecutiveLostLeases is how many lost leases in a row have the walk check
// whether its leases can still land (see [leaseWalk.lostLease]). Lease marks
// keep concurrent walks off each other's tasks, so losing a race to another
// walk is rare (a set-aside task leased once the wait budget is spent); a lost
// lease more often comes from the task (it was canceled, deleted or began
// backing off), its job or queue, or the worker, which stopped being leasable.
// A lost task alone is no reason to stop: it is no longer ready, so the next
// one is another task.
const maxConsecutiveLostLeases = 3

// leaseWalk is one lease request's walk over the ready steps. It is not safe
// for concurrent use; the per-worker lease lock serializes walks for a worker.
type leaseWalk struct {
	s      *Scheduler
	worker store.Worker
	now    time.Time
	free   store.Resources // still free on the worker, less what is set aside for a hold
	// replyCap is the most tasks one reply carries ([Config.AssignBatchSize]).
	// settled counts the tasks leased only to be failed as undeliverable,
	// which count against it with the batch, so a step whose assignment never
	// builds fails at most that many tasks per request.
	replyCap, settled int
	// exprShortfall is [Scheduler.workerExprShortfall] of worker.
	exprShortfall string
	locs          *storageLocations
	refused       map[refusalKey]bool
	// refusedHere holds the refusals whose reason is specific to this worker
	// ([leaseWalk.refuseFor]).
	refusedHere map[refusalKey]bool
	// passed holds the queue and farm caps the walk found below capacity.
	passed map[refusalKey]bool
	// refusedLocs holds the storage locations, by name, a task's own
	// parameters named with no root for this worker.
	refusedLocs map[string]bool
	// probing holds the jobs, by ID, whose exclusion of this worker has
	// ended with no probe in flight: the walk leases one task of each, then
	// refuses the job ([leaseWalk.endProbe]).
	probing map[string]bool
	// lost counts the leases lost in a row anywhere in the walk; a lease with
	// any other outcome resets it.
	lost int
	// drain is what draining the current row, or the last one drained, found.
	drain rowDrain
	// built counts the assignments the walk built (buildAssignMsg calls, each
	// of which parses the job's template).
	built int
	// specific is set once the walk skips work for a reason specific to this
	// worker, which another worker may not share ([leaseWalk.skipFor]).
	specific bool
	// stopped is set when a lease's outcome ended the whole walk
	// ([leaseWalkStopped]).
	stopped bool
	// markWait is what is left of the time the walk may wait for other
	// walks' leases of tasks it set aside ([leaseWalk.awaitMark]).
	markWait time.Duration
	// hold is what the walk does with worker holds (holdwalk.go).
	hold holdState

	// Per-walk memos: each record and count is read at most once per walk.
	jobs        map[string]store.Job
	queues      map[string]store.Queue
	farms       map[string]store.Farm
	pools       map[string]store.UsagePool // by lowercased name; nil until read
	claimCounts map[string]int             // by lowercased pool name

	batch [][]byte
}

// rowRecords are the records drainRow builds a row's assignments and claims
// from.
type rowRecords struct {
	job   store.Job
	queue store.Queue
	// stallTimeout is the task's resolved stall timeout ([ResolveStallTimeout]).
	stallTimeout time.Duration
	pools        map[string]store.UsagePool // nil when the step requests none
	// cost is what each of the row's tasks takes of the worker.
	cost store.Resources
}

// rowDrain is what [leaseWalk.drainRow] has found in one row.
type rowDrain struct {
	// lost counts the leases lost in a row; a lease with any other outcome
	// resets it.
	lost int
	// anyBuilt and anyNoRoot are set once a task's assignment was built and
	// once a task had no storage root here.
	anyBuilt, anyNoRoot bool
}

// newLeaseWalk starts a walk for worker with free still free on it.
func (s *Scheduler) newLeaseWalk(worker store.Worker, free store.Resources) *leaseWalk {
	return &leaseWalk{
		s:      s,
		worker: worker,
		now:    time.Now().UTC(),
		free:   free,
		// This worker's EXPR shortfall depends only on the worker and this
		// server's configuration, so it is computed once for the whole walk.
		exprShortfall: s.workerExprShortfall(worker),
		replyCap:      s.cfg.AssignBatchSize,
		markWait:      s.leaseMarkWaitBudget,
		hold:          s.newHoldState(worker.ID),
		locs:          newStorageLocations(s.store),
		refused:       map[refusalKey]bool{},
		refusedHere:   map[refusalKey]bool{},
		passed:        map[refusalKey]bool{},
		refusedLocs:   map[string]bool{},
		probing:       map[string]bool{},
		jobs:          map[string]store.Job{},
		queues:        map[string]store.Queue{},
		farms:         map[string]store.Farm{},
		claimCounts:   map[string]int{},
	}
}

// full reports whether the walk can take no more tasks: no core is free, or
// the reply holds as many tasks as it may. A worker out of memory or GPUs is
// not full, because a task needing none of it can still run.
func (w *leaseWalk) full() bool {
	return w.free.Cores <= 0 || len(w.batch)+w.settled >= w.replyCap
}

// room is how many more tasks costing cost each the walk can lease.
func (w *leaseWalk) room(cost store.Resources) int {
	return min(w.free.Fits(cost), w.replyCap-len(w.batch)-w.settled)
}

// Ready-step page sizes, in steps. A lease usually ends inside its first page,
// which holds more steps than a default reply has tasks. Each later page, read
// only once the walk has passed over every step of the one before, doubles up
// to maxReadyStepPage, so the reads grow with the logarithm of the steps the
// walk passes over until pages reach that size, and by one per
// maxReadyStepPage steps after that.
const (
	firstReadyStepPage = 64
	maxReadyStepPage   = 1024

	// maxReadyTaskPage caps a page of one step's ready tasks (see drainRow).
	maxReadyTaskPage = 1024
)

// walk walks the ready steps of farmID and the worker's queues in the lease's
// order ([store.TaskStore.ListReadySteps]), page by page, until the walk is
// full, stops, fails or runs out of steps. The batch so far is w.batch
// whatever it returns.
//
// The pages leave out the jobs that exclude the worker and the tasks that
// avoid it; the walk adds only the probe's one-task cap ([leaseWalk.loadProbes]).
func (w *leaseWalk) walk(ctx context.Context, farmID string) error {
	if err := w.loadProbes(ctx); err != nil {
		return err
	}
	var after store.ReadyStepCursor
	for limit := firstReadyStepPage; ; limit = min(2*limit, maxReadyStepPage) {
		rows, err := w.s.store.ListReadySteps(ctx, farmID, w.worker.QueueIDs, w.worker.ID, w.now, after, limit)
		if err != nil {
			return fmt.Errorf("lease: list ready steps: %w", err)
		}
		ended, err := w.walkRows(ctx, rows)
		if err != nil || ended {
			return err
		}
		if countSteps(rows) < limit {
			w.passedAllRows(ctx)
			return nil
		}
		after = rows[len(rows)-1].Cursor()
	}
}

// verdict is why the walk ended, given err, what walk returned. It does not
// look at the worker's exclusions, which leave jobs out of the steps walked;
// a walk that steers a hand-off chain adds them ([Scheduler.chainVerdict]).
func (w *leaseWalk) verdict(err error) leaseVerdict {
	return leaseVerdict{
		leased:   len(w.batch),
		full:     w.full(),
		specific: w.specific,
		failed:   err != nil || w.stopped,
	}
}

// loadProbes reads the jobs whose exclusion of the worker has ended without a
// success since, which may each give it one task to probe the job: one whose
// probe is already in flight is refused for the whole walk, and each other is
// recorded in probing. It reads nothing while the scheduler knows none of the
// worker's exclusions can have ended ([probeTimes]).
func (w *leaseWalk) loadProbes(ctx context.Context) error {
	times := &w.s.probeTimes
	if times.skip(w.worker.ID, w.now) {
		return nil
	}
	since := times.generation()
	probes, nextEnd, err := w.s.store.ListProbingJobs(ctx, w.worker.ID, w.now)
	if err != nil {
		return fmt.Errorf("lease: list probing jobs: %w", err)
	}
	times.set(w.worker.ID, nextProbeTime(w.now, len(probes) > 0, nextEnd), since)
	for _, p := range probes {
		if p.InFlight {
			w.refuseFor(refuseJob, p.JobID)
			continue
		}
		w.probing[p.JobID] = true
	}
	return nil
}

// nextProbeTime is the earliest time after a probe query at now that a lease
// could find a probe: now when the query found one (it may still be there),
// else when the next exclusion ends, else never.
func nextProbeTime(now time.Time, found bool, nextEnd *time.Time) time.Time {
	switch {
	case found:
		return now
	case nextEnd != nil:
		return *nextEnd
	default:
		return farFuture
	}
}

// endProbe refuses row's job and reports true when the job is probing the
// worker, once one of its tasks has been leased: the probe is that task.
func (w *leaseWalk) endProbe(row store.ReadyStep) bool {
	if !w.probing[row.Step.JobID] {
		return false
	}
	w.refuseFor(refuseJob, row.Step.JobID)
	return true
}

// countSteps returns the number of steps rows holds; a step's rows are
// adjacent.
func countSteps(rows []store.ReadyStep) int {
	n := 0
	for i, row := range rows {
		if i == 0 || rows[i-1].Step.ID != row.Step.ID {
			n++
		}
	}
	return n
}

// walkRows walks rows in order, draining each the worker may take, and
// reports whether the walk ended (it is full or stopped) before the rows did,
// or failed.
func (w *leaseWalk) walkRows(ctx context.Context, rows []store.ReadyStep) (ended bool, err error) {
	for _, row := range rows {
		if w.full() {
			return true, nil
		}
		if w.hold.current != nil {
			w.reachRow(ctx, row)
		}
		ok, err := w.judgeRow(ctx, row)
		if err != nil {
			return true, err
		}
		if !ok {
			if w.hold.current != nil {
				w.heldRowRefused(ctx, row)
			}
			continue
		}
		stop, err := w.drainRow(ctx, row)
		if err != nil || stop {
			return true, err
		}
		if w.hold.current != nil {
			w.heldRowDrained(ctx, row)
		}
	}
	return w.full(), nil
}

// refuse records a refusal for the rest of the walk.
func (w *leaseWalk) refuse(kind refusalKind, id string) {
	w.refused[refusalKey{kind, id}] = true
}

// refuseFor records a refusal for the rest of the walk whose reason is
// specific to this worker ([leaseWalk.skipFor]).
func (w *leaseWalk) refuseFor(kind refusalKind, id string) {
	w.refuse(kind, id)
	w.refusedHere[refusalKey{kind, id}] = true
	w.skipFor()
}

// skipFor notes that the walk skipped work for a reason specific to this
// worker, so the work may still be another worker's.
func (w *leaseWalk) skipFor() {
	w.specific = true
}

// refuseIfGone refuses kind id and reports true when err says that record no
// longer exists: it was deleted after its step was listed, so the step cannot
// be leased, which ends the row, not the walk (as in [leaseWalk.rowLeasable]).
func (w *leaseWalk) refuseIfGone(err error, kind refusalKind, id string) bool {
	if !errors.Is(err, store.ErrNotFound) {
		return false
	}
	w.refuse(kind, id)
	return true
}

// covered reports whether a recorded refusal covers row: its farm, queue, job
// or step is refused, or it requests a refused pool.
func (w *leaseWalk) covered(row store.ReadyStep) bool {
	_, ok := w.refusalOf(row)
	return ok
}

// refusalOf returns a recorded refusal that covers row, if there is one.
func (w *leaseWalk) refusalOf(row store.ReadyStep) (refusalKey, bool) {
	for _, key := range [...]refusalKey{
		{refuseFarm, row.FarmID},
		{refuseQueue, row.QueueID},
		{refuseJob, row.Step.JobID},
		{refuseStep, row.Step.ID},
	} {
		if w.refused[key] {
			return key, true
		}
	}
	for _, name := range stepPools(row.Step) {
		if key := (refusalKey{refusePool, strings.ToLower(name)}); w.refused[key] {
			return key, true
		}
	}
	return refusalKey{}, false
}

// stepPools returns the usage pools step requests.
func stepPools(step store.Step) []string {
	if step.HostRequirements == nil {
		return nil
	}
	return step.HostRequirements.UsagePools
}

// judgeRow reports whether row may be drained, recording any keyed refusal.
// The checks run cheapest first, so a recorded refusal, a resource misfit
// or a worker mismatch costs no store read, except a misfit checked for a
// worker hold ([leaseWalk.passOver]).
func (w *leaseWalk) judgeRow(ctx context.Context, row store.ReadyStep) (bool, error) {
	if w.covered(row) {
		return false, nil
	}
	// Cross-binary gates: an EXPR job is never handed to a worker whose
	// advertised caps are tighter than the ones this template was accepted
	// under, nor a job declaring a worker-enforced extension (SQI_LOG_CHECKS)
	// to a worker that did not advertise enforcing it. The task stays ready for
	// a capable worker; if none exists, the unschedulable sweep writes the same
	// reason onto it while that sweep is enabled. See exprcaps.go and
	// extcaps.go. The gates are defined only here and passed to the checks for
	// a worker hold, so a row that fits and one passed over meet the same ones.
	gates := func(job store.Job) bool { return workerCompatBlock(w.exprShortfall, w.worker, job) == "" }
	if !w.fits(ctx, row) {
		w.skipFor()
		return false, w.passOver(ctx, row, gates)
	}
	if _, ok := stepMatchesWorker(w.worker, row.FarmID, row.QueueID, row.Step); !ok {
		w.skipFor()
		return false, nil
	}
	if ok, err := w.compatible(ctx, row, gates); err != nil || !ok {
		return false, err
	}
	return w.limitsAllow(ctx, row)
}

// limitsAllow reports whether row's queue, farm and usage pools have room for
// another task, recording the refusal of one that has none.
func (w *leaseWalk) limitsAllow(ctx context.Context, row store.ReadyStep) (bool, error) {
	if ok, err := w.capsAllow(ctx, row); err != nil || !ok {
		return false, err
	}
	return w.poolsAllow(ctx, row)
}

// compatGates reports whether the walk's worker passes the cross-binary gates
// for a job ([workerCompatBlock]).
type compatGates func(job store.Job) bool

// compatible reports whether the worker's binary can run row's job, refusing a
// job it cannot. gates is [leaseWalk.judgeRow]'s.
func (w *leaseWalk) compatible(ctx context.Context, row store.ReadyStep, gates compatGates) (bool, error) {
	job, err := w.compatJob(ctx, row)
	if w.refuseIfGone(err, refuseJob, row.Step.JobID) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !gates(job) {
		w.refuseFor(refuseJob, row.Step.JobID)
		return false, nil
	}
	return true, nil
}

// fits reports whether one of row's tasks fits the worker's free cores, memory
// and GPUs. A misfit is not recorded: what is free only falls, so a later row
// of the same size fails the same arithmetic.
func (w *leaseWalk) fits(ctx context.Context, row store.ReadyStep) bool {
	cost, total := row.TaskCost(w.worker.CPUCount), w.worker.Resources()
	// A task needing more than the worker has in total can never run here
	// whatever its load; say so, once per row. Debug, because every request
	// from this worker repeats it while the step waits. This does not change
	// scheduling.
	if total.Fits(cost) == 0 {
		w.s.logger.DebugContext(ctx, "scheduler: task may be unschedulable on this worker",
			slog.String("step_id", row.Step.ID),
			slog.Any("task_needs", cost), slog.Any("worker_has", total))
	}
	return w.free.Fits(cost) > 0
}

// compatJob returns the job record the cross-binary gates judge row by: one
// built from the row when it records the job's declared extensions, which is
// all the gates read then, and otherwise the stored job, whose raw template
// the EXPR gate falls back to scanning.
func (w *leaseWalk) compatJob(ctx context.Context, row store.ReadyStep) (store.Job, error) {
	if row.ExtensionsRecorded {
		return recordedJob(row), nil
	}
	return w.job(ctx, row.Step.JobID)
}

// recordedJob is what the cross-binary gates read of row's job, built from a
// row that records the job's declared extensions.
func recordedJob(row store.ReadyStep) store.Job {
	return store.Job{
		ID: row.Step.JobID, FarmID: row.FarmID, QueueID: row.QueueID,
		DeclaredExtensions: row.DeclaredExtensions, ExtensionsRecorded: true,
	}
}

// capsAllow reports whether row's queue and farm are below their concurrency
// caps, recording the refusal of one that is not.
func (w *leaseWalk) capsAllow(ctx context.Context, row store.ReadyStep) (bool, error) {
	ok, err := w.capAllows(refusalKey{refuseQueue, row.QueueID}, func() (bool, error) {
		queue, err := w.queue(ctx, row.QueueID)
		if err != nil {
			return false, err
		}
		return queueAtCapacity(ctx, w.s.store, queue)
	})
	if err != nil || !ok {
		return false, err
	}
	return w.capAllows(refusalKey{refuseFarm, row.FarmID}, func() (bool, error) {
		farm, err := w.farm(ctx, row.FarmID)
		if err != nil {
			return false, err
		}
		return farmAtCapacity(ctx, w.s.store, farm)
	})
}

// capAllows reports whether the cap key names is below capacity, asking
// atCapacity only the first time the walk meets it: a pass is remembered and a
// refusal recorded.
func (w *leaseWalk) capAllows(key refusalKey, atCapacity func() (bool, error)) (bool, error) {
	if w.passed[key] {
		return true, nil
	}
	full, err := atCapacity()
	if w.refuseIfGone(err, key.kind, key.id) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if full {
		w.refused[key] = true
		return false, nil
	}
	w.passed[key] = true
	return true, nil
}

// poolsAllow reports whether every usage pool row requests is configured and
// below capacity, recording a refusal naming the first that is not.
func (w *leaseWalk) poolsAllow(ctx context.Context, row store.ReadyStep) (bool, error) {
	names := stepPools(row.Step)
	if len(names) == 0 {
		return true, nil
	}
	pools, err := w.usagePools(ctx)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		lk := strings.ToLower(name)
		pool, configured := pools[lk]
		if !configured {
			continue // firstBlockedPool refuses it
		}
		if _, counted := w.claimCounts[lk]; counted {
			continue
		}
		count, err := w.s.store.ActiveClaimCount(ctx, pool.ID)
		if err != nil {
			return false, fmt.Errorf("lease: active claim count for pool %q: %w", name, err)
		}
		w.claimCounts[lk] = count
	}
	if blocked, ok := firstBlockedPool(names, pools, w.claimCounts); ok {
		w.refuse(refusePool, blocked)
		return false, nil
	}
	return true, nil
}

// drainRow leases the row's tasks in order; stop ends the whole walk. A row
// whose job or queue stopped being leasable after the list was read is refused
// and drains nothing.
//
// Each task is claimed in [Scheduler.leaseMarks] before it is built, unless it
// names a location the walk refused, which is skipped unclaimed. A task
// another walk leased after the page was read is passed over; one another walk
// is leasing now is set aside and revisited once the row's pages are read
// ([leaseWalk.revisitDeferred]), so concurrent walks on one step spend their
// lease transactions on different tasks.
//
// It ends: every task it hands to leaseTask comes from a page after the
// cursor, which then moves past it, or from the tasks set aside, each
// revisited once, so a row makes at most one build and one LeaseTask call per
// ready task of its step, whatever their outcomes.
func (w *leaseWalk) drainRow(ctx context.Context, row store.ReadyStep) (stop bool, err error) {
	w.drain = rowDrain{}
	rec, ok, err := w.drainRecords(ctx, row)
	if err != nil || !ok {
		return false, err
	}

	var (
		after    store.TaskCursor
		deferred []deferredTask
	)
	for limit := 0; ; {
		room := w.room(rec.cost)
		if room <= 0 {
			return false, nil
		}
		// The first page holds what can still be leased and one task more, so
		// a lease that takes all it can ends on that task, seen to remain
		// ([leaseWalk.outOfRoom]), or on a short page, and makes no further
		// read. A later page is read only because tasks of the one before were
		// not leased (skipped for a refused location, passed over for another
		// walk's lease, lost to another lease, or settled as undeliverable),
		// and doubles up to maxReadyTaskPage, so a step of skipped tasks costs
		// a few reads. A page is fetched only after a full one: a short page is
		// the end of the row.
		limit = max(room+1, min(2*limit, maxReadyTaskPage))
		page := w.s.leaseMarks.pageStamp()
		tasks, err := w.s.store.ListReadyTasksInStep(ctx, row.Step.ID, row.RequiredCores, w.worker.ID, w.now, after, limit)
		if err != nil {
			return false, fmt.Errorf("lease: list ready tasks of step %s: %w", row.Step.ID, err)
		}
		for _, task := range tasks {
			if w.outOfRoom(w.room(rec.cost)) { // task remains, unleased
				return false, nil
			}
			if w.skipsRefusedLocation(task) {
				continue
			}
			mark, state := w.s.leaseMarks.claim(task.ID, page)
			switch state {
			case markTaken:
				w.s.countLeaseMark("passed_over")
				continue
			case markInFlight:
				w.s.countLeaseMark("deferred")
				deferred = append(deferred, deferredTask{task: task, page: page})
				continue
			case markClaimed:
			}
			next, err := w.leaseTask(ctx, row, rec, task, mark)
			if err != nil {
				return false, err
			}
			if end, stop := w.rowEnds(next); end {
				return stop, nil
			}
		}
		if len(tasks) < limit {
			return w.revisitDeferred(ctx, row, rec, deferred)
		}
		last := tasks[len(tasks)-1]
		after = store.TaskCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

// rowEnds reports whether next, what leasing a task means for the walk, ends
// the row, and whether it stops the whole walk too.
func (w *leaseWalk) rowEnds(next leaseStep) (end, stop bool) {
	switch next {
	case leaseRowRefused:
		return true, false
	case leaseWalkStopped:
		w.stopped = true
		return true, true
	case leaseNext:
	}
	return false, false
}

// deferredTask is a task drainRow set aside because another walk was leasing
// it, and the stamp of the page holding it ([leaseMarks.pageStamp]).
type deferredTask struct {
	task store.Task
	page uint64
}

// revisitDeferred goes back, once the row's pages are read, to the tasks it set
// aside because another walk was leasing them ([leaseWalk.awaitMark]): one
// that walk leased is passed over, one it did not take is leased here, and one
// still in flight when the walk's wait budget is spent is leased anyway, at
// worst a lost lease. The walk waits only here, after every
// mark it claimed in the row is resolved, so two walks never wait on each
// other. A task naming a location the walk refused after setting it aside is
// skipped before any wait, since it would not be built whatever that lease's
// outcome.
func (w *leaseWalk) revisitDeferred(
	ctx context.Context, row store.ReadyStep, rec rowRecords, deferred []deferredTask,
) (stop bool, err error) {
	for _, d := range deferred {
		if w.outOfRoom(w.room(rec.cost)) { // task remains, unleased
			return false, nil
		}
		if w.skipsRefusedLocation(d.task) {
			continue
		}
		mark, state := w.awaitMark(ctx, d)
		if state == markTaken {
			w.s.countLeaseMark("passed_over")
			continue
		}
		next, err := w.leaseTask(ctx, row, rec, d.task, mark) // mark is nil when still in flight
		if err != nil {
			return false, err
		}
		if end, stop := w.rowEnds(next); end {
			return stop, nil
		}
	}
	return false, nil
}

// awaitMark waits, within what is left of the walk's budget, for another
// walk's lease of d's task to resolve, and returns the mark the walk now holds
// on it: markClaimed with the walk's own mark when the other lease did not
// take the task (or the task is ready again), markTaken when it did, and
// markInFlight with no mark when the budget is spent (or the walk's context
// ended) before it resolved. It counts a task it waits for as waited, one it
// gives up on because the budget is spent as budget_spent (not one it gives up
// on because the walk's context ended), and the time it waits.
func (w *leaseWalk) awaitMark(ctx context.Context, d deferredTask) (*leaseMark, markState) {
	marks := w.s.leaseMarks
	waited := false
	for {
		mark, state := marks.claim(d.task.ID, d.page)
		if state != markInFlight {
			return mark, state
		}
		if w.markWait <= 0 {
			if ctx.Err() == nil { // a walk whose context ended did not run out of budget
				w.s.countLeaseMark("budget_spent")
			}
			return nil, markInFlight
		}
		if !waited {
			waited = true
			w.s.countLeaseMark("waited")
		}
		start := time.Now()
		timer := time.NewTimer(w.markWait)
		resolved := false
		select {
		case <-mark.Done():
			resolved = true
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		spent := time.Since(start)
		if resolved {
			w.markWait = max(0, w.markWait-spent)
		} else { // the budget ran out, or the walk's context ended
			w.markWait = 0
		}
		w.s.metrics.SchedulerLeaseMarkWait.Add(spent.Seconds())
	}
}

// outOfRoom reports whether room, the tasks of a row the walk can still
// lease, is none, with a ready task of the row known to remain. A walk that is
// not full has run out of room because that task needs more cores, memory
// or GPUs than are left: a misfit specific to this worker, as in
// [leaseWalk.fits].
func (w *leaseWalk) outOfRoom(room int) bool {
	if room > 0 {
		return false
	}
	if !w.full() {
		w.skipFor()
	}
	return true
}

// drainRecords reads the records drainRow builds row's assignments and claims
// from, and reports whether row may be drained: not when its job or queue is
// no longer leasable ([leaseWalk.leasable]), which is then refused.
func (w *leaseWalk) drainRecords(ctx context.Context, row store.ReadyStep) (rowRecords, bool, error) {
	job, err := w.job(ctx, row.Step.JobID)
	if w.refuseIfGone(err, refuseJob, row.Step.JobID) {
		return rowRecords{}, false, nil
	}
	if err != nil {
		return rowRecords{}, false, err
	}
	queue, err := w.queue(ctx, row.QueueID)
	if w.refuseIfGone(err, refuseQueue, row.QueueID) {
		return rowRecords{}, false, nil
	}
	if err != nil {
		return rowRecords{}, false, err
	}
	if !w.leasable(row, job, queue) {
		return rowRecords{}, false, nil
	}
	farm, err := w.farm(ctx, row.FarmID)
	if w.refuseIfGone(err, refuseFarm, row.FarmID) {
		return rowRecords{}, false, nil
	}
	if err != nil {
		return rowRecords{}, false, err
	}
	rec := rowRecords{
		job: job, queue: queue,
		stallTimeout: ResolveStallTimeout(queue, farm, w.s.cfg.DefaultStallTimeout),
		cost:         row.TaskCost(w.worker.CPUCount),
	}
	if len(stepPools(row.Step)) > 0 {
		if rec.pools, err = w.usagePools(ctx); err != nil {
			return rowRecords{}, false, err
		}
	}
	return rec, true, nil
}

// leaseTask builds one task's assignment and leases it: the only production
// caller of buildAssignMsg on the lease path. A leased task's payload joins the
// batch and its cost leaves what is free. Its callers skip a task naming a
// refused location first ([leaseWalk.skipsRefusedLocation]).
//
// mark is the walk's claim on the task in [Scheduler.leaseMarks] (nil for
// none). It is resolved as soon as the lease returns, taken only when the lease
// took the task, and removed on every path that returns before then.
func (w *leaseWalk) leaseTask(
	ctx context.Context, row store.ReadyStep, rec rowRecords, task store.Task, mark *leaseMark,
) (leaseStep, error) {
	defer mark.resolve(false)
	s := w.s
	// The assignment is built before the lease, so a failure commits nothing
	// unless it is one the task should be charged for (see
	// classifyAssignFailure), which is leased below and then failed through
	// handleUndeliverableLease.
	w.built++
	msg, buildErr := buildAssignMsg(ctx, task, w.worker, rec.job, row.Step, rec.queue, rec.stallTimeout, w.locs, s.cfg.ExprLimits)
	if buildErr != nil && classifyAssignFailure(buildErr) != assignFailsTask {
		return w.unbuildable(ctx, row, task, buildErr)
	}
	w.drain.anyBuilt = true

	// The walk's checks are early filters over values read a moment ago. This
	// call is the decision: one transaction leases the task, re-checks the
	// queue, farm and pool caps against their current values, and writes the
	// attempt and its claims (invariants I3 and I5). Every outcome other than
	// Leased writes nothing, so there is nothing to revert and the task stays
	// ready (or is no longer ours) for the next lease request.
	//
	// A worker read online must still be online, and still exist, when the
	// lease commits. A deregister or a deletion can land between that read and
	// this write: a preempted worker's own shutdown reports return its tasks
	// to ready and wake its parked request just before its deregister arrives,
	// and the task would otherwise be assigned to a worker that has left. A
	// worker read offline is still served (see "Known gaps" in
	// docs/architecture.md), so a live worker the sweep wrongly took offline is
	// refused at most once.
	now := time.Now().UTC()
	res, err := s.store.LeaseTask(ctx, store.LeaseRequest{
		TaskID:        task.ID,
		WorkerID:      w.worker.ID,
		AttemptID:     uuid.NewString(),
		Now:           now,
		Claims:        buildUsageClaims(row.Step, rec.pools),
		RequireOnline: w.worker.Status == store.WorkerStatusOnline,
	})
	mark.resolve(err == nil && res.Outcome == store.LeaseLeased)
	s.countLeaseOutcome(res.Outcome, err)
	if err != nil {
		return leaseWalkStopped, fmt.Errorf("lease: lease task %s: %w", task.ID, err)
	}
	if res.Outcome != store.LeaseLeased {
		s.logLeaseRefused(ctx, task.ID, res)
		return w.refusedAtLease(ctx, row, res)
	}
	w.lost, w.drain.lost = 0, 0
	w.leasedFrom(ctx, row)
	attempt := res.Attempt
	// The scheduler already knows both fields the log-ingest path needs, so
	// the cache is filled here and the first log chunk needs no store read.
	s.attemptCache.put(attempt.ID, attempt.WorkerID, attempt.TaskID)

	if buildErr != nil {
		// The lease committed only so the failure has an attempt to be
		// charged to: settle it as a failed attempt and go on to the next task.
		if err := s.handleUndeliverableLease(ctx, attempt, task, buildErr); err != nil {
			return leaseWalkStopped, fmt.Errorf("lease: fail undeliverable task %s: %w", task.ID, err)
		}
		w.settled++
		if w.endProbe(row) {
			return leaseRowRefused, nil
		}
		return w.stepAfterFailure(row, task), nil
	}
	payload, err := marshalAssignMsg(msg, attempt.ID, now)
	if err != nil {
		return leaseWalkStopped, fmt.Errorf("lease: marshal payload for %s: %w", task.ID, err)
	}
	w.batch = append(w.batch, payload)
	w.free = w.free.Sub(rec.cost)
	if w.endProbe(row) {
		return leaseRowRefused, nil
	}
	return leaseNext, nil
}

// unbuildable decides what a build failure that charges the task nothing
// ([assignSkipWorker], [assignStoreFailure]) means for the walk.
func (w *leaseWalk) unbuildable(ctx context.Context, row store.ReadyStep, task store.Task, buildErr error) (leaseStep, error) {
	if classifyAssignFailure(buildErr) == assignStoreFailure {
		return leaseWalkStopped, fmt.Errorf("lease: build payload for %s: %w", task.ID, buildErr)
	}
	w.s.logger.DebugContext(ctx, "scheduler: task's assignment cannot be built for this worker — leaving it for another",
		slog.String("task_id", task.ID), slog.String("worker_id", w.worker.ID), slog.Any("error", buildErr))
	return w.afterNoRoot(row, task, buildErr), nil
}

// stepAfterFailure is what a task's failed build, leased and settled as
// undeliverable, means for its row. A failure no parameter of the task can
// cause (it names no loc:// location itself) comes from the job, the step or
// the worker, so every other task of the step fails the same way here: refuse
// the step for the rest of the walk. One whose parameters reference a location
// may be that task's alone, so the row goes on.
//
// The test reads the task's own parameters whatever the cause of the failure,
// so any [assignFailsTask] failure on a task with no loc:// parameter refuses
// the step, and such a step progresses one task per request.
func (w *leaseWalk) stepAfterFailure(row store.ReadyStep, task store.Task) leaseStep {
	if paramsReferenceLocs(task.Parameters) {
		return leaseNext
	}
	w.refuseFor(refuseStep, row.Step.ID)
	return leaseRowRefused
}

// afterNoRoot is what a build failing for want of a storage root on this
// worker ([assignSkipWorker]) means for the walk. When the task's own
// parameters reference the location, the location is refused for the rest of
// the walk and the row goes on: other tasks may not reference it, and one that
// does, in any step, is skipped without being built, since its build would
// fail on the same location (the walk reads the storage locations once, and
// the worker's compute location is fixed). Otherwise the location comes from
// the job or the step, every task of the step fails the same way, and the step
// is refused.
func (w *leaseWalk) afterNoRoot(row store.ReadyStep, task store.Task, buildErr error) leaseStep {
	w.drain.anyNoRoot = true
	if noRoot, ok := errors.AsType[*openjd.NoRootError](buildErr); ok &&
		paramsReferenceLoc(task.Parameters, func(name string) bool { return name == noRoot.Location }) {
		w.refusedLocs[noRoot.Location] = true
		w.skipFor()
		return leaseNext
	}
	w.refuseFor(refuseStep, row.Step.ID)
	return leaseRowRefused
}

// skipsRefusedLocation reports whether task's parameters reference a location
// the walk has refused, so the task is skipped without being built, and counts
// the skip as specific to this worker ([leaseWalk.skipFor]).
func (w *leaseWalk) skipsRefusedLocation(task store.Task) bool {
	skip := len(w.refusedLocs) > 0 &&
		paramsReferenceLoc(task.Parameters, func(name string) bool { return w.refusedLocs[name] })
	if skip {
		w.drain.anyNoRoot = true
		w.skipFor()
	}
	return skip
}

// refusedAtLease records the cap a refused lease names, ending row, or, when
// the lease was lost, decides what that means ([leaseWalk.lostLease]).
func (w *leaseWalk) refusedAtLease(ctx context.Context, row store.ReadyStep, res store.LeaseResult) (leaseStep, error) {
	if res.Outcome == store.LeaseLost {
		return w.lostLease(ctx, row)
	}
	w.lost, w.drain.lost = 0, 0
	switch res.Outcome {
	case store.LeaseQueueFull:
		w.refuse(refuseQueue, row.QueueID)
	case store.LeaseFarmFull:
		w.refuse(refuseFarm, row.FarmID)
	case store.LeasePoolFull:
		w.refuse(refusePool, strings.ToLower(res.FullPool))
	default:
		return leaseNext, nil
	}
	return leaseRowRefused, nil
}

// lostLease skips a task whose lease was lost. [store.LeaseLost] has three
// kinds of cause, and each is either re-checked here or ends by itself:
//
//   - the task's own: another lease took it, it was canceled or deleted, or it
//     began backing off again. It is no longer ready, so the row's next task
//     is another one, and paging forward from the cursor makes progress.
//   - the job's or queue's: the job was paused, finished, moved to another
//     queue or farm, or deleted, or its queue was paused. After
//     [maxConsecutiveLostLeases] lost in a row in one row, the job and queue
//     are re-read past the walk's memo; one no longer leasable is refused and
//     the row ends.
//   - the worker's: it was disabled, began retiring or sleeping, or (when it
//     was read online) went offline or was deleted. After
//     [maxConsecutiveLostLeases] lost in a row anywhere in the walk, the worker
//     is re-read, and the walk ends if it may no longer be leased work.
//
// Otherwise the counts start again and the walk goes on. Every lost lease uses
// up one ready task of its row (see [leaseWalk.drainRow]), so this cannot
// loop, and the re-reads cost at most three reads per
// [maxConsecutiveLostLeases] lost leases.
func (w *leaseWalk) lostLease(ctx context.Context, row store.ReadyStep) (leaseStep, error) {
	w.lost++
	w.drain.lost++
	if w.lost >= maxConsecutiveLostLeases {
		w.lost = 0
		if ok, err := w.workerMayLease(ctx); err != nil || !ok {
			return leaseWalkStopped, err
		}
	}
	if w.drain.lost >= maxConsecutiveLostLeases {
		w.drain.lost = 0
		ok, err := w.rowLeasable(ctx, row)
		if err != nil {
			return leaseWalkStopped, err
		}
		if !ok {
			return leaseRowRefused, nil
		}
	}
	return leaseNext, nil
}

// workerMayLease re-reads the walk's worker and reports whether a lease to it
// can still land: it may take new work and, when the walk read it online (so
// its leases require it online), it still is. A worker with no row any more
// cannot.
func (w *leaseWalk) workerMayLease(ctx context.Context) (bool, error) {
	cur, err := w.s.store.GetWorker(ctx, w.worker.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lease: re-read worker %s: %w", w.worker.ID, err)
	}
	if !cur.MayTakeNewWork() {
		return false, nil
	}
	return w.worker.Status != store.WorkerStatusOnline || cur.Status == store.WorkerStatusOnline, nil
}

// rowLeasable re-reads row's job and queue, past the walk's memo, and reports
// whether a lease of the row's tasks can still land ([leaseWalk.leasable]). A
// job or queue that is gone is refused for the rest of the walk; a fresh read
// replaces the memo's.
func (w *leaseWalk) rowLeasable(ctx context.Context, row store.ReadyStep) (bool, error) {
	job, err := w.s.store.GetJob(ctx, row.Step.JobID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		w.refuse(refuseJob, row.Step.JobID)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("lease: re-read job %s: %w", row.Step.JobID, err)
	}
	queue, err := w.s.store.GetQueue(ctx, row.QueueID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		w.refuse(refuseQueue, row.QueueID)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("lease: re-read queue %s: %w", row.QueueID, err)
	}
	w.jobs[job.ID], w.queues[queue.ID] = job, queue
	return w.leasable(row, job, queue), nil
}

// leasable reports whether a lease of row's tasks can still land given its job
// and queue, refusing the one that stops it: the job is paused or terminal, or
// is no longer in the queue and farm the row was listed under (a lease checks
// all three, see [store.TaskStore.LeaseTask]), or the queue is paused.
func (w *leaseWalk) leasable(row store.ReadyStep, job store.Job, queue store.Queue) bool {
	if job.Status == store.JobStatusPaused || job.Status.IsTerminal() ||
		job.QueueID != row.QueueID || job.FarmID != row.FarmID {
		w.refuse(refuseJob, job.ID)
		return false
	}
	if queue.Paused {
		w.refuse(refuseQueue, queue.ID)
		return false
	}
	return true
}

// job returns the job id, read once per walk.
func (w *leaseWalk) job(ctx context.Context, id string) (store.Job, error) {
	return readMemo(ctx, w.jobs, "job", id, w.s.store.GetJob)
}

// queue returns the queue id, read once per walk.
func (w *leaseWalk) queue(ctx context.Context, id string) (store.Queue, error) {
	return readMemo(ctx, w.queues, "queue", id, w.s.store.GetQueue)
}

// farm returns the farm id, read once per walk.
func (w *leaseWalk) farm(ctx context.Context, id string) (store.Farm, error) {
	return readMemo(ctx, w.farms, "farm", id, w.s.store.GetFarm)
}

// readMemo returns the record id from memo, reading it with get the first
// time. Unlike [readOnce], a record that does not exist is an error.
func readMemo[T any](
	ctx context.Context, memo map[string]T, what, id string, get func(context.Context, string) (T, error),
) (T, error) {
	if v, ok := memo[id]; ok {
		return v, nil
	}
	v, err := get(ctx, id)
	if err != nil {
		return v, fmt.Errorf("lease: get %s %s: %w", what, id, err)
	}
	memo[id] = v
	return v, nil
}

// usagePools returns every configured usage pool keyed by lowercased name
// ([poolsByName]), read once per walk.
func (w *leaseWalk) usagePools(ctx context.Context) (map[string]store.UsagePool, error) {
	if w.pools != nil {
		return w.pools, nil
	}
	all, err := w.s.store.ListUsagePools(ctx)
	if err != nil {
		return nil, fmt.Errorf("lease: list usage pools: %w", err)
	}
	w.pools = poolsByName(all)
	return w.pools, nil
}
