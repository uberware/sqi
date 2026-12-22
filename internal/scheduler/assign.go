// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Task-assignment payload construction: builds the full task payload (resolved
// command, env, path map) returned to a worker when it leases a task.
//
// buildAssignMsg:
//
//  1. Parses job.RawTemplate to extract the matching StepTemplate by name.
//  2. Builds a protocol.AssignMsg with the step's OnRun action, embedded files,
//     and ordered environments (job environments first, then step environments).
//  3. Attaches the job-level parameters as JobParameters so the worker can
//     resolve {{Param.*}} format strings.
//  4. Populates PathMap with path-mapping rules (openjd mode) generated from
//     all registered storage locations for the worker's compute location.
//  5. Resolves loc:// URI references in command args, env vars, and task
// parameters to concrete local paths (resolved mode).
//
// Lease semantics:
// Workers request work via the core-NATS work.lease.<worker>.<queue> request/reply
// protocol ([handleLeaseRequest]). The scheduler selects an eligible, fitting
// batch of ready tasks, leases each atomically, and returns the marshaled
// payloads built here in the reply. The server never pushes assignments to a
// worker address; a worker only ever runs what it explicitly leased.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// storageLocations reads the farm's storage locations on first use and keeps
// them for the rest of one lease batch or one sweep: the list does not depend
// on the task, so it is read once rather than once per task. It is not safe
// for concurrent use.
type storageLocations struct {
	st     store.StorageLocationStore
	list   []store.StorageLocation
	loaded bool
}

// newStorageLocations returns a storageLocations that reads from st.
func newStorageLocations(st store.StorageLocationStore) *storageLocations {
	return &storageLocations{st: st}
}

// get returns the storage locations, reading them on the first call. A failed
// read is not kept, so a later call reads again.
func (l *storageLocations) get(ctx context.Context) ([]store.StorageLocation, error) {
	if !l.loaded {
		list, err := l.st.ListStorageLocations(ctx)
		if err != nil {
			return nil, err
		}
		l.list, l.loaded = list, true
	}
	return l.list, nil
}

// marshalAssignMsg stamps the lease's attempt ID and time into msg and
// marshals it. assignedAt is the time the lease stored as the task's
// assigned_at, so the two agree.
func marshalAssignMsg(msg protocol.AssignMsg, attemptID string, assignedAt time.Time) ([]byte, error) {
	msg.AttemptID = attemptID
	msg.AssignedAt = assignedAt
	return json.Marshal(msg)
}

// buildAssignMsg builds the [protocol.AssignMsg] for a task, without its
// attempt ID. [leaseWalk.leaseTask] calls it before the lease, so a task
// whose assignment cannot be built for this worker is never leased to it.
//
// It receives the store-level task, worker, job, step, and queue records, the
// stall timeout resolved for the task ([ResolveStallTimeout]; 0 = off, which
// leaves every action's field unset), and the storage locations used to build
// the path map and resolve loc:// URIs.
// The task's parameters are copied, not rewritten, so the same task can be
// built again.
//
// An error is returned if the raw OpenJD template cannot be re-parsed (which
// should not happen in production since the template was validated at submission
// time), if the named step cannot be found in the template, or if a loc://
// reference cannot be resolved: a storage location that does not exist, or one
// with no root for the worker's compute location (an [*openjd.NoRootError]). A
// failure to read the storage locations wraps [errAssignStoreRead].
func buildAssignMsg(
	ctx context.Context,
	task store.Task,
	worker store.Worker,
	job store.Job,
	step store.Step,
	queue store.Queue,
	stallTimeout time.Duration,
	locs *storageLocations,
	exprLimits openjd.ExprLimits,
) (protocol.AssignMsg, error) {
	// ── Parse the raw OpenJD template ─────────────────────────────────────
	tmpl, stepTmpl, jobParams, err := parseAssignTemplate(job, step.Name, exprLimits)
	if err != nil {
		return protocol.AssignMsg{}, err
	}

	// ── Build the protocol message ─────────────────────────────────────────
	msg := protocol.AssignMsg{
		Version:       protocol.ProtocolVersion,
		Type:          protocol.TypeAssign,
		TaskID:        task.ID,
		JobID:         task.JobID,
		StepID:        task.StepID,
		TaskName:      task.Name,
		WorkerID:      worker.ID,
		Parameters:    maps.Clone(task.Parameters),
		JobParameters: jobParams,
	}

	// ── Isolation (queue run-as-user) ──────────────────────────────────────
	// Nil RunAsUser means no isolation; msg.Isolation must stay nil in that
	// case (never an empty struct with a blank username — see
	// [protocol.IsolationSpec]).
	if queue.RunAsUser != nil && *queue.RunAsUser != "" {
		spec := &protocol.IsolationSpec{User: *queue.RunAsUser}
		if queue.RunAsGroup != nil {
			spec.Group = *queue.RunAsGroup
		}
		msg.Isolation = spec
	}

	// ── Expression evaluation (EXPR extension) ──────────────────────────────
	// internal/openjd's validateLetExtension rejects any let: block unless
	// the template declares EXPR, so a template without EXPR has no Let. The
	// hasEXPR gate in populateEXPRFields keeps ParameterTypes and
	// JobParameterTypes (which base-spec templates also populate, since typed
	// parameterDefinitions are base-spec) off the wire for a base-spec
	// assignment, so a template without EXPR carries none of the EXPR fields;
	// see [protocol.AssignMsg.EXPR].
	hasEXPR := populateEXPRFields(&msg, tmpl, stepTmpl, job.Name, step.Name)

	// ── OnRun action and step-level embedded files ─────────────────────────
	stallSeconds := int(stallTimeout / time.Second)
	if stepTmpl.Script != nil {
		onRun := stepTmpl.Script.Actions.OnRun
		msg.OnRun = convertAction(&onRun, stallSeconds)
		msg.EmbeddedFiles = convertEmbeddedFiles(stepTmpl.Script.EmbeddedFiles)
	}

	// ── Log checks (SQI_LOG_CHECKS) ─────────────────────────────────────────
	// Nil for a step with no block, which keeps the key off the wire. The
	// lease gate (workerExtensionBlock) has already kept this task away from a
	// worker that does not enforce it.
	msg.LogChecks = convertLogChecks(stepTmpl.LogChecks)

	// ── Log progress (SQI_LOG_PROGRESS) ─────────────────────────────────────
	// Nil for a step with no block, which keeps the key off the wire.
	msg.LogProgress = convertLogProgress(stepTmpl)

	// ── Environments (job then step order, per OpenJD spec) ────────────────
	envs := make([]protocol.AssignEnvironment, 0,
		len(tmpl.JobEnvironments)+len(stepTmpl.StepEnvironments))
	for _, e := range tmpl.JobEnvironments {
		envs = append(envs, convertEnvironment(e, hasEXPR, false, stallSeconds))
	}
	for _, e := range stepTmpl.StepEnvironments {
		envs = append(envs, convertEnvironment(e, hasEXPR, true, stallSeconds))
	}
	msg.Environments = envs

	// ── Storage locations (read once per lease batch or sweep) ─────────────
	allLocs, err := locs.get(ctx)
	if err != nil {
		return protocol.AssignMsg{}, fmt.Errorf("list storage locations: %w: %w", errAssignStoreRead, err)
	}

	// ── PathMap (openjd mode) ──────────────────────────────────────────────
	// Build source→destination path-mapping rules for the worker's compute
	// location.  Workers write these to the OpenJD pathmapping-1.0
	// path_mapping.json file in the session working directory so that
	// applications with native OpenJD path-mapping support can translate paths
	// themselves.
	msg.PathMap = buildPathMap(allLocs, worker.ComputeLocation, hasEXPR)

	// ── Path-translation deliveries ────────────────────────────────────────
	msg.PathDeliveries = convertPathDeliveries(tmpl.PathTranslation)

	// ── Resolved-mode path translation ───────────────────────────
	// Replace any loc:// URI references in the command, args, task parameters,
	// and environment variables with concrete local paths for this worker.
	// This ensures workers with no OpenJD path-mapping support see only
	// concrete paths.
	stagesLocally := hasDelivery(msg.PathDeliveries, string(openjd.DeliveryStageLocally))
	if err := resolveLocURIsInMsg(&msg, allLocs, worker.ComputeLocation, stagesLocally); err != nil {
		return protocol.AssignMsg{}, fmt.Errorf("resolve loc:// URIs: %w", err)
	}

	// ── Staging manifest (uses already-resolved job parameters) ────────────
	if stagesLocally {
		msg.Staging = buildStagingManifest(tmpl, msg.JobParameters)
	}

	return msg, nil
}

// ── Template → protocol conversion helpers ────────────────────────────────────

// parseAssignTemplate re-parses job's stored template and returns it, its
// step named stepName, and the job's parameters. The FEATURE_BUNDLE_1
// format-string timeouts and cancelations of the job environments and that
// step are resolved with those parameters, as Submit resolved and checked
// them, so each action the assignment carries has the number of seconds the
// worker applies. lim must be the limits Submit enforced, so a template it
// accepted resolves here too.
func parseAssignTemplate(
	job store.Job, stepName string, lim openjd.ExprLimits,
) (*openjd.JobTemplate, *openjd.StepTemplate, map[string]string, error) {
	format := openjd.FormatYAML
	if job.TemplateFormat == store.TemplateFormatJSON {
		format = openjd.FormatJSON
	}
	tmpl, err := openjd.Parse([]byte(job.RawTemplate), format)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("re-parse template for job %s: %w", job.ID, err)
	}
	stepIdx := -1
	for i := range tmpl.Steps {
		if tmpl.Steps[i].Name == stepName {
			stepIdx = i
			break
		}
	}
	if stepIdx < 0 {
		return nil, nil, nil, fmt.Errorf("step %q not found in template for job %s", stepName, job.ID)
	}
	jobParams := buildJobParameters(tmpl, job)
	if err := openjd.ResolveActionTimings(tmpl, stepIdx, jobParams, job.Name, lim); err != nil {
		return nil, nil, nil, fmt.Errorf("resolve action timing for job %s: %w", job.ID, err)
	}
	return tmpl, &tmpl.Steps[stepIdx], jobParams, nil
}

// buildJobParameters returns the job-parameter values to carry in the
// assignment message so the worker can resolve {{Param.*}} format strings.
//
// When job.Parameters is non-empty, those bound values (caller-supplied values
// and applied defaults) are used directly.
//
// When job.Parameters is empty (a job row that stores no bound parameters, or
// a job with no declared parameters), the defaults are taken from the parsed
// template.
func buildJobParameters(tmpl *openjd.JobTemplate, job store.Job) map[string]string {
	// Prefer persisted bound values when available. Clone so downstream
	// resolution (e.g. loc:// rewriting in resolveLocURIsInMsg) never mutates
	// the caller's store.Job — or, with the in-memory fake, the shared map in
	// the store.
	if len(job.Parameters) > 0 {
		return maps.Clone(job.Parameters)
	}
	// Fallback: extract defaults from parameter definitions.
	if len(tmpl.ParameterDefinitions) == 0 {
		return nil
	}
	params := make(map[string]string, len(tmpl.ParameterDefinitions))
	for _, p := range tmpl.ParameterDefinitions {
		if p.Default != nil {
			params[p.Name] = *p.Default
		}
	}
	if len(params) == 0 {
		return nil
	}
	return params
}

// convertAction converts an [openjd.Action] to its protocol counterpart,
// stamping the stall timeout the task resolved to (0 = off). A nil pointer is
// returned as nil.
func convertAction(a *openjd.Action, stallSeconds int) *protocol.Action {
	if a == nil {
		return nil
	}
	pa := &protocol.Action{
		Command:             a.Command,
		Args:                a.Args,
		TimeoutSeconds:      a.TimeoutSeconds,
		StallTimeoutSeconds: stallSeconds,
	}
	if a.Cancelation != nil {
		pa.Cancelation = &protocol.CancelationMethod{
			Mode:                string(a.Cancelation.Mode),
			NotifyPeriodSeconds: a.Cancelation.NotifyPeriodSeconds,
		}
	}
	return pa
}

// convertLogChecks converts a step's [openjd.LogChecks] to its wire form. A nil
// block, and a block that holds neither list, are returned as nil.
func convertLogChecks(lc *openjd.LogChecks) *protocol.LogChecks {
	if lc == nil || (len(lc.FailOn) == 0 && len(lc.RequireLine) == 0) {
		return nil
	}
	return &protocol.LogChecks{
		FailOn:      slices.Clone(lc.FailOn),
		RequireLine: slices.Clone(lc.RequireLine),
	}
}

// convertLogProgress converts a step's [openjd.LogProgress] to its wire form,
// resolving the frame parameter the step's progress patterns measure against. A
// nil block, and a block that holds neither list, are returned as nil.
func convertLogProgress(s *openjd.StepTemplate) *protocol.LogProgress {
	lp := s.LogProgress
	if lp == nil || (len(lp.Progress) == 0 && len(lp.Status) == 0) {
		return nil
	}
	return &protocol.LogProgress{
		FrameParameter: s.LogProgressFrameParameter(),
		Progress:       slices.Clone(lp.Progress),
		Status:         slices.Clone(lp.Status),
	}
}

// convertEmbeddedFiles converts a slice of [openjd.EmbeddedFile] to the
// protocol representation.
func convertEmbeddedFiles(files []openjd.EmbeddedFile) []protocol.EmbeddedFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]protocol.EmbeddedFile, len(files))
	for i, f := range files {
		out[i] = protocol.EmbeddedFile{
			Name:      f.Name,
			Filename:  f.Filename,
			Data:      f.Data,
			Runnable:  f.Runnable,
			EndOfLine: f.EndOfLine,
		}
	}
	return out
}

// convertEnvironment converts an [openjd.Environment] to the protocol
// representation, merging its script embedded files and actions. hasEXPR
// gates copying the environment's let: block onto the wire — see
// [protocol.AssignEnvironment.Let]. stallSeconds is the stall timeout carried
// on each of its actions.
func convertEnvironment(e openjd.Environment, hasEXPR, isStepEnvironment bool, stallSeconds int) protocol.AssignEnvironment {
	ae := protocol.AssignEnvironment{
		Name:      e.Name,
		Variables: e.Variables,
	}
	if e.Script != nil {
		ae.OnEnter = convertAction(e.Script.Actions.OnEnter, stallSeconds)
		ae.OnExit = convertAction(e.Script.Actions.OnExit, stallSeconds)
		ae.EmbeddedFiles = convertEmbeddedFiles(e.Script.EmbeddedFiles)
		if hasEXPR {
			ae.Let = e.Script.Let
		}
	}
	// StepEnvironment distinguishes a step-level environment from a job-level
	// one for the worker's phase-3 symbol-table builder (Step.Name is legal
	// in a step environment's script, per Template Schemas §3.6.2, but not in
	// a job environment's; see protocol.AssignEnvironment.StepEnvironment).
	// Gated on hasEXPR like every other EXPR-only field, so a base-spec
	// assignment does not carry it.
	ae.StepEnvironment = hasEXPR && isStepEnvironment
	return ae
}

// populateEXPRFields sets msg's EXPR flag and, only when the template
// declares the EXPR extension, its step-level let blocks, declared
// parameter-type maps, and the job's/step's own declared names (jobName,
// stepName — store.Job.Name and store.Step.Name at the caller, threaded
// through rather than re-derived here since buildAssignMsg already has
// both records). Returns hasEXPR so the caller can gate the EXPR-only
// environment let blocks it assembles afterward without re-deriving the same
// flag.
func populateEXPRFields(
	msg *protocol.AssignMsg, tmpl *openjd.JobTemplate, stepTmpl *openjd.StepTemplate, jobName, stepName string,
) bool {
	hasEXPR := declaresEXPR(tmpl)
	msg.EXPR = hasEXPR
	if !hasEXPR {
		return false
	}
	msg.StepTemplateLet = stepTmpl.Let
	if stepTmpl.Script != nil {
		msg.StepScriptLet = stepTmpl.Script.Let
	}
	msg.ParameterTypes = buildParameterTypes(stepTmpl)
	msg.JobParameterTypes = buildJobParameterTypes(tmpl)
	msg.JobName = jobName
	msg.StepName = stepName
	return true
}

// declaresEXPR reports whether tmpl declares the EXPR extension
// (extensions: [EXPR]). Mirrors internal/openjd's own gate for the identical
// question — exprcheck.go's checkTemplateExpressions tests
// tmpl.hasExtension("EXPR"), which is unexported and therefore not callable
// from this package; JobTemplate.Extensions is exported, so the check is
// duplicated here rather than exported solely for this one caller.
func declaresEXPR(tmpl *openjd.JobTemplate) bool {
	return slices.Contains(tmpl.Extensions, "EXPR")
}

// buildJobParameterTypes returns the declared OpenJD type of each job
// parameter from tmpl's parameterDefinitions, keyed by parameter name. See
// [protocol.AssignMsg.JobParameterTypes].
func buildJobParameterTypes(tmpl *openjd.JobTemplate) map[string]string {
	if len(tmpl.ParameterDefinitions) == 0 {
		return nil
	}
	types := make(map[string]string, len(tmpl.ParameterDefinitions))
	for _, p := range tmpl.ParameterDefinitions {
		types[p.Name] = string(p.Type)
	}
	return types
}

// buildParameterTypes returns the declared OpenJD type of each task
// parameter from the step's taskParameterDefinitions, keyed by parameter
// name. See [protocol.AssignMsg.ParameterTypes].
func buildParameterTypes(stepTmpl *openjd.StepTemplate) map[string]string {
	if stepTmpl.ParameterSpace == nil || len(stepTmpl.ParameterSpace.TaskParameterDefinitions) == 0 {
		return nil
	}
	defs := stepTmpl.ParameterSpace.TaskParameterDefinitions
	types := make(map[string]string, len(defs))
	for _, p := range defs {
		types[p.Name] = string(p.Type)
	}
	return types
}

// buildPathMap builds the ordered list of OpenJD path-mapping rules from all
// registered storage locations for the given compute location.
//
// For each location that has both a "default" root and a compute-location-
// specific root (and the two differ), a rule is emitted whose SourcePath is the
// default root, DestinationPath is the compute-location-specific root, and
// SourcePathFormat is the OpenJD enum derived from the source root via
// [detectPathFormat] (URI for a URI root in a job that declares EXPR, WINDOWS
// for drive-letter/backslash paths, else POSIX).
// This allows workers on non-default compute locations to translate canonical
// paths transparently.
//
// Locations that only have a "default" root are omitted — their canonical
// paths are already correct and no translation is needed.
func buildPathMap(locs []store.StorageLocation, computeLocation string, exprJob bool) []protocol.PathMapRule {
	var rules []protocol.PathMapRule
	for _, loc := range locs {
		defaultRoot, hasDefault := loc.Roots["default"]
		if !hasDefault || defaultRoot == "" {
			continue
		}

		// Find the compute-location-specific root.
		destRoot := defaultRoot
		if computeLocation != "" {
			if r, ok := loc.Roots[computeLocation]; ok && r != "" {
				destRoot = r
			}
		}

		// Only emit a rule when translation is needed.
		if destRoot == defaultRoot {
			continue
		}

		rules = append(rules, protocol.PathMapRule{
			SourcePathFormat: detectPathFormat(defaultRoot, exprJob),
			SourcePath:       defaultRoot,
			DestinationPath:  destRoot,
		})
	}
	return rules
}

// detectPathFormat returns the OpenJD pathmapping source-path-format enum for
// p: "URI" for a path with a URI scheme (e.g. "s3://bucket/prefix" or
// "https://host/path"; the EXPR path grammar's rule, [expr.IsURIPath]) in a
// job that declares EXPR, because "URI" is a source_path_format only under the
// EXPR extension; otherwise [protocol.DetectSourceFormat]'s WINDOWS or POSIX.
//
// The label reaches path_mapping.json, for OpenJD-aware applications, and the
// worker's EXPR path-mapping engine, which matches a URI source by string
// prefix on a "/" boundary with no normalization. sqi's own substitution
// (pathmap.Apply) is format-agnostic and keys solely on the literal SourcePath
// string.
func detectPathFormat(p string, exprJob bool) string {
	if exprJob && expr.IsURIPath(p) {
		return "URI"
	}
	return protocol.DetectSourceFormat(p)
}

// resolveLocURIsInParamValue concretizes loc:// URIs in one job-parameter
// value, dispatching on the parameter's declared type.
//
// A scalar is resolved by substring replacement. A LIST[*] value is canonical
// JSON, where substring replacement would splice the resolved path inside a
// JSON string literal, and a Windows path's backslashes are not legal JSON
// escapes. So a list is decoded, resolved element by element, and re-encoded
// through the same codec that produced it.
func resolveLocURIsInParamValue(
	value, declaredType string, resolve func(name, relPath string) (string, error),
) (string, error) {
	if !openjd.IsListParamTypeName(declaredType) {
		return openjd.ResolveLocURIs(value, resolve)
	}

	elems, err := openjd.DecodeListParamValue(value)
	if err != nil {
		return "", fmt.Errorf("list parameter value: %w", err)
	}
	changed := false
	for i, e := range elems {
		s, ok := e.(string)
		if !ok {
			continue // a non-string element cannot carry a loc:// URI
		}
		resolved, err := openjd.ResolveLocURIs(s, resolve)
		if err != nil {
			return "", err
		}
		if resolved != s {
			elems[i] = resolved
			changed = true
		}
	}
	if !changed {
		return value, nil
	}
	return openjd.EncodeListParamValue(elems)
}

// unstagedObjectStoreError is resolveLocURIsInMsg's error when a loc://
// reference resolves to an s3:// root for the worker's compute location and the
// job does not enable the stage_locally delivery. sqi never reads object
// storage itself, so the task would be handed a URI its application cannot
// open; failing the assignment says why instead. Only a reference sqi resolves
// is refused: an s3:// URI the template or a parameter value spells out is
// ordinary path text and passes through, as OpenJD passes an unmapped URI.
//
// The test is [openjd.IsS3Root], not the general URI test detectPathFormat
// uses: s3:// is the only object-store scheme a storage location accepts as a
// root (any other root is treated as a filesystem path).
type unstagedObjectStoreError struct {
	Path string // the s3:// path the reference resolved to
}

func (e *unstagedObjectStoreError) Error() string {
	return fmt.Sprintf("resolved path %q is an object-store URI but stage_locally is not enabled for this job; "+
		"enable the SQI_PATH_TRANSLATION stage_locally delivery or use a filesystem/mounted root", e.Path)
}

// locResolver returns the function that turns one loc:// reference (the
// location name and the relative path after it) into a concrete path for a
// worker in computeLocation. It fails for a location that does not exist, for
// one with no root for computeLocation ([*openjd.NoRootError]) and, unless
// stagesLocally, for one whose root there is an s3:// URI
// ([*unstagedObjectStoreError]).
func locResolver(
	locs []store.StorageLocation, computeLocation string, stagesLocally bool,
) func(name, relPath string) (string, error) {
	locMap := make(map[string]store.StorageLocation, len(locs))
	for _, loc := range locs {
		locMap[loc.Name] = loc
	}
	return func(name, relPath string) (string, error) {
		loc, ok := locMap[name]
		if !ok {
			return "", fmt.Errorf("storage location %q not found", name)
		}
		root, err := openjd.ResolveRoot(name, loc.Roots, computeLocation)
		if err != nil {
			return "", err
		}
		path := openjd.JoinPath(root, relPath)
		if openjd.IsS3Root(root) && !stagesLocally {
			return "", &unstagedObjectStoreError{Path: path}
		}
		return path, nil
	}
}

// resolveLocURIsInMsg rewrites all loc:// URI references inside msg in-place.
// It covers the OnRun action command/args, all environment variables and
// embedded-file data in every AssignEnvironment, and all task parameter values.
// A reference that resolves to an s3:// root fails with an
// [*unstagedObjectStoreError] unless stagesLocally (the job enables the
// stage_locally delivery).
func resolveLocURIsInMsg(
	msg *protocol.AssignMsg,
	locs []store.StorageLocation,
	computeLocation string,
	stagesLocally bool,
) error {
	resolve := locResolver(locs, computeLocation, stagesLocally)

	// Resolve job parameters. A PATH job parameter whose value (or applied
	// default) is a loc:// URI must be concretized here, server-side; otherwise
	// the worker would splice the raw URI into a {{Param.*}} expansion. The map
	// is a clone (see buildJobParameters), so this in-place rewrite is safe.
	// Keys are visited in order, so a message with several unresolvable
	// references always reports the same one.
	for _, k := range slices.Sorted(maps.Keys(msg.JobParameters)) {
		v := msg.JobParameters[k]
		resolved, err := resolveLocURIsInParamValue(v, msg.JobParameterTypes[k], resolve)
		if err != nil {
			return fmt.Errorf("job parameter %q: %w", k, err)
		}
		msg.JobParameters[k] = resolved
	}

	// Resolve task parameters.
	for _, k := range slices.Sorted(maps.Keys(msg.Parameters)) {
		v := msg.Parameters[k]
		resolved, err := openjd.ResolveLocURIs(v, resolve)
		if err != nil {
			return fmt.Errorf("parameter %q: %w", k, err)
		}
		msg.Parameters[k] = resolved
	}

	// Resolve OnRun action.
	if msg.OnRun != nil {
		if err := resolveAction(msg.OnRun, resolve); err != nil {
			return fmt.Errorf("onRun: %w", err)
		}
	}

	// Resolve embedded files (step-level).
	for i := range msg.EmbeddedFiles {
		resolved, err := openjd.ResolveLocURIs(msg.EmbeddedFiles[i].Data, resolve)
		if err != nil {
			return fmt.Errorf("embedded file %q: %w", msg.EmbeddedFiles[i].Name, err)
		}
		msg.EmbeddedFiles[i].Data = resolved
	}

	// Resolve environments.
	for i := range msg.Environments {
		if err := resolveEnvironment(&msg.Environments[i], resolve); err != nil {
			return fmt.Errorf("environment %q: %w", msg.Environments[i].Name, err)
		}
	}

	return nil
}

// convertPathDeliveries maps the parsed SQI_PATH_TRANSLATION block to the
// protocol delivery set, or the implicit default when the extension is absent.
func convertPathDeliveries(pt *openjd.PathTranslation) []protocol.PathDelivery {
	src := openjd.DefaultPathDeliveries()
	if pt != nil {
		src = pt.Deliveries
	}
	out := make([]protocol.PathDelivery, len(src))
	for i, d := range src {
		out[i] = protocol.PathDelivery{Kind: string(d.Kind), Pattern: d.Pattern, Variable: d.Variable}
	}
	return out
}

func hasDelivery(ds []protocol.PathDelivery, kind string) bool {
	for _, d := range ds {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

// buildStagingManifest produces a StageEntry per job-level PATH parameter that
// declares a dataFlow direction (IN/OUT/INOUT). NONE/undirected params and
// non-PATH params are skipped. The path value is taken from the already
// loc://-resolved job parameters.
func buildStagingManifest(tmpl *openjd.JobTemplate, jobParams map[string]string) []protocol.StageEntry {
	var out []protocol.StageEntry
	for _, p := range tmpl.ParameterDefinitions {
		isPath := p.Type == openjd.JobParamTypePath
		isListPath := p.Type == openjd.JobParamTypeListPath
		if !isPath && !isListPath {
			continue
		}
		dir := string(p.DataFlow)
		if dir != "IN" && dir != "OUT" && dir != "INOUT" {
			continue
		}
		val, ok := jobParams[p.Name]
		if !ok || val == "" {
			continue
		}

		for _, path := range stagedPaths(val, isListPath) {
			out = append(out, protocol.StageEntry{
				Path:       path,
				Direction:  dir,
				ObjectType: string(p.ObjectType),
			})
		}
	}
	return out
}

// stagedPaths returns the concrete paths one parameter value contributes: the
// value itself for a scalar PATH, or one per element for a LIST[PATH].
//
// A list value that does not decode contributes nothing rather than failing the
// whole assignment: it was validated at submission, so reaching here malformed
// means something upstream is wrong, and dropping the dispatch of every other
// parameter is a worse outcome than staging one fewer file. A non-string
// element is skipped for the same reason.
func stagedPaths(value string, isList bool) []string {
	if !isList {
		return []string{value}
	}
	elems, err := openjd.DecodeListParamValue(value)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(elems))
	for _, e := range elems {
		if s, ok := e.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// resolveAction rewrites loc:// URIs in an action's command and args.
func resolveAction(a *protocol.Action, resolve func(string, string) (string, error)) error {
	if a == nil {
		return nil
	}
	cmd, err := openjd.ResolveLocURIs(a.Command, resolve)
	if err != nil {
		return fmt.Errorf("command: %w", err)
	}
	a.Command = cmd

	for i, arg := range a.Args {
		resolved, err := openjd.ResolveLocURIs(arg, resolve)
		if err != nil {
			return fmt.Errorf("arg[%d]: %w", i, err)
		}
		a.Args[i] = resolved
	}
	return nil
}

// resolveEnvironment rewrites loc:// URIs in an environment's variables,
// embedded files, and lifecycle actions.
func resolveEnvironment(
	e *protocol.AssignEnvironment,
	resolve func(string, string) (string, error),
) error {
	for k, v := range e.Variables {
		resolved, err := openjd.ResolveLocURIs(v, resolve)
		if err != nil {
			return fmt.Errorf("variable %q: %w", k, err)
		}
		e.Variables[k] = resolved
	}
	for i := range e.EmbeddedFiles {
		resolved, err := openjd.ResolveLocURIs(e.EmbeddedFiles[i].Data, resolve)
		if err != nil {
			return fmt.Errorf("embedded file %q: %w", e.EmbeddedFiles[i].Name, err)
		}
		e.EmbeddedFiles[i].Data = resolved
	}
	if err := resolveAction(e.OnEnter, resolve); err != nil {
		return fmt.Errorf("onEnter: %w", err)
	}
	if err := resolveAction(e.OnExit, resolve); err != nil {
		return fmt.Errorf("onExit: %w", err)
	}
	return nil
}
