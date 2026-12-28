// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/store"
)

// ── Submitter ─────────────────────────────────────────────────────────────────

// Submitter handles the full OpenJD submission pipeline: parse, validate,
// expand the parameter space, persist the normalized job/step/task rows
// alongside the verbatim raw template, and enforce storage-location coverage.
//
// Create one with [NewSubmitter] or [NewSubmitterWithOptions] and reuse it
// across requests.
type Submitter struct {
	st            store.Store
	locSt         store.StorageLocationStore
	enforceLimits bool
	exprLimits    ExprLimits
}

// SubmitterOptions carries optional configuration for a [Submitter].
type SubmitterOptions struct {
	// EnforceLimits controls whether quantitative OpenJD limit checks are run
	// during validation.  Mirrors [ValidateOptions.EnforceLimits].
	// Defaults to true when using [NewSubmitter].
	EnforceLimits bool

	// ExprLimits carries the operator-configured EXPR expression limits into
	// both phases of the pipeline: phase 1, through the [ValidateOptions]
	// prepareTemplate builds, and phase 2, through the two [templateBudget]s it
	// allocates for checkExpressionsAtSubmit and for every step's
	// parameter-space and host-requirement resolution.
	//
	// The zero value means "use the defaults" ([ExprLimits.orDefaults]).
	//
	// Leave [ExprLimits.Deadline] zero here. It is an absolute time, set per
	// request, whereas a Submitter is built once at server boot and reused for
	// the process's life; a deadline stored here would be one instant computed at
	// boot. The per-request deadline is [SubmitOptions.Deadline], which
	// prepareTemplate copies onto the ExprLimits behind phase 1 and both phase-2
	// budgets, overwriting this field (zero included).
	//
	// A Deadline set here has no effect only because all three call sites
	// overwrite it. If one stopped doing so, every submission after the boot
	// instant would fail with no obvious cause.
	ExprLimits ExprLimits
}

// NewSubmitter returns a [Submitter] backed by st with default options
// (EnforceLimits: true).  The store must implement [store.StorageLocationStore]
// (which [store.Store] always does) so that named-location references in
// submitted templates can be validated at submission time.
func NewSubmitter(st store.Store) *Submitter {
	return NewSubmitterWithOptions(st, SubmitterOptions{EnforceLimits: true})
}

// NewSubmitterWithOptions returns a [Submitter] backed by st with the supplied
// options.  Use this when the caller needs to control [SubmitterOptions.EnforceLimits]
// based on operator configuration.
func NewSubmitterWithOptions(st store.Store, opts SubmitterOptions) *Submitter {
	return &Submitter{st: st, locSt: st, enforceLimits: opts.EnforceLimits, exprLimits: opts.ExprLimits}
}

// ── SubmitOptions ─────────────────────────────────────────────────────────────

// SubmitOptions carries the caller-supplied metadata attached to a job at
// submission time.  All fields are optional except FarmID and QueueID.
type SubmitOptions struct {
	// FarmID is the farm this job belongs to. Required.
	FarmID string
	// QueueID is the queue this job is placed in. Required.
	QueueID string
	// Owner is the human responsible for the job (e.g. artist login name).
	Owner string
	// Submitter is the authenticated identity that placed the job (e.g. a
	// service account or API token owner). May differ from Owner.
	Submitter string
	// Priority overrides the default priority, which is the queue's, else 50.
	// Values ≤ 0 are treated as the default.
	Priority int
	// Project is an optional label for grouping jobs in the UI and API.
	Project string
	// Note is the job's note, already normalized by the caller; empty means
	// none.
	Note string
	// Name overrides the job name, verbatim. When empty, the template's own
	// name is used, resolved with the bound parameters. Lets callers (e.g.
	// product submissions) give each job a distinct, human-meaningful name
	// without editing the template. Either way it is what Job.Name reads.
	Name string
	// Parameters holds the caller-supplied values for job-level parameters
	// declared in the template's parameterDefinitions.  Keys are parameter
	// names; values are raw strings.  Missing entries are filled from each
	// parameter's Default; parameters with neither a supplied value nor a
	// default produce a [SubmitValidationError].
	Parameters map[string]string

	// NumberParameters names the entries of Parameters whose value was
	// submitted as a JSON number; their text is the number's JSON text. A FLOAT
	// value submitted as a number has no text of its own, so it binds as
	// Python's repr(float) writes it (Template Schemas §2.4): 3 binds as 3.0. A
	// number for any other type binds as its text.
	NumberParameters map[string]bool
	// MaxAttempts, RetryDelaySeconds, and FailureLimit are optional per-job
	// retry overrides. Nil means inherit (queue -> farm -> server default).
	MaxAttempts       *int
	RetryDelaySeconds *int
	FailureLimit      *int
	// WorkerFailureLimit and WorkerFailureCooldownSeconds are optional
	// per-job worker-exclusion overrides. Nil means inherit; an explicit 0
	// limit turns exclusion off for the job.
	WorkerFailureLimit           *int
	WorkerFailureCooldownSeconds *int
	// EstimatedSeconds is the submitter's estimate of the job's total task run
	// time, summed over tasks. Nil means no estimate.
	EstimatedSeconds *int
	// ProductName and ProductVersion record the catalog product the job was
	// submitted from. Empty for a raw-template submission.
	ProductName    string
	ProductVersion string
	// Deadline, when non-zero, is an absolute wall-clock time after which this
	// submission's expression evaluation stops and [Submitter.Submit] returns
	// an error wrapping [expr.ErrDeadlineExceeded].
	//
	// It is set per call, not on [SubmitterOptions.ExprLimits], because it is
	// an absolute instant and a Submitter outlives every request. Callers
	// compute it from the configured openjd.expr_submission_deadline duration at
	// the top of the request; internal/api does so.
	//
	// The zero value means no deadline and costs the evaluator nothing.
	//
	// A breach is not a *SubmitValidationError, which is the client-fault
	// channel: a wall-clock stop is the server giving up on a template that
	// might be valid, so errors.Is/errors.As must tell the two apart at the
	// HTTP boundary (503, not 422).
	Deadline time.Time

	// DependsOn lists the IDs of upstream jobs this job must wait for (whole-job
	// cross-job dependencies). Each must already exist and be in the same farm;
	// none may already be failed or canceled. When any is not yet completed, the
	// job is created in store.JobStatusBlocked with all tasks held pending.
	DependsOn []string

	// Paused creates the job in store.JobStatusPaused, in the same write as the
	// rest of the submission, so no task can be leased before someone resumes
	// it. Steps and tasks start as they otherwise would: held pending when a
	// dependency is unsatisfied, ready when not. A paused job that is still
	// holding its dependencies resumes to blocked (store.Job.DependencyHold).
	Paused bool

	// Labels names the labels the job carries, matched ignoring case. A name
	// that matches no label fails the submission with a
	// [store.UnknownLabelsError].
	Labels []string
	// LabelsProduct names the product whose default labels the job also
	// carries; empty for a raw-template submission.
	LabelsProduct string
}

// ── SubmitResult ──────────────────────────────────────────────────────────────

// SubmitResult is returned by [Submitter.Submit] and holds every persisted row
// created during submission.
type SubmitResult struct {
	// Job is the persisted job row, including the verbatim raw template.
	Job store.Job
	// Steps holds the persisted step rows in template order.
	Steps []store.Step
	// Tasks holds all persisted task rows across all steps.
	Tasks []store.Task
	// BoundParameters is the fully-resolved name→value map produced by
	// [BindJobParameters].  Defaults from the template are merged in; every
	// declared parameter is guaranteed to have an entry here.
	// Later stages ({{Param.*}} resolution, worker carry) consume this map.
	BoundParameters map[string]string
}

// declaredExtensions returns a copy of the OpenJD extension names tmpl
// declares. The result is never nil: an empty list means the template declares
// nothing, which differs from having no recorded list (see
// [store.Job.DeclaresExtension]).
func declaredExtensions(tmpl *JobTemplate) []string {
	out := make([]string, len(tmpl.Extensions))
	copy(out, tmpl.Extensions)
	return out
}

// ── prepareTemplate ─────────────────────────────────────────────────────────

// prepareTemplate runs Submit's parse-through-parameter-binding steps: parse,
// validate (phase 1 of the expression evaluator, unresolved parameters),
// validate named storage location coverage, bind job parameters against the
// caller-supplied values, and re-check expressions with those now-concrete
// parameters (phase 2). Each step's error is wrapped as a
// *SubmitValidationError. It is separate from Submit to keep Submit's
// cyclomatic complexity within bounds.
//
// resolverBudget is the [templateBudget] that every step's parameter-space
// and host-requirement resolution spends against for this submission. It is
// allocated per call (never a Submitter field) and returned so Submit can
// thread it through the step loop. It is nil whenever err != nil.
//
// It is a separate budget from the one checkExpressionsAtSubmit spends
// (checkerBudget, local to this function). The resolver re-charges the same
// range positions and let bytes that checkTemplateExpressions already charged
// in the same phase, so sharing one allowance would halve the effective cap
// for those classes, and a template that ValidateWithOptions accepts could be
// rejected here. See TestSubmit_ValidateAcceptsMustNotRejectOnBudgetAlone
// (resolve_budget_test.go).
//
// deadline is [SubmitOptions.Deadline]: an absolute instant, zero for none. It
// is a parameter rather than a Submitter field because a Submitter outlives
// every request. It is copied onto the ExprLimits behind all three evaluation
// paths: phase 1's ValidateWithBudget, phase 2's checkerBudget, and the
// returned resolverBudget.
func (s *Submitter) prepareTemplate(
	ctx context.Context, rawTemplate string, format store.TemplateFormat, params map[string]string,
	numbers map[string]bool,
	deadline time.Time,
) (tmpl *JobTemplate, boundParams map[string]string, resolverBudget *templateBudget, locCache locRootCache, err error) {
	// ── 1. Parse ──────────────────────────────────────────────────────────
	parseFormat := FormatYAML
	if format == store.TemplateFormatJSON {
		parseFormat = FormatJSON
	}

	tmpl, err = Parse([]byte(rawTemplate), parseFormat)
	if err != nil {
		return nil, nil, nil, nil, &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: parse: %w", err)}
	}

	// ── 2. Validate ───────────────────────────────────────────────────────
	// ValidateWithBudget, not ValidateWithOptions: the latter discards the
	// second return value, which is the only channel a deadline breach travels
	// on, so an expired deadline would pass as a clean validation.
	validateErrs, deadlineErr := ValidateWithBudget(tmpl, ValidateOptions{
		EnforceLimits: s.enforceLimits,
		ExprLimits:    s.exprLimits,
		Deadline:      deadline,
	})
	// Checked before validateErrs and never wrapped in a SubmitValidationError,
	// as in checkExpressionsAtSubmit (phase 2, below). A deadline leaves the
	// ValidationErrors incomplete, and reporting it as the client's fault would
	// make acceptance depend on machine load.
	if deadlineErr != nil {
		return nil, nil, nil, nil, fmt.Errorf("openjd: submit: validation: %w", deadlineErr)
	}
	if len(validateErrs) > 0 {
		return nil, nil, nil, nil, &SubmitValidationError{
			Cause: fmt.Errorf("openjd: submit: validation: %w", validateErrs),
		}
	}

	// ── 2b. Validate named storage location coverage ────────────
	locCache, err = s.validateStorageLocations(ctx, tmpl)
	if err != nil {
		return nil, nil, nil, nil, &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: storage location validation: %w", err)}
	}

	// ── 2c. Bind job parameters ────────────────────────────────────────────
	boundParams, bindErrs := bindJobParameters(tmpl.ParameterDefinitions, params, numbers)
	if len(bindErrs) > 0 {
		return nil, nil, nil, nil, &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: parameter binding: %w", bindErrs)}
	}

	// ── 2d. Re-check template expressions with concrete parameters ────────
	// Phase 2 of the specification's Progressive Expression Evaluation model
	// (see exprcheck.go's doc comment): phase 1 ran inside ValidateWithBudget
	// with every Param./RawParam. symbol unresolved. Now that boundParams holds
	// the submitted values, re-run the same walk with those symbols concrete, so
	// an expression that only fails for a real value (dividing by a parameter
	// submitted as zero) is rejected here rather than while expanding the
	// parameter space. It must run before parameter-space resolution (called
	// per step in Submit's step loop).
	//
	// checkerBudget is spent here only; resolverBudget is a separate object (see
	// this function's doc comment). Both carry the request's deadline, which
	// bounds the request, not any single walk.
	phase2Limits := s.exprLimits
	phase2Limits.Deadline = deadline

	checkerBudget := newTemplateBudget(phase2Limits)
	if err := checkExpressionsAtSubmit(tmpl, boundParams, checkerBudget); err != nil {
		return nil, nil, nil, nil, err
	}

	resolverBudget = newTemplateBudget(phase2Limits)
	return tmpl, boundParams, resolverBudget, locCache, nil
}

// jobName returns the name the job is stored under, which is also what
// Job.Name reads from then on: in the fields Job creation resolves, and on the
// worker, which reads the stored name. It is the submitter's override,
// verbatim, or else the template's name resolved with the bound parameters.
// Either way it is checked against §1.1.1 here: at least one character, no Cc
// character, and with enforce at most maxJobNameLen characters, 512 with
// FEATURE_BUNDLE_1 (§1.1.1 measures the name after resolution).
// validateLimits also checks the length of a template name with no reference,
// at validation.
func (s *Submitter) jobName(tmpl *JobTemplate, override string, params map[string]string, deadline time.Time) (string, error) {
	name, ptr := override, "name"
	if name == "" {
		var err error
		if name, err = resolveTemplateJobName(tmpl, params, s.exprLimits, deadline); err != nil {
			return "", err
		}
		ptr = "/name"
	}
	var cause error
	maxLen := nameLimitsFor(tmpl).jobName
	switch n := utf8.RuneCountInString(name); {
	case n == 0:
		cause = fmt.Errorf("openjd: submit: %s: name must not be empty once resolved", ptr)
	case s.enforceLimits && n > maxLen:
		cause = fmt.Errorf("openjd: submit: %s: name must be at most %d characters (got %d)", ptr, maxLen, n)
	default:
		if errs := validateNoControlChars(name, ptr); len(errs) != 0 {
			cause = fmt.Errorf("openjd: submit: %w", errs)
		}
	}
	if cause != nil {
		return "", &SubmitValidationError{Cause: cause}
	}
	return name, nil
}

// resolveTemplateJobName returns the template's name with its format string
// resolved with the bound parameters.
func resolveTemplateJobName(tmpl *JobTemplate, params map[string]string, lim ExprLimits, deadline time.Time) (string, error) {
	if !strings.Contains(tmpl.Name, "{{") {
		return tmpl.Name, nil
	}
	exprEnabled := tmpl.hasExtension("EXPR")
	var syms expr.MapSymbols
	if exprEnabled {
		syms = symbolsFor(tmpl, nil, nil, ScopeJob, params)
	}
	lim.Deadline = deadline
	// The name resolves the way a STRING range-list entry does, as a
	// string-valued format string.
	name, err := resolveRangeListEntry(exprEnabled, tmpl.Name, TaskParamTypeString, syms, paramScope(params), lim.orDefaults())
	if err != nil {
		// Phase 2 has already evaluated the name, so this is a wall-clock
		// deadline or a defect, not a template error.
		return "", fmt.Errorf("openjd: submit: resolve job name: %w", err)
	}
	return name, nil
}

// ── Submit ────────────────────────────────────────────────────────────────────

// Submit parses rawTemplate, validates it, expands each step's parameter space
// into concrete tasks, and persists:
//
//   - one [store.Job] row containing rawTemplate verbatim
//   - one [store.Step] row per step in the template
//   - one [store.Task] row per element of the parameter-space expansion
//
// Steps whose DependsOn list is empty start in [store.StepStatusReady]; steps
// with dependencies start in [store.StepStatusPending].  Tasks inherit their
// step's initial status.
//
// Everything one submission creates (the job row, its cross-job dependency
// edges, every step and every task) is written by a single
// [store.JobStore.CreateJobSubmission] call, which is atomic on both store
// backends. A failure at any point leaves nothing behind: no orphaned pending
// job for a sweep to reap, and no job missing steps (checkJobCompletion derives
// job status from the steps that exist, so it would report such a job
// completed).
//
// Expansion runs to completion before that write, so a template that cannot
// expand never reaches the store. An over-cap job ([maxTasksPerJob]) is
// rejected during expansion, so it neither materializes its rows nor writes any.
func (s *Submitter) Submit(
	ctx context.Context,
	rawTemplate string,
	format store.TemplateFormat,
	opts SubmitOptions,
) (*SubmitResult, error) {
	// ── 1-2d. Parse, validate, bind parameters, re-check expressions ──────
	tmpl, boundParams, resolverBudget, locCache, err := s.prepareTemplate(
		ctx, rawTemplate, format, opts.Parameters, opts.NumberParameters, opts.Deadline,
	)
	if err != nil {
		return nil, err
	}
	name, err := s.jobName(tmpl, opts.Name, boundParams, opts.Deadline)
	if err != nil {
		return nil, err
	}
	tmpl.jobName = &name

	// ── 2d'. Resolve format-string timeouts and cancelations ─────────────
	// With FEATURE_BUNDLE_1 they may be format strings, resolved when the Job
	// is created (Template Schemas §5, §7.4), so a value that is not a positive
	// number of seconds, or not a cancelation mode, is refused here. The
	// scheduler resolves them again, with the same values, for each
	// assignment (ResolveActionTimings).
	timingLimits := s.exprLimits
	timingLimits.Deadline = opts.Deadline
	timingErrs, err := resolveActionTimings(tmpl, allSteps, boundParams, timingLimits)
	if err != nil {
		return nil, fmt.Errorf("openjd: submit: resolve action timing: %w", err)
	}
	if len(timingErrs) > 0 {
		return nil, &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: action timing: %w", timingErrs)}
	}

	// ── 2e. Validate cross-job dependencies ────────────────────────────────
	blocked, err := s.resolveDependencies(ctx, opts.DependsOn, opts.FarmID)
	if err != nil {
		return nil, err
	}

	// ── 3. Resolve priority default ───────────────────────────────────────
	priority, err := s.resolvePriority(ctx, opts)
	if err != nil {
		return nil, err
	}

	// ── 4. Build the Job row (verbatim template stored as-is) ─────────────
	now := time.Now().UTC()
	jobName := *tmpl.jobName
	// A job with an unsatisfied cross-job dependency is created blocked, in the
	// same write as the dependency edges that justify it — see step 6.
	jobStatus := store.JobStatusPending
	switch {
	case opts.Paused:
		jobStatus = store.JobStatusPaused
	case blocked:
		jobStatus = store.JobStatusBlocked
	}
	job := store.Job{
		ID:             uuid.NewString(),
		FarmID:         opts.FarmID,
		QueueID:        opts.QueueID,
		Name:           jobName,
		Owner:          opts.Owner,
		Submitter:      opts.Submitter,
		Priority:       priority,
		Status:         jobStatus,
		DependencyHold: blocked,
		Project:        opts.Project,
		Note:           opts.Note,
		RawTemplate:    rawTemplate,
		TemplateFormat: format,
		// Record the decoded, registry-validated extension declaration so the
		// scheduler need not scan rawTemplate for the bytes of an extension
		// name; a declaration spelled "\u0045XPR" is EXPR here but not to a byte
		// scan. See internal/scheduler/exprcaps.go, which reads it from the
		// ready-step row the lease walk judges, and migration 00027 for why the
		// "recorded" flag is separate.
		DeclaredExtensions: declaredExtensions(tmpl),
		ExtensionsRecorded: true,
		// Bound parameter values, so the scheduler can carry them to the worker
		// without re-deriving them from the raw template.
		Parameters:        boundParams,
		MaxAttempts:       opts.MaxAttempts,
		RetryDelaySeconds: opts.RetryDelaySeconds,
		FailureLimit:      opts.FailureLimit,

		WorkerFailureLimit:           opts.WorkerFailureLimit,
		WorkerFailureCooldownSeconds: opts.WorkerFailureCooldownSeconds,

		EstimatedSeconds: opts.EstimatedSeconds,
		ProductName:      opts.ProductName,
		ProductVersion:   opts.ProductVersion,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	// ── 5. Expand every step and task into memory ─────────────────────────
	// Nothing is written yet: a template that cannot expand never reaches the
	// store, and everything is handed to a single write. A helper handles each
	// step to keep Submit's cyclomatic complexity within bounds.
	deriveBounds := tmpl.hasExtension("SQI_CHUNK_BOUNDS")
	// One task budget for the whole job, so every step's expansion counts
	// against [maxTasksPerJob]; a per-step budget would be [maxTasksPerStep]
	// again. It is charged from countCombNode's arithmetic before any row is
	// built, so an over-cap job materializes no tasks and writes nothing.
	jobTasks := &jobTaskBudget{}
	steps := make([]store.Step, 0, len(tmpl.Steps))
	var tasks []store.Task
	for i, stepTmpl := range tmpl.Steps {
		step, stepTasks, err := s.buildStepWithTasks(
			tmpl, job, stepTmpl, i, boundParams, deriveBounds, blocked, now, resolverBudget, jobTasks, locCache,
		)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
		tasks = append(tasks, stepTasks...)
	}

	// ── 6. Persist the whole submission in one atomic write ───────────────
	//
	// The blocked status is written with the dependency edges, in one commit.
	//
	// The heartbeat sweep (scheduler.sweepBlockedJobs) releases any blocked job
	// whose edges are all satisfied. A blocked job row visible before its edges
	// would have zero edges, read as "nothing left to wait on", and be released
	// to pending; the edges and pending tasks written afterwards would leave a
	// job that is neither blocked nor scheduled, which the sweep never revisits.
	//
	// Writing the blocked status last, as a separate update, fails differently:
	// if that write fails, the job stays pending with pending tasks, which
	// ReconcileBlockedJob skips (it returns early unless the status is blocked)
	// and the scheduler never leases.
	//
	// The job row and its edges therefore commit together, so no sweep can
	// observe one without the other. Splitting this into separate writes
	// recreates one hang or the other.
	out, err := s.st.CreateJobSubmission(ctx, store.JobSubmission{
		Job:       job,
		DependsOn: opts.DependsOn,
		Steps:     steps,
		Tasks:     tasks,

		Labels:        opts.Labels,
		LabelsProduct: opts.LabelsProduct,
	})
	if err != nil {
		if dep, ok := errors.AsType[*store.DependencyUnsatisfiableError](err); ok {
			// An upstream failed, was canceled or was deleted after
			// resolveDependencies read it: the same client-visible validation
			// error, in the same words.
			return nil, unsatisfiedDependency(dep)
		}
		return nil, fmt.Errorf("openjd: submit: create job: %w", err)
	}

	return &SubmitResult{
		Job:             out.Job,
		Steps:           out.Steps,
		Tasks:           out.Tasks,
		BoundParameters: boundParams,
	}, nil
}

// defaultJobPriority is the priority of a job that names none, in a queue that
// sets none.
const defaultJobPriority = 50

// resolvePriority returns the priority a submitted job gets: its own when it
// names one (above zero), else its queue's, else [defaultJobPriority].
//
// A queue priority of zero or less means "not set": zero is what a queue
// created without one stores. A queue that does not exist falls back to the
// default too, and the create write then refuses the job.
func (s *Submitter) resolvePriority(ctx context.Context, opts SubmitOptions) (int, error) {
	if opts.Priority > 0 {
		return opts.Priority, nil
	}
	q, err := s.st.GetQueue(ctx, opts.QueueID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return defaultJobPriority, nil
	case err != nil:
		return 0, fmt.Errorf("openjd: submit: get queue: %w", err)
	case q.Priority > 0:
		return q.Priority, nil
	}
	return defaultJobPriority, nil
}

// buildStepWithTasks builds one [store.Step] value and all of its [store.Task]
// values for a single step template. It performs no store writes:
// [Submitter.Submit] writes everything in a single
// [store.JobStore.CreateJobSubmission] call, so a failure anywhere, including
// in this function's expansion, leaves nothing behind.
//
// It is separate from [Submitter.Submit] to keep that function's cyclomatic
// complexity within bounds.
func (s *Submitter) buildStepWithTasks(
	tmpl *JobTemplate,
	job store.Job,
	stepTmpl StepTemplate,
	stepIdx int,
	boundParams map[string]string,
	deriveBounds bool,
	holdPending bool,
	now time.Time,
	resolverBudget *templateBudget,
	jobTasks *jobTaskBudget,
	locCache locRootCache,
) (step store.Step, tasks []store.Task, err error) {
	// Collect dependency names from the template.
	dependsOn := make([]string, 0, len(stepTmpl.Dependencies))
	for _, dep := range stepTmpl.Dependencies {
		dependsOn = append(dependsOn, dep.DependsOn)
	}

	// Initial step status: ready immediately when there are no deps AND the job
	// is not blocked on a cross-job dependency.
	stepStatus := store.StepStatusReady
	if holdPending || len(dependsOn) > 0 {
		stepStatus = store.StepStatusPending
	}

	sc, resolvedHR, err := s.resolveStepScope(tmpl, &stepTmpl, stepIdx, boundParams, resolverBudget)
	if err != nil {
		return store.Step{}, nil, err
	}
	hostReqs, computeLoc := toStoreHostRequirements(resolvedHR)
	if err := checkResolvedLocCoverage(stepTmpl, stepIdx, computeLoc, locCache); err != nil {
		return store.Step{}, nil, err
	}

	step = store.Step{
		ID:               uuid.NewString(),
		JobID:            job.ID,
		Name:             stepTmpl.Name,
		DependsOn:        dependsOn,
		StepOrder:        stepIdx,
		Status:           stepStatus,
		HostRequirements: hostReqs,
		ComputeLocation:  computeLoc,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	// Task status mirrors the step's initial status.
	taskStatus := store.TaskStatusReady
	if stepStatus == store.StepStatusPending {
		taskStatus = store.TaskStatusPending
	}

	// ── Expand parameter space ──────────────────────────────────────────────
	taskParamList, err := s.expandStepTaskParams(stepTmpl, stepIdx, sc, deriveBounds, resolverBudget, jobTasks)
	if err != nil {
		return store.Step{}, nil, err
	}

	// ── Build one Task row per parameter combination ────────────────────────
	var reqCores *int
	if hostReqs != nil {
		reqCores = requiredCoresFromAmounts(hostReqs.Amounts)
	}

	tasks = make([]store.Task, 0, len(taskParamList))
	for j, params := range taskParamList {
		tasks = append(tasks, store.Task{
			ID:            uuid.NewString(),
			JobID:         job.ID,
			StepID:        step.ID,
			Name:          buildTaskName(stepTmpl.Name, j, params),
			Parameters:    params,
			Status:        taskStatus,
			RequiredCores: reqCores,
			CreatedAt:     now,
			UpdatedAt:     now,
		})
	}

	return step, tasks, nil
}

// resolveStepScope builds the stepScope shared by a step's fields resolved at
// Job creation, so its let: block is evaluated and charged once, and resolves
// its host requirements against it. The scope is built only when
// something needs it: a step with no parameterSpace and no host-requirement
// format string costs the resolver nothing.
func (s *Submitter) resolveStepScope(
	tmpl *JobTemplate, stepTmpl *StepTemplate, stepIdx int, boundParams map[string]string, b *templateBudget,
) (stepScope, *HostRequirements, error) {
	stepPrefix := fmt.Sprintf("/steps/%d", stepIdx)
	invalid := func(errs ValidationErrors) error {
		for k := range errs {
			if !strings.HasPrefix(errs[k].Pointer, stepPrefix) {
				errs[k].Pointer = stepPrefix + errs[k].Pointer
			}
		}
		return &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: resolve step %q: %w", stepTmpl.Name, errs)}
	}
	var sc stepScope
	if stepTmpl.ParameterSpace != nil || hostRequirementsHaveFormatStrings(stepTmpl.HostRequirements) {
		if tmpl.hasExtension("EXPR") && !b.ok() {
			return sc, nil, invalid(b.errs())
		}
		var letErrs ValidationErrors
		sc, letErrs = newStepScope(b, tmpl, stepTmpl, boundParams)
		if len(letErrs) > 0 {
			return sc, nil, invalid(letErrs)
		}
	}
	hr, errs := resolveHostRequirements(b, sc, stepTmpl.HostRequirements, stepIdx, s.enforceLimits)
	// A wall-clock stop is not the submitter's fault, so it is never a
	// SubmitValidationError; see templateBudget.deadline.
	if err := b.deadline(); err != nil {
		return sc, nil, fmt.Errorf("openjd: submit: resolve step %q: %w", stepTmpl.Name, err)
	}
	if len(errs) > 0 {
		return sc, nil, invalid(errs)
	}
	return sc, hr, nil
}

// expandStepTaskParams resolves {{Param.*}} / {{RawParam.*}} references in the
// step's parameter space, re-validates the resolved space's quantitative
// limits, expands it into one parameter set per task, and derives chunk
// bounds when requested. It is separate from [Submitter.buildStepWithTasks] to
// keep that function's cyclomatic complexity within bounds.
//
// jobTasks is the [jobTaskBudget] of this submission, shared by every step, so
// the [maxTasksPerJob] cap sees the whole job's task count.
func (s *Submitter) expandStepTaskParams(
	stepTmpl StepTemplate,
	stepIdx int,
	sc stepScope,
	deriveBounds bool,
	resolverBudget *templateBudget,
	jobTasks *jobTaskBudget,
) ([]TaskParams, error) {
	// Resolve {{Param.*}} / {{RawParam.*}} in the parameter space first,
	// against the step's stepScope: the job parameters plus, under EXPR, the
	// step's own let: block (Template Schemas section 3.6.2), which together
	// are what a section 1.3.12 whole-field range expression is evaluated
	// against: the same symbol table the checker used.
	//
	// resolverBudget is shared by every step's resolver call in this submission.
	// It is a separate object from checkExpressionsAtSubmit's budget; see
	// prepareTemplate's doc comment.
	var resolvedPS *StepParameterSpace
	var resolveErrs ValidationErrors
	if stepTmpl.ParameterSpace != nil {
		resolvedPS, resolveErrs = resolveParameterSpace(resolverBudget, sc, stepTmpl.ParameterSpace, nil)
	}
	// Checked before resolveErrs and never wrapped in a SubmitValidationError: a
	// wall-clock stop is not the submitter's fault, and the resolver reports it
	// through the shared budget. A deadline makes the resolver return (nil, nil),
	// which would otherwise fall through to expandParameterSpace(nil) and create
	// a job whose steps lost their parameter space. See templateBudget.deadline.
	if err := resolverBudget.deadline(); err != nil {
		return nil, fmt.Errorf("openjd: submit: resolve step %q parameter space: %w", stepTmpl.Name, err)
	}
	if len(resolveErrs) > 0 {
		stepPrefix := fmt.Sprintf("/steps/%d", stepIdx)
		for k := range resolveErrs {
			resolveErrs[k].Pointer = stepPrefix + resolveErrs[k].Pointer
		}
		return nil, &SubmitValidationError{
			Cause: fmt.Errorf("openjd: submit: resolve step %q parameter space: %w", stepTmpl.Name, resolveErrs),
		}
	}

	// Re-run the per-parameter value-count and overlap limits on the resolved
	// space. Validation (step 2) runs on the unresolved template and skips
	// ranges containing {{...}}, so a range like "{{Param.Start}}-{{Param.End}}"
	// would otherwise bypass maxTaskParamValues and overlap detection. Gated by
	// enforceLimits to match validation.
	if s.enforceLimits && resolvedPS != nil {
		stepPrefix := fmt.Sprintf("/steps/%d", stepIdx)
		if errs := validateParameterSpaceLimits(*resolvedPS, stepPrefix+"/parameterSpace", true); len(errs) > 0 {
			return nil, &SubmitValidationError{
				Cause: fmt.Errorf("openjd: submit: step %q resolved parameter space: %w", stepTmpl.Name, errs),
			}
		}
	}

	// expandParameterSpace, not the exported ExpandParameterSpace: this step's
	// task count is charged against the job-wide [maxTasksPerJob] allowance
	// shared by every step of the submission.
	taskParamList, err := expandParameterSpace(resolvedPS, jobTasks)
	if err != nil {
		return nil, &SubmitValidationError{
			Cause: fmt.Errorf("openjd: submit: expand step %q: %w", stepTmpl.Name, err),
		}
	}

	if deriveBounds {
		DeriveChunkBounds(taskParamList, resolvedPS)
	}

	return taskParamList, nil
}

// checkExpressionsAtSubmit re-runs checkTemplateExpressions with boundParams
// now concrete (phase 2 of the specification's Progressive Expression
// Evaluation model). Submit calls it after parameter binding and before any
// per-step parameter-space resolution. It is a free function because it
// touches neither ctx nor the store: it re-checks the already-parsed template
// against the already-bound parameter map, so tests can call it directly on a
// *JobTemplate. See TestCheckExpressionsAtSubmit_PhaseDistinction
// (submit_exprcheck_test.go).
//
// checkTemplateExpressions is a no-op for a template that does not declare the
// EXPR extension.
//
// budget is the submission-scoped [templateBudget] prepareTemplate builds for
// this call (checkerBudget). It is isolated from the resolver's budget; see
// prepareTemplate's doc comment. Test call sites that omit it get a throwaway
// allowance; see [templateBudgetOrFresh].
func checkExpressionsAtSubmit(tmpl *JobTemplate, boundParams map[string]string, budget ...*templateBudget) error {
	errs := tmpl.remapSimpleActionPointers(checkTemplateExpressions(tmpl, boundParams, budget...))

	// The deadline is checked before errs and is not a SubmitValidationError,
	// which becomes a 4xx: a wall-clock stop is the server giving up on a
	// template that might be fine, and it leaves errs incomplete. Returned
	// unwrapped so callers can match it with errors.Is against
	// [expr.ErrDeadlineExceeded].
	if len(budget) > 0 {
		if derr := budget[0].deadline(); derr != nil {
			return fmt.Errorf("openjd: submit: expression re-check with concrete parameters: %w", derr)
		}
	}

	if len(errs) > 0 {
		return &SubmitValidationError{
			Cause: fmt.Errorf("openjd: submit: expression re-check with concrete parameters: %w", errs),
		}
	}
	return nil
}

// resolveDependencies validates the requested cross-job dependencies against the
// store and reports whether the new job must start blocked. It returns a
// *SubmitValidationError (client fault) when a dependency is missing, in a
// different farm, or already terminated unsuccessfully.
func (s *Submitter) resolveDependencies(ctx context.Context, dependsOn []string, farmID string) (blocked bool, err error) {
	seen := make(map[string]struct{}, len(dependsOn))
	for _, id := range dependsOn {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		up, gerr := s.st.GetJob(ctx, id)
		if errors.Is(gerr, store.ErrNotFound) {
			return false, &SubmitValidationError{Cause: fmt.Errorf(dependsOnNotFoundFmt, id)}
		}
		if gerr != nil {
			return false, fmt.Errorf("openjd: submit: look up depends_on job %q: %w", id, gerr)
		}
		if up.FarmID != farmID {
			return false, &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: depends_on job %q is in a different farm", id)}
		}
		switch up.Status {
		case store.JobStatusFailed, store.JobStatusCanceled:
			return false, &SubmitValidationError{Cause: fmt.Errorf(dependsOnTerminatedFmt, id, up.Status)}
		case store.JobStatusCompleted:
			// already satisfied, does not block
		default:
			blocked = true
		}
	}
	return blocked, nil
}

// The two causes a dependency can be unsatisfiable for, worded once so the
// pre-read in [Submitter.resolveDependencies] and the race path in
// [unsatisfiedDependency] use identical text.
const (
	dependsOnNotFoundFmt   = "openjd: submit: depends_on job %q not found"
	dependsOnTerminatedFmt = "openjd: submit: depends_on job %q already terminated unsuccessfully (%s)"
)

// unsatisfiedDependencyError is the Cause of the *SubmitValidationError the
// race path returns. Its text is exactly the pre-read's wording for the same
// cause, and it unwraps to the store's typed error, so the 422 body reads like
// the pre-check's while errors.Is(err, [store.ErrDependencyUnsatisfiable]) and
// errors.As to [*store.DependencyUnsatisfiableError] still hold on Submit's
// result.
type unsatisfiedDependencyError struct {
	msg string
	dep *store.DependencyUnsatisfiableError
}

func (c *unsatisfiedDependencyError) Error() string { return c.msg }
func (c *unsatisfiedDependencyError) Unwrap() error { return c.dep }

// unsatisfiedDependency words a dependency the store found unsatisfiable inside
// the submission's write exactly as resolveDependencies words the same cause
// when its pre-read finds it, so a client cannot tell the race from the
// pre-check.
func unsatisfiedDependency(e *store.DependencyUnsatisfiableError) error {
	msg := fmt.Sprintf(dependsOnTerminatedFmt, e.UpstreamID, e.Status)
	if e.Status == "" {
		msg = fmt.Sprintf(dependsOnNotFoundFmt, e.UpstreamID)
	}
	return &SubmitValidationError{Cause: &unsatisfiedDependencyError{msg: msg, dep: e}}
}

// ── Storage location validation ────────────────────────────────────

// locRootCache maps location name → its roots map (or an error if not found).
type locRootCache map[string]locRootEntry

type locRootEntry struct {
	roots map[string]string
	err   error
}

// validateStorageLocations checks that every named storage location referenced
// via a "loc://" URI in the template:
//
//  1. Exists in the registry.
//  2. Has a root for every compute location a referencing step could run on,
//     or at minimum a "default" root when no affinity is declared.
//
// All problems are accumulated and returned as a single error.
func (s *Submitter) validateStorageLocations(ctx context.Context, tmpl *JobTemplate) (locRootCache, error) {
	allNames := ExtractTemplateLocRefs(tmpl)
	if len(allNames) == 0 {
		return nil, nil
	}

	cache := s.buildLocRootCache(ctx, allNames)

	var errs []string
	errs = append(errs, s.validateStepLocRefs(tmpl.Steps, cache)...)
	errs = append(errs, s.validateJobLocRefs(tmpl, cache)...)
	errs = append(errs, unreportedCacheErrors(cache, errs)...)

	if len(errs) == 0 {
		return cache, nil
	}
	sort.Strings(errs)
	return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
}

// buildLocRootCache fetches each referenced location once and returns a cache.
func (s *Submitter) buildLocRootCache(ctx context.Context, names []string) locRootCache {
	cache := make(locRootCache, len(names))
	for _, name := range names {
		loc, err := s.locSt.GetStorageLocationByName(ctx, name)
		if err != nil {
			cache[name] = locRootEntry{err: fmt.Errorf("location %q not found in registry", name)}
		} else {
			cache[name] = locRootEntry{roots: loc.Roots}
		}
	}
	return cache
}

// validateStepLocRefs checks root coverage for each step that references
// named storage locations.
func (*Submitter) validateStepLocRefs(steps []StepTemplate, cache locRootCache) []string {
	var errs []string
	for i, st := range steps {
		stepNames := ExtractStepLocRefs(st)
		if len(stepNames) == 0 {
			continue
		}
		// A format string anywhere in the host requirements can change the
		// compute location once resolved (a name, or a list item that is
		// skipped or flattened), so such a step is checked against the
		// resolved value, in buildStepWithTasks.
		if hostRequirementsHaveFormatStrings(st.HostRequirements) {
			continue
		}
		_, computeLoc := toStoreHostRequirements(st.HostRequirements)
		for _, name := range stepNames {
			errs = append(errs, checkLocRootCoverage(i, name, computeLoc, cache)...)
		}
	}
	return errs
}

// validateJobLocRefs checks root coverage for locations referenced at job scope
// (job-parameter defaults and job environments). Because a job environment may
// run on a worker in any compute location, a job-scope reference requires a
// "default" root — the universal resolution fallback. This reuses the
// no-affinity coverage rule (missingRootMsg with an empty compute location).
func (*Submitter) validateJobLocRefs(tmpl *JobTemplate, cache locRootCache) []string {
	var errs []string
	for _, name := range ExtractJobLevelLocRefs(tmpl) {
		entry := cache[name]
		if entry.err != nil {
			// Existence errors are reported by unreportedCacheErrors.
			continue
		}
		if msg := missingRootMsg(name, "", entry.roots); msg != "" {
			errs = append(errs, "/job: "+msg)
		}
	}
	return errs
}

// checkResolvedLocCoverage checks a step's storage-location roots against its
// resolved compute location when the template's host requirements hold a
// format string, the case validateStepLocRefs leaves to Job creation.
func checkResolvedLocCoverage(stepTmpl StepTemplate, stepIdx int, computeLoc string, cache locRootCache) error {
	if !hostRequirementsHaveFormatStrings(stepTmpl.HostRequirements) {
		return nil
	}
	var errs []string
	for _, name := range ExtractStepLocRefs(stepTmpl) {
		errs = append(errs, checkLocRootCoverage(stepIdx, name, computeLoc, cache)...)
	}
	if len(errs) == 0 {
		return nil
	}
	return &SubmitValidationError{Cause: fmt.Errorf("openjd: submit: storage location validation: %s", strings.Join(errs, "; "))}
}

// checkLocRootCoverage returns any coverage error for a single location
// reference within a step.
func checkLocRootCoverage(stepIdx int, name, computeLoc string, cache locRootCache) []string {
	entry := cache[name]
	if entry.err != nil {
		return []string{fmt.Sprintf("/steps/%d: %v", stepIdx, entry.err)}
	}
	if msg := missingRootMsg(name, computeLoc, entry.roots); msg != "" {
		return []string{fmt.Sprintf("/steps/%d: %s", stepIdx, msg)}
	}
	return nil
}

// missingRootMsg returns a non-empty string when roots lacks coverage for
// computeLoc, or an empty string when coverage is adequate.
func missingRootMsg(name, computeLoc string, roots map[string]string) string {
	_, hasDefault := roots["default"]
	if computeLoc != "" {
		if _, hasSpecific := roots[computeLoc]; hasSpecific {
			return "" // compute-location-specific root present — OK
		}
		if hasDefault {
			return "" // falls back to default — OK
		}
		return fmt.Sprintf(
			"storage location %q has no root for compute location %q and no default root",
			name, computeLoc,
		)
	}
	// No affinity declared — a default root is required.
	if hasDefault {
		return ""
	}
	return fmt.Sprintf(
		"storage location %q has no default root (required when no compute location affinity is declared)",
		name,
	)
}

// unreportedCacheErrors returns errors for locations that failed lookup but
// were not already mentioned in the accumulated error list (e.g. locations
// referenced only in job-level parameters or environments, not in any step).
func unreportedCacheErrors(cache locRootCache, existing []string) []string {
	var errs []string
	for name, entry := range cache {
		if entry.err == nil {
			continue
		}
		quoted := fmt.Sprintf("%q", name)
		reported := false
		for _, msg := range existing {
			if strings.Contains(msg, quoted) {
				reported = true
				break
			}
		}
		if !reported {
			errs = append(errs, entry.err.Error())
		}
	}
	return errs
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// ── Host-requirements conversion ──────────────────────────────────────────────

// usagePoolPrefix is the amount-requirement name prefix that signals a
// usage pool capacity requirement in the OpenJD hostRequirements block.
// The pool name follows the prefix, e.g. "amount.worker.usagepool.arnold".
const usagePoolPrefix = "amount.worker.usagepool."

// computeLocationAttr is the attribute name used to declare a compute-location
// affinity in the OpenJD hostRequirements block.
const computeLocationAttr = "attr.worker.computelocation"

// toStoreHostRequirements converts an OpenJD [HostRequirements] value into the
// scheduler-friendly [store.StepHostRequirements] representation. It also
// extracts the compute-location affinity (if present) as a plain string for
// SQL-level pre-filtering.
//
// Returns (nil, "") when hr is nil, indicating no requirements.
func toStoreHostRequirements(hr *HostRequirements) (reqs *store.StepHostRequirements, computeLoc string) {
	if hr == nil {
		return nil, ""
	}

	shr := &store.StepHostRequirements{}

	for _, a := range hr.Amounts {
		// Capability names are case-insensitive (OpenJD jobtemplate-2023-09), so
		// detect the usagepool namespace prefix case-insensitively. The pool name
		// after the prefix keeps its original case — it identifies an
		// operator-registered usage pool.
		if hasPrefixFold(a.Name, usagePoolPrefix) {
			if poolName := a.Name[len(usagePoolPrefix):]; poolName != "" {
				shr.UsagePools = append(shr.UsagePools, poolName)
			}
		}
		// Bounds are stored without the white space a numeric string may
		// carry (Template Schemas §7.5), so the scheduler reads plain numbers.
		shr.Amounts = append(shr.Amounts, store.StepAmountRequirement{
			Name: a.Name,
			Min:  trimmedBound(a.Min),
			Max:  trimmedBound(a.Max),
		})
	}

	for _, a := range hr.Attributes {
		// Extract compute-location from the well-known attribute, if present,
		// and mirror it as a plain string for SQL pre-filtering.
		if strings.EqualFold(a.Name, computeLocationAttr) {
			switch {
			case len(a.AnyOf) == 1:
				computeLoc = a.AnyOf[0]
			case len(a.AllOf) == 1:
				computeLoc = a.AllOf[0]
			}
		}
		shr.Attributes = append(shr.Attributes, store.StepAttributeRequirement{
			Name:  a.Name,
			AnyOf: a.AnyOf,
			AllOf: a.AllOf,
		})
	}

	return shr, computeLoc
}

// trimmedBound is an amount bound without surrounding numeric white space.
func trimmedBound(b *string) *string {
	if b == nil {
		return nil
	}
	t := expr.TrimNumericSpace(*b)
	return &t
}

// hasPrefixFold reports whether s begins with prefix, compared case-insensitively.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// requiredCoresFromAmounts extracts the task CPU reservation from a step's host
// requirements: amount.worker.vcpu min rounded up, as memory and GPUs are
// ([store.StepHostRequirements.Reserves]), and at least 1.
//
// A present amount.worker.vcpu with no explicit min defaults to a 1-core
// reservation: per OpenJD jobtemplate-2023-09, an omitted min defaults to the
// capability's minimum, which is 1 for amount.worker.vcpu (the spec's
// "Minimum Value" table). Returns nil only when the step
// declares no amount.worker.vcpu at all (undeclared = full machine at lease
// time) or when an explicit min cannot be parsed as a number.
func requiredCoresFromAmounts(amts []store.StepAmountRequirement) *int {
	for _, a := range amts {
		if !strings.EqualFold(a.Name, store.AmountVCPU) {
			continue
		}
		if a.Min == nil {
			n := 1 // spec default: reserved minimum for amount.worker.vcpu
			return &n
		}
		f, err := expr.ParseFloatString(*a.Min)
		if err != nil {
			return nil
		}
		// Clamped so that sums over a worker's tasks cannot overflow.
		n := int(max(min(math.Ceil(f), math.MaxInt32), 1))
		return &n
	}
	return nil
}

// buildTaskName constructs a human-readable name for one task instance.
//
// For parameter-free steps the step name alone is returned (there is exactly
// one task, so the step name uniquely identifies it).
//
// For parametric steps, parameter key=value pairs are sorted and joined in
// square brackets so names are deterministic regardless of map iteration order:
//
//	render[Frame=1]
//	composite[Frame=1,Layer=bg]
func buildTaskName(stepName string, _ int, params TaskParams) string {
	if len(params) == 0 {
		return stepName
	}

	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	sb.WriteString(stepName)
	sb.WriteByte('[')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(params[k])
	}
	sb.WriteByte(']')
	return sb.String()
}
