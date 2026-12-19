// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"log/slog"

	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
)

// envSink returns the session output sink that sends msg's environment action
// lines to [Config.EnvironmentOutput] as lines of msg's attempt, or nil when
// none is configured. A line over maxOutputLine reaches the handler in
// pieces, as task output does (see [lineSplitter]).
func (e *Executor) envSink(msg *protocol.AssignMsg) session.OutputSink {
	out := e.cfg.EnvironmentOutput
	if out == nil {
		return nil
	}
	taskID, attemptID := msg.TaskID, msg.AttemptID
	return func(sessionID, stream, line string) {
		lines := &lineSplitter{
			emit: func(b []byte) {
				out.HandleLine(context.Background(), taskID, attemptID, sessionID, stream, string(b))
			},
			onSplit: func() {},
		}
		lines.end([]byte(line))
	}
}

// endSession finishes msg's run before its terminal status is published: it
// exits the session's environments, whose onExit output reaches the task log,
// then flushes the attempt's log, so the server has the whole log before the
// task ends. It runs once per run. Without a session (one whose creation
// failed, having already exited what it entered) it only flushes. Without a
// run (an assignment handed back before Dispatch registered one) it does
// nothing.
//
// A hand-back (handBack: the worker is giving the attempt back, as the
// shutdown drain does) is not held up by the environments: endSession stops
// the session's output and only flushes, so the hand-back is published at
// once and the server can reclaim the task even if the machine goes away
// during a slow onExit. [session.Manager.Cleanup] exits the environments
// afterwards; their output reaches only the debug log, since a line handed
// to the log after the flush would be lost anyway, and the task runs again
// elsewhere.
//
// An onExit failure is logged and does not change the task's outcome.
// Otherwise [session.Manager.Cleanup], which runs later, finds no environment
// left to exit.
func (e *Executor) endSession(msg *protocol.AssignMsg, handBack bool) {
	e.mu.Lock()
	run := e.activeTasks[msg.AttemptID]
	var (
		sess      *session.Session
		sessionID string
	)
	if run != nil {
		sess, sessionID = run.sess, run.sessionID
	}
	e.mu.Unlock()
	if run == nil {
		return
	}
	run.ended.Do(func() {
		if sess != nil && handBack {
			sess.StopOutput()
		} else if sess != nil {
			if err := sess.ExitEnvironments(context.Background(), e.logger); err != nil {
				e.logger.WarnContext(
					context.Background(), "executor: environment teardown error before terminal status",
					slog.String("task_id", msg.TaskID),
					slog.String("attempt_id", msg.AttemptID),
					slog.String("session_id", sessionID),
					slog.Any("error", err),
				)
			}
		}
		e.flushTaskLogs(context.Background(), msg, sessionID)
	})
}
