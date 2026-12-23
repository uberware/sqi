// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// sweepUnschedulable flags each ready task that has waited longer than
// UnschedulableGrace and that no online worker can satisfy, and clears the
// flag on tasks that have become schedulable (e.g. a matching worker joined,
// or the job/step's requirements no longer apply). With [Config.HoldWorkerAfter]
// set, a task lease walks pass over for lack of room is flagged too
// ([Scheduler.roomReason]). A no-op when
// UnschedulableGrace <= 0, which is the "off" setting and is not replaced by a
// default (see [Config.UnschedulableGrace]).
func (s *Scheduler) sweepUnschedulable(ctx context.Context) {
	if s.cfg.UnschedulableGrace <= 0 {
		return
	}
	now := s.now().UTC()
	cutoff := now.Add(-s.cfg.UnschedulableGrace)

	// store.MaxLimit, not 0: ListReadyTasks treats a limit of 0 as "return zero
	// rows", not "unlimited". store.MaxLimit is this package's "fetch
	// effectively all" convention (e.g. checkStepCompletion).
	ready, err := s.store.ListReadyTasks(ctx, s.cfg.FarmID, nil, now, store.MaxLimit)
	if err != nil {
		s.logger.WarnContext(ctx, "scheduler: unschedulable sweep: list ready tasks failed", slog.Any("error", err))
		return
	}
	if len(ready) == 0 {
		return
	}

	workers, err := s.onlineWorkers(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "scheduler: unschedulable sweep: list workers failed", slog.Any("error", err))
		return
	}

	// A task's answer depends only on its step (which fixes its job), the
	// cores it needs and the worker it avoids until which minute, so each is
	// evaluated once per sweep: a backlog of one step costs one job, step and
	// pool read, not one per task. A task whose own parameters hold a loc://
	// reference is the exception, since its storage locations are its own,
	// and is evaluated by itself.
	verdicts := map[stepCores]string{}
	locs := newStorageLocations(s.store)
	exclusions := map[string]map[string]time.Time{}
	for _, task := range ready {
		if s.deposed() {
			return
		}
		// The grace window delays only the first flag on a freshly-ready task
		// (UnschedulableReason == ""), so newly-submitted work is not flagged
		// before a worker has had a chance to pick it up. A task already
		// flagged is re-evaluated on every tick regardless of age, so the flag
		// clears as soon as a matching worker appears. Gating the clear on the
		// same cutoff would re-arm the grace window each time
		// SetTaskUnschedulableReason bumps UpdatedAt.
		if task.UnschedulableReason == "" && task.UpdatedAt.After(cutoff) {
			continue // still within grace, not yet flagged
		}
		key := stepCores{stepID: task.StepID, cores: requiredCores(task)}
		if paramsReferenceLocs(task.Parameters) {
			key.taskID = task.ID
		}
		if avoid := activeAvoidance(task, now); avoid.workerID != "" {
			key.avoidWorkerID = avoid.workerID
			key.avoidUntil = avoid.until.UTC().Truncate(time.Minute)
		}
		reason, ok := verdicts[key]
		if !ok {
			reason = s.evaluateSchedulabilityWith(ctx, task, workers, locs, exclusions, now)
			verdicts[key] = reason
		}
		s.applySchedulability(ctx, task, reason)
	}
}

// stepCores is what a task's schedulability depends on besides the workers:
// its step and the cores it needs, the task itself when its parameters
// reference a storage location, and the worker it avoids with the minute the
// avoidance ends (the reason names that minute), so tasks that avoid one
// worker until the same minute share a verdict.
type stepCores struct {
	stepID        string
	cores         int
	taskID        string
	avoidWorkerID string
	avoidUntil    time.Time
}

// activeAvoidance returns task's avoidance while it is in force at now, and
// the zero value otherwise.
func activeAvoidance(task store.Task, now time.Time) retryAvoidance {
	if task.AvoidWorkerUntil == nil {
		return retryAvoidance{}
	}
	a := retryAvoidance{workerID: task.AvoidWorkerID, until: *task.AvoidWorkerUntil}
	if a.at(now) == "" {
		return retryAvoidance{}
	}
	return a
}

// requiredCores is the cores task declares it needs, or 0 for none.
func requiredCores(task store.Task) int {
	if task.RequiredCores != nil {
		return *task.RequiredCores
	}
	return 0
}

// reconcileTaskSchedulability computes task's current schedulability against
// workers and applies it ([Scheduler.applySchedulability]).
func (s *Scheduler) reconcileTaskSchedulability(ctx context.Context, task store.Task, workers []store.Worker) {
	s.applySchedulability(ctx, task, s.evaluateSchedulability(ctx, task, workers))
}

// applySchedulability persists reason as task's UnschedulableReason and
// notifies WebSocket subscribers, only when it differs from the stored one.
func (s *Scheduler) applySchedulability(ctx context.Context, task store.Task, reason string) {
	if reason == task.UnschedulableReason {
		return // no change — avoid notification churn
	}
	written, err := s.store.SetTaskUnschedulableReason(ctx, task.ID, reason)
	if s.stopIfFenced(ctx, err) {
		return
	}
	if err != nil {
		s.logger.WarnContext(
			ctx, "scheduler: unschedulable sweep: set reason failed",
			slog.String("task_id", task.ID),
			slog.Any("error", err),
		)
		return
	}
	if !written {
		return // the task left ready since the sweep read it: nothing to report
	}
	s.notifier.NotifyTask(ws.TaskEvent{
		JobID:               task.JobID,
		TaskID:              task.ID,
		Name:                task.Name,
		Status:              string(task.Status),
		WorkerID:            task.AssignedWorkerID,
		UnschedulableReason: reason,
		UpdatedAt:           time.Now().UTC(),
	})
}

// evaluateSchedulability returns "" if at least one online worker in workers
// is eligible to run task and the task is not waiting for room on one
// ([Scheduler.roomReason]), otherwise a human-readable reason suitable for
// [store.Task.UnschedulableReason]. A store lookup failure returns ""
// (schedulable), so a likely transient error does not flag the task.
//
// Where no worker is eligible, the reason is that the task waits for a
// capacity group when one that acts could bring a machine that runs it
// ([Scheduler.capacityWaitReason]). That view is in memory, so it adds no
// store call.
//
// A task that references a storage location is also checked against each
// otherwise eligible worker's compute location, as the lease does
// ([storageRootBlock]), once per compute location.
func (s *Scheduler) evaluateSchedulability(ctx context.Context, task store.Task, workers []store.Worker) string {
	return s.evaluateSchedulabilityWith(ctx, task, workers, newStorageLocations(s.store), nil, s.now().UTC())
}

// evaluateSchedulabilityWith is [Scheduler.evaluateSchedulability] reading
// storage locations through locs, which a sweep shares across its tasks, and
// judging exclusions at now, the sweep's instant. exclusions, when not nil,
// holds each job's exclusions as [Scheduler.jobExclusions] read them, filled
// as jobs are first read, so a sweep reads a job's once.
func (s *Scheduler) evaluateSchedulabilityWith(
	ctx context.Context, task store.Task, workers []store.Worker, locs *storageLocations,
	exclusions map[string]map[string]time.Time, now time.Time,
) string {
	if len(workers) == 0 && !s.hasWaitable() {
		return "no online workers"
	}

	// A read that fails reports the task schedulable, which leaves it alone,
	// except with no worker online: that reason needs no read, and reporting
	// it keeps a passing store error from clearing it.
	unread := ""
	if len(workers) == 0 {
		unread = "no online workers"
	}
	job, err := s.store.GetJob(ctx, task.JobID)
	if err != nil {
		return unread
	}
	excluded, ok := exclusions[job.ID]
	if !ok {
		if excluded, err = s.jobExclusions(ctx, job.ID, now); err != nil {
			return unread
		}
		if exclusions != nil {
			exclusions[job.ID] = excluded
		}
	}
	step, err := s.store.GetStep(ctx, task.StepID)
	if err != nil {
		return unread
	}
	pools, activeCounts, err := s.buildUsageContext(ctx, step)
	if err != nil {
		return unread
	}

	cores := requiredCores(task)
	wait := func(reason string) string {
		if r := s.capacityWaitReason(job, step, cores, pools); r != "" {
			return r
		}
		return reason
	}
	if len(workers) == 0 {
		return wait("no online workers")
	}

	roots := newRootChecker(task, job, step, locs, s.cfg.ExprLimits)
	avoid := activeAvoidance(task, now)
	found, lastReason, nextProbe, avoided := s.firstEligibleWorker(
		ctx, workers, job, step, pools, activeCounts, roots, excluded, avoid,
	)
	if found {
		return s.roomReason(step, cores)
	}
	return wait(heldBackReason(lastReason, nextProbe, avoided, avoid))
}

// roomReason is why step's tasks declaring cores (0 for none) wait although a
// worker is eligible: lease walks pass them over for lack of room, and this is
// what each needs. It is "" for a row with no clock ([workerHolds.waiting]), and
// always when holds are off. It does not say whether a worker is held, so a hold
// taken or ended rewrites no task's reason.
func (s *Scheduler) roomReason(step store.Step, cores int) string {
	if !s.holds.waiting(rowKey{stepID: step.ID, cores: cores}) {
		return ""
	}
	needs := []string{"the whole machine"}
	if cores > 0 {
		needs[0] = counted(cores, "core")
	}
	held := step.HostRequirements.Reserves()
	if mb := held.MemoryMB; mb > 0 && mb%1024 == 0 {
		needs = append(needs, strconv.Itoa(mb/1024)+" GB memory")
	} else if mb > 0 {
		needs = append(needs, strconv.Itoa(mb)+" MB memory")
	}
	if held.GPUs > 0 {
		needs = append(needs, counted(held.GPUs, "GPU"))
	}
	return "waiting for room on a worker: needs " + strings.Join(needs, ", ")
}

// counted is n and noun, in the plural unless n is 1.
func counted(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return strconv.Itoa(n) + " " + noun
}

// heldBackReason is why no worker may take a task: its job's exclusions
// (nextProbe set), else its avoidance of avoided, else lastReason.
func heldBackReason(lastReason string, nextProbe time.Time, avoided store.Worker, avoid retryAvoidance) string {
	switch {
	case !nextProbe.IsZero():
		return fmt.Sprintf("every eligible worker is excluded after repeated failures (next probe %s UTC)",
			nextProbe.UTC().Format("15:04"))
	case avoided.ID != "":
		return fmt.Sprintf("waiting for a worker other than %s (until %s UTC)",
			workerLabel(avoided), avoid.until.UTC().Format("15:04"))
	default:
		return "no eligible online worker: " + lastReason
	}
}

// jobExclusions returns when each worker jobID excludes stops being excluded,
// by worker ID, leaving out the rows whose exclusion has ended by now (a
// worker probing the job may lease it).
func (s *Scheduler) jobExclusions(ctx context.Context, jobID string, now time.Time) (map[string]time.Time, error) {
	rows, err := s.store.ListJobExclusions(ctx, jobID)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, r := range rows {
		if r.ExcludedUntil.After(now) {
			out[r.WorkerID] = *r.ExcludedUntil
		}
	}
	return out, nil
}

// firstEligibleWorker reports whether one of workers may run the task, and
// otherwise the reason the last worker tested may not and the earliest time a
// worker otherwise eligible but excluded from the job (excluded) may probe it,
// zero when there is none. avoided is the otherwise eligible worker the task
// avoids (avoid), the zero Worker when there is none.
func (s *Scheduler) firstEligibleWorker(
	ctx context.Context, workers []store.Worker, job store.Job, step store.Step,
	pools map[string]store.UsagePool, activeCounts map[string]int, roots *rootChecker, excluded map[string]time.Time,
	avoid retryAvoidance,
) (found bool, lastReason string, nextProbe time.Time, avoided store.Worker) {
	for _, w := range workers {
		// Both tests must run: the lease gate withholds a job from a worker
		// that fails workerCompatBlock (EXPR caps below this server's, or a
		// worker-enforced extension it does not advertise), so the sweep must
		// apply the same test or the task would sit ready while reported
		// schedulable.
		//
		// Ordinary eligibility is tested first, so a worker ineligible for a
		// plain reason (wrong queue, wrong compute location, a missing tag)
		// reports that reason. Only a worker that would otherwise be eligible
		// is reported as blocked by the compatibility gate. exprcaps.go's
		// reason names both config keys and both numbers.
		reason, ok := WorkerEligibleWithReason(w, job, step, pools, activeCounts)
		if !ok {
			lastReason = reason
			continue
		}
		if w.HealthReason != "" {
			lastReason = "worker unhealthy: " + w.HealthReason
			continue
		}
		if compatReason := workerCompatBlock(s.workerExprShortfall(w), w, job); compatReason != "" {
			lastReason = compatReason
			continue
		}
		if rootReason := roots.block(ctx, w); rootReason != "" {
			lastReason = rootReason
			continue
		}
		// A worker the job excludes is otherwise eligible: the task waits for
		// its probe. A worker the task avoids is skipped after it.
		if until, ok := excluded[w.ID]; ok {
			if nextProbe.IsZero() || until.Before(nextProbe) {
				nextProbe = until
			}
			continue
		}
		if avoid.workerID != "" && w.ID == avoid.workerID {
			avoided = w
			continue
		}
		return true, "", time.Time{}, store.Worker{}
	}
	return false, lastReason, nextProbe, avoided
}

// onlineWorkers returns every online worker the scheduler's farm can dispatch
// to, including unaffiliated workers (empty FarmID); the assignment path uses
// the same options (see [store.ListWorkersOptions.IncludeUnaffiliated]).
// It reads page after page of [store.MaxLimit], so a farm of any size is read
// whole. The pages are separate reads, so a worker that changes status between
// them can move across a page boundary: one seen twice is kept once, and one
// skipped is seen on the next sweep.
func (s *Scheduler) onlineWorkers(ctx context.Context) ([]store.Worker, error) {
	var out []store.Worker
	seen := map[string]bool{}
	for offset := 0; ; offset += store.MaxLimit {
		page, err := s.store.ListWorkers(ctx, store.ListWorkersOptions{
			Status:              store.WorkerStatusOnline,
			FarmID:              s.cfg.FarmID,
			IncludeUnaffiliated: true,
			Pagination:          store.Pagination{Limit: store.MaxLimit, Offset: offset},
		})
		if err != nil {
			return nil, err
		}
		for _, w := range page.Items {
			if !seen[w.ID] {
				seen[w.ID] = true
				out = append(out, w)
			}
		}
		if len(page.Items) < store.MaxLimit {
			return out, nil
		}
	}
}

// locScheme begins a storage-location reference in a template or parameter.
const locScheme = "loc://"

// paramsReferenceLocs reports whether any parameter value holds a loc://
// reference.
func paramsReferenceLocs(params map[string]string) bool {
	for _, v := range params {
		if strings.Contains(v, locScheme) {
			return true
		}
	}
	return false
}

// paramsReferenceLoc reports whether any parameter value holds a loc://
// reference to a location whose name match accepts. The references are read
// as an assignment resolves them ([openjd.ExtractLocRefs]), so a name it
// accepts is one the task's build looks up.
func paramsReferenceLoc(params map[string]string, match func(name string) bool) bool {
	for _, v := range params {
		if !strings.Contains(v, locScheme) {
			continue
		}
		for _, ref := range openjd.ExtractLocRefs(v) {
			if match(ref.LocationName) {
				return true
			}
		}
	}
	return false
}

// rootChecker answers, for one task, which compute locations lack a root for a
// storage location the task references, caching the answer per compute
// location. A task that references none is never checked.
type rootChecker struct {
	task  store.Task
	job   store.Job
	step  store.Step
	locs  *storageLocations
	lim   openjd.ExprLimits
	check bool
	seen  map[string]string // compute location -> reason, "" when it has every root
}

func newRootChecker(
	task store.Task, job store.Job, step store.Step, locs *storageLocations, lim openjd.ExprLimits,
) *rootChecker {
	return &rootChecker{
		task: task, job: job, step: step, locs: locs, lim: lim,
		check: strings.Contains(job.RawTemplate, locScheme) ||
			paramsReferenceLocs(job.Parameters) || paramsReferenceLocs(task.Parameters),
		seen: map[string]string{},
	}
}

// block returns why worker cannot be given the task for want of a storage
// root, or "".
func (r *rootChecker) block(ctx context.Context, worker store.Worker) string {
	if !r.check {
		return ""
	}
	reason, ok := r.seen[worker.ComputeLocation]
	if !ok {
		reason = storageRootBlock(ctx, r.task, worker, r.job, r.step, r.locs, r.lim)
		r.seen[worker.ComputeLocation] = reason
	}
	return reason
}

// storageRootBlock returns the reason worker cannot be given task because a
// storage location the task references has no root for the worker's compute
// location, or "" when it can. It builds the assignment as the lease does and
// reports only that failure: any other build failure leases the task and fails
// it, so it is not a reason the task waits. The queue only sets the run-as
// identity, which cannot fail, so none is read.
func storageRootBlock(
	ctx context.Context, task store.Task, worker store.Worker, job store.Job, step store.Step,
	locs *storageLocations, lim openjd.ExprLimits,
) string {
	_, err := buildAssignMsg(ctx, task, worker, job, step, store.Queue{}, 0, locs, lim)
	if noRoot, ok := errors.AsType[*openjd.NoRootError](err); ok {
		return noRoot.Error()
	}
	return ""
}
