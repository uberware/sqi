// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"slices"
	"sort"
)

// Origin distinguishes an upstream OpenJD extension from one defined by sqi.
type Origin string

const (
	// OriginOfficial marks an extension defined by the upstream OpenJD spec.
	OriginOfficial Origin = "official"
	// OriginVendor marks an extension defined by sqi. Vendor extension names
	// must carry the SQI_ prefix so they cannot collide with a future official
	// OpenJD name.
	OriginVendor Origin = "vendor"
)

// Extension status values. Status is the second half of the registration gate:
// validateExtensions accepts an extension only when it is both present in the
// registry and marked supported.
//
// The split lets a partially implemented extension be present, so the
// conformance harness can drive it through the real parse and validate path,
// while production rejects it with a stated reason.
const (
	// StatusSupported means the extension is fully implemented and accepted.
	StatusSupported = "supported"
	// StatusInProgress means the extension is registered for conformance
	// scoring but is not accepted: some required part of it is unimplemented.
	StatusInProgress = "in-progress"
)

// Extension is one entry in the supported-extension registry.
type Extension struct {
	// Name is the OpenJD extension identifier, matching [A-Z_0-9]{3,128}.
	Name string
	// Origin is official (upstream OpenJD) or vendor (sqi-defined).
	Origin Origin
	// Status is the implementation status, e.g. "supported".
	Status string
	// Summary is a one-line description.
	Summary string
	// DocPath points at the extension's contribution doc, repo-relative.
	DocPath string
	// StepBlock marks an extension whose configuration is a block keyed by the
	// extension's own name on each STEP (e.g. SQI_LOG_CHECKS), rather than a
	// block at the top level of the template (SQI_PATH_TRANSLATION). A StepBlock
	// name is therefore not a legal top-level key.
	StepBlock bool
	// WorkerEnforced marks an extension the worker must enforce at run time.
	// A worker that does not advertise support must not be handed a job that
	// declares one, because it would run the task with the check silently off.
	WorkerEnforced bool
}

// registry is the set of OpenJD extension names sqi knows about, keyed by name
// (case-sensitive). Presence alone is not enough for validateExtensions to
// accept a declared extension: the entry's Status must also be
// StatusSupported. validateExtensions rejects any declared extension not
// present here at all.
//
//   - TASK_CHUNKING: chunked integer task parameters (CHUNK[INT]); implemented
//     in expand.go.
//   - REDACTED_ENV_VARS: the openjd_redacted_env stdout directive; implemented
//     in internal/worker/openjd/envdirective.go and internal/worker/session.
//   - SQI_CHUNK_BOUNDS: derives Task.Param.<name>.Start/.End for CHUNK[INT]
//     parameters; implemented in expand.go (DeriveChunkBounds) and wired in
//     submit.go.
//   - SQI_LOG_CHECKS: a step-level failOn/requireLine block, parsed in
//     logchecks.go and enforced by the worker's executor.
//   - SQI_LOG_PROGRESS: a step-level progress/status block, parsed and validated
//     in logprogress.go and applied by the worker's OpenJD interceptor; not
//     worker-enforced.
//   - EXPR: the OpenJD expression language; implemented across internal/openjd
//     (scope model, checker, resolver), internal/openjd/expr and
//     internal/worker/fmtres. See that entry's own comment.
//   - FEATURE_BUNDLE_1: raised limits, format-string timeouts, cancelations
//     and amount bounds, endOfLine and the SimpleAction sugar; implemented in
//     featurebundle1.go, simpleaction.go and actiontiming.go. The sugar is
//     expanded into an ordinary script when the template is parsed and every
//     format string is resolved before a task is assigned; the worker applies
//     endOfLine AUTO (internal/worker/session), so it is worker-enforced.
//
// Read-only after initialisation.
var registry = map[string]Extension{
	"TASK_CHUNKING": {
		Name:    "TASK_CHUNKING",
		Origin:  OriginOfficial,
		Status:  StatusSupported,
		Summary: "Chunked integer task parameters (CHUNK[INT]).",
		DocPath: "docs/openjd-extensions/task-chunking.md",
	},
	"REDACTED_ENV_VARS": {
		Name:    "REDACTED_ENV_VARS",
		Origin:  OriginOfficial,
		Status:  StatusSupported,
		Summary: "openjd_redacted_env stdout directive; redacts a var's value from logs.",
		DocPath: "docs/openjd-extensions/redacted-env-vars.md",
	},
	"SQI_PATH_TRANSLATION": {
		Name:    "SQI_PATH_TRANSLATION",
		Origin:  OriginVendor,
		Status:  StatusSupported,
		Summary: "Per-product path-delivery checklist (swap/file/flags/env/stage).",
		DocPath: "docs/openjd-extensions/path-translation.md",
	},
	"SQI_CHUNK_BOUNDS": {
		Name:    "SQI_CHUNK_BOUNDS",
		Origin:  OriginVendor,
		Status:  StatusSupported,
		Summary: "Exposes a CHUNK[INT] chunk's first/last integer as Task.Param.<name>.Start/.End.",
		DocPath: "docs/openjd-extensions/sqi-chunk-bounds.md",
	},
	ExtensionLogChecks: {
		Name:           ExtensionLogChecks,
		Origin:         OriginVendor,
		Status:         StatusSupported,
		Summary:        "Step-level log checks: fail a task on a log pattern or a missing success line.",
		DocPath:        "docs/openjd-extensions/sqi-log-checks.md",
		StepBlock:      true,
		WorkerEnforced: true,
	},
	ExtensionLogProgress: {
		Name:      ExtensionLogProgress,
		Origin:    OriginVendor,
		Status:    StatusSupported,
		Summary:   "Step-level log progress: report task progress and status text from log lines.",
		DocPath:   "docs/openjd-extensions/sqi-log-progress.md",
		StepBlock: true,
	},
	// EXPR is the OpenJD expression language extension. It may be
	// StatusSupported only as a whole: the extension permits no partial
	// implementation, and section 1.2.2 makes the BOOL, RANGE_EXPR and
	// LIST[*] job parameter types part of it alongside the expression
	// language itself.
	ExtensionEXPR: {
		Name:    ExtensionEXPR,
		Origin:  OriginOfficial,
		Status:  StatusSupported,
		Summary: "Python-subset expression language in format strings.",
		DocPath: "docs/openjd-extensions/expr.md",
	},
	ExtensionFeatureBundle1: {
		Name:    ExtensionFeatureBundle1,
		Origin:  OriginOfficial,
		Status:  StatusSupported,
		Summary: "Raised limits, format-string timeouts and amounts, endOfLine, and python/bash/cmd/powershell/node actions.",
		DocPath: "docs/openjd-extensions/feature-bundle-1.md",
		// An embedded file's endOfLine AUTO, the extension's default, is the
		// worker host's own line ending; a worker without the extension writes
		// the data unchanged.
		WorkerEnforced: true,
	},
}

// ExtensionEXPR is the registry name of the OpenJD expression-language
// extension.
//
// Exported for internal/scheduler, which decides per lease request whether a
// job needs a worker capable of phase-3 expression evaluation. It compares this
// name against the extension list [Submitter.Submit] persists on the job row.
// For a job row that records no list (the column was added in migration
// 00027), the scheduler falls back to scanning the raw template for these
// bytes, a heuristic whose two error directions are described in that
// package's exprcaps.go.
const ExtensionEXPR = "EXPR"

// ExtensionFeatureBundle1 is the registry name of the OpenJD FEATURE_BUNDLE_1
// extension (RFC 0004).
const ExtensionFeatureBundle1 = "FEATURE_BUNDLE_1"

// ExtensionLogChecks is the registry name of the sqi-defined step-level
// log-check extension.
const ExtensionLogChecks = "SQI_LOG_CHECKS"

// ExtensionLogProgress is the registry name of the sqi-defined step-level
// log-progress extension.
const ExtensionLogProgress = "SQI_LOG_PROGRESS"

// WorkerEnforcedExtensions returns the sorted names of the registered
// extensions the worker enforces at run time. Workers advertise the subset they
// support at registration; the scheduler withholds a job declaring one from a
// worker that does not.
//
// The slice is computed once, from the read-only registry, and shared: the
// scheduler calls this for every lease candidate, so it must not allocate.
// Callers must not modify it.
func WorkerEnforcedExtensions() []string {
	return workerEnforcedExtensions
}

// workerEnforcedExtensions is [WorkerEnforcedExtensions]'s result. Package
// initialization runs it after registry, which it depends on.
var workerEnforcedExtensions = computeWorkerEnforcedExtensions()

func computeWorkerEnforcedExtensions() []string {
	var out []string
	for name, ext := range registry {
		if ext.WorkerEnforced {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	// Cap at the length, so an append by a caller copies rather than writing
	// into the shared backing array.
	return slices.Clip(out)
}

// LookupExtension returns the registry entry for name and whether it exists.
func LookupExtension(name string) (Extension, bool) {
	ext, ok := registry[name]
	return ext, ok
}
