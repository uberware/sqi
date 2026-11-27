// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// leasewalk.go selects a lease batch by walking the farm's ready steps in the
// lease's priority order ([store.TaskStore.ListReadySteps]) rather than a fixed
// number of ready tasks, so a worker behind any amount of work it cannot take
// still reaches work it can.
//
// Every refusal the walk can find before the lease is a function of the step
// and its declared cores, the worker and live counts, never of one task, so the
// walk judges a step once and refuses all its tasks together. The exception is
// a storage location a task's own parameters name with no root for the worker,
// found by building that task, which is refused by name for every later task
// that names it ([leaseWalk.afterNoRoot]). Within one walk a
// refusal never wears off (the walk's own leases only add to the counts, and
// the worker's free cores only fall), so each is recorded and refuses every
// later step it covers without another store read. A pass is remembered too,
// which is safe only because [store.TaskStore.LeaseTask] re-checks every cap
// and is the decision.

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
	refuseFarm     refusalKind = iota // the farm's concurrency cap is reached
	refuseQueue                       // the queue's concurrency cap is reached
	refusePool                        // a usage pool (lowercased name) is full or not configured
	refuseJob                         // the job is paused, terminal, moved or gone, or this worker's binary cannot run it
	refuseStep                        // the step's assignment cannot be built for this worker
	refuseLocation                    // a storage location (by name) has no root for this worker
)

// refusalKey names one recorded refusal.
type refusalKey struct {
	kind refusalKind
	id   string
}

// leaseStep is what leasing one task means for the rest of the walk.
type leaseStep int

const (
	leaseLeased      leaseStep = iota // the task is in the batch
	leaseSkipped                      // the task is not, and the row goes on
	leaseRowRefused                   // a refusal now covers the row: end it
	leaseWalkStopped                  // end the whole walk
)

// maxConsecutiveLostLeases is how many lost leases in a row have the walk check
// whether its leases can still land (see [leaseWalk.lostLease]). Losing a race
// to another walk on the same step is the common cause, and is no reason to
// stop: the lost task is no longer ready, so the next one is another task.
const maxConsecutiveLostLeases = 3

// leaseWalk is one lease request's walk over the ready steps. It is not safe
// for concurrent use; the per-worker lease lock serializes walks for a worker.
type leaseWalk struct {
	s      *Scheduler
	worker store.Worker
	now    time.Time
	free   int // cores still free on the worker
	// replyCap is the most tasks one reply carries ([Config.AssignBatchSize]).
	// settled counts the tasks leased only to be failed as undeliverable,
	// which count against it with the batch, so a step whose assignment never
	// builds fails at most that many tasks per request.
	replyCap, settled int
	// exprShortfall is [Scheduler.workerExprShortfall] of worker.
	exprShortfall string
	locs          *storageLocations
	refused       map[refusalKey]bool
	// lost counts the leases lost in a row anywhere in the walk, and rowLost
	// those in the row being drained; a lease with any other outcome resets
	// both.
	lost, rowLost int
	// locRefused reports whether a location refusal is recorded, so a task's
	// parameters are scanned for refused locations only once there is one.
	locRefused bool
	// built counts the assignments the walk built (buildAssignMsg calls, each
	// of which parses the job's template).
	built int

	// Per-walk memos: each record and count is read at most once per walk.
	jobs        map[string]store.Job
	queues      map[string]store.Queue
	farms       map[string]store.Farm
	queueFull   map[string]bool
	farmFull    map[string]bool
	pools       map[string]store.UsagePool // by lowercased name; nil until read
	claimCounts map[string]int             // by lowercased pool name

	batch [][]byte
}

// newLeaseWalk starts a walk for worker with free cores free. The caller sets
// exprShortfall.
func (s *Scheduler) newLeaseWalk(worker store.Worker, free int) *leaseWalk {
	return &leaseWalk{
		s:           s,
		worker:      worker,
		now:         time.Now().UTC(),
		free:        free,
		replyCap:    s.cfg.AssignBatchSize,
		locs:        newStorageLocations(s.store),
		refused:     map[refusalKey]bool{},
		jobs:        map[string]store.Job{},
		queues:      map[string]store.Queue{},
		farms:       map[string]store.Farm{},
		queueFull:   map[string]bool{},
		farmFull:    map[string]bool{},
		claimCounts: map[string]int{},
	}
}

// full reports whether the walk can take no more tasks: no core is free, or
// the reply holds as many tasks as it may.
func (w *leaseWalk) full() bool {
	return w.free <= 0 || len(w.batch)+w.settled >= w.replyCap
}

// walkRows walks rows in order, draining each the worker may take, until the
// walk is full, stops, or fails. The batch so far is w.batch whatever it
// returns.
func (w *leaseWalk) walkRows(ctx context.Context, rows []store.ReadyStep) error {
	for _, row := range rows {
		if w.full() {
			return nil
		}
		ok, err := w.judgeRow(ctx, row)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		stop, err := w.drainRow(ctx, row)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	return nil
}

// refuse records a refusal for the rest of the walk.
func (w *leaseWalk) refuse(kind refusalKind, id string) {
	w.refused[refusalKey{kind, id}] = true
}

// covered reports whether a recorded refusal covers row: its farm, queue, job
// or step is refused, or it requests a refused pool.
func (w *leaseWalk) covered(row store.ReadyStep) bool {
	if w.refused[refusalKey{refuseFarm, row.FarmID}] || w.refused[refusalKey{refuseQueue, row.QueueID}] ||
		w.refused[refusalKey{refuseJob, row.JobID}] || w.refused[refusalKey{refuseStep, row.Step.ID}] {
		return true
	}
	for _, name := range stepPools(row.Step) {
		if w.refused[refusalKey{refusePool, strings.ToLower(name)}] {
			return true
		}
	}
	return false
}

// stepPools returns the usage pools step requests.
func stepPools(step store.Step) []string {
	if step.HostRequirements == nil {
		return nil
	}
	return step.HostRequirements.UsagePools
}

// judgeRow reports whether row may be drained, recording any keyed refusal.
// The checks run cheapest first, so a recorded refusal, a core misfit or a
// worker mismatch costs no store read.
func (w *leaseWalk) judgeRow(ctx context.Context, row store.ReadyStep) (bool, error) {
	if w.covered(row) || !w.coresFit(ctx, row) {
		return false, nil
	}
	if _, ok := stepMatchesWorker(w.worker, row.FarmID, row.QueueID, row.Step); !ok {
		return false, nil
	}
	job, err := w.compatJob(ctx, row)
	if err != nil {
		return false, err
	}
	// Cross-binary gates: an EXPR job is never handed to a worker whose
	// advertised caps are tighter than the ones this template was accepted
	// under, nor a job declaring a worker-enforced extension (SQI_LOG_CHECKS)
	// to a worker that did not advertise enforcing it. The task stays ready for
	// a capable worker; if none exists, the unschedulable sweep writes the same
	// reason onto it while that sweep is enabled. See exprcaps.go and
	// extcaps.go.
	if workerCompatBlock(w.exprShortfall, w.worker, job) != "" {
		w.refuse(refuseJob, row.JobID)
		return false, nil
	}
	if ok, err := w.capsAllow(ctx, row); err != nil || !ok {
		return false, err
	}
	return w.poolsAllow(ctx, row)
}

// coresFit reports whether one of row's tasks fits the worker's free cores. A
// misfit is not recorded: free cores only fall, so a later row of the same
// size fails the same arithmetic.
func (w *leaseWalk) coresFit(ctx context.Context, row store.ReadyStep) bool {
	// A declared reservation above the worker's total cores can never run here
	// whatever its load; say so, once per row. Debug, because every request
	// from this worker repeats it while the step waits. This does not change
	// scheduling.
	if row.RequiredCores > w.worker.CPUCount {
		w.s.logger.DebugContext(ctx, "scheduler: task may be unschedulable on this worker",
			slog.String("step_id", row.Step.ID),
			slog.Int("required_cores", row.RequiredCores),
			slog.Int("worker_cores", w.worker.CPUCount))
	}
	return coresCost(row.RequiredCores, w.worker) <= w.free
}

// compatJob returns the job record the cross-binary gates judge row by: one
// built from the row when it records the job's declared extensions, which is
// all the gates read then, and otherwise the stored job, whose raw template
// the EXPR gate falls back to scanning.
func (w *leaseWalk) compatJob(ctx context.Context, row store.ReadyStep) (store.Job, error) {
	if row.ExtensionsRecorded {
		return store.Job{
			ID: row.JobID, FarmID: row.FarmID, QueueID: row.QueueID,
			DeclaredExtensions: row.DeclaredExtensions, ExtensionsRecorded: true,
		}, nil
	}
	return w.job(ctx, row.JobID)
}

// capsAllow reports whether row's queue and farm are below their concurrency
// caps, recording the refusal of one that is not.
func (w *leaseWalk) capsAllow(ctx context.Context, row store.ReadyStep) (bool, error) {
	queue, err := w.queue(ctx, row.QueueID)
	if err != nil {
		return false, err
	}
	full, seen := w.queueFull[queue.ID]
	if !seen {
		if full, err = queueAtCapacity(ctx, w.s.store, queue); err != nil {
			return false, err
		}
		w.queueFull[queue.ID] = full
	}
	if full {
		w.refuse(refuseQueue, queue.ID)
		return false, nil
	}

	farm, err := w.farm(ctx, row.FarmID)
	if err != nil {
		return false, err
	}
	full, seen = w.farmFull[farm.ID]
	if !seen {
		if full, err = farmAtCapacity(ctx, w.s.store, farm); err != nil {
			return false, err
		}
		w.farmFull[farm.ID] = full
	}
	if full {
		w.refuse(refuseFarm, farm.ID)
		return false, nil
	}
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
// whose job is no longer leasable by now (it stopped being leasable after the
// list was read) is refused and drains nothing.
//
// It ends: every task it hands to leaseTask comes from a page after the
// cursor, which then moves past it, so a row makes at most one build and one
// LeaseTask call per ready task of its step, whatever their outcomes.
func (w *leaseWalk) drainRow(ctx context.Context, row store.ReadyStep) (stop bool, err error) {
	job, queue, ok, err := w.drainRecords(ctx, row)
	if err != nil || !ok {
		return err != nil, err
	}
	w.rowLost = 0

	cost := coresCost(row.RequiredCores, w.worker)
	var after store.TaskCursor
	for {
		// Each page is no larger than what can still be leased, and is fetched
		// only after a full one: a short page is the end of the row.
		limit := min(w.free/cost, w.replyCap-len(w.batch)-w.settled)
		if limit <= 0 {
			return false, nil
		}
		tasks, err := w.s.store.ListReadyTasksInStep(ctx, row.Step.ID, row.RequiredCores, w.now, after, limit)
		if err != nil {
			return true, fmt.Errorf("lease: list ready tasks of step %s: %w", row.Step.ID, err)
		}
		for _, task := range tasks {
			next, err := w.leaseTask(ctx, row, job, queue, task)
			if err != nil {
				return true, err
			}
			switch next {
			case leaseRowRefused:
				return false, nil
			case leaseWalkStopped:
				return true, nil
			case leaseLeased, leaseSkipped:
			}
		}
		if len(tasks) < limit {
			return false, nil
		}
		last := tasks[len(tasks)-1]
		after = store.TaskCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

// drainRecords reads the job and queue drainRow builds row's assignments from,
// and the usage pools its leases claim, and reports whether row may be drained:
// not when its job is no longer leasable ([jobLeasable]), which is then refused.
func (w *leaseWalk) drainRecords(ctx context.Context, row store.ReadyStep) (store.Job, store.Queue, bool, error) {
	job, err := w.job(ctx, row.JobID)
	if err != nil {
		return store.Job{}, store.Queue{}, false, err
	}
	if !jobLeasable(job, row) {
		w.refuse(refuseJob, job.ID)
		return store.Job{}, store.Queue{}, false, nil
	}
	queue, err := w.queue(ctx, row.QueueID)
	if err != nil {
		return store.Job{}, store.Queue{}, false, err
	}
	if len(stepPools(row.Step)) > 0 {
		if _, err := w.usagePools(ctx); err != nil {
			return store.Job{}, store.Queue{}, false, err
		}
	}
	return job, queue, true, nil
}

// leaseTask builds one task's assignment and leases it: the only production
// caller of buildAssignMsg on the lease path. A leased task's payload joins the
// batch and its cores leave the free count.
func (w *leaseWalk) leaseTask(
	ctx context.Context, row store.ReadyStep, job store.Job, queue store.Queue, task store.Task,
) (leaseStep, error) {
	s := w.s
	if w.namesRefusedLocation(task) {
		return leaseSkipped, nil
	}
	// The assignment is built before the lease, so a failure commits nothing
	// unless it is one the task should be charged for (see
	// classifyAssignFailure).
	w.built++
	msg, buildErr := buildAssignMsg(ctx, task, w.worker, job, row.Step, queue, w.locs)
	if buildErr != nil {
		if next, done, err := w.unbuildable(ctx, row, task, buildErr); done {
			return next, err
		}
	}

	// The walk's checks are early filters over values read a moment ago. This
	// call is the decision: one transaction leases the task, re-checks the
	// queue, farm and pool caps against their current values, and writes the
	// attempt and its claims (invariants I3 and I5). Every outcome other than
	// Leased writes nothing, so there is nothing to revert and the task simply
	// stays ready (or is no longer ours) for the next lease request.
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
		Claims:        buildUsageClaims(row.Step, w.pools),
		RequireOnline: w.worker.Status == store.WorkerStatusOnline,
	})
	if err != nil {
		return leaseWalkStopped, fmt.Errorf("lease: lease task %s: %w", task.ID, err)
	}
	if res.Outcome != store.LeaseLeased {
		s.logLeaseRefused(ctx, task.ID, res)
		return w.refusedAtLease(ctx, row, res)
	}
	w.lost, w.rowLost = 0, 0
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
		return w.stepAfterFailure(row, task), nil
	}
	payload, err := marshalAssignMsg(msg, attempt.ID, now)
	if err != nil {
		return leaseWalkStopped, fmt.Errorf("lease: marshal payload for %s: %w", task.ID, err)
	}
	w.batch = append(w.batch, payload)
	w.free -= coresCost(row.RequiredCores, w.worker)
	return leaseLeased, nil
}

// unbuildable decides what a failed build means before the lease. done reports
// that next (and err) end this task's turn; otherwise the task is leased anyway,
// to be failed as undeliverable.
func (w *leaseWalk) unbuildable(
	ctx context.Context, row store.ReadyStep, task store.Task, buildErr error,
) (next leaseStep, done bool, err error) {
	switch classifyAssignFailure(buildErr) {
	case assignSkipWorker:
		w.s.logger.DebugContext(ctx, "scheduler: task's assignment cannot be built for this worker — leaving it for another",
			slog.String("task_id", task.ID), slog.String("worker_id", w.worker.ID), slog.Any("error", buildErr))
		return w.afterNoRoot(row, task, buildErr), true, nil
	case assignStoreFailure:
		return leaseWalkStopped, true, fmt.Errorf("lease: build payload for %s: %w", task.ID, buildErr)
	case assignFailsTask:
		// Leased below, then failed through handleUndeliverableLease.
	}
	return leaseLeased, false, nil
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
		return leaseSkipped
	}
	w.refuse(refuseStep, row.Step.ID)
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
	if noRoot, ok := errors.AsType[*openjd.NoRootError](buildErr); ok &&
		paramsReferenceLoc(task.Parameters, func(name string) bool { return name == noRoot.Location }) {
		w.refuse(refuseLocation, noRoot.Location)
		w.locRefused = true
		return leaseSkipped
	}
	w.refuse(refuseStep, row.Step.ID)
	return leaseRowRefused
}

// namesRefusedLocation reports whether task's parameters reference a location
// the walk has refused, so the task is skipped without being built.
func (w *leaseWalk) namesRefusedLocation(task store.Task) bool {
	return w.locRefused && paramsReferenceLoc(task.Parameters, func(name string) bool {
		return w.refused[refusalKey{refuseLocation, name}]
	})
}

// refusedAtLease records the cap a refused lease names, ending row, or, when
// the lease was lost, decides what that means ([leaseWalk.lostLease]).
func (w *leaseWalk) refusedAtLease(ctx context.Context, row store.ReadyStep, res store.LeaseResult) (leaseStep, error) {
	if res.Outcome == store.LeaseLost {
		return w.lostLease(ctx, row)
	}
	w.lost, w.rowLost = 0, 0
	switch res.Outcome {
	case store.LeaseQueueFull:
		w.refuse(refuseQueue, row.QueueID)
	case store.LeaseFarmFull:
		w.refuse(refuseFarm, row.FarmID)
	case store.LeasePoolFull:
		w.refuse(refusePool, strings.ToLower(res.FullPool))
	default:
		return leaseSkipped, nil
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
// loop, and the re-reads cost at most three reads per that many lost leases.
func (w *leaseWalk) lostLease(ctx context.Context, row store.ReadyStep) (leaseStep, error) {
	w.lost++
	w.rowLost++
	if w.lost >= maxConsecutiveLostLeases {
		w.lost = 0
		if ok, err := w.workerMayLease(ctx); err != nil || !ok {
			return leaseWalkStopped, err
		}
	}
	if w.rowLost >= maxConsecutiveLostLeases {
		w.rowLost = 0
		ok, err := w.rowLeasable(ctx, row)
		if err != nil {
			return leaseWalkStopped, err
		}
		if !ok {
			return leaseRowRefused, nil
		}
	}
	return leaseSkipped, nil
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
// whether a lease of the row's tasks can still land. A job or queue that is
// gone or no longer leasable is refused for the rest of the walk; a fresh read
// replaces the memo's.
func (w *leaseWalk) rowLeasable(ctx context.Context, row store.ReadyStep) (bool, error) {
	job, err := w.s.store.GetJob(ctx, row.JobID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		w.refuse(refuseJob, row.JobID)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("lease: re-read job %s: %w", row.JobID, err)
	case !jobLeasable(job, row):
		w.refuse(refuseJob, row.JobID)
		return false, nil
	}
	w.jobs[job.ID] = job

	queue, err := w.s.store.GetQueue(ctx, row.QueueID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		w.refuse(refuseQueue, row.QueueID)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("lease: re-read queue %s: %w", row.QueueID, err)
	case queue.Paused:
		w.refuse(refuseQueue, row.QueueID)
		return false, nil
	}
	w.queues[queue.ID] = queue
	return true, nil
}

// jobLeasable reports whether job's tasks can be leased under row: the job is
// neither paused nor terminal, and is still in the queue and farm the row was
// listed under (a lease checks both, see [store.TaskStore.LeaseTask]).
func jobLeasable(job store.Job, row store.ReadyStep) bool {
	return job.Status != store.JobStatusPaused && !job.Status.IsTerminal() &&
		job.QueueID == row.QueueID && job.FarmID == row.FarmID
}

// job returns the job id, read once per walk.
func (w *leaseWalk) job(ctx context.Context, id string) (store.Job, error) {
	if j, ok := w.jobs[id]; ok {
		return j, nil
	}
	j, err := w.s.store.GetJob(ctx, id)
	if err != nil {
		return store.Job{}, fmt.Errorf("lease: get job %s: %w", id, err)
	}
	w.jobs[id] = j
	return j, nil
}

// queue returns the queue id, read once per walk.
func (w *leaseWalk) queue(ctx context.Context, id string) (store.Queue, error) {
	if q, ok := w.queues[id]; ok {
		return q, nil
	}
	q, err := w.s.store.GetQueue(ctx, id)
	if err != nil {
		return store.Queue{}, fmt.Errorf("lease: get queue %s: %w", id, err)
	}
	w.queues[id] = q
	return q, nil
}

// farm returns the farm id, read once per walk.
func (w *leaseWalk) farm(ctx context.Context, id string) (store.Farm, error) {
	if f, ok := w.farms[id]; ok {
		return f, nil
	}
	f, err := w.s.store.GetFarm(ctx, id)
	if err != nil {
		return store.Farm{}, fmt.Errorf("lease: get farm %s: %w", id, err)
	}
	w.farms[id] = f
	return f, nil
}

// usagePools returns every configured usage pool keyed by lowercased name (pool
// names are case-insensitive per OpenJD), read once per walk.
func (w *leaseWalk) usagePools(ctx context.Context) (map[string]store.UsagePool, error) {
	if w.pools != nil {
		return w.pools, nil
	}
	all, err := w.s.store.ListUsagePools(ctx)
	if err != nil {
		return nil, fmt.Errorf("lease: list usage pools: %w", err)
	}
	pools := make(map[string]store.UsagePool, len(all))
	for _, p := range all {
		pools[strings.ToLower(p.Name)] = p
	}
	w.pools = pools
	return pools, nil
}
