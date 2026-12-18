// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// normalizeDeclaredExtensions mirrors what a round trip through the SQL
// declared_extensions column does to the pair of fields carrying a job's
// declared OpenJD extensions.
//
// The tri-state must survive identically on every backend, because the
// scheduler branches on all three: not recorded falls back to scanning the raw
// template, recorded-empty does not, and recorded-non-empty answers outright.
// The SQL stores write "" for the first and "[]" for the second and read a
// recorded row back as a non-nil slice. Without this, the fake would hand back
// a nil slice where the SQL stores hand back an empty one, so a nil-vs-empty
// assumption could pass every fake-backed test and fail against a real
// database.
func normalizeDeclaredExtensions(job store.Job) store.Job {
	if !job.ExtensionsRecorded {
		job.DeclaredExtensions = nil
		return job
	}
	job.DeclaredExtensions = copySlice(job.DeclaredExtensions)
	if job.DeclaredExtensions == nil {
		job.DeclaredExtensions = []string{}
	}
	return job
}

// CreateJobSubmission implements [store.JobStore]. It validates the whole
// submission before mutating anything, so a rejected submission leaves the
// store untouched, the in-memory equivalent of the SQL implementation's
// transaction.
func (s *Store) CreateJobSubmission(ctx context.Context, sub store.JobSubmission) (store.JobSubmission, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.JobSubmission{}, err
	}

	labels, err := s.validateSubmission(sub)
	if err != nil {
		return store.JobSubmission{}, err
	}

	now := time.Now().UTC()
	out := store.JobSubmission{
		DependsOn: copySlice(sub.DependsOn),
		Steps:     make([]store.Step, 0, len(sub.Steps)),
		Tasks:     make([]store.Task, 0, len(sub.Tasks)),
	}

	job := normalizeDeclaredExtensions(sub.Job)
	// As the SQL store writes it: a job created blocked always holds its
	// dependencies.
	job.DependencyHold = job.DependencyHold || job.Status == store.JobStatusBlocked
	job.Parameters = copyMap(job.Parameters)
	job.EstimatedSeconds = copyIntPtr(job.EstimatedSeconds)
	job.CreatedAt, job.UpdatedAt = now, now
	job.Labels = nil
	s.jobs[job.ID] = job
	s.setJobLabelsLocked(job.ID, labels)
	out.Job = job
	out.Job.Labels = labels

	existing := s.jobDependencies[job.ID]
	for _, up := range sub.DependsOn {
		if slices.Contains(existing, up) {
			continue
		}
		existing = append(existing, up)
	}
	if len(existing) > 0 {
		s.jobDependencies[job.ID] = existing
	}

	// Each step and task is stamped with its own, strictly later time,
	// mirroring the SQL implementation (rowClock in sqlstore/job.go), where
	// tasks within a step sharing one created_at would disable the
	// ready-task ordering tiebreaker and make ListTasks paging unstable. A coarse
	// wall clock returns the same instant for consecutive rows, so a row the
	// clock has not moved past is stamped a nanosecond after the one before
	// (stampLocked, which the store's other Create methods share).
	for _, step := range sub.Steps {
		rowNow := s.stampLocked()
		step.DependsOn = copySlice(step.DependsOn)
		step.CreatedAt, step.UpdatedAt = rowNow, rowNow
		s.steps[step.ID] = step
		out.Steps = append(out.Steps, step)
	}
	for _, task := range sub.Tasks {
		rowNow := s.stampLocked()
		task.Parameters = copyMap(task.Parameters)
		task.CreatedAt, task.UpdatedAt = rowNow, rowNow
		// A submission writes no avoidance: the SQL insert leaves the
		// columns at their defaults.
		task.AvoidWorkerID, task.AvoidWorkerUntil = "", nil
		s.tasks[task.ID] = task
		out.Tasks = append(out.Tasks, task)
	}

	return out, nil
}

// validateSubmission runs, before any mutation happens, the checks that make
// the fake reject what SQLite's schema and transaction would reject. Callers
// must hold s.mu.
//
// It mirrors five constraints: the jobs primary key, the upstream check
// (see checkUpstreamsLocked), the job's labels (see submissionLabelsLocked,
// whose labels it returns), the steps_job_name_unique UNIQUE (job_id, name)
// constraint, and the steps and tasks primary keys, each checked both within
// the submission and against what is already stored. Without the primary-key
// checks the fake would accept a duplicate ID, overwrite the row (the map
// assignment) and report success, so a Submit regression that reused an ID
// would pass every fake-backed test and return ErrConflict only against a
// real database.
//
// It does not mirror SQLite's foreign keys: a submission naming a nonexistent
// farm, queue or step is accepted here. (job_dependencies.depends_on_job_id
// carries no FK either, so an edge to a nonexistent upstream is not refused by
// the schema: it is refused by the explicit upstream check, on both backends.)
//
// The checks run in the order SQLite's transaction reaches them (job row,
// then the upstream check, then the labels, then steps, then tasks), so a
// submission that breaks more than one rule is refused with the same error on
// both backends.
func (s *Store) validateSubmission(sub store.JobSubmission) ([]store.Label, error) {
	if _, exists := s.jobs[sub.Job.ID]; exists {
		return nil, store.ErrConflict
	}
	if err := s.checkUpstreamsLocked(sub); err != nil {
		return nil, err
	}
	labels, err := s.submissionLabelsLocked(sub.Labels, sub.LabelsProduct)
	if err != nil {
		return nil, err
	}
	if err := s.validateSubmissionSteps(sub.Steps); err != nil {
		return nil, err
	}
	return labels, s.validateSubmissionTasks(sub.Tasks)
}

// checkUpstreamsLocked is the in-memory counterpart of sqlstore's
// checkUpstreamsTx: every DependsOn upstream must exist and must not have
// failed or been canceled, else the submission is refused with a
// [*store.DependencyUnsatisfiableError] (which matches
// [store.ErrDependencyUnsatisfiable]) naming the first offender in ID order and
// why (an empty Status means the upstream does not exist).
// SQLite has already inserted the new job's row when it checks, so an edge to
// the new job itself is judged by the new job's own status. Callers must hold
// s.mu.
func (s *Store) checkUpstreamsLocked(sub store.JobSubmission) error {
	ids := slices.Clone(sub.DependsOn)
	slices.Sort(ids)
	for _, up := range slices.Compact(ids) {
		status, exists := sub.Job.Status, up == sub.Job.ID
		if !exists {
			var upstream store.Job
			upstream, exists = s.jobs[up]
			status = upstream.Status
		}
		if !exists {
			return &store.DependencyUnsatisfiableError{UpstreamID: up}
		}
		if status == store.JobStatusFailed || status == store.JobStatusCanceled {
			return &store.DependencyUnsatisfiableError{UpstreamID: up, Status: status}
		}
	}
	return nil
}

// validateSubmissionTasks rejects a task ID that collides within the
// submission or with a stored task. Callers must hold s.mu.
func (s *Store) validateSubmissionTasks(tasks []store.Task) error {
	ids := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		if _, dup := ids[task.ID]; dup {
			return store.ErrConflict
		}
		if _, exists := s.tasks[task.ID]; exists {
			return store.ErrConflict
		}
		ids[task.ID] = struct{}{}
	}
	return nil
}

// validateSubmissionSteps rejects a step ID or a (job_id, name) pair that
// collides within the submission or with a stored step. Callers must hold
// s.mu.
func (s *Store) validateSubmissionSteps(steps []store.Step) error {
	ids := make(map[string]struct{}, len(steps))
	names := make(map[string]struct{}, len(steps))
	for _, step := range steps {
		if _, dup := ids[step.ID]; dup {
			return store.ErrConflict
		}
		if _, exists := s.steps[step.ID]; exists {
			return store.ErrConflict
		}
		ids[step.ID] = struct{}{}

		key := step.JobID + "\x00" + step.Name
		if _, dup := names[key]; dup {
			return store.ErrConflict
		}
		names[key] = struct{}{}
		for _, existing := range s.steps {
			if existing.JobID == step.JobID && existing.Name == step.Name {
				return store.ErrConflict
			}
		}
	}
	return nil
}

// GetJob returns the job with the given ID, or [store.ErrNotFound].
func (s *Store) GetJob(_ context.Context, id string) (store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	job, ok := s.jobs[id]
	if !ok {
		return store.Job{}, store.ErrNotFound
	}
	job.DependsOn = slices.Clone(s.jobDependencies[id])
	if job.DependsOn == nil {
		job.DependsOn = []string{}
	}
	return job, nil
}

// ListJobDependencyIDs returns the upstream job IDs jobID waits on, ordered
// by upstream job ID (matching the SQL implementation's ORDER BY).
func (s *Store) ListJobDependencyIDs(_ context.Context, jobID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := slices.Clone(s.jobDependencies[jobID])
	slices.Sort(out)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// ListDependents returns the IDs of jobs that declared a dependency on
// upstreamJobID, ordered by dependent job ID.
func (s *Store) ListDependents(_ context.Context, upstreamJobID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := []string{}
	for jobID, ups := range s.jobDependencies {
		if slices.Contains(ups, upstreamJobID) {
			out = append(out, jobID)
		}
	}
	slices.Sort(out) // deterministic for tests
	return out, nil
}

// ListBlockedJobs returns every job currently in [store.JobStatusBlocked].
func (s *Store) ListBlockedJobs(_ context.Context) ([]store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []store.Job
	for _, j := range s.jobs {
		if j.Status == store.JobStatusBlocked {
			out = append(out, j)
		}
	}
	slices.SortFunc(out, func(a, b store.Job) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// ListJobs returns a paginated, filtered, and sorted page of jobs matching opts.
func (s *Store) ListJobs(_ context.Context, opts store.ListJobsOptions) (store.Page[store.Job], error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := opts.Pagination.Validate(); err != nil {
		return store.Page[store.Job]{}, err
	}
	labels, err := store.LabelFilterNames(opts.Labels)
	if err != nil {
		return store.Page[store.Job]{}, err
	}
	labels, ok := store.LabelFilterTerms(labels, opts.LabelMatch)
	if !ok {
		return store.Page[store.Job]{Items: []store.Job{}, Limit: opts.Pagination.Limit, Offset: opts.Pagination.Offset}, nil
	}

	jobs := make([]store.Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		if filterJob(j, opts) && s.jobMatchesLabelsLocked(j.ID, labels, opts.LabelMatch) {
			jobs = append(jobs, j)
		}
	}

	slices.SortStableFunc(jobs, func(a, b store.Job) int {
		return cmpJob(a, b, opts.SortBy, opts.SortDir)
	})

	page := applyPage(jobs, opts.Pagination)
	for i := range page.Items {
		page.Items[i].Labels = s.jobLabelsLocked(page.Items[i].ID)
	}
	return page, nil
}

// UpdateJob replaces only the mutable user-settable fields of an existing job.
// Lifecycle and submission fields (status, started_at, completed_at,
// created_at, parameters, declared extensions, failed_attempts, park_reason)
// keep their stored values, as on SQLite, whose UPDATE does not set them.
func (s *Store) UpdateJob(ctx context.Context, job store.Job) (store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Job{}, err
	}

	existing, ok := s.jobs[job.ID]
	if !ok {
		return store.Job{}, store.ErrNotFound
	}

	// Lifecycle fields are owned by the status operations (FinalizeJob,
	// CancelJobStatus, ...), not by UpdateJob.
	job.Status = existing.Status
	job.StartedAt = existing.StartedAt
	job.CompletedAt = existing.CompletedAt
	job.CreatedAt = existing.CreatedAt
	job.Parameters = existing.Parameters // persisted at submit; not mutable via UpdateJob (parity with SQLite)
	// Same reason: declared_extensions is derived from the template at
	// submission and is not on sqlUpdateJob's SET list.
	job.DeclaredExtensions = copySlice(existing.DeclaredExtensions)
	job.ExtensionsRecorded = existing.ExtensionsRecorded
	// The product is fixed at submission; the estimate is written.
	job.ProductName = existing.ProductName
	job.ProductVersion = existing.ProductVersion
	job.EstimatedSeconds = copyIntPtr(job.EstimatedSeconds)
	// The failure counter and park reason are written by RecordTaskFailure,
	// ParkJob and ResumeJob, and are not on sqlUpdateJob's SET list.
	job.FailedAttempts = existing.FailedAttempts
	job.ParkReason = existing.ParkReason
	// The dependency hold is lifecycle state, not on sqlUpdateJob's SET list.
	job.DependencyHold = existing.DependencyHold
	// The note is written by SetJobNote only, not on sqlUpdateJob's SET list.
	job.Note = existing.Note
	// Labels are written by SetJobLabels only, and the SQL UPDATE's returned
	// row does not carry them.
	job.Labels = nil
	job.UpdatedAt = jobStamp(existing, time.Now())
	s.jobs[job.ID] = job
	return job, nil
}

// SetJobNote implements [store.JobStore]. Like the SQL stores it writes the
// note alone, leaving UpdatedAt as stored.
func (s *Store) SetJobNote(ctx context.Context, id, note string) (store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Job{}, err
	}
	job, ok := s.jobs[id]
	if !ok {
		return store.Job{}, store.ErrNotFound
	}
	job.Note = note
	s.jobs[id] = job
	return job, nil
}

// DemoteStalledJobs implements [store.JobStore]. It returns every running job
// with no assigned/running task — but at least one ready/pending task — to
// pending, and returns the demoted job IDs.
func (s *Store) DemoteStalledJobs(ctx context.Context, now time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return nil, err
	}

	// Tally each job's task statuses in one pass.
	type counts struct{ active, schedulable int }
	byJob := make(map[string]*counts)
	for _, t := range s.tasks {
		c := byJob[t.JobID]
		if c == nil {
			c = &counts{}
			byJob[t.JobID] = c
		}
		switch t.Status {
		case store.TaskStatusAssigned, store.TaskStatusRunning:
			c.active++
		case store.TaskStatusReady, store.TaskStatusPending:
			c.schedulable++
		}
	}

	var demoted []string
	for id, job := range s.jobs {
		if job.Status != store.JobStatusRunning {
			continue
		}
		c := byJob[id]
		if c == nil || c.active > 0 || c.schedulable == 0 {
			continue
		}
		job.Status = store.JobStatusPending
		job.UpdatedAt = jobStamp(job, now)
		s.jobs[id] = job
		demoted = append(demoted, id)
	}
	return demoted, nil
}

// CancelJobStatus implements [store.JobStore].
// Transitions the job to canceled unless it is already completed or failed.
func (s *Store) CancelJobStatus(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}

	job, ok := s.jobs[id]
	if !ok {
		return store.ErrNotFound
	}

	switch job.Status {
	case store.JobStatusCanceled:
		return nil // idempotent
	case store.JobStatusCompleted, store.JobStatusFailed:
		return store.ErrConflict
	}

	s.cancelJobRowLocked(id, time.Now().UTC())
	return nil
}

// DeleteTerminalJobsBefore implements [store.JobStore]. completed and canceled
// jobs are always eligible; failed jobs only when includeFailed. Effective
// completion time is CompletedAt, falling back to UpdatedAt when nil.
//
// A candidate still referenced as an upstream (depends_on_job_id) by a
// non-terminal dependent is skipped: purging it would leave the dependent's
// reconciler reading a GetJob ErrNotFound for an upstream that
// succeeded, which it treats as "missing" and cancels the dependent.
// Manual DeleteJob keeps the cancel-dependents behavior; this guard applies
// only to the automatic retention sweep.
//
// Each candidate is re-checked against the full eligibility predicate
// immediately before it is deleted, and skipped (not deleted, not reported)
// if it no longer matches. The whole sweep holds s.mu, so here the re-check can
// never skip; it is kept so the fake runs the same steps as the SQL store.
func (s *Store) DeleteTerminalJobsBefore(
	ctx context.Context, cutoff time.Time, includeFailed bool,
) ([]store.DeletedJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return nil, err
	}

	var ids []string
	for id, j := range s.jobs {
		if s.expiredJobLocked(j, cutoff, includeFailed) {
			ids = append(ids, id)
		}
	}

	var deleted []store.DeletedJob
	for _, id := range ids {
		j, ok := s.jobs[id]
		if !ok || !s.expiredJobLocked(j, cutoff, includeFailed) {
			continue
		}
		s.deleteJobLocked(id)
		deleted = append(deleted, store.DeletedJob{
			ID: j.ID, Name: j.Name, FarmID: j.FarmID, QueueID: j.QueueID,
		})
	}
	return deleted, nil
}

// expiredJobLocked reports whether j is eligible for the retention sweep: a
// terminal status the sweep covers, completed before cutoff, and not needed as
// an upstream by a non-terminal dependent. Callers must hold s.mu.
func (s *Store) expiredJobLocked(j store.Job, cutoff time.Time, includeFailed bool) bool {
	if !terminalJobEligible(j.Status, includeFailed) {
		return false
	}
	completed := j.UpdatedAt
	if j.CompletedAt != nil {
		completed = *j.CompletedAt
	}
	return completed.Before(cutoff) && !s.neededByNonTerminalDependentLocked(j.ID)
}

// neededByNonTerminalDependentLocked reports whether candidateID is recorded
// as an upstream (depends_on_job_id) of some dependent job that has not yet
// reached a terminal status. Callers must hold s.mu.
func (s *Store) neededByNonTerminalDependentLocked(candidateID string) bool {
	for dependentID, ups := range s.jobDependencies {
		if !slices.Contains(ups, candidateID) {
			continue
		}
		if dep, ok := s.jobs[dependentID]; ok && !dep.Status.IsTerminal() {
			return true
		}
	}
	return false
}

// terminalJobEligible reports whether a job in the given status is eligible for
// retention deletion. completed and canceled always qualify; failed only when
// includeFailed is set.
func terminalJobEligible(status store.JobStatus, includeFailed bool) bool {
	switch status {
	case store.JobStatusCompleted, store.JobStatusCanceled:
		return true
	case store.JobStatusFailed:
		return includeFailed
	default:
		return false
	}
}

// DeleteJob implements [store.JobStore]. It removes the job and every in-memory
// row that belongs to it: usage claims (by attempt), task logs (by task), task
// attempts, tasks, and steps, mirroring the SQLite cascade. Returns
// [store.ErrNotFound] when the job is absent.
func (s *Store) DeleteJob(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}

	if _, ok := s.jobs[id]; !ok {
		return store.ErrNotFound
	}
	s.deleteJobLocked(id)
	return nil
}

// deleteJobLocked removes the job and every row that belongs to it. The job
// must exist. Callers must hold s.mu.
func (s *Store) deleteJobLocked(id string) {
	// Collect this job's task IDs, then its attempt IDs.
	taskIDs := make(map[string]struct{})
	for tid, t := range s.tasks {
		if t.JobID == id {
			taskIDs[tid] = struct{}{}
		}
	}
	attemptIDs := make(map[string]struct{})
	for aid, a := range s.taskAttempts {
		if _, ok := taskIDs[a.TaskID]; ok {
			attemptIDs[aid] = struct{}{}
		}
	}

	// Usage claims referencing this job's attempts.
	for cid, c := range s.usageClaims {
		if _, ok := attemptIDs[c.TaskAttemptID]; ok {
			delete(s.usageClaims, cid)
		}
	}
	// Task logs for this job's tasks (taskLogs is a slice).
	kept := s.taskLogs[:0:0]
	for _, l := range s.taskLogs {
		if _, ok := taskIDs[l.TaskID]; !ok {
			kept = append(kept, l)
		}
	}
	s.taskLogs = kept
	// Attempts, tasks, steps, job.
	for aid := range attemptIDs {
		delete(s.taskAttempts, aid)
	}
	for tid := range taskIDs {
		delete(s.tasks, tid)
	}
	for sid, st := range s.steps {
		if st.JobID == id {
			delete(s.steps, sid)
		}
	}
	// Outgoing job_dependencies edges only; incoming edges (other jobs
	// depending on id) are left for the reconciler.
	delete(s.jobDependencies, id)
	// The job's label links, as ON DELETE CASCADE removes them.
	delete(s.jobLabels, id)
	// The job's exclusion rows, as ON DELETE CASCADE removes them.
	for k := range s.exclusions {
		if k.jobID == id {
			delete(s.exclusions, k)
		}
	}
	delete(s.jobs, id)
}

// ParkJob implements [store.JobStore]. It transitions the job to
// [store.JobStatusPaused] and records reason, but only while the job is
// non-terminal; a terminal job (completed/failed/canceled) is a legitimate
// no-op.
func (s *Store) ParkJob(ctx context.Context, jobID, reason string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}

	j, ok := s.jobs[jobID]
	if !ok {
		return store.ErrNotFound
	}
	switch j.Status {
	case store.JobStatusCompleted, store.JobStatusFailed, store.JobStatusCanceled:
		return nil // terminal: no-op
	}
	j.Status = store.JobStatusPaused
	j.ParkReason = reason
	j.UpdatedAt = jobStamp(j, now)
	s.jobs[jobID] = j
	return nil
}

// ResumeJob implements [store.JobStore]. It transitions a paused job back to
// [store.JobStatusPending], or to [store.JobStatusBlocked] while it still holds
// its dependencies; an auto-parked job (non-empty ParkReason) also has
// its ParkReason cleared and FailedAttempts reset. A job that is no longer
// paused is a legitimate no-op.
func (s *Store) ResumeJob(ctx context.Context, jobID string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}

	j, ok := s.jobs[jobID]
	if !ok {
		return store.ErrNotFound
	}
	if j.Status != store.JobStatusPaused {
		return nil // no longer paused: no-op
	}
	j.Status = j.ResumeStatus()
	if j.ParkReason != "" {
		j.FailedAttempts = 0
	}
	j.ParkReason = ""
	j.UpdatedAt = jobStamp(j, now)
	s.jobs[jobID] = j
	return nil
}

// jobMatchesSearch reports whether every whitespace-separated term in query
// matches (case-insensitive substring) one of j's name, id, owner, project or
// note fields. It uses the shared matcher, which the SQLite LIKE search also follows.
func jobMatchesSearch(j store.Job, query string) bool {
	return store.MatchesSearch(query, j.Name, j.ID, j.Owner, j.Project, j.Note)
}

// filterJob reports whether j matches all non-zero filter fields in opts.
func filterJob(j store.Job, opts store.ListJobsOptions) bool {
	if opts.FarmID != "" && j.FarmID != opts.FarmID {
		return false
	}
	if opts.QueueID != "" && j.QueueID != opts.QueueID {
		return false
	}
	if opts.Status != "" && j.Status != opts.Status {
		return false
	}
	if opts.Owner != "" && !strings.EqualFold(j.Owner, opts.Owner) {
		return false
	}
	if opts.Project != "" && j.Project != opts.Project {
		return false
	}
	if opts.Search != "" && !jobMatchesSearch(j, opts.Search) {
		return false
	}
	return true
}

// cmpJob returns a comparison value for two jobs by the given sort field and
// direction. An empty field defaults to [store.JobSortByCreatedAt]; an empty
// direction defaults to ascending. Rows that tie on the field compare by ID
// ascending, as the SQL stores order them.
func cmpJob(a, b store.Job, field store.JobSortField, dir store.SortDir) int {
	var n int
	switch field {
	case store.JobSortByPriority:
		n = cmp.Compare(a.Priority, b.Priority)
	case store.JobSortByStatus:
		n = cmp.Compare(string(a.Status), string(b.Status))
	case store.JobSortByUpdatedAt:
		n = a.UpdatedAt.Compare(b.UpdatedAt)
	case store.JobSortByName:
		n = cmp.Compare(a.Name, b.Name)
	default: // JobSortByCreatedAt
		n = a.CreatedAt.Compare(b.CreatedAt)
	}
	return withIDTieBreak(n, dir, a.ID, b.ID)
}

// copyIntPtr returns a pointer to a copy of *p, so a stored job never aliases
// the caller's value.
func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
