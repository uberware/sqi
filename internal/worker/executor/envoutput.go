// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
)

// envSink returns the session output sink that sends msg's environment action
// lines to [Config.EnvironmentOutput] as lines of msg's attempt, or nil when
// none is configured. A line over maxOutputLine reaches the handler in
// pieces, as task output does (see [lineSplitter]), and the first split on
// each stream is logged as a warning.
func (e *Executor) envSink(msg *protocol.AssignMsg) session.OutputSink {
	out := e.cfg.EnvironmentOutput
	if out == nil {
		return nil
	}
	taskID, attemptID := msg.TaskID, msg.AttemptID
	warned := map[string]func(){}
	var warnedMu sync.Mutex
	warnSplit := func(stream string) func() {
		warnedMu.Lock()
		defer warnedMu.Unlock()
		w, ok := warned[stream]
		if !ok {
			w = sync.OnceFunc(func() {
				e.logger.WarnContext(
					context.Background(), "executor: environment output line over 64 KiB delivered in pieces",
					slog.String("task_id", taskID),
					slog.String("attempt_id", attemptID),
					slog.String("stream", stream),
				)
			})
			warned[stream] = w
		}
		return w
	}
	return func(sessionID, stream, line string) {
		if len(line) <= maxOutputLine {
			out.HandleLine(context.Background(), taskID, attemptID, sessionID, stream, line)
			return
		}
		lines := &lineSplitter{
			emit: func(b []byte) {
				out.HandleLine(context.Background(), taskID, attemptID, sessionID, stream, string(b))
			},
			onSplit: warnSplit(stream),
		}
		lines.end([]byte(line))
	}
}

// endSession finishes msg's run before its terminal status is published: it
// exits the session's environments, whose onExit output reaches the task log,
// then flushes the attempt's log, so the server has the whole log before the
// task ends. It runs once per run. Without a session (one whose creation
// failed, having already exited what it entered) it only flushes. Without a
// registered run it does nothing.
//
// A hand-back (handBack: the worker is giving the attempt back, as the
// shutdown drain does) is not held up by the environments: endSession only
// flushes, so the hand-back is published at once and the server can reclaim
// the task even if the machine goes away during a slow onExit.
// [session.Manager.Cleanup] exits the environments afterwards; the log
// publisher drops their output, since the attempt is already flushed, and the
// task runs again elsewhere.
//
// An onExit cannot hold back an outcome the run has already reached for long:
// the shutdown drain stopping execution, or [Config.EnvironmentExitWait]
// running out, ends the wait, and the status is published at once (see
// [Executor.exitEnvironments]). A cancel does not: the server ended the task
// when it sent the cancel, so ending the wait would only lose onExit output.
//
// An onExit failure is logged and does not change the task's outcome. Once
// endSession has run, [session.Manager.Cleanup] finds no environment left to
// exit, except after a hand-back. It returns the run, nil when none is
// registered.
func (e *Executor) endSession(msg *protocol.AssignMsg, handBack bool) *taskRun {
	e.mu.Lock()
	run := e.activeTasks[msg.AttemptID]
	var sess *session.Session
	if run != nil {
		sess = run.sess
		run.ending = true
	}
	e.mu.Unlock()
	if run == nil {
		return nil
	}
	run.ended.Do(func() {
		sessionID := ""
		if sess != nil {
			sessionID = sess.ID
		}
		if sess != nil && !handBack {
			e.exitEnvironments(msg, run, sess)
		}
		e.flushTaskLogs(context.Background(), msg, sessionID)
		// Given back before the status is sent: the server counts the GPUs
		// free from then on and may lease this worker their next task.
		run.gpus.Release()
	})
	return run
}

// exitEnvironments exits sess's environments and waits until their onExit
// actions finish, the shutdown drain cancels execution, or
// [Config.EnvironmentExitWait] runs out. The onExit actions keep running after
// an interrupted wait, to their own timeouts, and
// [Executor.waitForEnvironmentExit] holds the session's cleanup until they
// finish; output they print after the attempt's flush is dropped by the log
// publisher. The run's staging scratch directory is not held: it is removed
// once the status is out, as it is on a hand-back.
func (e *Executor) exitEnvironments(msg *protocol.AssignMsg, run *taskRun, sess *session.Session) {
	exited := make(chan struct{})
	e.mu.Lock()
	run.exited = exited
	e.mu.Unlock()
	attrs := []any{
		slog.String("task_id", msg.TaskID),
		slog.String("attempt_id", msg.AttemptID),
		slog.String("session_id", sess.ID),
	}
	go func() {
		defer close(exited)
		if err := sess.ExitEnvironments(context.Background(), e.logger); err != nil {
			e.logger.WarnContext(context.Background(), "executor: environment teardown error",
				append(attrs, slog.Any("error", err))...)
		}
	}()

	var waitOut <-chan time.Time
	if d := e.cfg.EnvironmentExitWait; d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		waitOut = timer.C
	}
	var why string
	select {
	case <-exited:
	case <-e.execCtx.Done():
		why = "the worker is shutting down"
	case <-waitOut:
		why = "worker.environment_exit_wait (" + e.cfg.EnvironmentExitWait.String() + ") ran out"
	}
	if why != "" {
		e.logger.WarnContext(context.Background(),
			"executor: publishing the task's status before its environments' onExit finished, since "+why+
				"; output the onExit prints from now on is not in the task log",
			attrs...)
	}
}

// waitForEnvironmentExit waits until the onExit actions
// [Executor.exitEnvironments] started for run have finished, so the session is
// not cleaned up under them.
func (e *Executor) waitForEnvironmentExit(run *taskRun) {
	e.mu.Lock()
	exited := run.exited
	e.mu.Unlock()
	if exited != nil {
		<-exited
	}
}
