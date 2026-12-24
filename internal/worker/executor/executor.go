// SPDX-License-Identifier: AGPL-3.0-or-later

// Package executor implements the bare-metal task executor for sqi-worker.
//
// An [Executor] starts OS processes via [os/exec] for each assigned task,
// captures their stdout and stderr line-by-line, manages per-task execution
// timeouts and cancellation per the OpenJD Action.cancelation method (TERMINATE
// = immediate SIGKILL, the spec default; NOTIFY_THEN_TERMINATE = SIGTERM then
// SIGKILL after the notify period), and publishes task-status messages back to
// sqi-server via NATS.
//
// # Interfaces
//
// Executor implements [lease.Dispatcher], so it can be wired directly into the
// lease loop. It also satisfies [heartbeat.StateSource] by exposing
// [Executor.ActiveTaskCount], [Executor.ActiveTaskIDs], and
// [Executor.LastAssignmentAt], and [heartbeat.AttemptSource] by exposing
// [Executor.ActiveAttemptIDs].
//
// # Concurrency
//
// The server gates how many tasks a worker receives by accounting for its CPU
// cores, memory and GPUs; the worker runs whatever it is leased without an
// additional local cap.
// Multiple leases are dispatched in separate goroutines and run concurrently.
//
// # Output handling
//
// The [OutputHandler] interface abstracts what happens with each line of
// process output. The log-chunk publisher and the OpenJD progress
// line parser implement this interface; [LogOutput] forwards lines to the
// structured logger.
//
// # Root-user check
//
// Call [CheckRootUser] before creating an Executor. It returns an error if the
// worker process is running as root on Linux/macOS and [Config.AllowRoot] is
// false (see docs/worker-configuration.md, "worker.allow_root").
package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uberware/sqi/internal/openjd/logprogress"
	"github.com/uberware/sqi/internal/worker/cancel"
	"github.com/uberware/sqi/internal/worker/gpualloc"
	"github.com/uberware/sqi/internal/worker/lease"
	"github.com/uberware/sqi/internal/worker/memwatch"
	"github.com/uberware/sqi/internal/worker/metrics"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
	"github.com/uberware/sqi/internal/worker/staging"
	"github.com/uberware/sqi/internal/worker/status"
)

// ── Interfaces ────────────────────────────────────────────────────────────────

// OutputHandler processes lines of output emitted by a running task process.
// Implementations include the log-chunk publisher and the
// OpenJD progress-line parser. An OutputHandler must be safe
// for concurrent use from multiple goroutines (multiple tasks may emit output
// simultaneously).
type OutputHandler interface {
	// HandleLine is called for each line read from the task process stdout or
	// stderr. stream is "stdout" or "stderr". The line does not include a
	// trailing newline.
	HandleLine(ctx context.Context, taskID, attemptID, sessionID, stream, line string)
}

// LogFlusher is an optional interface that an [OutputHandler] may implement
// to flush remaining buffered log output for a specific task attempt before
// the terminal status message is published.
//
// If the configured OutputHandler also implements LogFlusher, the executor
// calls FlushLogs once per attempt, after the task process has exited and the
// session's environments have been exited (their onExit output included), and
// before publishing the terminal "succeeded", "failed", or "canceled" status.
// The server therefore has the complete log before the task reaches a terminal
// state. There are two exceptions: a hand-back, and a run whose wait for its
// onExit actions is cut short ([Config.EnvironmentExitWait], or the shutdown
// drain). The executor then flushes and publishes first, and onExit output can
// reach the handler afterwards, or while the flush runs, so a handler should
// drop lines for an attempt it has flushed (the worker's log publisher does).
type LogFlusher interface {
	// FlushLogs drains all remaining buffered lines for the given
	// (taskID, attemptID) pair and blocks until the drain is complete.
	// It is idempotent: calling it multiple times is safe.
	FlushLogs(ctx context.Context, taskID, attemptID string) error
}

// TaskLifecycleHook is an optional interface that an [OutputHandler] may
// implement to participate in the per-task execution lifecycle.
//
// The executor calls [RegisterTask] before starting each task process and
// [Deregister] after the task completes, giving the handler a per-task cancel
// function it can call when an OpenJD fail directive is seen. After the process
// exits, the executor calls [TakeFailReason] to retrieve any stored failure
// reason before publishing the terminal status message.
//
// The OpenJD interceptor (internal/worker/openjd) implements this interface so
// that openjd_fail directives can terminate a specific task without canceling
// the worker-wide context.
type TaskLifecycleHook interface {
	// RegisterTask associates task metadata and a cancel function with
	// attemptID. The cancel function is called when an openjd_fail directive
	// is seen; termination then honors the action's OpenJD cancelation method
	// (TERMINATE by default → immediate SIGKILL; NOTIFY_THEN_TERMINATE →
	// SIGTERM then SIGKILL after the notify period).
	RegisterTask(attemptID, taskID, jobID, sessionID string, taskCancel context.CancelFunc)

	// Deregister removes the per-task state for attemptID. Safe to call
	// multiple times.
	Deregister(attemptID string)

	// TakeFailReason returns the failure reason stored by an openjd_fail
	// directive for attemptID and true if one is present. Returns ("", false)
	// if no openjd_fail was seen.
	TakeFailReason(attemptID string) (string, bool)
}

// ProgressPatternHook is an optional interface that an [OutputHandler] may
// implement to turn a step's SQI_LOG_PROGRESS patterns into progress and status
// updates.
//
// When an assignment carries LogProgress, the executor compiles it after
// [TaskLifecycleHook.RegisterTask] and before the process starts, and hands the
// matcher over with SetLogProgress. The OpenJD interceptor
// (internal/worker/openjd) implements it.
type ProgressPatternHook interface {
	// SetLogProgress installs m as attemptID's matcher.
	SetLogProgress(attemptID string, m *logprogress.Matcher)
}

// DiscardOutput is an [OutputHandler] that silently drops every line.
// Use it in tests or when output logging is disabled.
type DiscardOutput struct{}

// HandleLine discards the output line.
func (DiscardOutput) HandleLine(_ context.Context, _, _, _, _, _ string) {}

// LogOutput is an [OutputHandler] that forwards each output line to the
// structured logger at debug level. This is the default handler used when
// nil is passed to [New].
type LogOutput struct {
	Logger *slog.Logger
}

// HandleLine logs the output line at debug level.
func (l LogOutput) HandleLine(ctx context.Context, taskID, attemptID, sessionID, stream, line string) {
	l.Logger.DebugContext(
		ctx, "executor: task output",
		slog.String("task_id", taskID),
		slog.String("attempt_id", attemptID),
		slog.String("session_id", sessionID),
		slog.String("stream", stream),
		slog.String("line", line),
	)
}

// ── Config ────────────────────────────────────────────────────────────────────

// Config holds the tunable parameters for an [Executor].
type Config struct {
	// KillGracePeriod is the time the executor waits after sending SIGTERM
	// before escalating to SIGKILL when forcibly terminating a process during
	// worker force-shutdown (DrainAndShutdown). Defaults to 10 s when zero or
	// negative.
	//
	// Per-task timeout and per-task cancellation do not use this value; they
	// follow the assignment's OpenJD Action.cancelation method (TERMINATE =
	// immediate SIGKILL; NOTIFY_THEN_TERMINATE = SIGTERM then the action's notify
	// period). KillGracePeriod governs only the worker-shutdown grace window.
	KillGracePeriod time.Duration

	// Memory measures each attempt's peak memory, reported on its terminal
	// status. Nil measures nothing and reports no value.
	Memory *memwatch.Sampler

	// AllowRoot, when true, allows the worker to run as the root user on
	// Linux/macOS. [CheckRootUser] returns an error if this is false and the
	// process UID is 0.
	AllowRoot bool

	// StagingScratchDir is the base directory for per-attempt staged copies.
	// Passed to staging.New; staging is disabled when empty.
	StagingScratchDir string

	// StagingSyncCommand is the operator-configured sync command template.
	// Passed to staging.New; staging is disabled when empty.
	StagingSyncCommand string

	// StagingDefaults enables the built-in copy + TEMP scratch when staging is
	// otherwise unconfigured (no StagingScratchDir/StagingSyncCommand). Passed
	// to staging.New; when false an unconfigured stage_locally job fails hard.
	StagingDefaults bool

	// StagingIsolationCapable records, once per worker, whether this worker can
	// run-as-user isolate at all. cmd/sqi-worker sets it from
	// executor.IsRunningAsRoot. Passed to staging.New via
	// staging.WithIsolationCapable so the shared scratch base and job directory
	// are created traversable (0711) on a capable worker whichever job type's
	// assignment arrives first, and stay at the narrower 0750 on a worker that
	// can never isolate. See staging.WithIsolationCapable's doc for why this is
	// a per-worker, not per-assignment, decision.
	StagingIsolationCapable bool

	// FaultObserver, when non-nil, is told the outcome of every attempt that
	// ends "failed" or "succeeded", so a health monitor can tell the worker's
	// own failures from the job's. A cancel, a shutdown reclaim and an
	// ambiguous fault (a process or run-as-user account that would not start,
	// see fault.Ambiguous) are not reported.
	FaultObserver FaultObserver

	// HealthGate, when non-nil, refuses work while the worker is unhealthy: an
	// assignment dispatched while its Reason is not empty is handed back like
	// one that arrives while the worker is stopping, and never started.
	HealthGate HealthGate

	// StallSampleInterval is how often a task with a stall timeout
	// ([protocol.Action.StallTimeoutSeconds]) has its process tree's CPU time
	// and output sampled. Zero means [stall.DefaultInterval].
	StallSampleInterval time.Duration

	// EnvironmentOutput receives every line an assignment's environment
	// actions (onEnter, onExit) print, for the attempt's task log. The worker
	// sets it to the log publisher itself, not to the [OutputHandler] that
	// wraps it, so the task directives that handler acts on (openjd_progress,
	// openjd_status, openjd_fail) do not apply to environment output. Nil sends
	// environment output only to the worker's debug log.
	//
	// The attempt's single flush goes through the [OutputHandler]'s
	// [LogFlusher], so that flush must also flush this handler's lines for
	// the attempt, as the interceptor's does by passing it to the publisher
	// it wraps. A handler it does not reach is never flushed.
	EnvironmentOutput OutputHandler

	// EnvironmentExitWait is the longest a run that has reached its outcome
	// waits for its environments' onExit actions before its terminal status
	// is published; the onExit actions run on after it. Zero waits for as
	// long as they run.
	EnvironmentExitWait time.Duration

	// GPUs hands this host's GPUs to the tasks that reserve them. Nil gives
	// every task every GPU.
	GPUs *gpualloc.Allocator
}

// HealthGate reports why the worker should take no work, "" when it may (the
// worker's health monitor).
type HealthGate interface {
	Reason() string
}

// FaultObserver receives the outcome of each finished attempt. workerFault is
// true when the failure was certainly the worker's own, and reason is the
// failure text ("" for a success). It is called on the goroutine that publishes
// the outcome and must not block.
type FaultObserver interface {
	ObserveOutcome(workerFault bool, reason string)
}

// ── Internal types ────────────────────────────────────────────────────────────

// taskRun holds the in-memory runtime state of an executing task. It is
// stored in [Executor.activeTasks], keyed by attempt ID, from Dispatch until
// the task goroutine exits, or until Dispatch fails to create its session.
type taskRun struct {
	taskID    string
	attemptID string
	jobID     string

	// pid is set after the OS process has been started successfully.
	pid int
	// startedAt is the wall-clock time of os.Process.Start().
	startedAt time.Time

	// cancelFunc is the per-run context cancellation function, set by
	// Dispatch after creating the run's context, before session setup.
	// External Cancel() calls use it to stop session setup or the running
	// process. Protected by Executor.mu; nil until Dispatch sets it.
	cancelFunc context.CancelFunc

	// cancelRequested is true when Cancel() was called before cancelFunc was
	// set. Protected by Executor.mu; checked by applyCancelFunc.
	cancelRequested bool

	// actionDeadline is when the onRun action's timeout passes, zero when it
	// has none. Its timeout starts before its expressions are resolved, so it
	// bounds that resolution and the process together. Set and read only by
	// the run's own goroutine.
	actionDeadline time.Time

	// sess is the run's session, nil until Dispatch has created it (and for
	// good when creating it failed). Protected by Executor.mu.
	sess *session.Session

	// meter measures the attempt's peak memory from before its session is
	// created until its terminal status is sent; nil measures nothing. Set by
	// Dispatch before the run is registered and never written again.
	meter *memwatch.Meter

	// ended makes [Executor.endSession] run once per run.
	ended sync.Once

	// exited is closed when the onExit actions endSession started have
	// finished, nil if it started none. The session is cleaned up only after
	// it is closed. Protected by Executor.mu.
	exited chan struct{}

	// releaseGPUs gives back the GPUs the run was given. Set by Dispatch
	// before the run is registered, and safe to call twice; see freeGPUs.
	releaseGPUs func()

	// ending is set when endSession starts: the run has reached its outcome,
	// so the shutdown drain does not count it as killed. Protected by
	// Executor.mu.
	ending bool
}

// freeGPUs gives back the run's GPUs, if it was given any.
func (r *taskRun) freeGPUs() {
	if r.releaseGPUs != nil {
		r.releaseGPUs()
	}
}

// ── Executor ─────────────────────────────────────────────────────────────────

// Executor starts and manages bare-metal OS processes for assigned tasks.
//
// Create an instance with [New] and wire it into the pull loop and heartbeat
// publisher. Call [CheckRootUser] before creating an Executor to verify the
// process is not running as root. The worker's cancel subscription
// (package cancel) delivers the server's cancels to [Executor.Cancel].
type Executor struct {
	statusPub     *status.Publisher
	sessionMgr    *session.Manager
	m             *metrics.Metrics
	outputHandler OutputHandler
	logger        *slog.Logger
	cfg           Config
	stager        *staging.Stager

	mu sync.Mutex
	// activeTasks is keyed by attempt ID, not task ID: a worker re-leased a
	// task while a stale attempt of it still runs holds both, and each must
	// stay reachable by a cancel naming it until its own goroutine exits.
	activeTasks      map[string]*taskRun
	lastAssignmentAt *time.Time

	// held is the set of attempt IDs this worker process holds: added by Hold
	// (the lease loop, as soon as a batch is decoded) or Dispatch, removed when
	// the task goroutine exits after publishing its terminal status, or when
	// Dispatch fails before a goroutine exists. The heartbeat reports it so the
	// server can tell an attempt a live worker lost track of from one still in
	// flight. Protected by mu.
	held map[string]struct{}

	// execCtx / execCancel control the lifetime of every run, session setup
	// included. Dispatch derives each run's context from execCtx rather than
	// from the worker's signal context, so runs survive a SIGINT/SIGTERM and
	// are only stopped when DrainAndShutdown cancels execCtx after the
	// shutdown grace period expires.
	execCtx    context.Context
	execCancel context.CancelFunc

	// shuttingDown is set to true immediately before execCancel() is called in
	// DrainAndShutdown. runTask (in the stopCancel branch) and
	// publishSetupFailure check it to distinguish a force-shutdown stop
	// (a [protocol.MessageWorkerShutdown] hand-back) from a normal per-task
	// server cancel (publish "canceled").
	shuttingDown atomic.Bool

	// wg tracks every run, from Dispatch registering it (before its session is
	// created) until its task goroutine exits or Dispatch fails it, so
	// DrainAndShutdown can block until all have published their terminal
	// statuses.
	wg sync.WaitGroup

	// stallHooks lets a test drive the stall watcher. Nil outside tests.
	stallHooks *stallHooks
}

// stallHooks drives a task's stall watch from a test.
type stallHooks struct {
	// ticks, when not nil, replaces the watcher's sampling ticker.
	ticks <-chan time.Time
	// fired, when not nil, runs when the watcher fires, before the executor
	// acts on it. end tells when the task's process tree has finished.
	fired func(end taskEnd)
}

// New creates a ready-to-use Executor.
//
// statusPub is the typed status publisher used for all task-status messages;
// it must not be nil.
//
// outputHandler may be nil; if so [LogOutput] is used to forward process
// output to the structured logger.
//
// cfg.KillGracePeriod defaults to 10 s if zero or negative.
func New(
	statusPub *status.Publisher,
	sessionMgr *session.Manager,
	m *metrics.Metrics,
	outputHandler OutputHandler,
	cfg Config,
	logger *slog.Logger,
) *Executor {
	if cfg.KillGracePeriod <= 0 {
		cfg.KillGracePeriod = 10 * time.Second
	}
	if outputHandler == nil {
		outputHandler = LogOutput{Logger: logger}
	}

	execCtx, execCancel := context.WithCancel(context.Background())

	return &Executor{
		statusPub:     statusPub,
		sessionMgr:    sessionMgr,
		m:             m,
		outputHandler: outputHandler,
		logger:        logger,
		cfg:           cfg,
		stager: staging.New(cfg.StagingScratchDir, cfg.StagingSyncCommand, cfg.StagingDefaults, logger,
			staging.WithIsolationCapable(cfg.StagingIsolationCapable)),
		activeTasks: make(map[string]*taskRun),
		held:        make(map[string]struct{}),
		execCtx:     execCtx,
		execCancel:  execCancel,
	}
}

// ── lease.Dispatcher ──────────────────────────────────────────────────────────

// Dispatch implements [lease.Dispatcher].
//
// It creates a session synchronously, which enters the assignment's
// environments, then runs the task process on its own goroutine. The run is
// registered, with its context derived from e.execCtx, before the session is
// created, so a [Executor.Cancel] and the shutdown drain reach an environment
// being entered. ctx, the worker's root context, is used for logging and to
// tell whether the worker is stopping.
//
// Once ctx is done (SIGINT/SIGTERM, a service stop, a preemption notice), an
// assignment is not started: it is handed back
// ([protocol.MessageWorkerShutdown]) so the server reclaims it. Otherwise the
// rest of a leased batch would enter its environments during the drain. An
// assignment dispatched while [Config.HealthGate] reports a reason is handed
// back the same way, with [protocol.MessageWorkerUnhealthy]. A hand-back is
// logged here and returns an error wrapping [ErrHandedBack].
//
// A failed session setup is published as a terminal status (see
// [Executor.publishSetupFailure]), so the server sees the actual reason rather
// than a lease timeout, and returns an error for the lease loop to log.
//
// An assignment for an attempt this executor has a registered run for is
// ignored: nothing is published or released for it, and Dispatch returns an
// error wrapping [ErrAttemptRunning] for the lease loop to log. The check is
// not atomic with the run's registration, and covers a run only until it is
// unregistered, before its session's cleanup. The server mints a new attempt
// ID for every lease, so a repeat comes only from a server fault.
func (e *Executor) Dispatch(ctx context.Context, msg *protocol.AssignMsg) error {
	// Idempotent: the lease loop normally held the whole batch already. From
	// here every return that does not start runTask must release the attempt,
	// except a repeat of a running attempt, whose run releases it; runTask
	// releases it on the paths that do.
	e.Hold(msg.AttemptID)

	// A repeat of an attempt already running here is ignored: publishing or
	// releasing anything for it would end the running attempt's report.
	e.mu.Lock()
	_, running := e.activeTasks[msg.AttemptID]
	e.mu.Unlock()
	if running {
		return fmt.Errorf("executor: attempt %s: %w", msg.AttemptID, ErrAttemptRunning)
	}

	if ctx.Err() != nil {
		return e.refuseStopping(ctx, msg)
	}
	if e.cfg.HealthGate != nil {
		if reason := e.cfg.HealthGate.Reason(); reason != "" {
			return e.refuseUnhealthy(ctx, msg, reason)
		}
	}

	run := &taskRun{
		taskID:    msg.TaskID,
		attemptID: msg.AttemptID,
		jobID:     msg.JobID,
		meter:     e.cfg.Memory.NewMeter(),
	}
	gpuEnv, releaseGPUs := e.cfg.GPUs.Take(msg.GPUs)
	run.releaseGPUs = releaseGPUs
	if len(gpuEnv) > 0 {
		e.logger.InfoContext(ctx, "executor: giving the task its GPUs",
			slog.String("task_id", msg.TaskID), slog.String("attempt_id", msg.AttemptID), slog.Any("env", gpuEnv))
	}

	// wg.Add(1) before addActiveTask closes the TOCTOU window: if DrainAndShutdown
	// polls activeTasks and sees this task, the WaitGroup counter is already ≥1,
	// so wg.Wait() will not return prematurely. Both happen before the session
	// is created so the drain waits for (and counts) a run still entering its
	// environments.
	e.wg.Add(1)
	e.addActiveTask(run)

	// The run's context, derived from e.execCtx (not from ctx) so session setup
	// and the task survive SIGINT/SIGTERM and are stopped only by a per-task
	// cancel or by DrainAndShutdown canceling execCtx after the grace period.
	// applyCancelFunc fires it at once if Cancel already flagged the run.
	runCtx, runCancel := context.WithCancel(e.execCtx)
	e.applyCancelFunc(run, runCancel)

	sess, err := e.sessionMgr.Create(runCtx, msg,
		session.WithOutput(e.envSink(msg)), session.WithMeter(run.meter), session.WithBaseEnv(gpuEnv))
	if err != nil {
		return e.failSetup(ctx, msg, run, runCtx, runCancel, err)
	}

	e.mu.Lock()
	run.sess = sess
	e.mu.Unlock()

	// Launch the task goroutine. ctx is used only for log call context; task
	// execution is gated on runCtx.
	go e.runTask(ctx, msg, sess, run, runCtx, runCancel)

	return nil
}

// failSetup ends a run whose session could not be created: it publishes the
// failure, then unregisters the run, releases the held attempt and signals the
// WaitGroup, and returns the wrapped error for Dispatch to return.
func (e *Executor) failSetup(
	ctx context.Context, msg *protocol.AssignMsg, run *taskRun,
	runCtx context.Context, runCancel context.CancelFunc, err error,
) error {
	wrapped := fmt.Errorf("executor: create session: %w", err)
	e.logger.ErrorContext(
		ctx, "executor: dispatch failed before task execution — failing task",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.Any("error", wrapped),
	)
	e.publishSetupFailure(msg, runCtx, wrapped)
	// Release only after the failure is published: a heartbeat that stops
	// reporting the attempt before its terminal status lands would invite
	// the server to reclaim an attempt this worker is still failing. wg.Done
	// last, so the drain returns only once all of this is done.
	e.removeActiveTask(run)
	e.release(msg.AttemptID)
	runCancel()
	e.wg.Done()
	return wrapped
}

// ErrAttemptRunning is wrapped by the error Dispatch returns for an assignment
// whose attempt this executor is already running; the assignment is ignored.
var ErrAttemptRunning = errors.New("attempt is already running here; ignoring the repeated assignment")

// ErrHandedBack is wrapped by the error Dispatch returns for an assignment it
// handed back unstarted, because the worker is stopping or unhealthy. It is
// [lease.ErrHandedBack], so the lease loop does not log the dispatch again.
var ErrHandedBack = lease.ErrHandedBack

// refuseStopping ends an assignment dispatched after the worker was told to
// stop, before anything of it is registered or started: it publishes a
// [protocol.MessageWorkerShutdown] hand-back, releases the held attempt, and
// returns an error wrapping [ErrHandedBack] and the stop's cause for Dispatch
// to return.
func (e *Executor) refuseStopping(ctx context.Context, msg *protocol.AssignMsg) error {
	e.logger.InfoContext(
		ctx, "executor: worker is stopping — not starting task",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
	)
	e.handBack(msg, protocol.MessageWorkerShutdown)
	return fmt.Errorf("executor: worker is stopping: %w: %w", context.Cause(ctx), ErrHandedBack)
}

// refuseUnhealthy ends an assignment that arrived while the worker is
// unhealthy (a lease request already waiting on the server when it turned
// unhealthy) the way [Executor.refuseStopping] does, with
// [protocol.MessageWorkerUnhealthy]: it is handed back as a reclaim, so the job
// is not charged for it, and the server records why.
func (e *Executor) refuseUnhealthy(ctx context.Context, msg *protocol.AssignMsg, reason string) error {
	e.logger.WarnContext(
		ctx, "executor: worker is unhealthy — handing task back",
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("reason", reason),
	)
	e.handBack(msg, protocol.MessageWorkerUnhealthy)
	return fmt.Errorf("executor: worker is unhealthy: %s: %w", reason, ErrHandedBack)
}

// handBack publishes a hand-back with message ([protocol.MessageWorkerShutdown]
// or [protocol.MessageWorkerUnhealthy]), which the server treats as a reclaim,
// for an assignment nothing of which was registered or started, then releases
// the held attempt.
func (e *Executor) handBack(msg *protocol.AssignMsg, message string) {
	st, reason, cause := handBackOutcome(message)
	e.publishEnded(msg, "", st, nil, reason, cause)
	// Released only after the status is published, as failSetup does.
	e.release(msg.AttemptID)
}

// Hold records attemptID as held by this worker from now until its task ends
// (or Dispatch fails before running it). The lease loop holds a whole batch
// before dispatching any of it, so an attempt waiting behind another's session
// setup is still reported. Idempotent.
func (e *Executor) Hold(attemptID string) {
	e.mu.Lock()
	e.held[attemptID] = struct{}{}
	e.mu.Unlock()
}

// release drops attemptID from the held set.
func (e *Executor) release(attemptID string) {
	e.mu.Lock()
	delete(e.held, attemptID)
	e.mu.Unlock()
}

// ActiveAttemptIDs returns a sorted snapshot of the held attempts together
// with those whose status report the stream has not yet acknowledged
// ([status.Publisher.WithPending]). Implements [heartbeat.AttemptSource].
func (e *Executor) ActiveAttemptIDs() []string {
	e.mu.Lock()
	ids := slices.Collect(maps.Keys(e.held))
	e.mu.Unlock()
	return e.statusPub.WithPending(ids)
}

// TaskMemory returns the memory each measured run holds now, in bytes, by task
// ID. Implements [heartbeat.MemorySource].
func (e *Executor) TaskMemory() map[string]int64 {
	e.mu.Lock()
	runs := slices.Collect(maps.Values(e.activeTasks))
	e.mu.Unlock()
	// Read outside the lock: a meter's own lock is held while it samples.
	out := make(map[string]int64, len(runs))
	for _, run := range runs {
		if n, ok := run.meter.Current(); ok {
			out[run.taskID] = n
		}
	}
	return out
}

// ── heartbeat.StateSource ─────────────────────────────────────────────────────

// ActiveTaskCount returns the number of runs in progress, from Dispatch
// registering a run until its goroutine exits.
// Implements [heartbeat.StateSource].
func (e *Executor) ActiveTaskCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.activeTasks)
}

// ActiveTaskIDs returns a snapshot of the IDs of all currently running tasks,
// each once, however many attempts of it run. Implements
// [heartbeat.StateSource].
func (e *Executor) ActiveTaskIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := make(map[string]struct{}, len(e.activeTasks))
	for _, run := range e.activeTasks {
		ids[run.taskID] = struct{}{}
	}
	return slices.Collect(maps.Keys(ids))
}

// LastAssignmentAt returns the time of the most recent task assignment
// dispatched to this executor, or nil if none has been dispatched.
// Implements [heartbeat.StateSource].
func (e *Executor) LastAssignmentAt() *time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastAssignmentAt
}

// ── Internal helpers ──────────────────────────────────────────────────────────

// addActiveTask registers run in the active-tasks map, updates the
// last-assignment timestamp, and increments the Prometheus gauge.
func (e *Executor) addActiveTask(run *taskRun) {
	now := time.Now()
	e.mu.Lock()
	e.activeTasks[run.attemptID] = run
	e.lastAssignmentAt = &now
	e.mu.Unlock()
	e.m.ActiveTasks.Inc()
}

// unfinishedRuns returns how many registered runs have not yet reached their
// outcome (see taskRun.ending).
func (e *Executor) unfinishedRuns() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, run := range e.activeTasks {
		if !run.ending {
			n++
		}
	}
	return n
}

// removeActiveTask removes run from the active-tasks map and decrements the
// Prometheus gauge.
func (e *Executor) removeActiveTask(run *taskRun) {
	// endSession gives the GPUs back before the status; this covers a run that
	// ended without one.
	run.freeGPUs()
	e.mu.Lock()
	if e.activeTasks[run.attemptID] == run {
		delete(e.activeTasks, run.attemptID)
	}
	e.mu.Unlock()
	run.meter.Close() // normally closed already, by the terminal status
	e.m.ActiveTasks.Dec()
}

// applyCancelFunc stores taskCancel in run (under e.mu) and calls it
// immediately if Cancel() was called before Dispatch made the run's context
// (cancelRequested flag path).
func (e *Executor) applyCancelFunc(run *taskRun, taskCancel context.CancelFunc) {
	e.mu.Lock()
	run.cancelFunc = taskCancel
	early := run.cancelRequested
	e.mu.Unlock()
	if early {
		taskCancel()
	}
}

// lastProgress returns the most-recently seen openjd_progress value for
// attemptID, or nil if the output handler does not implement progress
// tracking or no progress directive has been seen yet.
//
// It uses an anonymous interface check so the executor package does not need
// to import openjd.
func (e *Executor) lastProgress(attemptID string) *int {
	type progressReader interface {
		LastProgress(string) *int
	}
	if pr, ok := e.outputHandler.(progressReader); ok {
		return pr.LastProgress(attemptID)
	}
	return nil
}

// finishProgress flushes the output handler's pending progress snapshot for
// attemptID, stops later ones, and returns the last progress seen. Handlers
// without FinishProgress fall back to [Executor.lastProgress].
func (e *Executor) finishProgress(attemptID string) *int {
	type progressFinisher interface {
		FinishProgress(string) *int
	}
	if pf, ok := e.outputHandler.(progressFinisher); ok {
		return pf.FinishProgress(attemptID)
	}
	return e.lastProgress(attemptID)
}

// Cancel requests cancellation of the task identified by taskID.
//
// A run is known from the moment Dispatch registers it, before its session is
// created, so a cancel reaches session setup as well as the task. Its per-run
// context is canceled: an environment being entered is stopped by that
// action's cancelation method, the task never starts, and the attempt is
// reported canceled; a running task process is terminated per the
// assignment's OpenJD Action.cancelation method (TERMINATE by default →
// immediate SIGKILL; NOTIFY_THEN_TERMINATE → SIGTERM then SIGKILL after the
// notify period). If the run is known but its context does not exist yet, the
// cancel is noted and takes effect as soon as Dispatch makes it. A run that
// is exiting its environments is left to finish: its onExit actions run on and
// its status still waits for them (see [Executor.exitEnvironments]).
//
// A non-empty attemptID limits the cancel to that attempt
// ([protocol.TaskCancelMsg.AttemptID]); a run of another attempt is left
// alone. An empty one stops every run of the task. An empty taskID with a
// non-empty attemptID stops that attempt whatever its task; both empty stop
// nothing.
//
// Returns true if a matching run was found in the active-tasks map
// (regardless of whether cancellation completed), false if none was (already
// finished, never dispatched, or another attempt).
func (e *Executor) Cancel(taskID, attemptID string) bool {
	e.mu.Lock()
	var stop []context.CancelFunc
	found := false
	for _, run := range e.activeTasks {
		if !cancel.Applies(taskID, attemptID, run.taskID, run.attemptID) {
			continue
		}
		found = true
		// The server frees a canceled task's GPUs at once, so its replacement
		// can arrive while this run is still stopping.
		run.freeGPUs()
		if run.cancelFunc != nil {
			stop = append(stop, run.cancelFunc)
			continue
		}
		// cancelFunc not yet set: Dispatch has registered the run (addActiveTask)
		// but not yet created its context (applyCancelFunc). Flag the run so
		// applyCancelFunc cancels it as soon as it stores the function.
		run.cancelRequested = true
	}
	e.mu.Unlock()
	for _, f := range stop {
		f()
	}
	return found
}

// DrainAndShutdown implements the worker graceful-shutdown sequence.
//
// It first waits up to gracePeriod for all in-flight tasks to complete
// naturally. If tasks are still running when the grace period expires, it sets
// the shuttingDown flag (so goroutines publish a
// [protocol.MessageWorkerShutdown] hand-back rather than "canceled") and
// cancels the shared execCtx, triggering SIGTERM → SIGKILL escalation in each
// runTask goroutine and stopping each environment still being entered by its
// action's cancelation method. It then blocks until every run has published its
// terminal status and ended.
//
// A run counts from the moment Dispatch registers it, before its session is
// created, so a run still entering its environments is waited for and counted.
// A run that has reached its outcome counts as completed even if its onExit
// actions are still running when the grace period runs out (stopping
// execution ends the wait for them and its outcome is published unchanged);
// those actions are still waited for.
//
// Returns (completed, killed): the number of tasks that finished naturally
// during the grace period vs the number that were force-terminated.
//
// A gracePeriod of zero skips the wait phase and force-kills immediately.
func (e *Executor) DrainAndShutdown(gracePeriod time.Duration) (completed, killed int) {
	e.mu.Lock()
	initial := len(e.activeTasks)
	e.mu.Unlock()

	if initial == 0 {
		// A run that has published its status can still be exiting its
		// environments (see [Executor.exitEnvironments]); wait for it.
		e.wg.Wait()
		return 0, 0
	}

	if gracePeriod > 0 {
		// Poll until all tasks complete naturally or the grace period expires.
		timer := time.NewTimer(gracePeriod)
		defer timer.Stop()
		poll := time.NewTicker(50 * time.Millisecond)
		defer poll.Stop()

	drainLoop:
		for {
			select {
			case <-timer.C:
				break drainLoop
			case <-poll.C:
				e.mu.Lock()
				remaining := len(e.activeTasks)
				e.mu.Unlock()
				if remaining == 0 {
					// All tasks completed naturally within the grace period.
					e.wg.Wait()
					return initial, 0
				}
			}
		}
	}

	// Grace period expired (or gracePeriod == 0): snapshot the survivors, set
	// the shutdown flag, and cancel all task execution contexts.
	killed = e.unfinishedRuns()

	// A run Dispatch registers after the initial snapshot (one it began just
	// before the worker's context was canceled) can be among the survivors, so
	// killed may exceed initial; no run then finished naturally.
	completed = max(initial-killed, 0)

	e.shuttingDown.Store(true)
	e.execCancel() // cancels all task execution contexts → SIGTERM → SIGKILL

	// Block until every goroutine has published its terminal status and exited.
	e.wg.Wait()
	return
}
