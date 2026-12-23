// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// GetTask returns the task with the given ID, or [store.ErrNotFound].
func (s *Store) GetTask(_ context.Context, id string) (store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[id]
	if !ok {
		return store.Task{}, store.ErrNotFound
	}

	task.Parameters = copyMap(task.Parameters)
	return task, nil
}

// ListTasks returns a paginated, filtered, and sorted page of tasks matching opts.
func (s *Store) ListTasks(_ context.Context, opts store.ListTasksOptions) (store.Page[store.Task], error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := opts.Pagination.Validate(); err != nil {
		return store.Page[store.Task]{}, err
	}

	tasks := make([]store.Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		if filterTask(t, opts) {
			t.Parameters = copyMap(t.Parameters)
			tasks = append(tasks, t)
		}
	}

	slices.SortStableFunc(tasks, func(a, b store.Task) int {
		return cmpTask(a, b, opts.SortBy, opts.SortDir)
	})

	return applyPage(tasks, opts.Pagination), nil
}

// SetTaskUnschedulableReason implements [store.TaskStore]. A task that is no
// longer ready is a guarded no-op returning (false, nil); only an unknown task
// is an error.
func (s *Store) SetTaskUnschedulableReason(ctx context.Context, id, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return false, err
	}

	task, ok := s.tasks[id]
	if !ok {
		return false, store.ErrNotFound
	}
	if task.Status != store.TaskStatusReady {
		return false, nil // no longer ready: a guarded no-op
	}
	task.UnschedulableReason = reason
	task.UpdatedAt = time.Now()
	s.tasks[id] = task
	return true, nil
}

// transitionPendingTasksLocked is the task half of every pending-step move
// ([Store.ReleaseStep], [Store.CancelPendingStep]): it moves every pending task
// of the step to `to`, stamping updatedAt, clearing the unschedulable reason
// and stamping a non-empty failureReason on tasks that carry none, and returns
// copies of the moved tasks. The caller holds s.mu.
func (s *Store) transitionPendingTasksLocked(stepID string, to store.TaskStatus, failureReason string, updatedAt time.Time) []store.Task {
	return s.transitionPendingTasksWhereLocked(func(t store.Task) bool { return t.StepID == stepID }, to, failureReason, updatedAt)
}

// transitionPendingTasksWhereLocked moves every pending task for which match
// returns true, with the semantics transitionPendingTasksLocked documents.
// [Store.CancelBlockedJob] shares it with the step moves so the two cannot
// drift. The caller holds s.mu.
func (s *Store) transitionPendingTasksWhereLocked(
	match func(store.Task) bool, to store.TaskStatus, failureReason string, updatedAt time.Time,
) []store.Task {
	var affected []store.Task
	for id, t := range s.tasks {
		if t.Status != store.TaskStatusPending || !match(t) {
			continue
		}
		t.Status = to
		t.UnschedulableReason = ""
		if failureReason != "" && t.FailureReason == "" {
			t.FailureReason = failureReason
		}
		t.UpdatedAt = updatedAt
		s.tasks[id] = t

		out := t
		out.Parameters = copyMap(t.Parameters)
		affected = append(affected, out)
	}
	return affected
}

// ReclaimStaleAssignedTasks resets tasks stuck in [store.TaskStatusAssigned]
// with an AssignedAt older than cutoff back to [store.TaskStatusReady], closes
// each reclaimed task's running attempts as failed and releases the claims of
// its closed attempts, and returns the reclaimed tasks as they are after the
// reset (assigned_worker_id empty), matching the SQL store's RETURNING.
// Tasks named in skip are left as they are.
func (s *Store) ReclaimStaleAssignedTasks(ctx context.Context, cutoff time.Time, skip map[string]bool) ([]store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return nil, err
	}

	// Order mirrors SQLite's: the tasks, then their attempts, then the claims.
	// The store lock stands in for the row locks.
	return s.reclaimToReadyLocked(func(t store.Task) bool {
		return !skip[t.ID] && t.Status == store.TaskStatusAssigned && t.AssignedAt != nil && t.AssignedAt.Before(cutoff)
	}, "", time.Now().UTC()), nil
}

// ListReadyTasks returns up to limit tasks in [store.TaskStatusReady] that
// belong to non-paused queues within the given farm and, when queueIDs is
// non-empty, to one of those queues, excluding tasks still backing off
// (RetryAfter after now) and tasks whose job is paused or terminal, ordered by
// job priority descending then CreatedAt ascending.
func (s *Store) ListReadyTasks(_ context.Context, farmID string, queueIDs []string, now time.Time, limit int) ([]store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Build lookups: queue paused state and job priority.
	// farmID = "" means "all farms".
	queuePaused := s.queuePausedLocked()

	jobPriority := make(map[string]int)
	for _, j := range s.jobs {
		if farmID == "" || j.FarmID == farmID {
			jobPriority[j.ID] = j.Priority
		}
	}

	var readyTasks []store.Task
	for _, t := range s.tasks {
		if isReadyInFarm(t, farmID, now, s.jobs, queuePaused) &&
			(len(queueIDs) == 0 || slices.Contains(queueIDs, s.jobs[t.JobID].QueueID)) {
			t.Parameters = copyMap(t.Parameters)
			readyTasks = append(readyTasks, t)
		}
	}

	slices.SortStableFunc(readyTasks, func(a, b store.Task) int {
		return cmpReadyTask(a, b, jobPriority)
	})

	if len(readyTasks) > limit {
		readyTasks = readyTasks[:limit]
	}

	return readyTasks, nil
}

// filterTask reports whether t matches all non-zero filter fields in opts.
func filterTask(t store.Task, opts store.ListTasksOptions) bool {
	if opts.JobID != "" && t.JobID != opts.JobID {
		return false
	}
	if opts.StepID != "" && t.StepID != opts.StepID {
		return false
	}
	if len(opts.Statuses) > 0 {
		matched := slices.Contains(opts.Statuses, t.Status)
		if !matched {
			return false
		}
	} else if opts.Status != "" && t.Status != opts.Status {
		return false
	}
	if opts.WorkerID != "" && t.AssignedWorkerID != opts.WorkerID {
		return false
	}
	return true
}

// cmpTask returns a comparison value for two tasks by the given sort field and
// direction. An empty field defaults to [store.TaskSortByCreatedAt]; an empty
// direction defaults to ascending. Rows that tie on the field compare by ID
// ascending, as the SQL stores order them.
func cmpTask(a, b store.Task, field store.TaskSortField, dir store.SortDir) int {
	var n int
	switch field {
	case store.TaskSortByStatus:
		n = cmp.Compare(string(a.Status), string(b.Status))
	case store.TaskSortByUpdatedAt:
		n = a.UpdatedAt.Compare(b.UpdatedAt)
	case store.TaskSortByName:
		n = cmp.Compare(a.Name, b.Name)
	default: // TaskSortByCreatedAt
		n = a.CreatedAt.Compare(b.CreatedAt)
	}
	return withIDTieBreak(n, dir, a.ID, b.ID)
}

// CountActiveTasksInQueue returns the number of tasks in 'assigned' or
// 'running' state whose job belongs to queueID.
func (s *Store) CountActiveTasksInQueue(_ context.Context, queueID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.activeTasksLocked(func(j store.Job) bool { return j.QueueID == queueID }), nil
}

// CountActiveTasksInFarm returns the number of tasks in 'assigned' or
// 'running' state whose job belongs to farmID.
func (s *Store) CountActiveTasksInFarm(_ context.Context, farmID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.activeTasksLocked(func(j store.Job) bool { return j.FarmID == farmID }), nil
}

// activeTasksLocked counts the tasks in 'assigned' or 'running' state whose
// job exists and is in scope. Caller holds s.mu.
func (s *Store) activeTasksLocked(inScope func(store.Job) bool) int {
	n := 0
	for _, t := range s.tasks {
		if t.Status != store.TaskStatusAssigned && t.Status != store.TaskStatusRunning {
			continue
		}
		if job, ok := s.jobs[t.JobID]; ok && inScope(job) {
			n++
		}
	}
	return n
}

// RetryTasks revives failed/canceled tasks (ready under a ready step, else
// pending) and resets their terminal steps and the terminal job. See
// [store.TaskStore.RetryTasks].
func (s *Store) RetryTasks(ctx context.Context, jobID string, taskIDs []string, now time.Time) ([]store.Task, error) {
	return s.retryTasks(ctx, jobID, taskIDs, false, now)
}

// RetryTasksAndDependents is RetryTasks for the named tasks that also revives
// the job's upstream-failed cascade-canceled tasks. See
// [store.TaskStore.RetryTasksAndDependents].
func (s *Store) RetryTasksAndDependents(ctx context.Context, jobID string, taskIDs []string, now time.Time) ([]store.Task, error) {
	if len(taskIDs) == 0 {
		return nil, nil
	}
	return s.retryTasks(ctx, jobID, taskIDs, true, now)
}

// retryTasks revives the job's failed/canceled tasks (every one when taskIDs
// is nil, else the named ones) and, when dependents is set, refuses a
// canceled job and, once a named task revived, revives its upstream-failed
// cascade-canceled tasks; then it resets their steps and the job.
func (s *Store) retryTasks(ctx context.Context, jobID string, taskIDs []string, dependents bool, now time.Time) ([]store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return nil, err
	}
	if job, ok := s.jobs[jobID]; dependents && ok && job.Status == store.JobStatusCanceled {
		return nil, store.ErrJobCanceled
	}

	affectedSteps := make(map[string]struct{})
	// The operator's retry clears the avoidance too; the retry of what a
	// worker failed keeps it.
	clearAvoidance := !dependents
	revived := s.reviveLocked(retrySelector(jobID, taskIDs), affectedSteps, clearAvoidance, now)
	if dependents && len(revived) > 0 {
		revived = append(revived, s.reviveLocked(func(t store.Task) bool {
			return t.JobID == jobID && t.Status == store.TaskStatusCanceled && t.FailureReason == store.FailureReasonUpstreamFailed
		}, affectedSteps, clearAvoidance, now)...)
	}
	if len(revived) == 0 {
		return nil, nil
	}

	// Reset any terminal steps that owned a revived task.
	for stepID := range affectedSteps {
		st, ok := s.steps[stepID]
		if !ok {
			continue
		}
		switch st.Status {
		case store.StepStatusFailed, store.StepStatusCanceled:
			st.Status = store.StepStatusPending
			st.UpdatedAt = now
			s.steps[stepID] = st
		}
	}

	s.retryResetJobLocked(jobID, now)

	return revived, nil
}

// reviveLocked revives every task match selects, adding each one's step to
// steps, and returns copies of the revived rows. clearAvoidance also clears
// each one's avoidance. Caller must hold s.mu.
func (s *Store) reviveLocked(match func(store.Task) bool, steps map[string]struct{}, clearAvoidance bool, now time.Time) []store.Task {
	var revived []store.Task
	for id, t := range s.tasks {
		if !match(t) {
			continue
		}
		t.Status = s.revivedStatusLocked(t.StepID)
		t.UnschedulableReason = ""
		t.FailedAttempts = 0
		t.RetryAfter = nil
		t.FailureReason = ""
		if clearAvoidance {
			t.AvoidWorkerID, t.AvoidWorkerUntil = "", nil
		}
		t.UpdatedAt = now
		s.tasks[id] = t
		steps[t.StepID] = struct{}{}

		out := t
		out.Parameters = copyMap(t.Parameters)
		revived = append(revived, out)
	}
	return revived
}

// retrySelector reports whether a retry of jobID revives a task: a failed or
// canceled task of the job that is named in taskIDs, or any such task when
// taskIDs is nil.
func retrySelector(jobID string, taskIDs []string) func(store.Task) bool {
	var only map[string]struct{}
	if taskIDs != nil {
		only = make(map[string]struct{}, len(taskIDs))
		for _, id := range taskIDs {
			only[id] = struct{}{}
		}
	}
	return func(t store.Task) bool {
		if t.JobID != jobID || (t.Status != store.TaskStatusFailed && t.Status != store.TaskStatusCanceled) {
			return false
		}
		if only == nil {
			return true
		}
		_, named := only[t.ID]
		return named
	}
}

// revivedStatusLocked is the status a retried task of stepID is revived into:
// ready when its step is still ready, as SQLite's CASE does, and pending
// otherwise. A step in the running status counts as ready, for rows written
// outside the store operations (none writes it). Caller must hold s.mu.
func (s *Store) revivedStatusLocked(stepID string) store.TaskStatus {
	if st, ok := s.steps[stepID]; ok && (st.Status == store.StepStatusReady || st.Status == store.StepStatusRunning) {
		return store.TaskStatusReady
	}
	return store.TaskStatusPending
}

// retryResetJobLocked resets the job to pending when it is currently terminal
// or auto-parked (paused with a park reason), clearing its failure counter and
// park reason. A manually paused job (empty park reason) stays paused —
// retrying its tasks must not override the operator's pause. Caller must hold
// s.mu.
func (s *Store) retryResetJobLocked(jobID string, now time.Time) {
	job, ok := s.jobs[jobID]
	if !ok {
		return
	}
	terminal := job.Status == store.JobStatusFailed || job.Status == store.JobStatusCanceled
	autoParked := job.AutoParked()
	if !terminal && !autoParked {
		return
	}
	job.Status = store.JobStatusPending
	job.CompletedAt = nil
	job.FailedAttempts = 0
	job.DependencyHold = false
	job.ParkReason = ""
	job.UpdatedAt = jobStamp(job, now)
	s.jobs[jobID] = job
}

// CountReadyTasksByQueue returns the number of leasable ready tasks of the
// given farm's jobs ("" = all farms), keyed by queue and job farm — the same
// eligibility predicate as ListReadyTasks (see isReadyInFarm).
func (s *Store) CountReadyTasksByQueue(_ context.Context, farmID string, now time.Time) (map[store.QueueFarm]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	queuePaused := s.queuePausedLocked()

	counts := make(map[store.QueueFarm]int)
	for _, t := range s.tasks {
		if isReadyInFarm(t, farmID, now, s.jobs, queuePaused) {
			job := s.jobs[t.JobID]
			counts[store.QueueFarm{QueueID: job.QueueID, FarmID: job.FarmID}]++
		}
	}
	return counts, nil
}

// isReadyInFarm reports whether t is eligible for assignment: status Ready,
// job belongs to farmID (or farmID is "" meaning all farms), the job's queue
// is not paused, the job itself is not paused or terminal, and t is not
// still backing off (RetryAfter, if set, must not be after now).
func isReadyInFarm(t store.Task, farmID string, now time.Time, jobs map[string]store.Job, queuePaused map[string]bool) bool {
	if t.Status != store.TaskStatusReady {
		return false
	}
	job, ok := jobs[t.JobID]
	if !ok {
		return false
	}
	if farmID != "" && job.FarmID != farmID {
		return false
	}
	if queuePaused[job.QueueID] {
		return false
	}
	if job.Status == store.JobStatusPaused || job.Status.IsTerminal() {
		return false
	}
	if t.RetryAfter != nil && t.RetryAfter.After(now) {
		return false
	}
	return true
}

// CountTasksByJob returns the number of tasks for the given job keyed by status.
// Statuses with zero tasks are omitted from the returned map.
func (s *Store) CountTasksByJob(_ context.Context, jobID string) (map[store.TaskStatus]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	counts := make(map[store.TaskStatus]int)
	for _, t := range s.tasks {
		if t.JobID == jobID {
			counts[t.Status]++
		}
	}
	return counts, nil
}

// CountTasksByJobSteps implements [store.TaskStore].
func (s *Store) CountTasksByJobSteps(_ context.Context, jobID string) (map[string]map[store.TaskStatus]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	counts := make(map[string]map[store.TaskStatus]int)
	for _, t := range s.tasks {
		if t.JobID != jobID {
			continue
		}
		if counts[t.StepID] == nil {
			counts[t.StepID] = make(map[store.TaskStatus]int)
		}
		counts[t.StepID][t.Status]++
	}
	return counts, nil
}

// CountUnschedulableTasksByJob returns the number of ready tasks for the
// given job that carry a non-empty unschedulable reason.
func (s *Store) CountUnschedulableTasksByJob(_ context.Context, jobID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for _, t := range s.tasks {
		if t.JobID == jobID && t.Status == store.TaskStatusReady && t.UnschedulableReason != "" {
			n++
		}
	}
	return n, nil
}

// FailureReasonSummary implements [store.TaskStore]. It mirrors the SQL
// group-by-then-order-by(n DESC, reason ASC) semantics: the dominant reason
// is the most frequent one, ties broken by reason string ascending.
func (s *Store) FailureReasonSummary(_ context.Context, jobID string) (store.FailureSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	counts := make(map[string]int)
	for _, t := range s.tasks {
		if t.JobID == jobID && t.Status == store.TaskStatusFailed && t.FailureReason != "" {
			counts[t.FailureReason]++
		}
	}
	if len(counts) == 0 {
		return store.FailureSummary{}, nil
	}

	reasons := make([]string, 0, len(counts))
	for reason := range counts {
		reasons = append(reasons, reason)
	}
	slices.SortFunc(reasons, func(a, b string) int {
		if n := counts[b] - counts[a]; n != 0 {
			return n // descending by count
		}
		return cmp.Compare(a, b) // ascending by reason
	})

	var sum store.FailureSummary
	sum.DominantReason = reasons[0]
	sum.DistinctReasons = len(reasons)
	for _, reason := range reasons {
		sum.FailedCount += counts[reason]
	}
	return sum, nil
}

// GetWorkerCommitment implements [store.TaskStore].
func (s *Store) GetWorkerCommitment(_ context.Context, workerID string) (store.WorkerCommitment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var c store.WorkerCommitment
	held := inFlightOn(workerID)
	for _, t := range s.tasks {
		if held(t) {
			c = s.addCommitmentLocked(c, t)
		}
	}
	return c, nil
}

// addCommitmentLocked returns c with what t, an assigned or running task, holds
// on its worker added. The caller holds s.mu.
func (s *Store) addCommitmentLocked(c store.WorkerCommitment, t store.Task) store.WorkerCommitment {
	req := s.steps[t.StepID].HostRequirements
	if t.RequiredCores != nil {
		return c.AddStep(req, 1, *t.RequiredCores, 0)
	}
	return c.AddStep(req, 1, 0, 1)
}

// queuePausedLocked returns every queue keyed by ID to whether it is paused,
// for [isReadyInFarm]. It covers every farm because a job's queue may belong
// to a farm other than the job's. The caller holds s.mu.
func (s *Store) queuePausedLocked() map[string]bool {
	paused := make(map[string]bool, len(s.queues))
	for _, q := range s.queues {
		paused[q.ID] = q.Paused
	}
	return paused
}

// declaredCores returns t's declared core reservation, 0 when it declares none.
func declaredCores(t store.Task) int {
	if t.RequiredCores == nil {
		return 0
	}
	return *t.RequiredCores
}

// ListReadySteps implements [store.TaskStore]: [Store.ListReadyStepDemand]'s
// rows for queueIDs, after the cursor, for up to limit steps.
func (s *Store) ListReadySteps(
	_ context.Context, farmID string, queueIDs []string, workerID string, now time.Time, after store.ReadyStepCursor, limit int,
) ([]store.ReadyStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []store.ReadyStep
	steps := 0
	for _, d := range s.readyStepDemandLocked(farmID, queueIDs, now, s.mayLeaseLocked(workerID, now)) {
		if after.JobID != "" && cmpStepCursor(d.Cursor(), after) <= 0 {
			continue
		}
		if len(out) == 0 || out[len(out)-1].Step.ID != d.Step.ID {
			if steps == limit {
				break
			}
			steps++
		}
		out = append(out, d.ReadyStep)
	}
	return out, nil
}

// ListReadyStepDemand implements [store.TaskStore], with the eligibility
// predicate of ListReadyTasks (see isReadyInFarm) and the SQL store's row
// order.
func (s *Store) ListReadyStepDemand(_ context.Context, farmID string, now time.Time) ([]store.StepDemand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyStepDemandLocked(farmID, nil, now, nil), nil
}

// mayLeaseLocked returns the walk reads' per-worker filter: whether workerID
// may lease t at now, its job not excluding the worker and t not avoiding it.
// "" is no filter (nil). The caller holds s.mu.
func (s *Store) mayLeaseLocked(workerID string, now time.Time) func(store.Task) bool {
	if workerID == "" {
		return nil
	}
	return func(t store.Task) bool {
		return !s.excludesLocked(t.JobID, workerID, now) && !avoids(t, workerID, now)
	}
}

// readyStepDemandLocked groups the leasable ready tasks of farmID ("" = every
// farm) and, when queueIDs is non-empty, of those queues, that keep accepts
// (nil = every one), by step and reservation, in the SQL store's row order.
// The caller holds s.mu.
func (s *Store) readyStepDemandLocked(farmID string, queueIDs []string, now time.Time, keep func(store.Task) bool) []store.StepDemand {
	queuePaused := s.queuePausedLocked()

	type key struct {
		stepID string
		cores  int
	}
	groups := make(map[key]*store.StepDemand)
	for _, t := range s.tasks {
		if !isReadyInFarm(t, farmID, now, s.jobs, queuePaused) || keep != nil && !keep(t) {
			continue
		}
		job := s.jobs[t.JobID]
		if len(queueIDs) > 0 && !slices.Contains(queueIDs, job.QueueID) {
			continue
		}
		k := key{stepID: t.StepID, cores: declaredCores(t)}
		g := groups[k]
		if g == nil {
			step, ok := s.steps[t.StepID]
			if !ok {
				continue
			}
			step.DependsOn = copySlice(step.DependsOn)
			g = &store.StepDemand{
				QueueID: job.QueueID, FarmID: job.FarmID, JobPriority: job.Priority, JobCreatedAt: job.CreatedAt,
				DeclaredExtensions: copySlice(job.DeclaredExtensions), ExtensionsRecorded: job.ExtensionsRecorded,
				Step: step, RequiredCores: k.cores,
			}
			groups[k] = g
		}
		g.Ready++
	}

	out := make([]store.StepDemand, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b store.StepDemand) int {
		return cmp.Or(cmpStepCursor(a.Cursor(), b.Cursor()), cmp.Compare(a.RequiredCores, b.RequiredCores))
	})
	return out
}

// cmpStepCursor orders step positions as the SQL store does: job priority
// descending, then job CreatedAt, job ID, step order and step ID ascending.
func cmpStepCursor(a, b store.ReadyStepCursor) int {
	return cmp.Or(
		cmp.Compare(b.JobPriority, a.JobPriority),
		a.JobCreatedAt.Compare(b.JobCreatedAt),
		cmp.Compare(a.JobID, b.JobID),
		cmp.Compare(a.StepOrder, b.StepOrder),
		cmp.Compare(a.StepID, b.StepID),
	)
}

// ListReadyTasksInStep implements [store.TaskStore], with the eligibility
// predicate of ListReadyTasks (see isReadyInFarm), ordered by creation time
// then ID.
func (s *Store) ListReadyTasksInStep(
	_ context.Context, stepID string, requiredCores int, workerID string, now time.Time, after store.TaskCursor, limit int,
) ([]store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	queuePaused := s.queuePausedLocked()

	var tasks []store.Task
	for _, t := range s.tasks {
		if t.StepID != stepID || !isReadyInFarm(t, "", now, s.jobs, queuePaused) {
			continue
		}
		// The SQL read judges only the task's avoidance here: the job's
		// exclusion was judged by the step page that listed the step.
		if workerID != "" && avoids(t, workerID, now) {
			continue
		}
		if declaredCores(t) != requiredCores {
			continue
		}
		if c := t.CreatedAt.Compare(after.CreatedAt); c < 0 || (c == 0 && t.ID <= after.ID) {
			continue
		}
		tasks = append(tasks, t)
	}
	slices.SortFunc(tasks, func(a, b store.Task) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	if limit >= 0 && len(tasks) > limit {
		tasks = tasks[:limit]
	}
	for i := range tasks {
		tasks[i].Parameters = copyMap(tasks[i].Parameters)
	}
	return tasks, nil
}

// ListWorkerCommitments implements [store.TaskStore].
func (s *Store) ListWorkerCommitments(_ context.Context, farmID string) (map[string]store.WorkerCommitment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]store.WorkerCommitment)
	for _, t := range s.tasks {
		if t.AssignedWorkerID == "" || !inFlightTask(t.Status) {
			continue
		}
		if farmID != "" && s.jobs[t.JobID].FarmID != farmID {
			continue
		}
		out[t.AssignedWorkerID] = s.addCommitmentLocked(out[t.AssignedWorkerID], t)
	}
	return out, nil
}

// RecordTaskFailure implements [store.TaskStore]. Under the store lock it
// closes the attempt as failed, increments the task's and job's
// FailedAttempts counters and counts the failure toward the job's exclusion of
// the attempt's worker, only when the attempt is still running (the first
// delivery of the failure). A redelivery — whose attempt is already terminal,
// or whose attempt is unknown — does not re-count; it returns the current
// counters so the caller's retry/park decision is stable across redeliveries.
// Either way the attempt's active usage claims are released (invariant I3).
func (s *Store) RecordTaskFailure(
	ctx context.Context,
	attemptID, taskID string,
	exitCode *int,
	sessionID, message string,
	workerFault bool,
	p store.ExclusionPolicy,
	now time.Time,
) (store.TaskFailureResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.TaskFailureResult{}, err
	}

	t, ok := s.tasks[taskID]
	if !ok {
		return store.TaskFailureResult{}, store.ErrNotFound
	}
	j, ok := s.jobs[t.JobID]
	if !ok {
		return store.TaskFailureResult{}, store.ErrNotFound
	}

	// now is the worker's reported time and stamps only the attempt; the rows'
	// updated_at, the claims' released_at and the exclusion take server time,
	// as SQLite's.
	serverNow := time.Now().UTC()

	// Gate the counts on the attempt's running→failed transition. Only the
	// first close of a still-running attempt counts; redeliveries no-op.
	var out store.TaskFailureResult
	attempt, ok := s.taskAttempts[attemptID]
	if ok && attempt.Status == store.AttemptStatusRunning {
		out.FirstClose = true
		attempt.Status = store.AttemptStatusFailed
		endedAt := now
		attempt.EndedAt = &endedAt
		if exitCode != nil {
			code := *exitCode
			attempt.ExitCode = &code
		}
		if sessionID != "" {
			attempt.SessionID = sessionID
		}
		if message != "" {
			attempt.Message = message
		}
		s.taskAttempts[attemptID] = attempt

		t.FailedAttempts++
		t.UpdatedAt = serverNow
		s.tasks[taskID] = t

		j.FailedAttempts++
		j.UpdatedAt = jobStamp(j, serverNow)
		s.jobs[t.JobID] = j

		out.Exclusion = s.recordWorkerJobFailureLocked(t.JobID, attempt.WorkerID, workerFault, p, serverNow)
	}

	// Invariant I3: a closed attempt holds no claims. Released unconditionally,
	// like SQLite's, so a redelivery is also safe.
	s.releaseAttemptClaimsLocked(attemptID, serverNow)

	out.TaskFailed, out.JobFailed = t.FailedAttempts, j.FailedAttempts
	return out, nil
}

// RequeueTaskForRetry implements [store.TaskStore]. It returns the task to
// [store.TaskStatusReady], clears its worker assignment, and stamps RetryAfter.
// Guarded to assigned/running and to attemptID being the task's latest attempt
// (open or already closed, as SQLite's); anything else (including a missing
// task) is a legitimate no-op reported as false. It sets the avoidance to
// attemptID's worker until avoidUntil, or clears it for a zero avoidUntil.
func (s *Store) RequeueTaskForRetry(ctx context.Context, taskID, attemptID string, retryAfter, avoidUntil, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return false, err
	}

	t, ok := s.tasks[taskID]
	if !ok || !inFlightTask(t.Status) || !s.isLatestAttemptLocked(taskID, attemptID) {
		return false, nil
	}
	t.Status = store.TaskStatusReady
	t.AssignedWorkerID = ""
	t.AssignedAt = nil
	ra := retryAfter
	t.RetryAfter = &ra
	t.AvoidWorkerID, t.AvoidWorkerUntil = "", nil
	if !avoidUntil.IsZero() {
		s.avoidAttemptWorkerLocked(&t, attemptID, avoidUntil)
	}
	t.FailureReason = ""
	t.UpdatedAt = now
	s.tasks[taskID] = t
	return true, nil
}

// RecordWorkerFault implements [store.TaskStore]: closes the attempt failed
// (only while it is running) and releases its claims as RecordTaskFailure
// does, without the counters, then returns the task to ready with no
// RetryAfter under RequeueTaskForRetry's guard, setting the avoidance as the
// interface describes.
func (s *Store) RecordWorkerFault(ctx context.Context, attemptID, taskID string, exitCode *int, sessionID, message string, p store.ExclusionPolicy, avoidUntil, now time.Time) (requeued, firstClose bool, ex store.ExclusionUpdate, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return false, false, ex, err
	}
	t, ok := s.tasks[taskID]
	if !ok {
		return false, false, ex, store.ErrNotFound
	}
	serverNow := time.Now().UTC()
	if attempt, ok := s.taskAttempts[attemptID]; ok && attempt.Status == store.AttemptStatusRunning {
		firstClose = true
		attempt.Status = store.AttemptStatusFailed
		endedAt := now
		attempt.EndedAt = &endedAt
		if exitCode != nil {
			code := *exitCode
			attempt.ExitCode = &code
		}
		if sessionID != "" {
			attempt.SessionID = sessionID
		}
		if message != "" {
			attempt.Message = message
		}
		s.taskAttempts[attemptID] = attempt
		ex = s.recordWorkerJobFailureLocked(t.JobID, attempt.WorkerID, true, p, serverNow)
	}
	s.releaseAttemptClaimsLocked(attemptID, serverNow)

	if !inFlightTask(t.Status) || !s.isLatestAttemptLocked(taskID, attemptID) {
		return false, firstClose, ex, nil
	}
	t.Status = store.TaskStatusReady
	t.AssignedWorkerID = ""
	t.AssignedAt = nil
	t.RetryAfter = nil
	if !avoidUntil.IsZero() && (t.AvoidWorkerUntil == nil || !t.AvoidWorkerUntil.After(avoidUntil)) {
		s.avoidAttemptWorkerLocked(&t, attemptID, avoidUntil)
	}
	t.FailureReason = ""
	t.UpdatedAt = serverNow
	s.tasks[taskID] = t
	return true, firstClose, ex, nil
}

// avoidAttemptWorkerLocked makes t avoid attemptID's worker until until. s.mu
// must be held.
func (s *Store) avoidAttemptWorkerLocked(t *store.Task, attemptID string, until time.Time) {
	u := until.UTC()
	t.AvoidWorkerID, t.AvoidWorkerUntil = s.taskAttempts[attemptID].WorkerID, &u
}

// cmpReadyTask orders tasks by job priority descending, then CreatedAt ascending.
func cmpReadyTask(a, b store.Task, jobPriority map[string]int) int {
	if n := cmp.Compare(jobPriority[b.JobID], jobPriority[a.JobID]); n != 0 {
		return n // higher priority first
	}
	return a.CreatedAt.Compare(b.CreatedAt)
}

// ListTasksFailedOnWorker implements [store.TaskStore].
func (s *Store) ListTasksFailedOnWorker(_ context.Context, workerID string, since time.Time, after store.FailedOnWorker, limit int) ([]store.FailedOnWorker, error) {
	page := store.Pagination{Limit: limit}
	page.Validate() //nolint:errcheck // Validate only clamps; never errors

	s.mu.Lock()
	defer s.mu.Unlock()

	latest := make(map[string]store.TaskAttempt)
	for _, a := range s.taskAttempts {
		if cur, ok := latest[a.TaskID]; !ok || a.AttemptNumber > cur.AttemptNumber {
			latest[a.TaskID] = a
		}
	}
	var out []store.FailedOnWorker
	for _, t := range s.tasks {
		a, ok := latest[t.ID]
		if t.Status == store.TaskStatusFailed && ok && a.WorkerID == workerID &&
			a.Status == store.AttemptStatusFailed && a.EndedAt != nil && !a.EndedAt.Before(since) &&
			(t.JobID > after.JobID || (t.JobID == after.JobID && t.ID > after.TaskID)) {
			out = append(out, store.FailedOnWorker{TaskID: t.ID, JobID: t.JobID})
		}
	}
	slices.SortFunc(out, func(a, b store.FailedOnWorker) int {
		return cmp.Or(cmp.Compare(a.JobID, b.JobID), cmp.Compare(a.TaskID, b.TaskID))
	})
	if len(out) > page.Limit {
		out = out[:page.Limit]
	}
	return out, nil
}

// ListParkedJobsFailedOnWorker implements [store.TaskStore].
func (s *Store) ListParkedJobsFailedOnWorker(_ context.Context, workerID string, since time.Time) ([]store.ParkedJobFailureShare, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	shares := make(map[string]*store.ParkedJobFailureShare)
	for _, a := range s.taskAttempts {
		if a.Status != store.AttemptStatusFailed || a.EndedAt == nil || a.EndedAt.Before(since) {
			continue
		}
		jobID := s.tasks[a.TaskID].JobID
		j, ok := s.jobs[jobID]
		if !ok || !j.AutoParked() {
			continue
		}
		p := shares[jobID]
		if p == nil {
			p = &store.ParkedJobFailureShare{JobID: jobID}
			shares[jobID] = p
		}
		p.TotalFailures++
		if a.WorkerID == workerID {
			p.WorkerFailures++
		}
	}
	var out []store.ParkedJobFailureShare
	for _, p := range shares {
		if p.WorkerFailures > 0 {
			out = append(out, *p)
		}
	}
	slices.SortFunc(out, func(a, b store.ParkedJobFailureShare) int { return cmp.Compare(a.JobID, b.JobID) })
	return out, nil
}
