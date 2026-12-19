// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

// workerexprcaps.go holds the comparison between a worker's advertised OpenJD
// EXPR evaluation caps and this server's openjd.expr_* limits. The scheduler
// uses it to withhold EXPR work from a worker whose caps undercut the server's
// (internal/scheduler/exprcaps.go explains the invariant), and the REST API
// uses the same function to show that verdict on the worker, so the two can
// never disagree.

import (
	"fmt"
	"strings"

	"github.com/uberware/sqi/internal/store"
)

// assumedWorkerExprCaps is what a worker that advertises no caps is assumed to
// enforce: the worker defaults, fmtres.DefaultExprLimits().
//
// A worker that advertises caps always reports positive values (its
// configuration layer rejects 0 and registration normalizes before
// publishing), so a zero means the worker sent none. Reading it as 0 would
// refuse the worker everything; reading it as unlimited would fail open.
//
// fmtres's TestExprLimits_DefaultsMatchLiteralValues pins
// fmtres.DefaultExprLimits() to these numbers, and
// TestWorkerExprCapsOrDefaults_UnadvertisedAreTheWorkerDefaults pins this copy
// against fmtres.
//
// They are duplicated rather than imported so the server binary does not link
// the worker's evaluator.
var assumedWorkerExprCaps = store.WorkerExprLimits{
	OperationLimit:          1_000_000,
	MemoryLimit:             20_000_000,
	AssignmentPositions:     10_000,
	AssignmentRetainedBytes: 20_000_000,
	LetRetainedBytes:        10_000_000,
}

// WorkerExprCapsOrDefaults replaces every unadvertised (<= 0) cap with the value
// in [assumedWorkerExprCaps].
func WorkerExprCapsOrDefaults(c store.WorkerExprLimits) store.WorkerExprLimits {
	d := assumedWorkerExprCaps
	c.OperationLimit = orDefault(c.OperationLimit, d.OperationLimit)
	c.MemoryLimit = orDefault(c.MemoryLimit, d.MemoryLimit)
	c.AssignmentPositions = orDefault(c.AssignmentPositions, d.AssignmentPositions)
	c.AssignmentRetainedBytes = orDefault(c.AssignmentRetainedBytes, d.AssignmentRetainedBytes)
	c.LetRetainedBytes = orDefault(c.LetRetainedBytes, d.LetRetainedBytes)
	return c
}

// orDefault returns v, or d when v is unset (<= 0).
func orDefault(v, d int64) int64 {
	if v <= 0 {
		return d
	}
	return v
}

// WorkerExprShortfall returns "" when caps can run everything srv accepts, or an
// operator-facing description of every dimension where they cannot.
//
// srv must already be normalized ([ExprLimits.Normalized]); the
// scheduler normalizes once, in its New, and the REST API once per handler.
//
// The comparison is >=, so a worker configured to exactly the server's value
// passes: the relation is "not tighter", not "strictly wider".
//
// Each dimension pairs a server-side budget with the worker-side budget that
// meters the same quantity one phase later:
//
//	openjd.expr_template_positions       <= expr.assignment_positions
//	openjd.expr_operation_limit          <= expr.operation_limit
//	openjd.expr_memory_limit             <= expr.memory_limit
//	openjd.expr_template_retained_bytes  <= expr.assignment_retained_bytes
//	openjd.expr_template_retained_bytes  <= expr.let_retained_bytes
//
// The first is a true subset relation: an assignment resolves a subset of the
// template's positions, and a position is a position on both sides. The others
// relate budgets over the same quantity at different scopes (one evaluation,
// one symbol table, one assignment, one template walk), where the worker's
// value is also inflated by concrete data, so they are necessary conditions,
// not guarantees. See internal/scheduler/exprcaps.go's file header.
//
// The fifth pairing has no exact counterpart. expr.let_retained_bytes bounds
// one phase-3 symbol table, a scope the server does not meter.
// openjd.expr_template_retained_bytes is the cumulative size of every let:
// binding the whole template walk retains, so for any accepted template the
// let bindings in any one of its tables fit under it.
//
// That bounds the let bindings only. The server charges the net delta a let:
// block adds (exprcheck.go's stepLet diff and the script blocks' before/after
// subtraction); the worker meters the whole table it binds into, including
// Task.Param.*, Task.File.*, Session.* and Env.File.*. A 3 MB string parameter
// puts a table at about 6 MB before any binding is evaluated (see
// evalLetBindings), and the server never charges that. A worker set exactly at
// openjd.expr_template_retained_bytes can therefore still fail an accepted job
// on its parameters alone.
//
// The comparison is conservative: a template that spreads the template-wide
// budget across many steps needs far less in any one table, so a worker can be
// withheld work no single table of it would exceed. The
// assignment_retained_bytes pairing has the same property. A refusal naming
// both keys is preferred to a per-task failure after acceptance.
//
// openjd.expr_memory_limit, the largest single value one evaluation may hold,
// is not a sound counterpart because a table accumulates. At the defaults
// (memory 1,000,000; template retained 10,000,000) a worker at the
// expr.let_retained_bytes floor of 1,000,000 would pass that comparison, while
// a let: block of eight 1,000,000-byte bindings is accepted by this server and
// rejected on that worker at the second binding. Template Schemas section 3.6
// allows 50 bindings per block, so the sufficient form would be
// 50 x openjd.expr_memory_limit: 500,000,000 at the server's ceiling, above
// fmtres.MaxExprLetRetainedBytes (100,000,000), so no legal worker
// configuration could satisfy it. The template-wide budget is satisfiable at
// every legal server setting (both ceilings are 100,000,000) and is the
// tightest server-side quantity that upper-bounds one table's let bindings.
//
// As with the other pairings, a job whose own parameters are large, or whose
// bindings grow once resolved, can still exceed a worker that passes.
func WorkerExprShortfall(caps store.WorkerExprLimits, srv ExprLimits) string {
	c := WorkerExprCapsOrDefaults(caps)

	var short []string
	if c.AssignmentPositions < srv.TemplatePositions {
		short = append(short, fmt.Sprintf(
			"resolves at most %d expression positions per assignment but this server accepts "+
				"templates costing up to %d (expr.assignment_positions vs openjd.expr_template_positions)",
			c.AssignmentPositions, srv.TemplatePositions,
		))
	}
	if c.OperationLimit < srv.SubmissionOperations {
		short = append(short, fmt.Sprintf(
			"allows %d operations per expression evaluation but this server accepts expressions "+
				"costing up to %d (expr.operation_limit vs openjd.expr_operation_limit)",
			c.OperationLimit, srv.SubmissionOperations,
		))
	}
	if c.MemoryLimit < srv.SubmissionMemoryBytes {
		short = append(short, fmt.Sprintf(
			"allows %d live bytes per expression evaluation but this server accepts expressions "+
				"holding up to %d (expr.memory_limit vs openjd.expr_memory_limit)",
			c.MemoryLimit, srv.SubmissionMemoryBytes,
		))
	}
	if c.AssignmentRetainedBytes < srv.TemplateRetainedBytes {
		short = append(short, fmt.Sprintf(
			"lets let: bindings retain %d bytes per assignment but this server accepts templates "+
				"retaining up to %d (expr.assignment_retained_bytes vs "+
				"openjd.expr_template_retained_bytes)",
			c.AssignmentRetainedBytes, srv.TemplateRetainedBytes,
		))
	}
	if c.LetRetainedBytes < srv.TemplateRetainedBytes {
		short = append(short, fmt.Sprintf(
			"lets one symbol table hold %d live bytes but this server accepts templates whose "+
				"let: bindings retain up to %d (expr.let_retained_bytes vs "+
				"openjd.expr_template_retained_bytes)",
			c.LetRetainedBytes, srv.TemplateRetainedBytes,
		))
	}
	if len(short) == 0 {
		return ""
	}
	return "worker EXPR limits are tighter than this server's: it " + strings.Join(short, "; ") +
		". A job accepted under the server's limits would fail on this worker once per task, " +
		"so it is not offered EXPR work"
}
