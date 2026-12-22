// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"slices"
	"time"
)

// JobStatus is the lifecycle state of a job as a whole.
type JobStatus string

const (
	// JobStatusPending means the job has been submitted but no tasks are
	// running yet (e.g. waiting on step dependency resolution or queue capacity).
	JobStatusPending JobStatus = "pending"
	// JobStatusRunning means at least one task is currently assigned or running.
	JobStatusRunning JobStatus = "running"
	// JobStatusPaused means the job has been administratively paused; no new
	// task assignments will be made until it is resumed.
	JobStatusPaused JobStatus = "paused"
	// JobStatusBlocked means the job is waiting on one or more cross-job
	// dependencies (other whole jobs) to complete. Its tasks are held pending
	// and never leased until every upstream job reaches JobStatusCompleted, at
	// which point it is released to JobStatusPending. If any upstream fails, is
	// canceled, or is deleted, the blocked job is canceled (upstream-failed).
	JobStatusBlocked JobStatus = "blocked"
	// JobStatusCompleted means all tasks across all steps succeeded.
	JobStatusCompleted JobStatus = "completed"
	// JobStatusFailed means one or more tasks failed and the job cannot proceed.
	JobStatusFailed JobStatus = "failed"
	// JobStatusCanceled means the job was explicitly canceled by a user or API
	// call before it could complete.
	JobStatusCanceled JobStatus = "canceled"
)

// IsTerminal reports whether s is a terminal job state (completed, failed,
// canceled). A terminal job cannot be modified and its tasks are never
// eligible for assignment.
func (s JobStatus) IsTerminal() bool {
	switch s {
	case JobStatusCompleted, JobStatusFailed, JobStatusCanceled:
		return true
	}
	return false
}

// TemplateFormat identifies the serialization format of [Job.RawTemplate].
type TemplateFormat string

const (
	// TemplateFormatYAML means the raw template was submitted as YAML.
	TemplateFormatYAML TemplateFormat = "yaml"
	// TemplateFormatJSON means the raw template was submitted as JSON.
	TemplateFormatJSON TemplateFormat = "json"
)

// Job is the top-level unit of work submitted to sqi-server. It holds the
// verbatim OpenJD template alongside derived metadata used by the scheduler.
type Job struct {
	ID             string
	FarmID         string
	QueueID        string
	Name           string
	Owner          string // human responsible for the job
	Submitter      string // authenticated identity that placed the job
	Priority       int    // higher = more urgent; default: the queue's priority, else 50
	Status         JobStatus
	Project        string
	Note           string // free text kept on the job; written at submission and by SetJobNote, never UpdateJob
	RawTemplate    string // verbatim OpenJD YAML or JSON as submitted
	TemplateFormat TemplateFormat
	// Parameters holds the fully-bound job-parameter values produced by
	// BindJobParameters at submission time, including applied defaults.
	// Nil or empty for a job with no declared parameters, or one written
	// before migration 00009 added the column; the scheduler then falls back
	// to the template defaults.
	Parameters map[string]string
	// DeclaredExtensions holds the OpenJD extension names the template declared
	// (its top-level `extensions:` list), as internal/openjd decoded and
	// validated them at submission. Meaningless unless ExtensionsRecorded is
	// true; a nil slice with the flag false says nothing about the template.
	DeclaredExtensions []string
	// ExtensionsRecorded reports whether DeclaredExtensions is an answer at
	// all. It is false for every job row written before migration 00027 added
	// the column, and true for everything submission writes since.
	//
	// The flag is separate from the slice because the scheduler must tell
	// three states apart: not recorded, recorded-empty and recorded-non-empty.
	// "Not recorded" does not mean "declares nothing": for the first the
	// scheduler falls back to scanning the raw template, and for the second it
	// does not. Nil-versus-empty cannot carry that difference, since Go
	// erases it at every len() check, append and clone, and a *[]string makes
	// every read site dereference.
	ExtensionsRecorded bool
	// DependsOn holds the IDs of the upstream jobs this job waits on (whole-job
	// cross-job dependencies). Populated by GetJob; ListJobs leaves it nil to
	// avoid N+1 queries. Empty for jobs with no cross-job dependencies.
	DependsOn []string
	// FailedAttempts is the job's cumulative count of genuine task failures.
	FailedAttempts int
	// PeakMemoryBytes is the highest peak memory any of the job's attempts
	// reported, nil until one did; PeakMemoryTaskID is the task whose attempt
	// reached it first, empty with it. Both are written only by
	// [TaskStore.RecordAttemptPeakMemory].
	PeakMemoryBytes  *int64
	PeakMemoryTaskID string
	// MaxAttempts, RetryDelaySeconds, and FailureLimit are per-job retry policy
	// overrides. Nil means "inherit" (Queue -> Farm -> server default).
	MaxAttempts       *int
	RetryDelaySeconds *int
	FailureLimit      *int
	// WorkerFailureLimit and WorkerFailureCooldownSeconds are the job-level
	// overrides for excluding a worker from a job after its failures there.
	// Nil means "inherit".
	WorkerFailureLimit           *int
	WorkerFailureCooldownSeconds *int
	// ParkReason is empty for a manual pause; set when the failure-limit sweep
	// auto-parks the job (e.g. "failure limit reached (25)").
	ParkReason string
	// DependencyHold is true while the job's cross-job dependency hold is in
	// place: it is set when the job is submitted with an upstream that has not
	// completed, and cleared when [JobStore.ReleaseBlockedJob] releases it. A
	// held job that is paused resumes to [JobStatusBlocked] rather than
	// [JobStatusPending], so its held steps are released by the dependency
	// sweep and never left pending forever.
	DependencyHold bool
	// EstimatedSeconds is the submitter's estimate of the job's total task run
	// time, nil when none was given. UpdateJob writes it.
	EstimatedSeconds *int
	// ProductName and ProductVersion name the product the job was submitted
	// from, empty for a raw-template job. Submission writes them; UpdateJob
	// leaves them as stored.
	ProductName    string
	ProductVersion string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	StartedAt      *time.Time
	CompletedAt    *time.Time

	// Labels are the labels the job carries, ordered by name ignoring case,
	// then by ID. Only ListJobs, SetJobLabels and the job CreateJobSubmission
	// returns populate it, empty but not nil when the job carries none. Every
	// other read leaves it nil, GetJob included: the scheduler calls GetJob on
	// its lease and completion paths and never reads labels, so a caller that
	// needs one job's labels reads them with [LabelStore.ListJobLabels]. Writes
	// other than CreateJobSubmission and SetJobLabels ignore it.
	Labels []Label
}

// ResumeStatus is the status [JobStore.ResumeJob] moves a paused job to:
// [JobStatusBlocked] while it holds its cross-job dependencies, else
// [JobStatusPending].
func (j Job) ResumeStatus() JobStatus {
	if j.DependencyHold {
		return JobStatusBlocked
	}
	return JobStatusPending
}

// DeclaresExtension reports whether the job's template declares the OpenJD
// extension name, and, in recorded, whether that answer is known at all.
//
// A caller must branch on recorded before believing declared: recorded == false
// means the row predates migration 00027 and carries no extension list, and
// declared is then always false and means nothing, not "declares nothing".
//
// The comparison is exact, not case-folded: extension names are validated
// against internal/openjd's registry at submission, so a stored name is one of
// the spellings that registry accepts.
func (j Job) DeclaresExtension(name string) (declared, recorded bool) {
	if !j.ExtensionsRecorded {
		return false, false
	}
	return slices.Contains(j.DeclaredExtensions, name), true
}

// AutoParked reports whether the failure limit paused the job: it is paused
// and carries a park reason. A job paused by hand has no park reason.
func (j Job) AutoParked() bool {
	return j.Status == JobStatusPaused && j.ParkReason != ""
}

// JobSortField is a column by which [JobStore.ListJobs] results can be ordered.
type JobSortField string

const (
	// JobSortByCreatedAt orders jobs by submission time (default).
	JobSortByCreatedAt JobSortField = "created_at"
	// JobSortByPriority orders jobs by priority (higher values first when SortDesc).
	JobSortByPriority JobSortField = "priority"
	// JobSortByStatus orders jobs alphabetically by status string.
	JobSortByStatus JobSortField = "status"
	// JobSortByUpdatedAt orders jobs by the time of the most recent change.
	JobSortByUpdatedAt JobSortField = "updated_at"
	// JobSortByName orders jobs alphabetically by name.
	JobSortByName JobSortField = "name"
)

// DeletedJob is the summary of a job removed by [JobStore.DeleteTerminalJobsBefore],
// carrying the fields a WebSocket "removed" event needs.
type DeletedJob struct {
	ID      string
	Name    string
	FarmID  string
	QueueID string
}

// JobSubmission is everything one job submission creates.
//
// It exists so a job, its dependency edges, its steps and its tasks are
// created together or not at all — see [JobStore.CreateJobSubmission].
type JobSubmission struct {
	Job       Job
	DependsOn []string
	Steps     []Step
	Tasks     []Task
	// Labels names the labels requested for the job, matched ignoring case.
	Labels []string
	// LabelsProduct names the product whose default labels the job also
	// carries ([ProductLabelKey]); empty for a raw-template job.
	LabelsProduct string
}

// JobStore is the persistence interface for [Job] records.
type JobStore interface {
	// CreateJobSubmission atomically creates a job, its dependency edges, its
	// steps, its tasks and its labels. On any error nothing is written.
	//
	// The job carries the labels sub.Labels names and the default labels of
	// sub.LabelsProduct, each once. More than [MaxLabelsPerJob] of them is
	// [ErrTooManyLabels]; a name in sub.Labels that matches no label is an
	// [UnknownLabelsError] naming every such name. A default label deleted
	// while the submission runs is left off rather than refused.
	//
	// The rows must not be written by separate calls: a failure partway would
	// strand a pending job that no sweep reaps, or leave a job whose missing
	// steps make the scheduler's checkJobCompletion, which derives job status
	// from the steps that exist, report it completed.
	//
	// The returned JobSubmission carries the rows as stored. Read the edges
	// back from its DependsOn field, not from its Job.DependsOn: the returned
	// [Job] is scanned straight from the insert, which does not join the edge
	// table, so Job.DependsOn is backend-dependent and must not be relied on.
	// Only [JobStore.GetJob] populates it.
	//
	// Before it commits, it re-checks inside its own transaction that every
	// DependsOn upstream still exists and has not failed or been canceled, and
	// returns a [*DependencyUnsatisfiableError] (which matches
	// [ErrDependencyUnsatisfiable] under errors.Is) naming the first such
	// upstream, in ID order, if one has: UpstreamID is its ID and Status its
	// status (failed or canceled), empty when it was deleted. A backend must
	// fill both, because the submitter words its 422 from them. The
	// submitter's own pre-read runs before the transaction, so an upstream can
	// change in between. An upstream completing in that window is not
	// refused: the job is created blocked and sweepBlockedJobs releases it on
	// its next tick.
	CreateJobSubmission(ctx context.Context, sub JobSubmission) (JobSubmission, error)

	// GetJob returns the job with the given ID, or [ErrNotFound].
	GetJob(ctx context.Context, id string) (Job, error)

	// ListJobDependencyIDs returns the IDs of the upstream jobs jobID waits on,
	// ordered by upstream job ID. Some IDs may reference jobs that have since
	// been deleted — the caller (the reconciler) treats a missing upstream as
	// unsatisfiable. Returns an empty slice when there are no dependencies.
	ListJobDependencyIDs(ctx context.Context, jobID string) ([]string, error)

	// ListDependents returns the IDs of jobs that declared a dependency on
	// upstreamJobID (i.e. jobs waiting for it), ordered by dependent job ID.
	// Returns an empty slice when none.
	ListDependents(ctx context.Context, upstreamJobID string) ([]string, error)

	// ListBlockedJobs returns every job currently in JobStatusBlocked, for the
	// scheduler's periodic reconciliation sweep.
	ListBlockedJobs(ctx context.Context) ([]Job, error)

	// ListJobs returns a paginated, filtered, and sorted page of jobs matching
	// opts. Call [Pagination.Validate] on opts.Pagination before passing it to
	// ensure sensible defaults are applied.
	ListJobs(ctx context.Context, opts ListJobsOptions) (Page[Job], error)

	// UpdateJob replaces the mutable user-settable fields of an existing job
	// (farm_id, queue_id, name, owner, submitter, priority, project,
	// raw_template, template_format, max_attempts, retry_delay_seconds,
	// failure_limit, estimated_seconds) and updates UpdatedAt. product_name and
	// product_version are fixed at submission and left as stored.
	//
	// status, started_at, completed_at, failed_attempts, and park_reason are
	// lifecycle columns and are excluded; use [CancelJobStatus],
	// [FinalizeJob], or the scheduler's failure-limit sweep for those. note
	// is excluded too; use [SetJobNote]. The returned Job reflects the
	// current DB state of all columns.
	//
	// Returns [ErrNotFound] if the job does not exist.
	UpdateJob(ctx context.Context, job Job) (Job, error)

	// SetJobNote replaces a job's note, in any job status, and writes nothing
	// else (updated_at included). An empty note clears it. The note is
	// stored as given; callers normalize and validate it. Returns the job as
	// stored, or [ErrNotFound] if it does not exist.
	SetJobNote(ctx context.Context, id, note string) (Job, error)

	// CancelJobStatus transitions a job to [JobStatusCanceled] only when the
	// job is not already in a terminal state, preventing a race where a
	// concurrent scheduler transition to completed/failed would be overwritten.
	//
	//   - Non-terminal job → canceled, returns nil.
	//   - Already canceled → no-op, returns nil (idempotent).
	//   - Already completed or failed → returns [ErrConflict].
	//   - Job not found → returns [ErrNotFound].
	CancelJobStatus(ctx context.Context, id string) error

	// PromoteJobRunning moves a pending job to running, stamping StartedAt on
	// first start. Guarded on pending (invariant I1), so a late running report
	// can never un-pause, un-cancel or revive a job. Returns false, writing
	// nothing, for any other status (an unknown job included).
	PromoteJobRunning(ctx context.Context, id string, now time.Time) (bool, error)

	// PauseJob administratively pauses a pending, running or blocked job. A
	// blocked job keeps its [Job.DependencyHold], so it resumes to blocked.
	// Guarded in the write (invariant I1): a job in any other status is left
	// untouched and [ErrConflict] is returned. [ErrNotFound] for an unknown job.
	PauseJob(ctx context.Context, id string, now time.Time) error

	// FinalizeJob derives the job's terminal status from its steps and writes
	// it in one statement (invariant I4): failed if any step failed, else
	// canceled if any was canceled, else completed, stamping CompletedAt. The
	// return contract matches [StepStore.FinalizeStep]. Returns ErrNotFound for
	// an unknown job.
	FinalizeJob(ctx context.Context, id string, now time.Time) (JobStatus, bool, error)

	// ReleaseBlockedJob moves a blocked job to pending, but only while every
	// one of its upstream edges points at an existing completed job. The check
	// is evaluated inside the write (invariant I4). Returns false, writing
	// nothing, when the job is not blocked or an upstream is not completed, so
	// a job another writer already canceled is never revived (invariant I1).
	// Returns ErrNotFound for an unknown job.
	ReleaseBlockedJob(ctx context.Context, id string, now time.Time) (bool, error)

	// CancelBlockedJob cancels a blocked job together with every non-terminal
	// step and every pending task it owns, stamping reason on tasks that carry
	// none, in one transaction. Guarded on the job being blocked; otherwise it
	// returns (false, nil, nil) and writes nothing. Returns the canceled tasks,
	// and ErrNotFound for an unknown job.
	CancelBlockedJob(ctx context.Context, id, reason string, now time.Time) (bool, []Task, error)

	// DemoteStalledJobs returns any job in [JobStatusRunning] that currently has
	// no task in [TaskStatusAssigned] or [TaskStatusRunning] — yet still has at
	// least one schedulable (ready or pending) task — back to [JobStatusPending],
	// stamping updated_at = now. It reconciles the [JobStatusRunning] invariant
	// ("at least one task is currently assigned or running") after the heartbeat
	// sweep or stale-assigned reaper returns a job's last in-flight task to the
	// ready queue with no worker to pick it up, leaving the job spuriously marked
	// running. Jobs whose tasks are all terminal are left untouched so the
	// completion logic can finalize them to completed/failed. StartedAt is
	// preserved (the job did start). Returns the IDs of the demoted jobs; on
	// error, the result lists the jobs already demoted.
	DemoteStalledJobs(ctx context.Context, now time.Time) ([]string, error)

	// DeleteJob hard-deletes a job and every row that belongs to it, in one
	// transaction and FK-safe order: usage_claims (for the job's task attempts),
	// task_logs, task_attempts, tasks, steps, the job's own job_dependencies
	// rows (its outgoing edges), then the jobs row. Incoming edges — rows where
	// the deleted job is the depends_on_job_id of some other job — are
	// left intact for the reconciler to observe as "upstream
	// deleted". Returns [ErrNotFound] when the job does not exist. The
	// audit_log is left intact (it references entities by id, not by foreign
	// key).
	//
	// The job's anchor row is locked first, which serializes the cascade
	// against the other job-anchored writers (cancel, retry, finalize,
	// completion, retention) and against leases, which hold it FOR SHARE. A
	// concurrent log append ([TaskLogStore.CreateTaskLog]) takes no anchor;
	// on a store without a single writer the SQL store also locks the job's
	// tasks that have attempts, so such an append waits for the delete and
	// then fails on its foreign key instead of inserting a child row
	// mid-cascade. As a backstop the store retries the cascade itself, inside
	// DeleteJob, on a foreign-key or deadlock error; the REST handler that
	// calls it does not retry. SQLite cannot produce either error, because
	// its single write connection serializes every writer.
	DeleteJob(ctx context.Context, id string) error

	// DeleteTerminalJobsBefore hard-deletes terminal jobs whose completion time
	// (completed_at, falling back to updated_at when NULL) is before cutoff, and
	// returns a summary of each removed job. completed and canceled jobs are
	// always eligible; failed jobs are included only when includeFailed is true.
	// Active jobs are never removed. Each removed job's children are deleted via
	// the same cascade as [DeleteJob].
	//
	// Each job is re-checked against that eligibility rule, under its anchor
	// lock, immediately before its cascade starts. A job that a concurrent
	// retry has made live since the eligibility read is skipped: it is neither
	// deleted nor included in the returned summary. Each job is deleted in its
	// own transaction, so on error the result lists the jobs already deleted.
	DeleteTerminalJobsBefore(ctx context.Context, cutoff time.Time, includeFailed bool) ([]DeletedJob, error)

	// ParkJob transitions a job to [JobStatusPaused] and records reason in
	// ParkReason, but only while the job is non-terminal (not completed,
	// failed, or canceled). A terminal job is a legitimate no-op: ParkJob
	// returns nil without modifying it. Returns [ErrNotFound] if the job does
	// not exist.
	ParkJob(ctx context.Context, jobID, reason string, now time.Time) error

	// ResumeJob is the inverse of [ParkJob] and of a manual pause. It moves a
	// paused job to [JobStatusPending], or to [JobStatusBlocked] when the job
	// still has its [Job.DependencyHold], so the dependency sweep releases or
	// cancels it as it would any blocked job. An auto-parked job
	// (non-empty ParkReason) additionally has its ParkReason cleared and its
	// FailedAttempts reset to zero, re-arming the failure limit; without the
	// reset the next genuine failure would re-park the job immediately.
	// A manually paused job (empty ParkReason) keeps its FailedAttempts.
	// A job that is no longer paused is a legitimate no-op: ResumeJob returns
	// nil without modifying it. Returns [ErrNotFound] if the job does not
	// exist.
	ResumeJob(ctx context.Context, jobID string, now time.Time) error
}

// ListJobsOptions filters and orders [JobStore.ListJobs] results.
// Zero values mean "no filter / use defaults".
type ListJobsOptions struct {
	// Filters
	FarmID  string
	QueueID string
	Status  JobStatus // empty = all statuses
	// Owner filters by job owner, compared case-insensitively. Empty = no
	// filter.
	Owner   string
	Project string
	// Search is a case-insensitive substring matched against name, id, owner,
	// and project. Empty = no search filter.
	Search string
	// Labels keeps only the jobs that carry the named labels, every one or
	// any one as LabelMatch says, names matched ignoring case. Blank names and
	// repeats are ignored ([LabelFilterNames]); more than [MaxLabelsPerJob]
	// names left is [ErrTooManyLabels]. A name that matches no label is
	// carried by no job. Empty = no label filter.
	Labels []string
	// LabelMatch is [LabelMatchAll] or [LabelMatchAny]; empty means
	// LabelMatchAll.
	LabelMatch LabelMatch

	// Ordering — zero values use JobSortByCreatedAt / SortAsc.
	SortBy  JobSortField
	SortDir SortDir

	// Pagination — call Pagination.Validate() before use.
	Pagination Pagination
}

// NextStamp returns now in UTC, or prev plus a nanosecond when now is not after
// prev, so stamps taken in sequence strictly increase even when the clock does
// not.
func NextStamp(prev, now time.Time) time.Time {
	now = now.UTC()
	if !now.After(prev) {
		now = prev.Add(time.Nanosecond).UTC()
	}
	return now
}
