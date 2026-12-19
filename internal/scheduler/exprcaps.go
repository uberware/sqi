// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// exprcaps.go enforces the one invariant that spans the two binaries: a
// worker's OpenJD EXPR evaluation caps must not be tighter than the server's,
// or a job the server accepts fails on the worker — after submission, once per
// task, naming a budget the submitter never saw.
//
// Both sides are operator configuration, so a test relating the two binaries'
// default constants (internal/openjd's TestTemplateBudget_WorkerCapIsNotTighter)
// cannot enforce it on a running farm.
//
// The worker advertises the caps it enforces in its registration message; the
// server persists them on the worker record ([store.WorkerExprLimits]); and the
// scheduler does not dispatch an EXPR job to a worker whose advertised caps are
// below this server's configured limits. The reason string is also what the
// unschedulable sweep writes onto the task, so an operator sees the cause on
// the job.
//
// The check is at dispatch, not at submission: rejecting at submission would
// make acceptance depend on which workers are online and defeat per-worker
// sizing. At dispatch a capable worker still runs the job.
//
// Only EXPR jobs are withheld, because the caps bound nothing but phase-3 EXPR
// evaluation; the worker keeps running base-spec work.
//
// Worker >= server is necessary, not sufficient. Phase 3 evaluates concrete
// values where phase 2 had placeholders, so the same expression can cost more
// on the worker than it did at submission (the worker's default operation
// budget is 100x the server's and its memory budget 20x). This gate covers
// misconfiguration, not costs that come from the values themselves.

import (
	"strings"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
)

// jobUsesEXPR reports whether job declares the OpenJD EXPR extension. For a
// job row that records its declared extensions (jobs.declared_extensions,
// parsed and registry-validated by internal/openjd at submission) the answer
// is exact.
//
// It costs no extra query: the column is on jobCols, and the lease walk takes
// the declared extensions from the [store.ReadyStep] row, reading the job only
// when the row records none.
//
// A row whose column holds the default empty string records nothing and falls back to the
// byte scan in [jobMayUseEXPR]. A recorded empty list ('[]') means the template
// declares no extensions and does not fall back.
func jobUsesEXPR(job store.Job) bool {
	if declared, recorded := job.DeclaresExtension(openjd.ExtensionEXPR); recorded {
		return declared
	}
	return jobMayUseEXPR(job)
}

// jobMayUseEXPR is the fallback for a job row that records no declared
// extensions (see [jobUsesEXPR]). It reports whether job's raw template
// contains both the bytes "EXPR" and the bytes "extensions", the key any
// declaration must sit under. It is a heuristic and can be wrong in both
// directions.
//
// Authoring tools spell a declaration literally (`extensions: [EXPR]` /
// `"extensions":["EXPR"]`). Over the vendored conformance corpus it matches
// every EXPR fixture that declares the extension and none of the base or
// TASK_CHUNKING fixtures.
//
// Requiring "extensions" as well as "EXPR" keeps a base-spec template that
// mentions EXPR in a comment or an environment variable name (such as
// HOUDINI_EXPR_CACHE) from matching; such a template would otherwise be
// withheld from every short worker with a reason naming limits it does not
// use. A line-scoped check would miss the block-sequence form, which puts the
// value on its own line.
//
// False positive: a template that declares another extension and separately
// mentions EXPR. Its work is withheld, never wrongly dispatched.
//
// False negative: a declaration is a decoded string, not a byte sequence: YAML's
// "EXP\x52" and JSON's "\u0045XPR" both decode to EXPR, are accepted by
// openjd.Parse, and are stored verbatim in store.Job.RawTemplate, so this
// returns false for them (an escaped "extensions" key likewise). The job can
// then be dispatched to a worker that cannot run it, and its tasks fail. No
// authoring tool writes such a spelling, and only the submitter's own tasks
// are affected.
//
// Treating an unrecorded row as "declares nothing" instead would dispatch
// every such EXPR job to short workers, and parsing the document per
// job per lease request costs more than the failure it prevents.
func jobMayUseEXPR(job store.Job) bool {
	return strings.Contains(job.RawTemplate, openjd.ExtensionEXPR) &&
		strings.Contains(job.RawTemplate, extensionsKey)
}

// extensionsKey is the top-level template key every extension declaration sits
// under, the one internal/openjd's parse.go reads (`getStringSlice(raw,
// "extensions")`). It is a literal because this file matches bytes in the raw
// document, not a decoded field.
const extensionsKey = "extensions"

// exprCapsBlock returns "" when a worker whose shortfall is workerShortfall may
// be given job, or the operator-facing reason it may not.
//
// workerShortfall is [openjd.WorkerExprShortfall] for that worker, taken as a
// parameter rather than recomputed because it depends only on the worker and
// this server's configuration, constant for a whole lease walk, while this
// function is called once per row the walk judges. On a misconfigured farm it
// formats up to five sentences, so [Scheduler.newLeaseWalk] computes it
// once before the walk. The template scan runs only when the shortfall is
// non-empty.
//
// It is reached through [workerCompatBlock], which both callers need:
// [leaseWalk.judgeRow] withholds the task, and
// [Scheduler.evaluateSchedulability] gives the operator the same reason,
// written onto the task by the unschedulable sweep.
func exprCapsBlock(workerShortfall string, job store.Job) string {
	if workerShortfall == "" || !jobUsesEXPR(job) {
		return ""
	}
	return workerShortfall
}

// workerExprShortfall is [openjd.WorkerExprShortfall] for worker, against the
// limits this server accepts templates under.
func (s *Scheduler) workerExprShortfall(worker store.Worker) string {
	return openjd.WorkerExprShortfall(worker.ExprLimits, s.cfg.ExprLimits)
}
