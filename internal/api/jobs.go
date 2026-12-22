// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// Job REST handlers.
//
// Route summary:
//
//	POST /api/v1/jobs — submit an OpenJD job
//	GET /api/v1/jobs — list jobs with pagination + filters
//	GET /api/v1/jobs/{id} — job detail with steps and task counts
//	PATCH /api/v1/jobs/{id} — priority, queue move, pause/resume
//	PUT /api/v1/jobs/{id}/note — replace the job's note
//	PUT /api/v1/jobs/{id}/labels — replace the labels the job carries
//	POST /api/v1/jobs/{id}/cancel — cancel job
//	POST /api/v1/jobs/{id}/retry — retry failed/canceled tasks
//	DELETE /api/v1/jobs/{id} — delete job and all data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/uberware/sqi/internal/eta"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// jobCanceler is the subset of [scheduler.Scheduler] used by the job handler.
// Keeping it as an interface makes the handler testable without a live NATS instance.
type jobCanceler interface {
	CancelJob(ctx context.Context, jobID string) error
	RetryJob(ctx context.Context, jobID string) (int, error)
	// WakeQueue wakes every lease request parked on queueID, so a resumed
	// job's ready tasks are leased without waiting out the long-poll hold.
	WakeQueue(queueID string)
	// WakeQueueForTasks wakes one lease request parked on queueID per task a
	// submission of a job in farmID made ready.
	WakeQueueForTasks(queueID, farmID string, tasks int)
	// ReconcileBlockedJob releases or cancels jobID if it is blocked, used right
	// after a resume, which returns a job still holding its dependencies to
	// blocked.
	ReconcileBlockedJob(ctx context.Context, jobID string) error
	// ReconcileDependents cancels or unblocks jobs waiting on upstreamJobID,
	// used to react immediately when the upstream is deleted rather than
	// waiting for the periodic sweep.
	ReconcileDependents(ctx context.Context, upstreamJobID string) error
}

// JobSubmitter is the subset of [openjd.Submitter] the submission handlers
// use. It is an interface so tests can stub the OpenJD pipeline to check the
// handlers' error mapping. It is exported because [Deps.Submitter] has this
// type rather than *openjd.Submitter, which lets a test drive a router built
// by [NewRouter] with a recording stub and observe the submission deadline
// passed from Config to the handler.
type JobSubmitter interface {
	Submit(
		ctx context.Context, rawTemplate string, format store.TemplateFormat, opts openjd.SubmitOptions,
	) (*openjd.SubmitResult, error)
}

// jobHandler handles all job-related REST endpoints.
type jobHandler struct {
	store     store.Store
	submitter JobSubmitter
	// sched is nil when no scheduler is wired: see [Deps.Scheduler].
	sched jobCanceler
	// notifier pushes a removed event when a job is deleted so other connected
	// clients drop it live. May be nil (no push).
	notifier ws.Notifier
	logger   *slog.Logger
	// retryDefaults is the server-level fallback retry policy, used to report
	// the resolved effective_retry in job detail responses. The zero value is
	// tolerated (resolution clamps max attempts up to 1).
	retryDefaults scheduler.RetryPolicy
	// ownerLookup validates a submit-as owner override against known users.
	// Nil disables validation (auth.validate_job_owner = false).
	ownerLookup ownerLookup
	// exprDeadline is how long the OpenJD expression checker may work on one
	// submission before the server gives up on it
	// (config openjd.expr_submission_deadline). Zero disables the deadline.
	// It is converted to an absolute instant per request by [exprDeadlineAt].
	exprDeadline time.Duration
}

// ── Wire-format types ─────────────────────────────────────────────────────────

// jobResponse is the JSON representation of a job returned by the list and
// create endpoints.
type jobResponse struct {
	// The retry-policy and worker-failure overrides; nil means inherit.
	retryOverridesJSON

	ID             string     `json:"id"`
	FarmID         string     `json:"farm_id"`
	QueueID        string     `json:"queue_id"`
	QueueName      string     `json:"queue_name,omitempty"`
	Name           string     `json:"name"`
	Owner          string     `json:"owner"`
	Submitter      string     `json:"submitter"`
	Priority       int        `json:"priority"`
	Status         string     `json:"status"`
	DependsOn      []string   `json:"depends_on,omitempty"`
	Project        string     `json:"project,omitempty"`
	Note           string     `json:"note,omitempty"`
	TemplateFormat string     `json:"template_format"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	// FailedAttempts is the job's cumulative count of genuine task failures.
	FailedAttempts int `json:"failed_attempts"`
	// PeakMemoryBytes is the highest peak memory any of the job's attempts
	// reported, in bytes, and PeakMemoryTaskID the task that reached it first;
	// both omitted until an attempt reports one.
	PeakMemoryBytes  *int64 `json:"peak_memory_bytes,omitempty"`
	PeakMemoryTaskID string `json:"peak_memory_task_id,omitempty"`
	// ParkReason is set when the failure-limit sweep auto-parked the job.
	ParkReason string `json:"park_reason,omitempty"`
	// EstimatedSeconds is the submitter's estimate of total task run time (not
	// wall-clock). ProductName and ProductVersion name the product the job was
	// submitted from.
	EstimatedSeconds *int   `json:"estimated_seconds,omitempty"`
	ProductName      string `json:"product_name,omitempty"`
	ProductVersion   string `json:"product_version,omitempty"`
	// Labels are the labels the job carries, ordered by name ignoring case;
	// [] when none.
	Labels []labelResponse `json:"labels"`
}

// stepResponse is the JSON representation of a step within a job detail response.
type stepResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	StepOrder int       `json:"step_order"`
	Status    string    `json:"status"`
	DependsOn []string  `json:"depends_on,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// TaskCounts and ProgressPercent are set by job detail only. A nil
	// *ProgressPercent (non-nil outer pointer) renders as null: the step has no
	// non-canceled tasks.
	TaskCounts      *stepTaskCountsResponse `json:"task_counts,omitempty"`
	ProgressPercent **float64               `json:"progress_percent,omitempty"`
}

// stepTaskCountsResponse is a step's per-status task counts.
type stepTaskCountsResponse struct {
	Total     int `json:"total"`
	Pending   int `json:"pending"`
	Ready     int `json:"ready"`
	Assigned  int `json:"assigned"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Canceled  int `json:"canceled"`
}

// taskCountsResponse is the per-status task count summary included in job detail.
type taskCountsResponse struct {
	Total     int `json:"total"`
	Pending   int `json:"pending"`
	Ready     int `json:"ready"`
	Assigned  int `json:"assigned"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Canceled  int `json:"canceled"`
	// Unschedulable is the number of Ready tasks that currently carry a
	// non-empty unschedulable reason (a subset of Ready, not an additional
	// status).
	Unschedulable int `json:"unschedulable"`
}

// jobDetailResponse is returned by GET /api/v1/jobs/{id}.
type jobDetailResponse struct {
	jobResponse
	remainingResponse

	Steps      []stepResponse     `json:"steps"`
	TaskCounts taskCountsResponse `json:"task_counts"`
	// ProgressPercent is the job's completion, 0-100, or null when it has no
	// non-canceled tasks.
	ProgressPercent *float64 `json:"progress_percent"`
	// FailureSummary aggregates the job's failed tasks by failure reason. Nil
	// when the job has no failed tasks with a recorded reason.
	FailureSummary *failureSummaryResponse `json:"failure_summary,omitempty"`
	// EffectiveRetry is the resolved retry policy the job runs under, after
	// job -> queue -> farm -> server-default inheritance. Omitted only when
	// the queue or farm lookup fails.
	EffectiveRetry *effectiveRetryResponse `json:"effective_retry,omitempty"`
	// ExcludedWorkers are the workers this job has excluded after their
	// repeated failures, always present. An entry whose ExcludedUntil has
	// passed is probing.
	ExcludedWorkers []excludedWorkerResponse `json:"excluded_workers"`
}

// effectiveRetryResponse is the resolved (non-nullable) retry policy included
// in job detail. FailureLimit 0 means the auto-park failure limit is off.
type effectiveRetryResponse struct {
	MaxAttempts       int `json:"max_attempts"`
	RetryDelaySeconds int `json:"retry_delay_seconds"`
	FailureLimit      int `json:"failure_limit"`

	// WorkerFailureLimit is how many failures one worker may cause on the job
	// before it is excluded from it; 0 means exclusion is off.
	WorkerFailureLimit           int `json:"worker_failure_limit"`
	WorkerFailureCooldownSeconds int `json:"worker_failure_cooldown_seconds"`
}

// failureSummaryResponse is the JSON representation of [store.FailureSummary],
// included in job detail when the job has failed tasks with recorded reasons.
type failureSummaryResponse struct {
	FailedCount     int    `json:"failed_count"`
	DominantReason  string `json:"dominant_reason,omitempty"`
	DistinctReasons int    `json:"distinct_reasons"`
}

// jobListItemResponse is a single entry in the job list. It carries the base
// job fields plus the aggregate task counts used to render progress without a
// per-row detail fetch. The remaining-work fields are present only when the
// request asked for them with include=timing; nil omits all three keys.
type jobListItemResponse struct {
	jobResponse
	*remainingResponse

	TaskCounts taskCountsResponse `json:"task_counts"`
	// ProgressPercent is as on [jobDetailResponse].
	ProgressPercent *float64 `json:"progress_percent"`
}

// remainingResponse is a job's remaining work, as on [eta.Remaining]. The
// seconds are null, and the basis omitted, when nothing is known or the timing
// read failed.
type remainingResponse struct {
	RemainingSeconds *int64    `json:"remaining_seconds"`
	RemainingBasis   eta.Basis `json:"remaining_basis,omitempty"`
	AsOf             time.Time `json:"as_of"`
}

// remainingFor computes a job's remaining work. A terminal job needs only its
// status (0, finished); any other job is read from timings, and one absent
// from them (or a nil map, after a failed read) reports nothing known.
func remainingFor(timings map[string]store.JobTiming, j store.Job, now time.Time) remainingResponse {
	out := remainingResponse{AsOf: now}
	if j.Status.IsTerminal() {
		zero := int64(0)
		out.RemainingSeconds, out.RemainingBasis = &zero, eta.BasisFinished
		return out
	}
	if t, ok := timings[j.ID]; ok {
		r := eta.Job(t, now)
		out.RemainingSeconds, out.RemainingBasis = r.Seconds, r.Basis
	}
	return out
}

// jobTimings reads the remaining-time inputs of jobIDs in one query. A failure
// is logged and degrades every job to nothing known.
func (h *jobHandler) jobTimings(ctx context.Context, jobIDs []string) map[string]store.JobTiming {
	if len(jobIDs) == 0 {
		return nil
	}
	m, err := h.store.JobTimings(ctx, jobIDs)
	if err != nil {
		h.logger.WarnContext(ctx, "jobs: timing read failed", slog.Any("error", err))
		return nil
	}
	return m
}

// nonTerminalIDs returns the IDs of the jobs whose remaining time must be
// read; a terminal job's figure needs only its status.
func nonTerminalIDs(jobs ...store.Job) []string {
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if !j.Status.IsTerminal() {
			ids = append(ids, j.ID)
		}
	}
	return ids
}

// jobListResponse is the paginated result returned by GET /api/v1/jobs.
type jobListResponse struct {
	Items  []jobListItemResponse `json:"items"`
	Total  int                   `json:"total"`
	Limit  int                   `json:"limit"`
	Offset int                   `json:"offset"`
}

// patchJobRequest is the body accepted by PATCH /api/v1/jobs/{id}.
// Fields are optional; only non-zero/non-nil fields are applied.
type patchJobRequest struct {
	// The retry-policy and worker-failure overrides; nil means inherit.
	retryOverridesJSON

	// Priority sets the job priority when non-nil. Values ≤ 0 are ignored.
	Priority *int `json:"priority,omitempty"`
	// QueueID moves the job to a different queue when non-empty.
	QueueID string `json:"queue_id,omitempty"`
	// Action must be "pause" or "resume" when non-empty.
	Action string `json:"action,omitempty"`
	// EstimatedSeconds sets the run-time estimate; null clears it, omitting the
	// key leaves it unchanged.
	EstimatedSeconds optionalInt `json:"estimated_seconds,omitzero"`
}

// ── Handler constructors ──────────────────────────────────────────────────────

// newJobHandler returns a jobHandler wired to the given store, submitter,
// scheduler, and optional notifier. validateOwner controls whether a submit-as
// owner override is checked against known users (config.AuthConfig.ValidateJobOwner).
// exprDeadline is the configured wall-clock allowance for one submission's
// expression evaluation; zero disables the backstop.
func newJobHandler(
	st store.Store,
	sub JobSubmitter,
	sched jobCanceler,
	notifier ws.Notifier,
	logger *slog.Logger,
	retryDefaults scheduler.RetryPolicy,
	validateOwner bool,
	exprDeadline time.Duration,
) *jobHandler {
	return &jobHandler{
		store:         st,
		submitter:     sub,
		sched:         sched,
		notifier:      notifier,
		logger:        logger,
		retryDefaults: retryDefaults,
		ownerLookup:   newOwnerLookup(st, validateOwner),
		exprDeadline:  exprDeadline,
	}
}

// ── POST /api/v1/jobs ─────────────────────────────────────────────────────────

// submitJob accepts a raw OpenJD template (YAML or JSON) and creates the job.
//
// The Content-Type header determines the template format:
//   - application/yaml, application/x-yaml, text/yaml → YAML
//   - anything else (or absent) → JSON
//
// Query parameters: farm_id (required), queue_id (required), owner,
// submitter, priority (integer ≥ 1; defaults to the queue's priority, else 50), project, max_attempts,
// retry_delay_seconds, failure_limit (all optional per-job retry-policy
// overrides; omitted means inherit queue -> farm -> server default, a
// malformed or out-of-range value is a 400), estimated_seconds (optional
// integer 1..2147483647, the job's estimated total task run time), paused
// (optional boolean; true creates the job paused, so nothing runs until it is
// resumed), label (repeatable; each names a label the job carries, matched
// ignoring case, and an unknown one is a 400 that creates nothing).
// Job-parameter values are supplied as param.<Name>=<value> query parameters
// (e.g. ?param.FrameStart=1&param.Quality=high).
func (h *jobHandler) submitJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	farmID := r.URL.Query().Get("farm_id")
	queueID := r.URL.Query().Get("queue_id")
	if farmID == "" || queueID == "" {
		writeProblem(w, r, http.StatusBadRequest, "missing required query parameters: farm_id, queue_id")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20)) // 4 MiB cap
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "failed to read request body")
		return
	}

	format, storeFormat := detectFormat(r.Header.Get("Content-Type"))

	priority := queryPriority(r.URL.Query())

	ov, problem := parseSubmitOverrides(r.URL.Query())
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	note, problem := normalizeJobNote(r.URL.Query().Get("note"))
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	params, numbers, status, problem := submitParameters(r.URL.Query())
	if problem != "" {
		writeProblem(w, r, status, problem)
		return
	}

	owner, submitter, identityProblem, identityStatus := bindSubmitIdentity(
		ctx, h.ownerLookup, r.URL.Query().Get("owner"), r.URL.Query().Get("submitter"),
	)
	if identityStatus != 0 {
		writeProblem(w, r, identityStatus, identityProblem)
		return
	}

	opts := openjd.SubmitOptions{
		FarmID:            farmID,
		QueueID:           queueID,
		Owner:             owner,
		Submitter:         submitter,
		Priority:          priority,
		Project:           r.URL.Query().Get("project"),
		Note:              note,
		Parameters:        params,
		NumberParameters:  numbers,
		MaxAttempts:       ov.maxAttempts,
		RetryDelaySeconds: ov.retryDelaySeconds,
		FailureLimit:      ov.failureLimit,

		WorkerFailureLimit:           ov.workerFailureLimit,
		WorkerFailureCooldownSeconds: ov.workerFailureCooldown,

		EstimatedSeconds: ov.estimatedSeconds,
		DependsOn:        r.URL.Query()["depends_on"],
		Paused:           ov.paused,
		Deadline:         exprDeadlineAt(h.exprDeadline),
		Labels:           r.URL.Query()["label"],
	}

	result, err := h.submitter.Submit(ctx, string(body), storeFormat, opts)
	if err != nil {
		// The wall-clock deadline is checked before the validation branch and
		// answers 503: 422 says the template is wrong, while a deadline means
		// the server gave up on a template that may be valid.
		if writeExprDeadlineProblem(w, r, h.logger, err,
			"jobs: submit exceeded its expression deadline", exprDeadlineProblemDetail, h.exprDeadline,
			slog.String("farm_id", farmID), slog.String("queue_id", queueID)) {
			return
		}
		if writeLabelProblem(w, r, err, jobLabelsLimitProblem) {
			return
		}
		// Parse and validation errors are the client's; the rest are storage errors.
		if isSubmitValidationError(err) {
			writeProblem(w, r, http.StatusUnprocessableEntity, err.Error())
			return
		}
		h.logger.ErrorContext(
			ctx, "jobs: submit failed",
			slog.String("farm_id", farmID),
			slog.String("queue_id", queueID),
			slog.String("format", string(format)),
			slog.Any("error", err),
		)
		writeProblem(w, r, http.StatusInternalServerError, "failed to create job")
		return
	}

	// Wake one parked lease request per ready task so the new tasks are leased
	// without waiting out the long-poll hold. A paused job has nothing to
	// lease.
	if !ov.paused && h.sched != nil {
		h.sched.WakeQueueForTasks(result.Job.QueueID, result.Job.FarmID, readyTaskCount(result.Tasks))
	}

	respJob := refetchDependsOn(ctx, h.store, h.logger, result.Job, opts.DependsOn, "jobs")

	writeJSON(w, http.StatusCreated, toJobResponse(respJob))
}

// readyTaskCount returns how many of a submission's tasks are ready. A step
// waiting on another step, or a job waiting on another job, holds its tasks
// pending.
func readyTaskCount(tasks []store.Task) int {
	n := 0
	for _, t := range tasks {
		if t.Status == store.TaskStatusReady {
			n++
		}
	}
	return n
}

// submitOverrides are the optional per-job values of a submission's query: the
// retry and worker-failure policy overrides, the estimate and the paused flag.
type submitOverrides struct {
	maxAttempts, retryDelaySeconds, failureLimit *int
	workerFailureLimit, workerFailureCooldown    *int
	estimatedSeconds                             *int
	paused                                       bool
}

// parseSubmitOverrides reads them, returning a problem string for the first
// malformed one.
func parseSubmitOverrides(q url.Values) (ov submitOverrides, problem string) {
	if problem = parseOptionalIntsQuery(
		q,
		intQueryParam{"max_attempts", &ov.maxAttempts},
		intQueryParam{"retry_delay_seconds", &ov.retryDelaySeconds},
		intQueryParam{"failure_limit", &ov.failureLimit},
		intQueryParam{"worker_failure_limit", &ov.workerFailureLimit},
		intQueryParam{"worker_failure_cooldown_seconds", &ov.workerFailureCooldown},
	); problem != "" {
		return ov, problem
	}
	if problem = validateRetryOverrides(ov.maxAttempts, ov.retryDelaySeconds, ov.failureLimit,
		ov.workerFailureLimit, ov.workerFailureCooldown, nil); problem != "" {
		return ov, problem
	}
	if ov.estimatedSeconds, problem = parseEstimatedSecondsQuery(q); problem != "" {
		return ov, problem
	}
	ov.paused, problem = parsePausedQuery(q)
	return ov, problem
}

// parsePausedQuery reads the optional paused query parameter. Any value
// [strconv.ParseBool] accepts is allowed; anything else is a problem string for
// a 400.
func parsePausedQuery(q url.Values) (paused bool, problem string) {
	raw := q.Get("paused")
	if raw == "" {
		return false, ""
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, "paused must be true or false"
	}
	return v, ""
}

// refetchDependsOn re-fetches job by ID when requested is non-empty, so a
// submit response echoes the persisted DependsOn edges: openjd.Submitter's
// returned job never carries DependsOn (only [store.Store.GetJob] populates
// it, via a join over job_dependencies). The re-read job keeps the labels of
// job, which GetJob leaves unread. Best-effort: on failure it logs under
// component (e.g. "jobs" or "products", matching each handler's other log
// lines) and falls back to the unpopulated job rather than failing the whole
// request. Shared by submitJob and productHandler.submitProductJob.
func refetchDependsOn(
	ctx context.Context, st store.Store, logger *slog.Logger, job store.Job, requested []string, component string,
) store.Job {
	if len(requested) == 0 {
		return job
	}
	full, err := st.GetJob(ctx, job.ID)
	if err != nil {
		logger.ErrorContext(ctx, component+": refetch after submit for depends_on failed",
			slog.String("job_id", job.ID), slog.Any("error", err))
		return job
	}
	full.Labels = job.Labels
	return full
}

// ── GET /api/v1/jobs ──────────────────────────────────────────────────────────

// listJobs returns a paginated, filtered, and sorted list of jobs.
//
// Query parameters:
//   - status    — filter by [store.JobStatus]
//   - owner     — filter by owner string
//   - farm_id   — filter by farm ID
//   - queue_id  — filter by queue ID
//   - project   — filter by project label
//   - search    — case-insensitive substring over name, id, owner, project
//   - label     — repeatable; keeps the jobs carrying the named labels,
//     matched ignoring case. Blank values and repeated names are ignored; at
//     most [store.MaxLabelsPerJob] names remain. No job carries a name no
//     label has.
//   - label_match — all | any  (default: all); whether a job must carry every
//     named label or at least one
//   - sort_by   — created_at | priority | status | updated_at | name  (default: created_at)
//   - sort_dir  — asc | desc  (default: asc)
//   - limit     — page size, 1–1000  (default: 50)
//   - offset    — zero-based item offset  (default: 0)
//   - include   — "timing" adds each job's remaining_seconds, remaining_basis
//     and as_of. The read costs time proportional to the page's unfinished
//     jobs' succeeded tasks, so callers that do not show the figures omit it.
func (h *jobHandler) listJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	opts, withTiming, problem := listJobsOptions(r)
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	// Owner scoping: a principal without jobs.read.all may only see its own
	// jobs. The forced value overrides any client-supplied ?owner= rather than
	// merging with it: a scoped caller aiming the filter at another user gets
	// its own jobs.
	owner, scoped := scopeFilter(ctx)
	if scoped {
		opts.Owner = owner
	}

	// A scoped request with an empty owner means scopeFilter failed closed
	// (no principal in the context; see jobscope.go). An empty opts.Owner means
	// "unfiltered" to the store, so such a request returns an empty page
	// without querying.
	var page store.Page[store.Job]
	if scoped && owner == "" {
		page = store.Page[store.Job]{
			Items:  []store.Job{},
			Total:  0,
			Limit:  opts.Pagination.Limit,
			Offset: opts.Pagination.Offset,
		}
	} else {
		var err error
		page, err = h.store.ListJobs(ctx, opts)
		if errors.Is(err, store.ErrTooManyLabels) {
			writeProblem(w, r, http.StatusBadRequest, labelFilterLimitProblem)
			return
		}
		if err != nil {
			h.logger.ErrorContext(ctx, "jobs: list failed", slog.Any("error", err))
			writeProblem(w, r, http.StatusInternalServerError, "failed to list jobs")
			return
		}
	}

	queueNames := resolveQueueNames(ctx, h.store, page.Items)

	resp := jobListResponse{
		Items:  make([]jobListItemResponse, len(page.Items)),
		Total:  page.Total,
		Limit:  page.Limit,
		Offset: page.Offset,
	}
	// Per-job count queries, one per row as in resolveQueueNames. A count
	// failure degrades to zero counts rather than failing the list.
	counts := make([]map[store.TaskStatus]int, len(page.Items))
	var runningJobs []string
	for i, j := range page.Items {
		c, err := h.store.CountTasksByJob(ctx, j.ID)
		if err != nil {
			continue
		}
		counts[i] = c
		if c[store.TaskStatusRunning] > 0 {
			runningJobs = append(runningJobs, j.ID)
		}
	}
	running := h.runningProgressBatch(ctx, runningJobs)

	now := time.Now().UTC()
	var timings map[string]store.JobTiming
	if withTiming {
		timings = h.jobTimings(ctx, nonTerminalIDs(page.Items...))
	}

	for i, j := range page.Items {
		r := toJobResponse(j)
		r.QueueName = queueNames[j.QueueID]
		item := jobListItemResponse{jobResponse: r}
		if withTiming {
			rem := remainingFor(timings, j, now)
			item.remainingResponse = &rem
		}
		if counts[i] != nil {
			unschedulable, uErr := h.store.CountUnschedulableTasksByJob(ctx, j.ID)
			if uErr != nil {
				unschedulable = 0
			}
			item.TaskCounts = toTaskCountsResponse(counts[i], unschedulable)
			item.ProgressPercent = eta.ProgressPercent(counts[i], running[j.ID])
		}
		resp.Items[i] = item
	}

	writeJSON(w, http.StatusOK, resp)
}

// listJobsOptions reads a job list's filter, sort and page parameters, and
// whether include asks for timing. problem is the 400 detail for a parameter
// that is not valid, or empty.
func listJobsOptions(r *http.Request) (opts store.ListJobsOptions, withTiming bool, problem string) {
	withTiming, problem = parseInclude(r)
	if problem != "" {
		return store.ListJobsOptions{}, false, problem
	}
	q := r.URL.Query()
	labelMatch, ok := parseLabelMatch(q.Get("label_match"))
	if !ok {
		return store.ListJobsOptions{}, false, labelMatchProblem
	}
	pg := store.Pagination{
		Limit:  parseIntQuery(q.Get("limit"), store.DefaultLimit),
		Offset: parseIntQuery(q.Get("offset"), 0),
	}
	pg.Validate() //nolint:errcheck // Validate only clamps; never errors

	return store.ListJobsOptions{
		FarmID:     q.Get("farm_id"),
		QueueID:    q.Get("queue_id"),
		Status:     store.JobStatus(q.Get("status")),
		Owner:      q.Get("owner"),
		Project:    q.Get("project"),
		Search:     q.Get("search"),
		Labels:     q["label"],
		LabelMatch: labelMatch,
		SortBy:     toJobSortField(q.Get("sort_by")),
		SortDir:    toSortDir(q.Get("sort_dir")),
		Pagination: pg,
	}, withTiming, ""
}

// labelFilterLimitProblem is the 400 detail for a job list naming more label
// filters than a job can carry.
var labelFilterLimitProblem = fmt.Sprintf("at most %d label filters are allowed", store.MaxLabelsPerJob)

// labelMatchProblem is the 400 detail for a job list whose label_match is
// neither "all" nor "any".
const labelMatchProblem = `label_match must be "all" or "any"`

// parseLabelMatch reads a job list's label_match parameter: "all" or "any",
// or empty for the default. ok is false for any other value.
func parseLabelMatch(v string) (match store.LabelMatch, ok bool) {
	switch m := store.LabelMatch(v); m {
	case "", store.LabelMatchAll:
		return store.LabelMatchAll, true
	case store.LabelMatchAny:
		return m, true
	}
	return "", false
}

// runningProgressBatch sums each listed job's running tasks' progress in one query.
// A failure degrades every job to zero running progress (absent from the map)
// rather than failing the list. No jobs skips the query.
func (h *jobHandler) runningProgressBatch(ctx context.Context, jobIDs []string) map[string]float64 {
	if len(jobIDs) == 0 {
		return nil
	}
	m, err := h.store.RunningProgressByJobs(ctx, jobIDs)
	if err != nil {
		h.logger.WarnContext(ctx, "jobs: running progress failed", slog.Any("error", err))
		return nil
	}
	return m
}

// runningProgress is the sum of one job's running tasks' progress. A job with
// no running task sums to zero, so the query is skipped.
func (h *jobHandler) runningProgress(ctx context.Context, jobID string, counts map[store.TaskStatus]int) (float64, error) {
	if counts[store.TaskStatusRunning] == 0 {
		return 0, nil
	}
	return h.store.RunningProgressByJob(ctx, jobID)
}

// addStepProgress fills each step's task_counts and progress_percent. A store
// failure on either lookup leaves the steps without the two fields rather than
// failing the detail. jobCounts are the job's own task counts: with no task
// running, every step's running progress is zero and its query is skipped.
func (h *jobHandler) addStepProgress(ctx context.Context, jobID string, jobCounts map[store.TaskStatus]int, steps []stepResponse) {
	counts, err := h.store.CountTasksByJobSteps(ctx, jobID)
	if err != nil {
		h.logger.WarnContext(ctx, "jobs: step task counts failed", slog.String("id", jobID), slog.Any("error", err))
		return
	}
	var running map[string]float64
	if jobCounts[store.TaskStatusRunning] > 0 {
		running, err = h.store.RunningProgressByJobSteps(ctx, jobID)
		if err != nil {
			h.logger.WarnContext(ctx, "jobs: step running progress failed", slog.String("id", jobID), slog.Any("error", err))
			return
		}
	}
	for i := range steps {
		c := counts[steps[i].ID]
		tc := toTaskCountsResponse(c, 0)
		steps[i].TaskCounts = &stepTaskCountsResponse{
			Total: tc.Total, Pending: tc.Pending, Ready: tc.Ready, Assigned: tc.Assigned,
			Running: tc.Running, Succeeded: tc.Succeeded, Failed: tc.Failed, Canceled: tc.Canceled,
		}
		pct := eta.ProgressPercent(c, running[steps[i].ID])
		steps[i].ProgressPercent = &pct
	}
}

// ── GET /api/v1/jobs/{id} ─────────────────────────────────────────────────────

// getJob returns the job with its steps and aggregate task counts by status.
func (h *jobHandler) getJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	job, ok := h.getJobWithLabels(w, r, id)
	if !ok {
		return
	}

	steps, err := h.store.ListSteps(ctx, id)
	if err != nil {
		h.logger.ErrorContext(ctx, "jobs: list steps failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job steps")
		return
	}

	taskCounts, err := h.store.CountTasksByJob(ctx, id)
	if err != nil {
		h.logger.ErrorContext(ctx, "jobs: count tasks failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve task counts")
		return
	}

	unschedulableCount, err := h.store.CountUnschedulableTasksByJob(ctx, id)
	if err != nil {
		h.logger.ErrorContext(ctx, "jobs: count unschedulable tasks failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve task counts")
		return
	}

	// A running-progress failure degrades to zero rather than failing the
	// detail, as in the list.
	runningProgress, err := h.runningProgress(ctx, id, taskCounts)
	if err != nil {
		h.logger.WarnContext(ctx, "jobs: running progress failed", slog.String("id", id), slog.Any("error", err))
		runningProgress = 0
	}

	stepResps := make([]stepResponse, len(steps))
	for i, s := range steps {
		stepResps[i] = toStepResponse(s)
	}
	h.addStepProgress(ctx, id, taskCounts, stepResps)

	jr := toJobResponse(job)
	queue, queueErr := h.store.GetQueue(ctx, job.QueueID)
	if queueErr == nil {
		jr.QueueName = queue.Name
	}

	resp := jobDetailResponse{
		jobResponse: jr,
		Steps:       stepResps,
		TaskCounts:  toTaskCountsResponse(taskCounts, unschedulableCount),

		ProgressPercent: eta.ProgressPercent(taskCounts, runningProgress),
	}
	resp.ExcludedWorkers = h.excludedWorkers(ctx, id)
	now := time.Now().UTC()
	resp.remainingResponse = remainingFor(h.jobTimings(ctx, nonTerminalIDs(job)), job, now)

	// Resolved retry policy (job -> queue -> farm -> server default). Best
	// effort like QueueName: omitted if the queue or farm lookup fails.
	if farm, err := h.store.GetFarm(ctx, job.FarmID); err == nil && queueErr == nil {
		policy := scheduler.ResolveRetryPolicy(job, queue, farm, h.retryDefaults)
		resp.EffectiveRetry = &effectiveRetryResponse{
			MaxAttempts:       policy.MaxAttempts,
			RetryDelaySeconds: int(policy.RetryDelay / time.Second),
			FailureLimit:      policy.FailureLimit,

			WorkerFailureLimit:           policy.WorkerFailureLimit,
			WorkerFailureCooldownSeconds: int(policy.WorkerFailureCooldown / time.Second),
		}
	}

	// Queried only when the job has failed tasks; this endpoint is refetched
	// on every WebSocket-driven invalidation and most jobs have none.
	if taskCounts[store.TaskStatusFailed] > 0 {
		if summary, err := h.store.FailureReasonSummary(ctx, id); err == nil && summary.FailedCount > 0 {
			resp.FailureSummary = &failureSummaryResponse{
				FailedCount:     summary.FailedCount,
				DominantReason:  summary.DominantReason,
				DistinctReasons: summary.DistinctReasons,
			}
		} else if err != nil {
			h.logger.WarnContext(ctx, "jobs: failure reason summary failed", slog.String("id", id), slog.Any("error", err))
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// getJobWithLabels reads job id and the labels it carries, which GetJob
// leaves unread because it is on the scheduler's lease path. When either read
// fails it writes the error response and reports false.
func (h *jobHandler) getJobWithLabels(w http.ResponseWriter, r *http.Request, id string) (store.Job, bool) {
	ctx := r.Context()
	job, err := h.store.GetJob(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "job not found")
			return store.Job{}, false
		}
		h.logger.ErrorContext(ctx, "jobs: get failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job")
		return store.Job{}, false
	}
	job, err = withJobLabels(ctx, h.store, job)
	if err != nil {
		h.logger.ErrorContext(ctx, "jobs: list labels failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job labels")
		return store.Job{}, false
	}
	return job, true
}

// ── PATCH /api/v1/jobs/{id} ───────────────────────────────────────────────────

// patchJob supports priority changes, queue moves, estimate and retry-override
// edits, and pause/resume. A change to the estimate is announced over the
// job notifier.
// The request body is a JSON object; only present fields are applied.
func (h *jobHandler) patchJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	var req patchJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, bodyDecodeProblem(err))
		return
	}

	job, err := h.store.GetJob(ctx, id)
	if err != nil {
		handleStoreError(w, r, err, h.logger, "jobs: patch get failed", id)
		return
	}

	if job.Status.IsTerminal() {
		writeProblem(w, r, http.StatusConflict, "job is in a terminal state and cannot be modified")
		return
	}

	prevEstimate := cloneIntPtr(job.EstimatedSeconds)

	if req.Priority != nil && *req.Priority > 0 {
		job.Priority = *req.Priority
	}

	if req.QueueID != "" {
		if !h.validateQueueMove(w, r, req.QueueID) {
			return
		}
		job.QueueID = req.QueueID
	}

	if !applyRetryOverridePatch(w, r, &req, &job) {
		return
	}

	newStatus, ok := h.resolveAction(w, r, job.Status, req.Action)
	if !ok {
		return
	}

	updated, err := h.store.UpdateJob(ctx, job)
	if err != nil {
		handleStoreError(w, r, err, h.logger, "jobs: patch update failed", id)
		return
	}

	if newStatus != "" {
		updated, err = h.applyStatusChange(w, r, id, req.Action, newStatus, updated)
		if err != nil {
			return
		}
	}

	if !equalIntPtr(prevEstimate, updated.EstimatedSeconds) {
		h.announceJob(r.Context(), updated.ID, ws.JobChangeEstimate)
	}

	writeJSON(w, http.StatusOK, jobResponseAfterWrite(ctx, h.store, h.logger, updated))
}

// announceJob announces the committed row of job jobID with
// [scheduler.AnnounceJob]. change is [ws.JobChangeEstimate],
// [ws.JobChangeNote] or [ws.JobChangeLabels] for an event sent because the
// estimate, note or labels changed, and empty for a status change. Either way
// the event's status and stamp come from that one committed row, so a status
// the scheduler committed after the handler's write travels with the stamp
// that covers it.
func (h *jobHandler) announceJob(ctx context.Context, jobID, change string) {
	if h.notifier == nil {
		return
	}
	scheduler.AnnounceJob(ctx, h.store, h.notifier, h.logger, jobID, change)
}

// ── PUT /api/v1/jobs/{id}/note ────────────────────────────────────────────────

// putJobNoteRequest is the body accepted by PUT /api/v1/jobs/{id}/note. Note
// is a pointer so that a body without it is refused instead of clearing the
// note.
type putJobNoteRequest struct {
	Note *string `json:"note"`
}

// putJobNote replaces a job's note in any job status, writing nothing else,
// and announces the change over the job notifier. An empty note clears it.
func (h *jobHandler) putJobNote(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	var req putJobNoteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, bodyDecodeProblem(err))
		return
	}
	if req.Note == nil {
		writeProblem(w, r, http.StatusBadRequest, "missing required field: note")
		return
	}
	note, problem := normalizeJobNote(*req.Note)
	if problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return
	}

	updated, err := h.store.SetJobNote(ctx, id, note)
	if err != nil {
		handleStoreError(w, r, err, h.logger, "jobs: set note failed", id)
		return
	}
	h.announceJob(r.Context(), updated.ID, ws.JobChangeNote)
	writeJSON(w, http.StatusOK, jobResponseAfterWrite(ctx, h.store, h.logger, updated))
}

// ── PUT /api/v1/jobs/{id}/labels ──────────────────────────────────────────────

// putJobLabels replaces the labels a job carries in any job status, product
// defaults included, and announces the change over the job notifier. An empty
// list clears them.
func (h *jobHandler) putJobLabels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	names, ok := decodeSetLabels(w, r)
	if !ok {
		return
	}

	updated, err := h.store.SetJobLabels(ctx, id, names)
	if err != nil {
		if writeLabelProblem(w, r, err, jobLabelsLimitProblem) {
			return
		}
		handleStoreError(w, r, err, h.logger, "jobs: set labels failed", id)
		return
	}
	h.announceJob(ctx, updated.ID, ws.JobChangeLabels)
	writeJSON(w, http.StatusOK, toJobResponse(updated))
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// validateQueueMove checks that queueID exists and writes an error response if
// it does not. It returns true when the queue is valid.
func (h *jobHandler) validateQueueMove(w http.ResponseWriter, r *http.Request, queueID string) bool {
	_, err := h.store.GetQueue(r.Context(), queueID)
	if err == nil {
		return true
	}
	if errors.Is(err, store.ErrNotFound) {
		writeProblem(w, r, http.StatusBadRequest, "target queue_id does not exist")
		return false
	}
	h.logger.ErrorContext(
		r.Context(), "jobs: patch get queue failed",
		slog.String("queue_id", queueID),
		slog.Any("error", err),
	)
	writeProblem(w, r, http.StatusInternalServerError, "failed to validate queue")
	return false
}

// applyRetryOverridePatch validates the PATCH request's optional retry
// override fields and applies the present ones to job. On an out-of-range
// value it writes the 400 response and reports false.
func applyRetryOverridePatch(w http.ResponseWriter, r *http.Request, req *patchJobRequest, job *store.Job) bool {
	if problem := req.validate(nil); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return false
	}
	if req.MaxAttempts != nil {
		job.MaxAttempts = req.MaxAttempts
	}
	if req.RetryDelaySeconds != nil {
		job.RetryDelaySeconds = req.RetryDelaySeconds
	}
	if req.FailureLimit != nil {
		job.FailureLimit = req.FailureLimit
	}
	if req.WorkerFailureLimit != nil {
		job.WorkerFailureLimit = req.WorkerFailureLimit
	}
	if req.WorkerFailureCooldownSeconds != nil {
		job.WorkerFailureCooldownSeconds = req.WorkerFailureCooldownSeconds
	}
	if !req.EstimatedSeconds.Set {
		return true
	}
	if problem := validateEstimatedSeconds(req.EstimatedSeconds.Value); problem != "" {
		writeProblem(w, r, http.StatusBadRequest, problem)
		return false
	}
	job.EstimatedSeconds = req.EstimatedSeconds.Value
	return true
}

// resolveAction maps a pause/resume action string to the target [store.JobStatus].
// It writes an error response and returns ("", false) when the action or current
// status is invalid. An empty action is valid and returns ("", true).
func (*jobHandler) resolveAction(
	w http.ResponseWriter,
	r *http.Request,
	current store.JobStatus,
	action string,
) (store.JobStatus, bool) {
	switch action {
	case "pause":
		if current != store.JobStatusRunning && current != store.JobStatusPending && current != store.JobStatusBlocked {
			writeProblem(w, r, http.StatusConflict, "job cannot be paused in its current state")
			return "", false
		}
		return store.JobStatusPaused, true
	case "resume":
		if current != store.JobStatusPaused {
			writeProblem(w, r, http.StatusConflict, "only paused jobs can be resumed")
			return "", false
		}
		return store.JobStatusPending, true
	case "":
		return "", true
	default:
		writeProblem(w, r, http.StatusBadRequest, `action must be "pause" or "resume"`)
		return "", false
	}
}

// applyStatusChange persists a status transition and returns the updated job.
// It writes an error response and returns a non-nil error when persistence fails.
// A resume goes through [store.JobStore.ResumeJob] so an auto-parked job also
// has its park reason cleared and failure counter reset (re-arming the failure
// limit); a pause goes through [store.JobStore.PauseJob], which is guarded in
// the write, so a job that completed, failed or was canceled after the
// handler's status read answers 409 instead of being overwritten.
func (h *jobHandler) applyStatusChange(
	w http.ResponseWriter,
	r *http.Request,
	id, action string,
	newStatus store.JobStatus,
	job store.Job,
) (store.Job, error) {
	var err error
	switch action {
	case "resume":
		err = h.store.ResumeJob(r.Context(), id, time.Now().UTC())
	case "pause":
		err = h.store.PauseJob(r.Context(), id, time.Now().UTC())
	}
	switch {
	case errors.Is(err, store.ErrConflict):
		// The job left pending/running/blocked between the handler's read and the
		// guarded write.
		writeProblem(w, r, http.StatusConflict, "job cannot be paused in its current state")
		return job, err
	case errors.Is(err, store.ErrNotFound):
		writeProblem(w, r, http.StatusNotFound, "job not found")
		return job, err
	case err != nil:
		h.logger.ErrorContext(
			r.Context(), "jobs: patch status update failed",
			slog.String("id", id),
			slog.String("status", string(newStatus)),
			slog.Any("error", err),
		)
		writeProblem(w, r, http.StatusInternalServerError, "failed to update job status")
		return job, err
	}
	if action == "resume" {
		// Announced before the reconcile, which announces any release or
		// cancel of its own after it.
		h.announceJob(r.Context(), id, "")
		return h.resumedJob(r.Context(), job), nil
	}
	job.Status = newStatus
	h.announceJob(r.Context(), id, "")
	return job, nil
}

// resumedJob reconciles a just-resumed job and returns it as stored. A job
// still holding its cross-job dependencies resumes to blocked, and its
// upstreams may have completed (it is released) or failed (it is canceled)
// while it was paused; reconciling here decides it at once instead of at the
// sweep's next pass. ReconcileBlockedJob leaves any job that is not blocked
// alone, and a failure is logged and left to that sweep. A job that ends up
// pending wakes its queue's parked workers, as a submission does. If the job
// cannot be re-read, the response reports the status ResumeJob wrote, with the
// other fields as the handler last read them. With no scheduler wired, the
// reconcile and the wake are skipped.
func (h *jobHandler) resumedJob(ctx context.Context, job store.Job) store.Job {
	if h.sched != nil {
		if err := h.sched.ReconcileBlockedJob(ctx, job.ID); err != nil {
			h.logger.ErrorContext(ctx, "jobs: reconcile after resume failed", slog.String("id", job.ID), slog.Any("error", err))
		}
	}
	got, err := h.store.GetJob(ctx, job.ID)
	if err != nil {
		h.logger.ErrorContext(ctx, "jobs: re-read after resume failed", slog.String("id", job.ID), slog.Any("error", err))
		job.Status = job.ResumeStatus()
		return job
	}
	if got.Status == store.JobStatusPending && h.sched != nil {
		h.sched.WakeQueue(got.QueueID)
	}
	return got
}

// handleStoreError writes the appropriate HTTP error for a store lookup failure.
// It logs unexpected errors. id is included in log output for diagnostics.
func handleStoreError(w http.ResponseWriter, r *http.Request, err error, logger *slog.Logger, msg, id string) {
	if errors.Is(err, store.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "job not found")
		return
	}
	logger.ErrorContext(r.Context(), msg, slog.String("id", id), slog.Any("error", err))
	writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job")
}

// ── POST /api/v1/jobs/{id}/cancel ────────────────────────────────────────────

// cancelJob cancels the job and propagates the cancellation to any assigned
// workers via the scheduler.
func (h *jobHandler) cancelJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	job, err := h.store.GetJob(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "job not found")
			return
		}
		h.logger.ErrorContext(ctx, "jobs: cancel get failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job")
		return
	}

	// Fast-path: already canceled → idempotent 204; completed/failed → 409.
	// The store's cancel applies the same guard to the job row inside its
	// transaction, so a concurrent transition that races past here is still
	// safe.
	switch job.Status {
	case store.JobStatusCanceled:
		w.WriteHeader(http.StatusNoContent)
		return
	case store.JobStatusCompleted, store.JobStatusFailed:
		writeProblem(w, r, http.StatusConflict, "job has already completed and cannot be canceled")
		return
	}

	if h.sched == nil {
		writeSchedulerUnavailable(w, r)
		return
	}
	// CancelJob cancels the tasks, finalizes the steps and cancels the job row
	// in one store transaction, then sends the workers their cancel signals.
	if err = h.sched.CancelJob(ctx, id); err != nil {
		h.logger.ErrorContext(ctx, "jobs: cancel scheduler failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to cancel job tasks")
		return
	}

	// CancelJobStatus confirms the cancel: its conditional UPDATE (WHERE status
	// NOT IN terminal states) reports a conflict for a job that a concurrent
	// scheduler transition completed or failed between the GetJob check above
	// and the cancel.
	if err = h.store.CancelJobStatus(ctx, id); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Job reached a terminal state (completed/failed) concurrently.
			// Any task still open was canceled above; treat as a conflict.
			writeProblem(w, r, http.StatusConflict, "job completed before cancellation could be applied")
			return
		}
		h.logger.ErrorContext(ctx, "jobs: cancel status update failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to update job status")
		return
	}

	// A canceled upstream can never satisfy jobs blocked on it, so cancel them
	// immediately rather than waiting for the periodic sweep, as deleteJob does.
	if err := h.sched.ReconcileDependents(ctx, id); err != nil {
		h.logger.ErrorContext(ctx, "jobs: reconcile dependents after cancel failed",
			slog.String("job_id", id), slog.Any("error", err))
	}

	w.WriteHeader(http.StatusNoContent)
}

// ── POST /api/v1/jobs/{id}/retry ──────────────────────────────────────────────

// retryJobResponse is returned by POST /api/v1/jobs/{id}/retry.
type retryJobResponse struct {
	JobID   string `json:"job_id"`
	Retried int    `json:"retried"`
}

// retryJob revives every failed/canceled task of the job (and the job/step
// status) so the scheduler re-runs them. It is idempotent: a job with no
// eligible tasks returns 200 with retried=0.
func (h *jobHandler) retryJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	if _, err := h.store.GetJob(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "job not found")
			return
		}
		h.logger.ErrorContext(ctx, "jobs: retry get failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job")
		return
	}

	if h.sched == nil {
		writeSchedulerUnavailable(w, r)
		return
	}
	n, err := h.sched.RetryJob(ctx, id)
	if err != nil {
		h.logger.ErrorContext(ctx, "jobs: retry failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retry job tasks")
		return
	}

	writeJSON(w, http.StatusOK, retryJobResponse{JobID: id, Retried: n})
}

// ── DELETE /api/v1/jobs/{id} ──────────────────────────────────────────────────

// deleteJob hard-deletes a job and all of its data. If the job is still active
// (not in a terminal state) its tasks are canceled first via the scheduler so
// assigned workers stop work, as cancelJob does. The delete itself is
// always permitted regardless of job state.
func (h *jobHandler) deleteJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")

	job, err := h.store.GetJob(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "job not found")
			return
		}
		h.logger.ErrorContext(ctx, "jobs: delete get failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to retrieve job")
		return
	}

	// Active job → cancel its tasks immediately so workers stop. Terminal jobs
	// have nothing in flight, so the cancel is skipped.
	if !job.Status.IsTerminal() {
		if h.sched == nil {
			writeSchedulerUnavailable(w, r)
			return
		}
		if err := h.sched.CancelJob(ctx, id); err != nil {
			h.logger.ErrorContext(ctx, "jobs: delete cancel failed", slog.String("id", id), slog.Any("error", err))
			writeProblem(w, r, http.StatusInternalServerError, "failed to cancel job tasks")
			return
		}
	}

	if err := h.store.DeleteJob(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProblem(w, r, http.StatusNotFound, "job not found")
			return
		}
		h.logger.ErrorContext(ctx, "jobs: delete failed", slog.String("id", id), slog.Any("error", err))
		writeProblem(w, r, http.StatusInternalServerError, "failed to delete job")
		return
	}

	if h.notifier != nil {
		h.notifier.NotifyJob(ws.JobEvent{
			JobID: job.ID,
			Name:  job.Name,
			// Owner must be set here: the row is already gone, so the hub's
			// ownerCache fallback (GetJob on a deleted row) cannot resolve it
			// and would drop this event for every owner-scoped subscriber,
			// including the job's owner. Other NotifyJob callers
			// (internal/scheduler) fire while the row still exists.
			Owner:     job.Owner,
			QueueID:   job.QueueID,
			Status:    ws.JobStatusRemoved,
			UpdatedAt: time.Now().UTC(),
		})
	}

	// A deleted upstream can never satisfy jobs blocked on it, so cancel them
	// immediately rather than waiting for the periodic sweep.
	if h.sched != nil {
		if err := h.sched.ReconcileDependents(ctx, id); err != nil {
			h.logger.ErrorContext(ctx, "jobs: reconcile dependents after delete failed",
				slog.String("job_id", id), slog.Any("error", err))
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// ── Conversion helpers ────────────────────────────────────────────────────────

// resolveQueueNames builds a map of queue ID → queue name for the unique queue
// IDs present in jobs. Missing or erroring queues are omitted so a
// deleted queue does not break the job list response.
func resolveQueueNames(ctx context.Context, s store.Store, jobs []store.Job) map[string]string {
	seen := make(map[string]struct{}, len(jobs))
	for _, j := range jobs {
		seen[j.QueueID] = struct{}{}
	}
	names := make(map[string]string, len(seen))
	for id := range seen {
		if q, err := s.GetQueue(ctx, id); err == nil {
			names[id] = q.Name
		}
	}
	return names
}

// toJobResponse converts a [store.Job] into the API wire type.
func toJobResponse(j store.Job) jobResponse {
	return jobResponse{
		ID:             j.ID,
		FarmID:         j.FarmID,
		QueueID:        j.QueueID,
		Name:           j.Name,
		Owner:          j.Owner,
		Submitter:      j.Submitter,
		Priority:       j.Priority,
		Status:         string(j.Status),
		DependsOn:      j.DependsOn,
		Project:        j.Project,
		Note:           j.Note,
		TemplateFormat: string(j.TemplateFormat),
		CreatedAt:      j.CreatedAt,
		UpdatedAt:      j.UpdatedAt,
		StartedAt:      j.StartedAt,
		CompletedAt:    j.CompletedAt,

		FailedAttempts:               j.FailedAttempts,
		PeakMemoryBytes:              j.PeakMemoryBytes,
		PeakMemoryTaskID:             j.PeakMemoryTaskID,
		ParkReason:                   j.ParkReason,
		MaxAttempts:                  j.MaxAttempts,
		RetryDelaySeconds:            j.RetryDelaySeconds,
		FailureLimit:                 j.FailureLimit,
		WorkerFailureLimit:           j.WorkerFailureLimit,
		WorkerFailureCooldownSeconds: j.WorkerFailureCooldownSeconds,
		EstimatedSeconds:             j.EstimatedSeconds,
		ProductName:                  j.ProductName,
		ProductVersion:               j.ProductVersion,
		Labels:                       toLabelResponses(j.Labels),
	}
}

// toStepResponse converts a [store.Step] into the API wire type.
func toStepResponse(s store.Step) stepResponse {
	return stepResponse{
		ID:        s.ID,
		Name:      s.Name,
		StepOrder: s.StepOrder,
		Status:    string(s.Status),
		DependsOn: s.DependsOn,
		CreatedAt: s.CreatedAt,
		UpdatedAt: s.UpdatedAt,
	}
}

// toTaskCountsResponse builds a [taskCountsResponse] from a status→count map
// plus the separately-queried unschedulable count.
func toTaskCountsResponse(counts map[store.TaskStatus]int, unschedulable int) taskCountsResponse {
	tc := taskCountsResponse{Unschedulable: unschedulable}
	for status, n := range counts {
		tc.Total += n
		switch status {
		case store.TaskStatusPending:
			tc.Pending = n
		case store.TaskStatusReady:
			tc.Ready = n
		case store.TaskStatusAssigned:
			tc.Assigned = n
		case store.TaskStatusRunning:
			tc.Running = n
		case store.TaskStatusSucceeded:
			tc.Succeeded = n
		case store.TaskStatusFailed:
			tc.Failed = n
		case store.TaskStatusCanceled:
			tc.Canceled = n
		}
	}
	return tc
}

// ── Format detection ──────────────────────────────────────────────────────────

// templateFormat is the wire-format label used in log messages.
type templateFormat string

const (
	templateFormatYAML templateFormat = "yaml"
	templateFormatJSON templateFormat = "json"
)

// detectFormat returns the template format implied by a Content-Type header
// value and the corresponding [store.TemplateFormat].
// YAML types: application/yaml, application/x-yaml, text/yaml, text/x-yaml.
// Everything else is treated as JSON.
func detectFormat(contentType string) (templateFormat, store.TemplateFormat) {
	ct := strings.ToLower(contentType)
	// Strip parameters (e.g. "; charset=utf-8").
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch ct {
	case "application/yaml", "application/x-yaml", "text/yaml", "text/x-yaml":
		return templateFormatYAML, store.TemplateFormatYAML
	default:
		return templateFormatJSON, store.TemplateFormatJSON
	}
}

// ── Sort / pagination helpers ─────────────────────────────────────────────────

// toJobSortField maps a query-parameter string to a [store.JobSortField].
// Unknown values fall back to the default sort field.
func toJobSortField(s string) store.JobSortField {
	switch s {
	case "priority":
		return store.JobSortByPriority
	case "status":
		return store.JobSortByStatus
	case "updated_at":
		return store.JobSortByUpdatedAt
	case "name":
		return store.JobSortByName
	default:
		return store.JobSortByCreatedAt
	}
}

// toSortDir maps a query-parameter string to a [store.SortDir].
// "desc" → descending; anything else → ascending.
func toSortDir(s string) store.SortDir {
	if strings.EqualFold(s, "desc") {
		return store.SortDesc
	}
	return store.SortAsc
}

// parseIntQuery parses a string as an integer, returning fallback on failure.
func parseIntQuery(s string, fallback int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return fallback
}

// ── Validation helpers ────────────────────────────────────────────────────────

// isSubmitValidationError returns true for errors originating from the OpenJD
// parser, validator, or storage-location checker, signaling that a 422 rather
// than a 500 is appropriate. It matches [openjd.SubmitValidationError] with
// [errors.As], so wrapped errors match.
func isSubmitValidationError(err error) bool {
	var ve *openjd.SubmitValidationError
	return errors.As(err, &ve)
}

// isSubmitDeadlineError reports whether err is the submission pipeline's
// wall-clock deadline (openjd.expr_submission_deadline) tripping rather than
// any verdict about the template. It matches the exported sentinel, not a
// message. The pipeline never wraps a deadline in a
// [openjd.SubmitValidationError], so this and [isSubmitValidationError] cannot
// both be true.
func isSubmitDeadlineError(err error) bool {
	return errors.Is(err, expr.ErrDeadlineExceeded)
}

// exprDeadlineProblemDetail is the 503 body every route that walks a
// client-supplied OpenJD template returns when the wall-clock deadline trips.
// It names the configuration key: nothing about the submitted body is wrong, so
// the caller can retry or ask the operator to widen the budget. The preset
// route sends its own wording because it loads a preset definition, not a
// template.
const exprDeadlineProblemDetail = "template validation exceeded its time budget on this server; retry, " +
	"or ask the operator about openjd.expr_submission_deadline"

// exprDeadlineAt returns the absolute wall-clock instant one request's
// expression evaluation must stop at, given the configured duration (config
// openjd.expr_submission_deadline). A non-positive duration means no deadline
// is configured and yields the zero time.
//
// It must be called once per request: computed at boot or on the shared
// Submitter, one instant would be shared by every request.
func exprDeadlineAt(d time.Duration) time.Time {
	if d <= 0 {
		return time.Time{}
	}
	return time.Now().Add(d)
}

// writeExprDeadlineProblem reports err as a 503 when it is the submission
// pipeline's wall-clock deadline tripping, and reports whether it did. A false
// return means err is something else and the caller's own mapping
// applies unchanged.
//
// Every route that walks a client-supplied template shares this 503 contract.
// Callers must test the deadline before any validation branch, since a deadline
// and a verdict travel the same return path.
//
// The response is a 503, never a 4xx: the body may be valid, and the same bytes
// would validate on an idle host.
//
// It logs at warn, not error: the event is client-provokable and load-dependent,
// and each error-level record takes a slot in the bounded diagnostics ring
// buffer (internal/diag), where a run of deadlines would evict genuine server
// errors.
//
// logMsg names the route, detail is the client-facing body (see
// [exprDeadlineProblemDetail]), and extra carries any route-specific log
// attributes, logged ahead of the deadline and the error.
func writeExprDeadlineProblem(
	w http.ResponseWriter, r *http.Request, logger *slog.Logger,
	err error, logMsg, detail string, deadline time.Duration, extra ...any,
) bool {
	if !isSubmitDeadlineError(err) {
		return false
	}
	logger.WarnContext(r.Context(), logMsg,
		append(extra, slog.Duration("deadline", deadline), slog.Any("error", err))...)
	writeProblem(w, r, http.StatusServiceUnavailable, detail)
	return true
}

// parseParamQueryParams extracts job-parameter values from query parameters
// using the prefix convention "param.<Name>=<value>".
//
// For example, ?param.FrameStart=1&param.FrameEnd=100 yields:
//
//	map[string]string{"FrameStart": "1", "FrameEnd": "100"}
//
// Keys that do not start with "param." are ignored. The returned
// map is nil when no matching keys are present.
func parseParamQueryParams(query map[string][]string) map[string]string {
	const prefix = "param."
	var result map[string]string
	for key, vals := range query {
		name, ok := strings.CutPrefix(key, prefix)
		if !ok || name == "" || len(vals) == 0 {
			continue
		}
		if result == nil {
			result = make(map[string]string)
		}
		result[name] = vals[0] // first value wins; duplicates are ignored
	}
	return result
}

// queryPriority reads raw submit's priority query value. A missing or
// non-integer value is 0, which means the queue's priority.
func queryPriority(query url.Values) int {
	n, err := strconv.Atoi(query.Get("priority"))
	if err != nil {
		return 0
	}
	return n
}

// submitParameters reads raw submit's job-parameter values from its param.*
// keys and its parameters object, and on a problem the status to answer it
// with.
func submitParameters(query url.Values) (params map[string]string, numbers map[string]bool, status int, problem string) {
	raw, problem := parseParameterQuery(query)
	if problem != "" {
		return nil, nil, http.StatusBadRequest, problem
	}
	text := parseParamQueryParams(query)
	if problem := givenBothWays(text, raw); problem != "" {
		return nil, nil, http.StatusBadRequest, problem
	}
	values, numbers, problem := decodeParameterObject(raw)
	if problem != "" {
		return nil, nil, http.StatusUnprocessableEntity, problem
	}
	if text == nil {
		return values, numbers, 0, ""
	}
	maps.Copy(text, values)
	return text, numbers, 0, ""
}

// writeProblem and writeJSON are defined in errors.go.
