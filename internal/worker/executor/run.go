// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/openjd/logprogress"
	"github.com/uberware/sqi/internal/worker/envutil"
	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/pathmap"
	"github.com/uberware/sqi/internal/worker/procout"
	"github.com/uberware/sqi/internal/worker/proctree"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
	"github.com/uberware/sqi/internal/worker/stall"
)

// applyCredential attaches an isolation.Credential to a process before it
// starts. Defaults to isolation.Apply; tests override it to record that the
// task-process launch site attaches a credential without a real OS identity
// switch. A fake cannot verify real uid/gid switching (see isolation.NewFake);
// make test-isolation covers that.
var applyCredential = isolation.Apply

// ── processResult ─────────────────────────────────────────────────────────────

// processResult captures the complete outcome of an OS process execution
// (PID, start time, end time, exit code).
type processResult struct {
	// ExitCode is the process exit code. -1 if the process was killed by a
	// signal and the OS did not produce a meaningful exit code.
	ExitCode int
	// PID is the OS process ID, recorded after a successful Start.
	PID int
	// StartedAt is the wall-clock time when cmd.Start() returned successfully.
	StartedAt time.Time
	// EndedAt is the wall-clock time when the process was confirmed to have
	// exited (cmd.Wait() returned).
	EndedAt time.Time
	// Err is a non-nil error only for unexpected failures (failed to start,
	// unexpected wait error). A non-zero exit code is not reflected in Err;
	// it is captured in ExitCode. Process termination due to a signal (when
	// Cause is not stopNone) also does not set Err.
	Err error
	// Cause is why the executor stopped the process, or stopNone when it
	// exited by itself.
	Cause stopCause
}

// stopCause is why the executor stopped a task's process, if it did.
type stopCause int

const (
	stopNone    stopCause = iota // the process exited by itself
	stopTimeout                  // the action's OnRun.TimeoutSeconds elapsed
	stopCancel                   // a per-task cancel or the shutdown drain
	stopStall                    // the tree used almost no CPU time and wrote no output for the stall timeout
)

// duration returns the wall-clock execution time of the process.
func (r processResult) duration() time.Duration {
	return r.EndedAt.Sub(r.StartedAt)
}

// ── runTask ───────────────────────────────────────────────────────────────────

// runTask is the goroutine that drives the full lifecycle of a single task:
//
//  1. Stop at once, starting nothing, if a cancel or the shutdown drain
//     already stopped the run.
//  2. Validate OnRun action.
//  3. Build env and start the OS process.
//  4. Publish "running" status.
//  5. Read stdout/stderr concurrently, forwarding to the OutputHandler.
//  6. Honor per-task timeout and context cancellation.
//  7. Exit the session's environments, flush the attempt's log and publish
//     the terminal status (succeeded/failed/canceled); see
//     [Executor.endSession], which every terminal publish runs first.
//  8. Update metrics.
//  9. Remove from active-tasks.
//  10. Clean up the session.
//  11. Release the held attempt.
//
// runTask is launched by [Executor.Dispatch] and runs independently until the
// task terminates. Dispatch registered run and made its context, taskCtx,
// before creating the session, and has already handed taskCancel to run, so a
// cancel and the shutdown drain reach it at every stage; runTask cancels
// taskCtx when it returns. ctx is used only for logging.
func (e *Executor) runTask(
	ctx context.Context, msg *protocol.AssignMsg, sess *session.Session, run *taskRun,
	taskCtx context.Context, taskCancel context.CancelFunc,
) {
	// Signal the WaitGroup when this goroutine exits so DrainAndShutdown can
	// block until all goroutines have published their terminal statuses.
	// Registered first so it runs last in LIFO order, after all other cleanup
	// defers have completed.
	defer e.wg.Done()

	// Registered second so it runs second to last: the attempt stays held
	// through the terminal status publish and every cleanup below, and is
	// released immediately before wg.Done.
	defer e.release(run.attemptID)

	// failed controls the keepFailedSessions behavior in Cleanup.
	failed := false

	// openjd_fail and per-task server cancels call taskCancel directly, which
	// only cancels this specific task without touching other tasks or execCtx.
	defer taskCancel()

	// Register the per-task cancel with the OpenJD interceptor, when the output
	// handler is one.
	if hook, ok := e.outputHandler.(TaskLifecycleHook); ok {
		hook.RegisterTask(msg.AttemptID, msg.TaskID, msg.JobID, sess.ID, taskCancel)
		defer hook.Deregister(msg.AttemptID)
	}

	// Hand the step's SQI_LOG_PROGRESS matcher to the interceptor, if both are
	// present. Never fails the task.
	e.installLogProgress(ctx, msg)

	// Defers run last-registered first:
	//   Registered 1st → runs last:        wg.Done
	//   Registered 2nd → runs next-to-last: release (the held attempt)
	//   Registered 3rd → runs 4th:         taskCancel
	//   Registered 4th → runs 3rd:         hook.Deregister (if hook is wired)
	//   Registered 5th → runs 2nd:         sessionMgr.Cleanup
	//   Registered 6th → runs 1st:         removeActiveTask
	//
	// stager.Cleanup, registered further down, runs before all of these.
	// wg.Done runs last so DrainAndShutdown.wg.Wait() returns only after all
	// cleanup is complete.
	defer func() { e.sessionMgr.Cleanup(context.Background(), sess, failed) }()
	defer e.removeActiveTask(run)

	// ── Stopped before it started ─────────────────────────────────────────────
	// The deferred session cleanup still exits the environments.
	if e.stoppedBeforeStart(ctx, msg, sess.ID, taskCtx, &failed) {
		return
	}

	// ── Nil-action guard and command validation ─────────────────────────────────
	if e.endedByOnRunGuard(ctx, msg, sess.ID, &failed) {
		return
	}

	// ── Stage inputs + build effective path-map lookup ──────────────────────────
	// buildEffectiveLookup handles stage_locally copy-in (if enabled), constructs
	// the combined lookup (staging rules prepended so they take precedence), and
	// rewrites path_mapping.json when staging rules are added alongside the
	// translation_file delivery.
	//
	// Pre-execution failures below publish a "running" status immediately
	// before the terminal "failed", as the nil-action and empty-command
	// branches above and execProcess do. The server's state machine needs a
	// running→terminal transition for every attempt; the running status does
	// not mean a process exists.
	lookup, scratchDir, ok := e.buildEffectiveLookup(ctx, msg, sess, &failed)
	defer e.stager.Cleanup(scratchDir)
	if !ok {
		return
	}

	// ── OpenJD path mapping file ────────────────────────────────────
	// The pathmapping-1.0 path_mapping.json file is written once at session
	// creation (session.Manager.Create) for the base path-map rules. When
	// staging is active and translation_file is enabled, buildEffectiveLookup
	// rewrites the file with the combined (staging-prepended) rules above.

	// ── Resolve OpenJD {{...}} format strings ──────────────────────────────────
	// The session working directory (Session.WorkingDirectory) is known only at
	// run time, so command/args, environment-variable values, and embedded
	// file data are resolved here on the worker rather than server-side. A bad
	// reference fails the task cleanly with a descriptive message naming the
	// offending variable. resolvedFiles are the step embedded files with their
	// data resolved against the task scope (which includes Task.File.*).
	resolvedRun, resolvedEnvVars, resolvedFiles, ok := e.resolveTask(ctx, taskCtx, msg, sess, run, &failed)
	if !ok {
		return
	}

	// ── Pre-exec validation: s3:// guard + embedded file write ─────────────────
	// Guards the object-store path (see guardUnstagedS3) and materializes
	// step-level embedded files before OnRun.
	// It also compiles the step's SQI_LOG_CHECKS, if any, into the checker that
	// watches the process's output.
	checker, ok := e.preExecValidate(ctx, msg, sess, resolvedRun, resolvedEnvVars, resolvedFiles, &failed)
	if !ok {
		return
	}

	// ── Execute process ───────────────────────────────────────────────────────
	result := e.execProcess(taskCtx, msg, sess, run, lookup, resolvedRun, resolvedEnvVars, checker.wrap(e.outputHandler))

	// ── Retrieve openjd_fail reason ────────────────────────────────
	// Must be called inline (before deferred Deregister runs) so the stored
	// reason is available for the terminal status switch below.
	// Both the reason and the bool are kept: openjdFailed=true when openjd_fail
	// was seen, even if the emitted reason text was empty.
	openjdFailReason, openjdFailed := e.takeFailReason(msg.AttemptID)

	// ── Snapshot last-known progress ────────────────────────────────
	// Publishes any pending progress snapshot now, after the output readers
	// have drained, so it precedes the terminal status and none can follow it.
	// Must run before deferred Deregister removes the attempt state from the
	// openjd interceptor.
	lp := e.finishProgress(msg.AttemptID)

	// The checker's verdict only matters to a task the cases below would
	// otherwise mark succeeded; it sits after the exit-code case for that reason.
	checkReason, checkFailed := checker.verdict()

	// ── Publish terminal status and update metrics ────────────────────────────
	// Cases are ordered so that openjdFailed and the worker-shutdown paths take
	// priority. result.Err (unexpected start/wait failure) is checked after
	// the stop causes because makeResult only sets Err for non-ExitError
	// failures, which cannot co-occur with a stop.
	switch {
	case openjdFailed:
		// The task self-reported failure via openjd_fail. The process was
		// terminated via taskCancel using the action's cancelation method
		// (TERMINATE by default → immediate SIGKILL); treat the terminal
		// state as "failed" with the process-supplied reason rather than
		// "canceled" so the server records the correct outcome.
		// openjdFailReason may be an empty string when the process emitted
		// "openjd_fail:" with no accompanying text.
		failed = true
		exitCode := result.ExitCode
		e.logger.WarnContext(
			ctx, "executor: task failed (openjd_fail)",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sess.ID),
			slog.String("reason", openjdFailReason),
			slog.Int("pid", result.PID),
			slog.Duration("duration", result.duration()),
		)
		e.publishTerminal(msg, sess.ID, "failed", &exitCode, openjdFailReason, nil, lp, result)

	case result.Cause == stopCancel:
		// Task was killed due to context cancellation: by the shutdown drain
		// (a MessageWorkerShutdown hand-back) or by a per-task cancel ("canceled").
		failed = true
		status, reason, cause := e.stopOutcome()
		e.logger.InfoContext(
			ctx, "executor: task stopped",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sess.ID),
			slog.String("status", status),
			slog.String("reason", reason),
			slog.Int("pid", result.PID),
			slog.Duration("duration", result.duration()),
		)
		e.publishTerminal(msg, sess.ID, status, nil, reason, cause, lp, result)

	case result.Cause == stopTimeout:
		// Per-task timeout exceeded.
		failed = true
		exitCode := result.ExitCode
		reason := onRunTimeoutReason(msg)
		e.logger.WarnContext(
			ctx, "executor: task timed out",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sess.ID),
			slog.Int("pid", result.PID),
			slog.Int("timeout_seconds", msg.OnRun.TimeoutSeconds),
			slog.Duration("duration", result.duration()),
		)
		e.publishTerminal(msg, sess.ID, "failed", &exitCode, reason, nil, lp, result)

	case result.Cause == stopStall:
		// The tree used almost no CPU time and wrote no output for the stall timeout.
		failed = true
		e.failStalled(ctx, msg, sess.ID, result, lp)

	case result.Err != nil:
		// Process failed to start or produced an unexpected wait error.
		// Checked after the stop causes because makeResult only sets Err
		// for non-ExitError failures — SIGTERM/SIGKILL termination returns an
		// ExitError, so Err is nil in those paths.
		failed = true
		exitCode := result.ExitCode
		reason := fmt.Sprintf("process error: %v", result.Err)
		e.logger.ErrorContext(
			ctx, "executor: task process error",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sess.ID),
			slog.Any("error", result.Err),
		)
		e.publishTerminal(msg, sess.ID, "failed", &exitCode, reason, result.Err, lp, result)

	case result.ExitCode != 0:
		// Non-zero exit code → failure.
		failed = true
		exitCode := result.ExitCode
		reason := fmt.Sprintf("process exited with code %d", exitCode)
		e.logger.InfoContext(
			ctx, "executor: task failed (non-zero exit code)",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sess.ID),
			slog.Int("exit_code", exitCode),
			slog.Int("pid", result.PID),
			slog.Duration("duration", result.duration()),
		)
		e.publishTerminal(msg, sess.ID, "failed", &exitCode, reason, nil, lp, result)

	case checkFailed:
		// The process would have succeeded, but its output failed the step's
		// SQI_LOG_CHECKS. Every case above takes precedence, and outputs are not
		// staged out: a failed check says the task's outputs cannot be trusted.
		failed = true
		e.failLogChecks(ctx, msg, sess.ID, result, checkReason, lp)

	default:
		// Successful completion: copy outputs back before publishing terminal status.
		e.completeSucceeded(ctx, msg, sess.ID, scratchDir, result, lp, &failed)
	}
}

// endedByOnRunGuard reports whether the assignment's OnRun action ended the
// task before anything was staged: no action is treated as succeeded, an empty
// command fails the task and sets *failed.
func (e *Executor) endedByOnRunGuard(ctx context.Context, msg *protocol.AssignMsg, sessID string, failed *bool) bool {
	if msg.OnRun == nil {
		e.logger.WarnContext(
			ctx, "executor: assignment has no OnRun action — treating as succeeded",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
		)
		zero := 0
		e.publishEnded(msg, sessID, "succeeded", &zero, "", nil)
		return true
	}

	if msg.OnRun.Command == "" {
		e.logger.ErrorContext(
			ctx, "executor: OnRun.Command is empty — failing task",
			slog.String("task_id", msg.TaskID),
		)
		e.failPreExec(msg, sessID, failed, errors.New("task has an empty command"))
		return true
	}
	return false
}

// stoppedBeforeStart reports whether a cancel or the shutdown drain stopped the
// run after its environments were entered and before its task started. If so,
// it publishes the outcome the canceled branch of runTask would, without
// staging or starting anything, and sets *failed.
func (e *Executor) stoppedBeforeStart(
	ctx context.Context, msg *protocol.AssignMsg, sessID string, taskCtx context.Context, failed *bool,
) bool {
	if taskCtx.Err() == nil {
		return false
	}
	*failed = true
	status, reason, cause := e.stopOutcome()
	e.logger.InfoContext(
		ctx, "executor: task stopped before it started",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("session_id", sessID),
		slog.String("status", status),
	)
	e.publishEnded(msg, sessID, status, nil, reason, cause)
	return true
}

// installLogProgress compiles msg.LogProgress against the task's frames and
// installs it on the output handler, when the assignment carries a block and the
// handler is a [ProgressPatternHook]. Progress is advisory, so a compile failure
// (impossible for a validated template, short of a missing frame parameter)
// disables it for this attempt with a warning and the task runs on.
func (e *Executor) installLogProgress(ctx context.Context, msg *protocol.AssignMsg) {
	if msg.LogProgress == nil {
		return
	}
	hook, ok := e.outputHandler.(ProgressPatternHook)
	if !ok {
		return
	}
	lp := msg.LogProgress
	m, err := logprogress.Compile(lp.Progress, lp.Status, msg.Parameters[lp.FrameParameter], protocol.SanitizeStatusText)
	if err != nil {
		e.logger.WarnContext(
			ctx, "executor: SQI_LOG_PROGRESS disabled for this attempt",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("frame_parameter", lp.FrameParameter),
			slog.Any("error", err),
		)
		return
	}
	hook.SetLogProgress(msg.AttemptID, m)
}

// completeSucceeded stages a successful task's outputs out and publishes its
// terminal "succeeded" status, or the "failed" one stageOutputs publishes when
// staging out fails.
func (e *Executor) completeSucceeded(ctx context.Context, msg *protocol.AssignMsg, sessID, scratchDir string, result processResult, lp *int, failed *bool) {
	if !e.stageOutputs(ctx, msg, sessID, scratchDir, failed) {
		e.m.ExecDuration.WithLabelValues("failed").Observe(result.duration().Seconds())
		return
	}
	zero := 0
	e.logger.InfoContext(
		ctx, "executor: task succeeded",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("session_id", sessID),
		slog.Int("pid", result.PID),
		slog.Duration("duration", result.duration()),
	)
	e.publishTerminal(msg, sessID, "succeeded", &zero, "", nil, lp, result)
}

// failLogChecks publishes the terminal "failed" status for a task whose process
// exited 0 but whose output failed its SQI_LOG_CHECKS. The reason reaches the
// task's failure_reason (through the status message) and the worker's
// diagnostic log; it is not written to the task log.
func (e *Executor) failLogChecks(ctx context.Context, msg *protocol.AssignMsg, sessID string, result processResult, reason string, lp *int) {
	exitCode := result.ExitCode
	e.logger.InfoContext(
		ctx, "executor: task failed (SQI_LOG_CHECKS)",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("session_id", sessID),
		slog.String("reason", reason),
		slog.Int("pid", result.PID),
		slog.Duration("duration", result.duration()),
	)
	e.publishTerminal(msg, sessID, "failed", &exitCode, reason, nil, lp, result)
}

// failStalled publishes the terminal "failed" status for a task killed by its
// stall watch. A stall is the job's fault, and its outputs are not staged out.
func (e *Executor) failStalled(ctx context.Context, msg *protocol.AssignMsg, sessID string, result processResult, lp *int) {
	exitCode := result.ExitCode
	reason := protocol.StallReason(time.Duration(msg.OnRun.StallTimeoutSeconds) * time.Second)
	e.logger.WarnContext(
		ctx, "executor: task stalled",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("session_id", sessID),
		slog.Int("pid", result.PID),
		slog.Int("stall_timeout_seconds", msg.OnRun.StallTimeoutSeconds),
		slog.Duration("duration", result.duration()),
	)
	e.publishTerminal(msg, sessID, "failed", &exitCode, reason, stall.Error(reason), lp, result)
}

// publishTerminal publishes a task's terminal status and records it in the
// task metrics under the same status label. cause is the failure's error, nil
// for none; it carries the fault ([faultOf]), the stall flag ([stalledOf]) and
// whether the worker is handing the attempt back ([handBackOf]).
func (e *Executor) publishTerminal(msg *protocol.AssignMsg, sessID, status string, exitCode *int, reason string, cause error, lp *int, result processResult) {
	e.sendTerminal(msg, sessID, status, exitCode, reason, cause, lp, result.EndedAt)
	e.observeOutcome(status, reason, cause)
	e.m.TasksTotal.WithLabelValues(status).Inc()
	e.m.ExecDuration.WithLabelValues(status).Observe(result.duration().Seconds())
}

// resolveAssignment resolves the OpenJD {{...}} format strings for a task:
//   - the OnRun action against the task-action scope (Task.Param.*, Task.File.*,
//     Param.*, Session.*);
//   - each step embedded file's data against that same task scope, so file data
//     may reference Task.Param.* and Task.File.* (the materialized path of any
//     step file, including itself or a sibling);
//
// The environment-variable map is the static environment session.Create
// resolved at enter time, each environment's values against its own
// environment scope (Task.Param.* is unavailable; Env.File.* is exposed so a
// value may reference that environment's file paths).
//
// It returns the resolved action copy, the environment-variable map, and the
// step embedded files with their data resolved, or a descriptive error naming
// the offending reference.
//
// msg.EXPR selects the resolution path. A base-spec assignment (EXPR false,
// the zero value) takes the fmtstring.Resolve-backed resolveAssignmentBaseSpec.
// An EXPR assignment takes resolveAssignmentExpr, which builds the worker-side
// (phase-3) symbol table with fmtres.TaskSymbols and resolves through the
// EXPR-aware evaluator (fmtres.ResolveActionExpr / ResolveEmbeddedFilesExpr).
func resolveAssignment(ctx context.Context, msg *protocol.AssignMsg, sess *session.Session) (*protocol.Action, map[string]string, []protocol.EmbeddedFile, error) {
	if !msg.EXPR {
		return resolveAssignmentBaseSpec(msg, sess)
	}
	return resolveAssignmentExpr(ctx, msg, sess)
}

// resolveAssignmentBaseSpec is resolveAssignment's base-spec implementation:
// plain "{{...}}" substitution via fmtstring.Resolve (through
// fmtres.TaskScope/ResolveAction/ResolveEmbeddedFiles). Every base-spec
// assignment resolves through this path, so its output must not depend on
// EXPR support.
func resolveAssignmentBaseSpec(msg *protocol.AssignMsg, sess *session.Session) (*protocol.Action, map[string]string, []protocol.EmbeddedFile, error) {
	workDir := sess.WorkDir
	pathMapFile := sess.PathMappingRulesFile()
	hasPathMap := sess.HasPathMappingRules()

	taskScope := fmtres.TaskScope(msg.JobParameters, msg.Parameters, workDir, pathMapFile, hasPathMap)
	// Expose Task.File.<name> -> materialized path for each step embedded file
	// before resolving the command/args and the files' own data, so both can
	// reference a file's on-disk path.
	if err := fmtres.AddFileVars(taskScope, "Task.File", msg.EmbeddedFiles, workDir); err != nil {
		return nil, nil, nil, fmt.Errorf("step embedded files: %w", err)
	}
	resolvedRun, err := fmtres.ResolveAction(msg.OnRun, taskScope)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve command: %w", err)
	}
	resolvedFiles, err := fmtres.ResolveEmbeddedFiles(msg.EmbeddedFiles, taskScope)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve embedded file data: %w", err)
	}

	// Reuse the static environment that session.Create resolved at enter
	// time. Each environment's Variables are resolved against that
	// environment's own Env.File.* scope; re-resolving here against a merged
	// all-environments scope would repeat the work and could resolve a
	// same-named Env.File.* reference to a different file (last-wins across
	// environments).
	resolvedEnvVars := sess.StaticEnv()
	return resolvedRun, resolvedEnvVars, resolvedFiles, nil
}

// resolveAssignmentExpr is resolveAssignment's EXPR-aware implementation. It
// builds the worker-side (phase-3) symbol table (fmtres.TaskSymbols),
// evaluates the task's let: bindings into it once (fmtres.ApplyTaskLet: a
// second call over the same table makes every binding fail the shadow
// check), and resolves OnRun and the step embedded files against that one
// table via ResolveActionExpr/ResolveEmbeddedFilesExpr.
func resolveAssignmentExpr(ctx context.Context, msg *protocol.AssignMsg, sess *session.Session) (*protocol.Action, map[string]string, []protocol.EmbeddedFile, error) {
	workDir := sess.WorkDir
	pathMapFile := sess.PathMappingRulesFile()
	hasPathMap := sess.HasPathMappingRules()

	// sess.ExprBudget() is the one fmtres.AssignmentBudget the whole
	// assignment shares: every environment table the session entered
	// (session.go's enterOne) charges it, and so does this task's table, so
	// the assignment's total resolved-position and retained-byte spend across
	// every table it builds is bounded together. See fmtres.AssignmentBudget.
	budget := sess.ExprBudget()

	// The error label is wider than the base-spec path's "step embedded
	// files" because TaskSymbols also fails on job- and task-parameter
	// binding (mapPathParamValue, via bindJobParamSymbols /
	// bindTaskParamSymbols), such as a PATH parameter that cannot be mapped.
	//
	// budget supplies the limits here and is not charged: binding a PATH
	// parameter runs an apply_path_mapping evaluation, which must be metered
	// by the same operator-configured limits as every evaluation below. The
	// budget must therefore be obtained before the table is built, or that
	// evaluation falls back to the compiled-in defaults.
	syms, err := fmtres.TaskSymbols(ctx, msg, workDir, pathMapFile, hasPathMap, budget)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("build expression symbols: %w", err)
	}

	// One call over this table (see fmtres.ApplyTaskLet). Every resolution
	// below (OnRun, then the embedded files) reuses this syms.
	if err := fmtres.ApplyTaskLet(ctx, msg, syms, msg.PathMap, budget); err != nil {
		return nil, nil, nil, fmt.Errorf("let bindings: %w", err)
	}
	resolvedRun, err := fmtres.ResolveActionExpr(ctx, msg.OnRun, syms, msg.PathMap, budget)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve command: %w", err)
	}
	resolvedFiles, err := fmtres.ResolveEmbeddedFilesExpr(ctx, msg.EmbeddedFiles, syms, msg.PathMap, budget)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolve embedded file data: %w", err)
	}

	// Reuse the static environment that session.Create resolved at enter
	// time, for the reason given in resolveAssignmentBaseSpec.
	resolvedEnvVars := sess.StaticEnv()
	return resolvedRun, resolvedEnvVars, resolvedFiles, nil
}

// preExecExitCode returns the exit code reported for a task that failed before
// its process ran.
func preExecExitCode() *int {
	code := -1
	return &code
}

// failPreExec publishes the terminal "failed" status for a pre-execution
// failure (exit code -1), with err's text as the reason and its fault
// ([faultOf]), and marks the task failed. Callers log their own
// context-specific message before calling.
func (e *Executor) failPreExec(msg *protocol.AssignMsg, sessID string, failed *bool, err error) {
	*failed = true
	e.publishEnded(msg, sessID, "failed", preExecExitCode(), err.Error(), err)
}

// publishSetupFailure publishes the outcome of a run whose session could not be
// created. A run whose context was stopped gets [Executor.stopOutcome];
// otherwise it failed with exit code -1 and err's text. No session exists, so
// the messages carry no session ID.
func (e *Executor) publishSetupFailure(msg *protocol.AssignMsg, runCtx context.Context, err error) {
	if runCtx.Err() == nil {
		e.publishEnded(msg, "", "failed", preExecExitCode(), err.Error(), err)
		return
	}
	status, reason, cause := e.stopOutcome()
	e.publishEnded(msg, "", status, nil, reason, cause)
}

// stopOutcome returns the terminal status, reason and cause for a run whose
// context was canceled: a "failed" hand-back with
// [protocol.MessageWorkerShutdown] when the shutdown drain stopped it,
// "canceled" with no reason when a cancel did.
func (e *Executor) stopOutcome() (status, reason string, cause error) {
	if e.shuttingDown.Load() {
		return handBackOutcome(protocol.MessageWorkerShutdown)
	}
	return "canceled", "", nil
}

// publishEnded publishes status for a task that ended without a process
// result, and records it in the task metrics under status. A nil exitCode
// reports none. cause is the failure's error, nil for none; it carries the
// fault ([faultOf]), the stall flag ([stalledOf]) and whether the worker is
// handing the attempt back ([handBackOf]).
//
// No "running" is sent first: the server moves an assigned task straight to
// its terminal status (store.ValidateTaskTransition), and the publisher drops
// a still-pending first "running" when the terminal is handed over. An inline
// "running" would cost the caller (the lease loop, for a refused or failed
// dispatch) a second ack timeout while JetStream is down. Terminal waits at
// most one and leaves a report the stream has not acknowledged to retry in the
// background.
func (e *Executor) publishEnded(msg *protocol.AssignMsg, sessID, status string, exitCode *int, reason string, cause error) {
	e.sendTerminal(msg, sessID, status, exitCode, reason, cause, nil, time.Now())
	e.m.TasksTotal.WithLabelValues(status).Inc()
	e.observeOutcome(status, reason, cause)
}

// faultOf is the fault a failure's error reports: [protocol.FaultWorker] when
// it was marked as the worker's ([fault.Worker]), "" otherwise and for nil.
func faultOf(err error) string {
	if fault.IsWorker(err) {
		return protocol.FaultWorker
	}
	return ""
}

// stalledOf reports whether a failure's error is a stall ([stall.ErrStalled]).
func stalledOf(err error) bool {
	return errors.Is(err, stall.ErrStalled)
}

// handBackError is the cause of a "failed" that is the worker giving the
// attempt back rather than the task failing; message is the hand-back message
// ([protocol.MessageWorkerShutdown] or [protocol.MessageWorkerUnhealthy]).
type handBackError struct{ message string }

func (e handBackError) Error() string { return e.message }

// handBackOutcome is the terminal status, reason and cause of the worker
// handing an attempt back with message, the one place they are put together.
func handBackOutcome(message string) (status, reason string, cause error) {
	return "failed", message, handBackError{message}
}

// handBackOf is the hand-back message a failure's error carries
// ([handBackOutcome]), "" for any other error and for nil. Only the worker makes
// one; a task's own failure reason never does, whatever it says.
func handBackOf(err error) string {
	if hb, ok := errors.AsType[handBackError](err); ok {
		return hb.message
	}
	return ""
}

// sendTerminal hands a terminal status to the status publisher: as a
// hand-back ([status.Publisher.HandBack]) when cause is one ([handBackOf]),
// otherwise as an ordinary terminal report carrying cause's fault and stall
// flag. A hand-back ignores status, exitCode, reason and lp: it is always a
// "failed" report carrying only the flag, so build its arguments with
// [handBackOutcome].
func (e *Executor) sendTerminal(
	msg *protocol.AssignMsg, sessID, status string, exitCode *int, reason string, cause error, lp *int, endedAt time.Time,
) {
	// The attempt's environments are exited and its log flushed first, so the
	// task log is complete, onExit output included, before the server sees the
	// task end. A hand-back is the exception: it goes out at once and the
	// environments are exited afterwards (see endSession).
	hb := handBackOf(cause)
	e.endSession(msg, hb != "")
	if hb != "" {
		e.statusPub.HandBack(msg, sessID, hb, endedAt)
		return
	}
	e.statusPub.Terminal(msg, sessID, status, exitCode, reason, faultOf(cause), stalledOf(cause), lp, endedAt)
}

// observeOutcome reports a terminal "failed" or "succeeded" to the configured
// [FaultObserver]. A cancel, and a hand-back ([handBackOf]: a shutdown or an
// unhealthy worker giving an attempt back), are not outcomes of
// the worker's health and are not reported, so a hand-back neither counts as a
// fault nor ends a run of them. Nor is an ambiguous fault
// ([fault.Ambiguous]): a job whose command is missing everywhere would
// otherwise make every worker that ran it unhealthy. The server, which sees
// the outcome on every worker, decides whose fault it was.
func (e *Executor) observeOutcome(status, reason string, cause error) {
	if e.cfg.FaultObserver == nil {
		return
	}
	if status != "failed" && status != "succeeded" {
		return
	}
	if status == "failed" && (handBackOf(cause) != "" || fault.IsAmbiguous(cause)) {
		return
	}
	e.cfg.FaultObserver.ObserveOutcome(fault.IsWorker(cause), reason)
}

// errResolveTimedOut is the cause of a resolution stopped by the onRun
// action's timeout, which starts before resolution (taskRun.actionDeadline).
var errResolveTimedOut = errors.New("the action's timeout passed while its expressions were resolved")

// resolveTask resolves the task's format strings (resolveAssignment) under
// taskCtx, and under the onRun action's timeout when it has one, which starts
// here: it records the deadline in run.actionDeadline, so the process gets
// only what is left (processTimeout). When resolution fails it ends the task
// and reports false: as stopped (stoppedBeforeStart) when taskCtx is done,
// since a cancel or the shutdown drain stops an EXPR resolution part-way
// (expr.WithContext); as timed out when the timeout stopped it; and otherwise
// as a resolution failure.
func (e *Executor) resolveTask(
	ctx, taskCtx context.Context, msg *protocol.AssignMsg, sess *session.Session, run *taskRun, failed *bool,
) (*protocol.Action, map[string]string, []protocol.EmbeddedFile, bool) {
	resolveCtx := taskCtx
	if secs := msg.OnRun.TimeoutSeconds; secs > 0 {
		run.actionDeadline = time.Now().Add(time.Duration(secs) * time.Second)
		var cancel context.CancelFunc
		resolveCtx, cancel = context.WithDeadlineCause(taskCtx, run.actionDeadline, errResolveTimedOut)
		defer cancel()
	}
	resolvedRun, resolvedEnvVars, resolvedFiles, err := resolveAssignment(resolveCtx, msg, sess)
	if err == nil {
		return resolvedRun, resolvedEnvVars, resolvedFiles, true
	}
	switch {
	case e.stoppedBeforeStart(ctx, msg, sess.ID, taskCtx, failed):
	case errors.Is(err, errResolveTimedOut):
		// Like a timed-out process, the task's failure, not the worker's: a
		// plain error carries no fault.
		e.logger.WarnContext(ctx, "executor: task timed out resolving its expressions",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sess.ID),
			slog.Int("timeout_seconds", msg.OnRun.TimeoutSeconds))
		e.failPreExec(msg, sess.ID, failed, errors.New(onRunTimeoutReason(msg)))
	default:
		e.failResolution(ctx, msg, sess, failed, err)
	}
	return nil, nil, nil, false
}

// failResolution publishes the terminal "failed" status for a task that could
// not have its OpenJD format strings resolved, mirroring the other
// pre-execution failure paths in runTask. It sets *failed so the deferred
// session cleanup honors keepFailedSessions, and records the failure metric.
func (e *Executor) failResolution(ctx context.Context, msg *protocol.AssignMsg, sess *session.Session, failed *bool, err error) {
	e.logger.ErrorContext(
		ctx, "executor: format-string resolution failed — failing task",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.Any("error", err),
	)
	e.failPreExec(msg, sess.ID, failed, err)
}

// ── execProcess ──────────────────────────────────────────────────────────────

// execProcess starts the OS process for msg.OnRun, reads its output, and
// waits for it to exit (or timeout/cancel). It returns only after the process
// has exited and its output has been read as procout.Output.Wait describes.
//
// lookup contains the resolved-mode path map parsed by the caller; it is
// applied to the OnRun command and args before the process is started.
//
// Callers must check [processResult.Err] for start/wait failures and
// [processResult.Cause] for forced termination.
// resolvedRun is the OnRun action with its format strings already resolved by
// the caller; envVars is the merged, format-string-resolved environment-variable
// map to apply on top of the inherited process environment; handler receives
// every scrubbed output line.
func (e *Executor) execProcess(ctx context.Context, msg *protocol.AssignMsg, sess *session.Session, run *taskRun, lookup *pathmap.Lookup, resolvedRun *protocol.Action, envVars map[string]string, handler OutputHandler) processResult {
	// The onRun timeout started before resolution, and the embedded-file
	// writes and log-check compile since can use up the rest. A process
	// started now would be stopped at once, but under NOTIFY_THEN_TERMINATE it
	// would still run for the whole notify period, so it is not started.
	if !run.actionDeadline.IsZero() && !time.Now().Before(run.actionDeadline) {
		now := time.Now()
		return processResult{ExitCode: -1, StartedAt: now, EndedAt: now, Cause: stopTimeout}
	}

	// Apply path-delivery transformations: swap_in_place substitutes paths in
	// the action, command_flags appends rendered flag strings, and environment
	// sets the configured variable. translation_file is written at session
	// creation (and rewritten by buildEffectiveLookup when staging adds rules),
	// not here.
	action, envVars := applyDeliveries(msg.PathDeliveries, lookup, resolvedRun, envVars)

	// Swap the job's command name for the operator's worker.commands entry, if
	// there is one. After applyDeliveries so a path substituted into the command
	// is mapped like any other; before exec.Command so the mapped path is what
	// the process is started from. The environment onEnter/onExit launch site in
	// the session package makes the same call.
	action = sess.ResolveAction(action)

	// exec.Command, not exec.CommandContext (noctx): CommandContext sends a
	// fixed signal when ctx is canceled, bypassing the OpenJD
	// Action.cancelation policy (TERMINATE vs NOTIFY_THEN_TERMINATE) that
	// killAndWait applies.
	cmd := exec.Command(action.Command, action.Args...) //nolint:gosec,noctx // command from the server's assignment; context handled manually
	cmd.Dir = sess.WorkDir

	// Start the task in its own process group so a timeout or cancel
	// terminates the task and every child it spawns, and so procout keeps
	// waiting for output while any process of the group runs. On Windows the
	// group is the job object proctree.Supervise creates after Start.
	proctree.Configure(cmd)

	// The task's OnRun action is job-supplied code, and this is one of the two
	// launch sites that must carry a credential (the other is the OpenJD
	// environment onEnter/onExit action in session.go's runAction). It is
	// applied after proctree.Configure because isolation.Apply keeps the
	// SysProcAttr fields already set, such as Setpgid, and would not see ones
	// set later.
	// A credential that will not apply, and a process that will not start,
	// are ambiguous faults: the job (its queue's account, a missing
	// executable) fails the same way on every worker.
	if err := applyCredential(cmd, sess.Credential()); err != nil {
		return earlyResult(fault.Ambiguous(fmt.Errorf("apply run-as-user credential: %w", err)), time.Time{})
	}

	// Merge the session's dynamic environment (accumulated from openjd_env /
	// openjd_redacted_env / openjd_unset_env directives emitted by environment
	// actions) on top of the task's static environment variables. Precedence:
	// session base env (lowest, already filtered once at session creation) <
	// static env Variables < session dynamic env; openjd_unset_env removes a
	// variable even if a static entry or the session base environment set it.
	overrides := envVars
	if dyn := sess.EnvOverrides(); len(dyn) > 0 {
		overrides = make(map[string]string, len(envVars)+len(dyn))
		maps.Copy(overrides, envVars)
		maps.Copy(overrides, dyn)
	}
	// The token MarkEnv adds marks every process of the task's tree, so if this
	// worker is killed the next one on its data directory finds and kills them
	// (proctree.Ledger.Sweep).
	cmd.Env = proctree.MarkEnv(envutil.BuildFromBase(sess.BaseEnv(), overrides, sess.EnvUnset()))

	startedAt := time.Now()

	// Publish "running" status before Start so the server records the attempt
	// even if the command is not found or cannot be executed. If Start fails
	// the caller publishes a terminal "failed" immediately after.
	// The status carries no progress: the process has emitted no output.
	e.statusPub.Running(msg, sess.ID, startedAt)

	// procout, not StdoutPipe, so the task's exit is seen while a descendant
	// still holds its output open, such as Unreal Editor's detached
	// UnrealTraceServer.
	out, err := procout.Start(cmd)
	if err != nil {
		return earlyResult(fault.Ambiguous(fmt.Errorf("start %q: %w", action.Command, err)), startedAt)
	}

	// Place the process (and, on Windows, everything it spawns) under
	// supervision immediately after Start so killAndWait reaches the full
	// tree, including a grandchild orphaned before the kill, which
	// "taskkill /F /T" would miss. Release, deferred below, does not kill
	// processes still in the tree, matching POSIX; see internal/worker/proctree.
	tree, err := proctree.Supervise(cmd)
	if err != nil {
		// The process exists (on Windows still suspended, or already killed
		// by closing its job), but nothing has registered it for cleanup yet
		// (run.pid, sess.AddTask, the output readers) and there is no tree to
		// call Kill on. Kill and reap it here so a Supervise failure
		// (resource exhaustion, restrictive policy, or a run-as-user
		// permission problem) does not leave an unmanaged process behind.
		if killErr := out.Abort(); killErr != nil {
			e.logger.WarnContext(context.Background(), "executor: kill process after supervise failure", slog.Any("error", killErr))
		}
		return earlyResult(fault.Worker(fmt.Errorf("supervise task process tree: %w", err)), startedAt)
	}
	label := proctree.Label{Kind: "task", AttemptID: msg.AttemptID, TaskID: msg.TaskID, SessionID: sess.ID}
	if err := tree.Track(sess.Ledger(), label); err != nil {
		e.logger.WarnContext(ctx, "executor: record process tree; it will not be stopped if this worker is killed",
			slog.String("attempt_id", msg.AttemptID), slog.Any("error", err))
	}
	defer func() {
		if relErr := tree.Release(); relErr != nil {
			// context.Background(), not ctx: this defer can run after ctx is
			// canceled (task done, worker shutting down), and the warning
			// should still be logged, as in flushTaskLogs.
			e.logger.WarnContext(context.Background(), "executor: release process tree", slog.Any("error", relErr))
		}
	}()

	pid := cmd.Process.Pid
	run.pid = pid
	run.startedAt = startedAt

	// Track this task ID in the session so Session.ActiveTaskCount() is accurate.
	sess.AddTask(msg.TaskID)
	defer sess.RemoveTask(msg.TaskID)

	// Read stdout and stderr concurrently to prevent pipe-buffer
	// deadlocks (if one pipe fills up waiting for the other to be drained,
	// both sides block indefinitely).
	//
	// With SQI_LOG_CHECKS the caller wraps handler so the checker sees each line
	// after redaction (scanOutput scrubs before it calls the handler), the same
	// text the task log shows. act counts the bytes read, for the stall watch.
	act := &stall.Activity{}
	var readWg sync.WaitGroup
	readWg.Add(2)
	go func() {
		defer readWg.Done()
		scanOutput(ctx, act.Reader(out.Stdout), "stdout", msg.TaskID, msg.AttemptID, sess.ID, handler, sess.ScrubRedacted, e.logger)
	}()
	go func() {
		defer readWg.Done()
		scanOutput(ctx, act.Reader(out.Stderr), "stderr", msg.TaskID, msg.AttemptID, sess.ID, handler, sess.ScrubRedacted, e.logger)
	}()

	// Wait for the process, then end the scanners and wait for them, so every
	// line read reaches the handler before the result is reported. treeDone
	// closes once out.Wait returns: the process has exited and so has every
	// member of its tree, or the output has closed. Until then the task is
	// still running, so the stall watch keeps watching it.
	waitDone := make(chan error, 1)
	treeDone := make(chan struct{})
	go func() {
		stillOpen, waitErr := out.Wait(tree.Alive)
		close(treeDone)
		readWg.Wait()
		if stillOpen {
			e.logger.WarnContext(ctx,
				"executor: the task and its process group exited but a process outside the group still holds the output; output after the drain delay is not captured",
				slog.String("task_id", msg.TaskID), slog.Duration("waited", procout.DrainDelay))
		}
		waitDone <- waitErr
	}()

	stalled, stopWatch := e.startStallWatch(ctx, msg, action, tree, act, treeDone)
	defer stopWatch()

	// The OpenJD Action.cancelation method governs how the process is terminated
	// on timeout, cancellation or stall (TERMINATE = immediate SIGKILL, the spec
	// default; NOTIFY_THEN_TERMINATE = SIGTERM then SIGKILL after the notify
	// period).
	timeout := processTimeout(action.TimeoutSeconds, run.actionDeadline)
	end := taskEnd{done: treeDone, exited: out.Exited(), alive: tree.Alive}
	return e.waitForExit(ctx, tree, run, waitDone, end, stalled, startedAt, pid, timeout, action)
}

// processTimeout is how long the process may run. With a deadline it is what
// is left before it, at least a nanosecond so a deadline already passed still
// stops the process at once. With none (a run that never set one) it is the
// action's whole timeout of secs seconds, zero meaning no timeout.
func processTimeout(secs int, deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return time.Duration(secs) * time.Second
	}
	return max(time.Until(deadline), time.Nanosecond)
}

// onRunTimeoutReason is the failure reason of a task whose onRun timeout
// passed.
func onRunTimeoutReason(msg *protocol.AssignMsg) string {
	return protocol.TimeoutReason(time.Duration(msg.OnRun.TimeoutSeconds) * time.Second)
}

// taskEnd tells whether a task's process tree has finished. done closes when
// the process and its tree have finished and the output has closed, or when
// the drain delay after the tree finished runs out; exited closes when the
// process exits; alive reports whether any member of the tree is running.
type taskEnd struct {
	done   <-chan struct{}
	exited <-chan struct{}
	alive  func() bool
}

// finished reports whether the task's tree has finished: done has closed, or
// the process has exited and no member of its tree is left, so only a process
// outside the tree can be holding the output open.
func (t taskEnd) finished() bool {
	select {
	case <-t.done:
		return true
	default:
	}
	select {
	case <-t.exited:
		return !t.alive()
	default:
		return false
	}
}

// ── Stall watch ───────────────────────────────────────────────────────────────

// startStallWatch starts watching the task's tree for a stall when the action
// has a stall timeout, and returns the channel on which the watch delivers a
// stall (nil, which never fires, without a timeout) and the function that stops
// it.
// The watch also stops once the task's tree has finished (treeDone closes) or
// ctx ends.
func (e *Executor) startStallWatch(
	ctx context.Context, msg *protocol.AssignMsg, action *protocol.Action,
	tree *proctree.Tree, act *stall.Activity, treeDone <-chan struct{},
) (stalled <-chan stall.Stall, stop func()) {
	cfg := stall.Config{
		Timeout:  time.Duration(action.StallTimeoutSeconds) * time.Second,
		Interval: e.cfg.StallSampleInterval,
		Logger:   e.logger,
		Attrs: []slog.Attr{
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("command", action.Command),
		},
	}
	if e.stallHooks != nil {
		cfg.Ticks = e.stallHooks.ticks
	}
	return stall.Start(ctx, cfg, tree, act, treeDone)
}

// stallStop decides what a fired stall watch does. A task whose tree has
// already finished ([taskEnd.finished]) is not stopped (ok is false), so its
// exit is reported. A task whose context has ended is stopped as canceled: a
// cancel and the shutdown drain take precedence over a stall. Any other is
// stopped as stalled, and the stall's facts are logged at WARN here, where the
// stop is committed.
func (e *Executor) stallStop(ctx context.Context, run *taskRun, command string, s stall.Stall, end taskEnd) (cause stopCause, ok bool) {
	if e.stallHooks != nil && e.stallHooks.fired != nil {
		e.stallHooks.fired(end)
	}
	// The task may have finished first: waitForExit's select chooses at random
	// among ready cases, and waitDone arrives only after the output drain.
	if end.finished() {
		return stopNone, false
	}
	if ctx.Err() != nil {
		return stopCancel, true
	}
	stall.LogStopped(
		e.logger, s,
		slog.String("task_id", run.taskID),
		slog.String("attempt_id", run.attemptID),
		slog.String("command", command),
		slog.Int("pid", run.pid),
	)
	return stopStall, true
}

// ── Wait helpers ──────────────────────────────────────────────────────────────

// waitForExit blocks until the process exits, the per-task timeout elapses
// (only when timeout is positive), ctx is canceled or the stall watch fires (a
// stall arrives on stalled), whichever comes first. cancelation is the OpenJD
// Action.cancelation method honored when the process must be forcibly
// terminated. end tells whether the process and its tree have finished, which
// waitDone reports only after the output drain.
func (e *Executor) waitForExit(
	ctx context.Context,
	tree *proctree.Tree,
	run *taskRun,
	waitDone <-chan error,
	end taskEnd,
	stalled <-chan stall.Stall,
	startedAt time.Time,
	pid int,
	timeout time.Duration,
	action *protocol.Action,
) processResult {
	cancelation := action.Cancelation
	var timedOut <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timedOut = timer.C
	}
	for {
		select {
		case waitErr := <-waitDone:
			return makeResult(waitErr, pid, startedAt, stopNone)
		case <-timedOut:
			return e.killAndWait(ctx, tree, run, waitDone, startedAt, pid, stopTimeout, cancelation)
		case <-ctx.Done():
			return e.killAndWait(ctx, tree, run, waitDone, startedAt, pid, stopCancel, cancelation)
		case s := <-stalled:
			stalled = nil // it fires once
			if cause, ok := e.stallStop(ctx, run, action.Command, s, end); ok {
				return e.killAndWait(ctx, tree, run, waitDone, startedAt, pid, cause, cancelation)
			}
		}
	}
}

// defaultNotifyPeriod is the OpenJD default notify period for an OnRun action
// using NOTIFY_THEN_TERMINATE when notifyPeriodInSeconds is unset (other
// actions default to 30 s; see internal/worker/session).
const defaultNotifyPeriod = 120 * time.Second

// killAndWait terminates the process and blocks until waitDone reports that it
// has exited and its output readers have finished.
//
// The termination strategy follows the OpenJD Action.cancelation method carried
// by the assignment (cancelation):
//
//   - TERMINATE (or nil — the OpenJD spec default): SIGKILL immediately, with no
//     SIGTERM and no grace period.
//   - NOTIFY_THEN_TERMINATE: SIGTERM (notify), wait the effective notify period,
//     then escalate to SIGKILL.
//
// Worker force-shutdown (DrainAndShutdown → execCtx cancellation) is a separate
// concern: it always uses the graceful SIGTERM → [Config.KillGracePeriod] →
// SIGKILL escalation regardless of the action's cancelation method, so the
// configured shutdown grace window is honored for every in-flight task.
//
// Telling worker shutdown from a per-task cancel relies on DrainAndShutdown
// setting the shuttingDown flag before it cancels execCtx. A concurrent
// external Cancel racing a shutdown is harmless: the server keeps the first
// terminal status for a task and ignores later ones.
func (e *Executor) killAndWait(
	ctx context.Context,
	tree *proctree.Tree,
	run *taskRun,
	waitDone <-chan error,
	startedAt time.Time,
	pid int,
	cause stopCause,
	cancelation *protocol.CancelationMethod,
) processResult {
	// Decide whether to notify (SIGTERM first) and, if so, the grace period
	// before escalating to SIGKILL.
	var notify bool
	var gracePeriod time.Duration
	switch {
	case cause == stopCancel && e.shuttingDown.Load():
		// Worker force-shutdown: preserve the configured shutdown grace window
		// independent of the per-action cancelation method.
		notify = true
		gracePeriod = e.cfg.KillGracePeriod
	default:
		// Per-task action cancelation (per-task timeout, stall, per-task server
		// cancel, or openjd_fail): honor the OpenJD Action.cancelation method. TERMINATE
		// (the spec default) kills immediately; NOTIFY_THEN_TERMINATE notifies
		// first and waits the effective notify period.
		notify, gracePeriod = proctree.Resolve(cancelation, defaultNotifyPeriod)
	}

	e.logger.WarnContext(
		ctx, "executor: terminating process",
		slog.String("task_id", run.taskID),
		slog.String("attempt_id", run.attemptID),
		slog.Int("pid", pid),
		slog.Bool("timed_out", cause == stopTimeout),
		slog.Bool("canceled", cause == stopCancel),
		slog.Bool("stalled", cause == stopStall),
		slog.Bool("notify", notify),
		slog.Duration("grace_period", gracePeriod),
	)

	// TERMINATE (default): SIGKILL immediately — no SIGTERM, no grace period.
	if !notify {
		if killErr := tree.Kill(); killErr != nil {
			e.logger.WarnContext(
				ctx, "executor: SIGKILL failed",
				slog.String("task_id", run.taskID),
				slog.String("attempt_id", run.attemptID),
				slog.Int("pid", pid),
				slog.Any("error", killErr),
			)
		}
		waitErr := <-waitDone
		return makeResult(waitErr, pid, startedAt, cause)
	}

	// NOTIFY_THEN_TERMINATE (or worker shutdown): SIGTERM first.
	if err := tree.Notify(); err != nil {
		e.logger.WarnContext(
			ctx, "executor: SIGTERM failed — escalating to SIGKILL immediately",
			slog.String("task_id", run.taskID),
			slog.String("attempt_id", run.attemptID),
			slog.Int("pid", pid),
			slog.Any("error", err),
		)
		if killErr := tree.Kill(); killErr != nil {
			e.logger.WarnContext(
				ctx, "executor: SIGKILL failed",
				slog.String("task_id", run.taskID),
				slog.String("attempt_id", run.attemptID),
				slog.Int("pid", pid),
				slog.Any("error", killErr),
			)
		}
		waitErr := <-waitDone
		return makeResult(waitErr, pid, startedAt, cause)
	}

	// Wait for the process to exit gracefully or escalate to SIGKILL.
	// time.NewTimer, not time.After, so the timer is stopped when the process
	// exits before the grace period elapses.
	graceTimer := time.NewTimer(gracePeriod)
	defer graceTimer.Stop()
	select {
	case waitErr := <-waitDone:
		return makeResult(waitErr, pid, startedAt, cause)
	case <-graceTimer.C:
		e.logger.WarnContext(
			ctx, "executor: process did not exit after SIGTERM — sending SIGKILL",
			slog.String("task_id", run.taskID),
			slog.String("attempt_id", run.attemptID),
			slog.Int("pid", pid),
			slog.Duration("grace_period", gracePeriod),
		)
		if killErr := tree.Kill(); killErr != nil {
			e.logger.WarnContext(
				ctx, "executor: SIGKILL failed",
				slog.String("task_id", run.taskID),
				slog.String("attempt_id", run.attemptID),
				slog.Int("pid", pid),
				slog.Any("error", killErr),
			)
		}
		waitErr := <-waitDone
		return makeResult(waitErr, pid, startedAt, cause)
	}
}

// earlyResult is the result of a run that failed with err before there was a
// process to wait for. It ends now; startedAt is when the run started, or
// zero when it failed before that, in which case it starts now too.
func earlyResult(err error, startedAt time.Time) processResult {
	endedAt := time.Now()
	if startedAt.IsZero() {
		startedAt = endedAt
	}
	return processResult{Err: err, StartedAt: startedAt, EndedAt: endedAt}
}

// makeResult converts a raw cmd.Wait() error into a structured [processResult]
// for a process the executor stopped for cause, or that exited by itself
// (stopNone).
func makeResult(waitErr error, pid int, startedAt time.Time, cause stopCause) processResult {
	endedAt := time.Now()
	exitCode := 0
	var unexpectedErr error

	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
		// Clean exit.
	case errors.As(waitErr, &exitErr):
		// Non-zero exit code or signal termination.
		exitCode = exitErr.ExitCode()
		// exitErr.ExitCode() returns -1 when the process was killed by a
		// signal. That is expected when the executor stopped it.
	default:
		// Unexpected wait failure (e.g., process not found, OS error).
		unexpectedErr = waitErr
		exitCode = -1
	}

	return processResult{
		ExitCode:  exitCode,
		PID:       pid,
		StartedAt: startedAt,
		EndedAt:   endedAt,
		Err:       unexpectedErr,
		Cause:     cause,
	}
}

// flushTaskLogs calls FlushLogs on the OutputHandler if it implements
// [LogFlusher], draining buffered lines before the terminal status is
// published. Uses context.Background() so the flush completes
// even when ctx is already canceled (e.g., during worker shutdown).
func (e *Executor) flushTaskLogs(ctx context.Context, msg *protocol.AssignMsg, sessionID string) {
	flusher, ok := e.outputHandler.(LogFlusher)
	if !ok {
		return
	}
	if err := flusher.FlushLogs(context.Background(), msg.TaskID, msg.AttemptID); err != nil {
		e.logger.WarnContext(
			ctx, "executor: log flush failed before terminal status",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.String("session_id", sessionID),
			slog.Any("error", err),
		)
	}
}

// takeFailReason retrieves the openjd_fail reason stored for attemptID by the
// output handler's TaskLifecycleHook, if wired. Returns ("", false) when no
// openjd_fail was seen or no hook is configured.
func (e *Executor) takeFailReason(attemptID string) (string, bool) {
	if hook, ok := e.outputHandler.(TaskLifecycleHook); ok {
		return hook.TakeFailReason(attemptID)
	}
	return "", false
}

// ── Path-delivery helpers ─────────────────────────────────────────────────────

// applyDeliveries runs the non-staging deliveries over the effective lookup:
// swap_in_place substitutes paths in the action; command_flags appends rendered
// flags; environment sets the configured variable. translation_file is handled
// at session/executor file-write time, not here. Returns the (possibly new)
// action and the env map; a non-nil env is written in place, and a nil one is
// replaced by a new map when the environment delivery sets a variable.
//
// Deliveries are applied in a fixed order (swap_in_place → command_flags →
// environment) whatever order the template declares them in, so a template that
// lists command_flags before swap_in_place does not have its appended flag
// strings substituted a second time.
func applyDeliveries(deliveries []protocol.PathDelivery, lookup *pathmap.Lookup, action *protocol.Action, env map[string]string) (outAction *protocol.Action, outEnv map[string]string) {
	// Index enabled deliveries by kind so we can apply in fixed canonical order.
	type kindCfg struct{ pattern, variable string }
	kinds := make(map[string]kindCfg, len(deliveries))
	for _, d := range deliveries {
		kinds[d.Kind] = kindCfg{d.Pattern, d.Variable}
	}

	out := action
	// 1. swap_in_place: substitute source paths in command and args first so that
	//    the appended command_flags use the original (untranslated) source path.
	if _, ok := kinds["swap_in_place"]; ok {
		out = lookup.ApplyToAction(out)
	}
	// 2. command_flags: append rendered flag strings after swap so they are not
	//    re-substituted by any subsequent (mis-ordered) swap.
	if c, ok := kinds["command_flags"]; ok {
		flags := lookup.CommandFlags(c.pattern)
		if len(flags) > 0 {
			args := make([]string, 0, len(out.Args)+len(flags))
			args = append(args, out.Args...)
			args = append(args, flags...)
			na := *out
			na.Args = args
			out = &na
		}
	}
	// 3. environment: set the configured variable. The assignment may carry no
	//    OpenJD environment variables, in which case env is nil — allocate it
	//    before writing rather than panicking on a nil-map assignment.
	if c, ok := kinds["environment"]; ok {
		if v := lookup.EnvValue(); v != "" {
			if env == nil {
				env = make(map[string]string, 1)
			}
			env[c.variable] = v
		}
	}
	return out, env
}

// hasDelivery reports whether deliveries contains an entry with the given kind.
// It is a local copy because scheduler and executor are same-level internal
// packages that must not cross-import.
func hasDelivery(ds []protocol.PathDelivery, kind string) bool {
	for _, d := range ds {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

// preExecValidate runs the pre-exec steps that sit between resolveAssignment
// and the process launch: (1) compiling the step's SQI_LOG_CHECKS, (2) the s3://
// path guard and (3) step embedded-file materialization. It returns the log
// checker (nil when the step has no checks) and true when all steps pass; false
// when any failed the task (caller must return).
func (e *Executor) preExecValidate(
	ctx context.Context,
	msg *protocol.AssignMsg,
	sess *session.Session,
	resolvedRun *protocol.Action,
	resolvedEnvVars map[string]string,
	resolvedFiles []protocol.EmbeddedFile,
	failed *bool,
) (*logChecker, bool) {
	// The server validated the patterns at submission, so a compile error is not
	// expected here; it fails the task before anything runs.
	checker, err := newLogChecker(msg.LogChecks)
	if err != nil {
		e.logger.ErrorContext(
			ctx, "executor: invalid SQI_LOG_CHECKS pattern — failing task",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.Any("error", err),
		)
		e.failPreExec(msg, sess.ID, failed, fmt.Errorf("invalid SQI_LOG_CHECKS pattern: %w", err))
		return nil, false
	}
	if e.guardUnstagedS3(ctx, msg, sess.ID, resolvedRun, resolvedEnvVars, failed) {
		return nil, false
	}
	// Files are written into the session working directory before OnRun so the
	// task command can reference them by name (and by {{Task.File.<name>}}).
	// Environment-level embedded files are materialized earlier, at
	// environment-enter time (session.enterOne). Data was resolved above against
	// the task scope; the writer materializes the already-resolved copies.
	if err := sess.WriteEmbeddedFiles(resolvedFiles); err != nil {
		e.logger.ErrorContext(
			ctx, "executor: step embedded file write failed — failing task",
			slog.String("task_id", msg.TaskID),
			slog.String("attempt_id", msg.AttemptID),
			slog.Any("error", err),
		)
		e.failPreExec(msg, sess.ID, failed, err)
		return nil, false
	}
	return checker, true
}

// guardUnstagedS3 checks whether the resolved command/args/env contains an
// s3:// URI without stage_locally enabled, and if so fails the task pre-exec
// with a clear reason. It returns true when the task was failed (caller must
// return), false otherwise.
func (e *Executor) guardUnstagedS3(
	ctx context.Context,
	msg *protocol.AssignMsg,
	sessID string,
	resolvedRun *protocol.Action,
	resolvedEnvVars map[string]string,
	failed *bool,
) bool {
	if hasDelivery(msg.PathDeliveries, "stage_locally") {
		return false
	}
	p, ok := FirstS3Path(resolvedRun, resolvedEnvVars)
	if !ok {
		return false
	}
	e.logger.ErrorContext(
		ctx, "executor: object-store path without staging — failing task",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("path", p),
	)
	e.failPreExec(msg, sessID, failed, fmt.Errorf(
		"resolved path %q is an object-store URI but stage_locally is not enabled for this job; "+
			"enable the SQI_PATH_TRANSLATION stage_locally delivery or use a filesystem/mounted root", p,
	))
	return true
}

// FirstS3Path returns the first s3:// URI found among the resolved action's
// command, args, and env-var values, or ("", false) if none. It underpins the
// pre-exec guard that rejects an object-store path which was not staged to local
// scratch. Env iteration order is unspecified, so tests should place the token in
// the command or args when they assert a specific value.
func FirstS3Path(action *protocol.Action, env map[string]string) (string, bool) {
	if action != nil {
		if s, ok := s3Token(action.Command); ok {
			return s, true
		}
		for _, a := range action.Args {
			if s, ok := s3Token(a); ok {
				return s, true
			}
		}
	}
	for _, v := range env {
		if s, ok := s3Token(v); ok {
			return s, true
		}
	}
	return "", false
}

// s3Token returns the substring of s starting at the first lowercase "s3://"
// occurrence, or ("", false) if absent.
func s3Token(s string) (string, bool) {
	if i := strings.Index(s, "s3://"); i >= 0 {
		return s[i:], true
	}
	return "", false
}

// buildEffectiveLookup handles the staging + path-map phases of runTask.
// It stages inputs if the stage_locally delivery is enabled, builds the
// combined (staging-rules-prepended) lookup so staging paths take precedence,
// and rewrites path_mapping.json when staging rules are added alongside
// translation_file (through Session.ReplacePathMappingRules).
//
// On any failure it calls failPathSetup; if staging was not yet active it returns
// (nil, "", false), otherwise it returns (nil, scratchDir, false) so the caller's
// deferred Cleanup always receives the real scratch path. On success it returns
// the effective lookup, the scratch directory (empty string if staging was not
// active), and true.
func (e *Executor) buildEffectiveLookup(
	ctx context.Context,
	msg *protocol.AssignMsg,
	sess *session.Session,
	failed *bool,
) (*pathmap.Lookup, string, bool) {
	var scratchDir string
	var stagingRules []protocol.PathMapRule

	if hasDelivery(msg.PathDeliveries, "stage_locally") {
		if !e.stager.Configured() {
			e.failPathSetup(ctx, msg, sess.ID, failed, fault.Worker(errors.New("worker not configured for staging (set staging.scratch_dir and staging.sync_command, or enable staging.defaults)")))
			return nil, "", false
		}
		var stErr error
		stagingRules, scratchDir, stErr = e.stager.StageIn(ctx, msg.JobID, msg.AttemptID, msg.Staging, sess.Credential())
		if stErr != nil {
			e.failPathSetup(ctx, msg, sess.ID, failed, fault.Worker(stErr))
			return nil, "", false
		}
	}

	effectiveRules := append(append([]protocol.PathMapRule{}, stagingRules...), msg.PathMap...)
	lookup, err := pathmap.NewLookup(effectiveRules)
	if err != nil {
		e.failPathSetup(ctx, msg, sess.ID, failed, err)
		return nil, scratchDir, false
	}

	if len(stagingRules) > 0 {
		if werr := sess.ReplacePathMappingRules(effectiveRules); werr != nil {
			e.failPathSetup(ctx, msg, sess.ID, failed, fault.Worker(werr))
			return nil, scratchDir, false
		}
	}

	return lookup, scratchDir, true
}

// failPathSetup logs a staging or path-mapping setup failure and fails the
// task through failPreExec.
func (e *Executor) failPathSetup(ctx context.Context, msg *protocol.AssignMsg, sessID string, failed *bool, err error) {
	e.logger.ErrorContext(
		ctx, "executor: staging or path-mapping setup failed — failing task",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.Any("error", err),
	)
	e.failPreExec(msg, sessID, failed, err)
}

// stageOutputs copies staged outputs back to their original paths after a
// successful process exit. If staging was not active (scratchDir == "") it
// returns true immediately. On copy-out failure it logs the error, publishes a
// terminal failed status, sets *failed, and returns false; the caller must
// return.
func (e *Executor) stageOutputs(ctx context.Context, msg *protocol.AssignMsg, sessID, scratchDir string, failed *bool) bool {
	if scratchDir == "" {
		return true
	}
	soErr := e.stager.StageOut(ctx, scratchDir, msg.Staging)
	if soErr == nil {
		return true
	}
	e.logger.ErrorContext(
		ctx, "executor: stage-out failed",
		slog.String("task_id", msg.TaskID),
		slog.Any("error", soErr),
	)
	*failed = true
	minusOne := -1
	e.publishEnded(msg, sessID, "failed", &minusOne, soErr.Error(), nil)
	return false
}

// ── Output capture ────────────────────────────────────────────────────────────

// scanOutput reads lines from r, scrubs each through scrub, and forwards the
// result to handler.HandleLine. It returns when r reaches EOF or a read fails.
// For a procout stream, EOF comes once every process holding the output has
// closed it, or when procout.Output.Wait ends delivery after the drain delay.
// No line is too long to read, so what a process prints cannot stop the
// reading and leave it blocked on a full pipe.
//
// A line longer than maxOutputLine (64 KiB) is forwarded as consecutive pieces
// of at most that many bytes, never cut inside a UTF-8 character, and the first
// split on a stream logs one WARN. Each piece is scrubbed and handled on its
// own, as if it were a line: a redacted value that straddles a piece boundary
// is not guaranteed to be scrubbed (one longer than 64 KiB never is), an openjd
// directive longer than 64 KiB reaches the handler as its first piece only, and
// a later piece that happens to begin with a directive prefix is taken for a
// directive.
//
// scrub redacts any openjd_redacted_env values the step may echo to its own
// output; it may be nil to disable scrubbing.
//
// Stdout and stderr are read in separate goroutines to prevent pipe
// deadlocks.
func scanOutput(
	ctx context.Context,
	r io.Reader,
	stream, taskID, attemptID, sessionID string,
	handler OutputHandler,
	scrub func(string) string,
	logger *slog.Logger,
) {
	lines := &lineSplitter{
		emit: func(b []byte) {
			line := string(b)
			if scrub != nil {
				line = scrub(line)
			}
			handler.HandleLine(ctx, taskID, attemptID, sessionID, stream, line)
		},
		onSplit: sync.OnceFunc(func() {
			logger.WarnContext(
				context.Background(), "executor: task output line over 64 KiB delivered in pieces",
				slog.String("task_id", taskID),
				slog.String("attempt_id", attemptID),
				slog.String("stream", stream),
			)
		}),
	}
	br := bufio.NewReaderSize(r, maxOutputLine)
	for {
		chunk, err := br.ReadSlice('\n')
		switch {
		case err == nil:
			lines.end(chunk[:len(chunk)-1])
			continue
		case errors.Is(err, bufio.ErrBufferFull):
			lines.partial(chunk)
			continue
		}
		// EOF or a read error: deliver the final unterminated line, if any.
		if len(chunk) > 0 || lines.split {
			lines.end(chunk)
		}
		// A non-EOF error here typically means the process was killed and the
		// pipe was closed abruptly; log at debug level to avoid alarming
		// operators on expected termination paths.
		if !errors.Is(err, io.EOF) {
			// Use a background context in case ctx is already canceled.
			logger.DebugContext(
				context.Background(), "executor: output scan error",
				slog.String("task_id", taskID),
				slog.String("attempt_id", attemptID),
				slog.String("stream", stream),
				slog.Any("error", err),
			)
		}
		return
	}
}
