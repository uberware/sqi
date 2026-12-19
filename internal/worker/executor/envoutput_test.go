// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// envRecorder is an OutputHandler and LogFlusher that records task output,
// environment output and flushes as one ordered list of events:
// "line:<stream>:<text>" for a line and "flush" for a FlushLogs. It also
// records how many status messages had been published when each flush ran, so
// a test can tell the flush came before the terminal status.
type envRecorder struct {
	nc *stubNATS

	mu              sync.Mutex
	events          []string
	statusesAtFlush []int
}

func (r *envRecorder) HandleLine(_ context.Context, _, _, _, stream, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "line:"+stream+":"+line)
}

func (r *envRecorder) FlushLogs(_ context.Context, _, _ string) error {
	n := len(r.nc.statuses())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "flush")
	r.statusesAtFlush = append(r.statusesAtFlush, n)
	return nil
}

func (r *envRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *envRecorder) has(event string) bool {
	return slices.Contains(r.all(), event)
}

// count returns how many recorded events equal event.
func (r *envRecorder) count(event string) int {
	n := 0
	for _, ev := range r.all() {
		if ev == event {
			n++
		}
	}
	return n
}

// waitFor fails the test unless event is recorded within timeout.
func (r *envRecorder) waitFor(t *testing.T, event string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !r.has(event) {
		if time.Now().After(deadline) {
			t.Fatalf("event %q not recorded within %s; events %q", event, timeout, r.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// newEnvOutputExecutor returns an executor whose task output and environment
// output both go to one envRecorder, as the worker wires them.
func newEnvOutputExecutor(t *testing.T) (*executor.Executor, *stubNATS, *envRecorder) {
	t.Helper()
	rec := &envRecorder{}
	exec, nc, _ := buildTestExecutor(t, rec, fmtres.ExprLimits{}, executor.Config{EnvironmentOutput: rec})
	rec.nc = nc
	return exec, nc, rec
}

func shAction(script string) *protocol.Action {
	return &protocol.Action{Command: "sh", Args: []string{"-c", script}}
}

// envOutputAssign is an assignment running onRun inside one environment that
// prints ENTER on entry and EXIT on exit.
func envOutputAssign(attemptID string, onRun *protocol.Action) *protocol.AssignMsg {
	return &protocol.AssignMsg{
		Version:   protocol.ProtocolVersion,
		Type:      protocol.TypeAssign,
		TaskID:    "task-" + attemptID,
		AttemptID: attemptID,
		JobID:     "job-envout",
		OnRun:     onRun,
		Environments: []protocol.AssignEnvironment{
			{Name: "NameEnv", OnEnter: shAction("echo ENTER"), OnExit: shAction("echo EXIT")},
		},
	}
}

// assertInOrder fails unless want appears in events in that order.
func assertInOrder(t *testing.T, events, want []string) {
	t.Helper()
	i := 0
	for _, ev := range events {
		if i < len(want) && ev == want[i] {
			i++
		}
	}
	if i != len(want) {
		t.Fatalf("events %q do not contain %q in order", events, want)
	}
}

// assertFlushedOnceLastBeforeTerminal fails unless the log was flushed exactly
// once, after every line, before any terminal status was published.
func assertFlushedOnceLastBeforeTerminal(t *testing.T, rec *envRecorder) {
	t.Helper()
	events := rec.all()
	if n := rec.count("flush"); n != 1 {
		t.Fatalf("flushed %d times; want 1 (events %q)", n, events)
	}
	if events[len(events)-1] != "flush" {
		t.Fatalf("last event = %q; want flush (events %q)", events[len(events)-1], events)
	}
	rec.mu.Lock()
	at := rec.statusesAtFlush[0]
	rec.mu.Unlock()
	statuses := rec.nc.statuses()
	for _, st := range statuses[:min(at, len(statuses))] {
		if st != "running" {
			t.Fatalf("terminal status %q was published before the flush (statuses %v)", st, statuses)
		}
	}
}

func dispatchAndWait(t *testing.T, exec *executor.Executor, nc *stubNATS, msg *protocol.AssignMsg) {
	t.Helper()
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Logf("Dispatch: %v", err)
	}
	waitForTerminal(t, nc, 15*time.Second)
}

// TestEnvironmentOutput_OrderedBeforeTerminal pins the task log's order on
// each way a task can end on the worker: the environments' entry output, the
// task's, the environments' exit output, one flush, and only then the
// terminal status.
func TestEnvironmentOutput_OrderedBeforeTerminal(t *testing.T) {
	skipOnWindows(t)
	tests := []struct {
		name       string
		onRun      string
		edit       func(*protocol.AssignMsg)
		wantOrder  []string
		wantStatus string
		// forbidden is an event the run must not record.
		forbidden string
	}{
		{
			name:       "succeeded",
			onRun:      "echo TASK",
			wantOrder:  []string{"line:stdout:ENTER", "line:stdout:TASK", "line:stdout:EXIT", "flush"},
			wantStatus: "succeeded",
		},
		{
			name:       "failed",
			onRun:      "echo TASK; exit 2",
			wantOrder:  []string{"line:stdout:ENTER", "line:stdout:TASK", "line:stdout:EXIT", "flush"},
			wantStatus: "failed",
		},
		{
			// The onRun will not resolve, so the task fails before its process
			// starts; the environments it entered are still exited first.
			name:       "pre-execution failure",
			onRun:      "echo TASK {{Task.Param.Missing}}",
			wantOrder:  []string{"line:stdout:ENTER", "line:stdout:EXIT", "flush"},
			wantStatus: "failed",
			forbidden:  "line:stdout:TASK",
		},
		{
			// The second environment's onEnter fails: the first's entry, the
			// failing action's own output and the first's exit are flushed
			// before the setup failure.
			name:  "failed onEnter",
			onRun: "echo TASK",
			edit: func(m *protocol.AssignMsg) {
				m.Environments = []protocol.AssignEnvironment{
					{Name: "one", OnEnter: shAction("echo enter-1"), OnExit: shAction("echo exit-1")},
					{Name: "two", OnEnter: shAction("echo enter-2; exit 3")},
				}
			},
			wantOrder:  []string{"line:stdout:enter-1", "line:stdout:enter-2", "line:stdout:exit-1", "flush"},
			wantStatus: "failed",
		},
		{
			// An onExit that fails is logged and leaves the task succeeded.
			name:  "onExit failure",
			onRun: "echo TASK",
			edit: func(m *protocol.AssignMsg) {
				m.Environments[0].OnExit = shAction("echo EXIT; exit 4")
			},
			wantOrder:  []string{"line:stdout:TASK", "line:stdout:EXIT", "flush"},
			wantStatus: "succeeded",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec, nc, rec := newEnvOutputExecutor(t)
			msg := envOutputAssign("a-order", shAction(tt.onRun))
			if tt.edit != nil {
				tt.edit(msg)
			}
			dispatchAndWait(t, exec, nc, msg)

			assertInOrder(t, rec.all(), tt.wantOrder)
			assertFlushedOnceLastBeforeTerminal(t, rec)
			if tt.forbidden != "" && rec.has(tt.forbidden) {
				t.Errorf("recorded %q; events %q", tt.forbidden, rec.all())
			}
			if got := nc.lastStatus().Status; got != tt.wantStatus {
				t.Errorf("last status = %q; want %q", got, tt.wantStatus)
			}
		})
	}
}

// TestEnvironmentOutput_CanceledTaskRunsOnExitFirst pins that a task canceled
// while it runs exits its environments, and flushes their output, before
// canceled is published.
func TestEnvironmentOutput_CanceledTaskRunsOnExitFirst(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-cancel", shAction("echo TASK; sleep 30"))
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	rec.waitFor(t, "line:stdout:TASK", 10*time.Second)
	if !exec.Cancel(msg.TaskID, msg.AttemptID) {
		t.Fatal("Cancel found no run")
	}
	waitForTerminal(t, nc, 15*time.Second)

	assertInOrder(t, rec.all(), []string{"line:stdout:ENTER", "line:stdout:TASK", "line:stdout:EXIT", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)
	if got := nc.lastStatus().Status; got != "canceled" {
		t.Errorf("last status = %q; want canceled", got)
	}
}

// TestEnvironmentOutput_LongLineSplit pins that an environment line over
// 64 KiB reaches the log in pieces, as task output does.
func TestEnvironmentOutput_LongLineSplit(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-long", shAction("echo TASK"))
	msg.Environments[0].OnEnter = shAction("head -c 70000 /dev/zero | tr '\\0' a; echo")
	dispatchAndWait(t, exec, nc, msg)

	var lens []int
	for _, ev := range rec.all() {
		if rest, ok := strings.CutPrefix(ev, "line:stdout:"); ok && strings.HasPrefix(rest, "aaa") {
			lens = append(lens, len(rest))
		}
	}
	if want := []int{65536, 70000 - 65536}; !slices.Equal(lens, want) {
		t.Errorf("long line delivered as pieces of %v bytes; want %v", lens, want)
	}
}

// TestEnvironmentOutput_RedactedThroughExecutor pins that environment output
// reaches the worker's handler redacted: an onEnter's openjd_redacted_env value
// is replaced in its own directive, in a later openjd_env line and in an
// onExit that echoes it.
func TestEnvironmentOutput_RedactedThroughExecutor(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-redact", shAction("echo TASK"))
	msg.Environments[0].OnEnter = shAction("echo 'openjd_redacted_env: PW=shh'; echo 'openjd_env: URL=u:shh@h'")
	msg.Environments[0].OnExit = shAction(`echo "exit $PW"`)
	dispatchAndWait(t, exec, nc, msg)

	assertInOrder(t, rec.all(), []string{
		"line:stdout:openjd_redacted_env: PW=<redacted>",
		"line:stdout:openjd_env: URL=u:<redacted>@h",
		"line:stdout:exit <redacted>",
		"flush",
	})
	for _, ev := range rec.all() {
		if strings.Contains(ev, "shh") {
			t.Errorf("secret value reached the handler: %q", ev)
		}
	}
}

// TestEnvironmentOutput_NotSentToTaskHandler pins that environment output
// goes to Config.EnvironmentOutput, never through the task's OutputHandler,
// whose task directives (openjd_progress, openjd_fail) do not apply to it.
func TestEnvironmentOutput_NotSentToTaskHandler(t *testing.T) {
	skipOnWindows(t)
	task, env := &captureOutput{}, &captureOutput{}
	exec, nc, _ := buildTestExecutor(t, task, fmtres.ExprLimits{}, executor.Config{EnvironmentOutput: env})
	msg := envOutputAssign("a-route", shAction("echo TASK"))
	msg.Environments[0].OnEnter = shAction("echo 'openjd_progress: 50'")
	dispatchAndWait(t, exec, nc, msg)

	if !slices.Contains(env.all(), capturedLine{stream: "stdout", line: "openjd_progress: 50"}) {
		t.Errorf("environment handler lines = %v; want the onEnter line", env.all())
	}
	for _, l := range task.all() {
		if l.line == "openjd_progress: 50" || l.line == "EXIT" {
			t.Errorf("task handler received environment line %q", l.line)
		}
	}
}

// TestEnvironmentOutput_ShutdownHandBackPublishesBeforeOnExit pins that a task
// the shutdown drain stops is handed back before its environments are exited,
// so the server reclaims it at once even when an onExit is slow or the machine
// goes away during it. The onExit still runs, and its output reaches the
// handler only after the attempt's flush (the log publisher drops it there;
// see logstreamer's TestHandleLineAfterFlush).
func TestEnvironmentOutput_ShutdownHandBackPublishesBeforeOnExit(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	marker := filepath.Join(t.TempDir(), "exited")
	msg := envOutputAssign("a-handback", shAction("echo TASK; sleep 30"))
	msg.Environments[0].OnExit = shAction("sleep 6; echo EXIT; touch '" + marker + "'")
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	rec.waitFor(t, "line:stdout:TASK", 10*time.Second)

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		exec.DrainAndShutdown(0)
	}()

	waitForTerminal(t, nc, 10*time.Second)
	wantWorkerShutdown(t, nc)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the onExit finished before the hand-back was published; want the hand-back first")
	}

	select {
	case <-drained:
	case <-time.After(15 * time.Second):
		t.Fatal("DrainAndShutdown did not return")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the onExit never ran: %v", err)
	}
	assertInOrder(t, rec.all(), []string{"line:stdout:TASK", "flush", "line:stdout:EXIT"})
	if n := rec.count("flush"); n != 1 {
		t.Errorf("flushed %d times; want 1", n)
	}
}

// TestEnvironmentOutput_InterruptedOnExitPublishesAtOnce pins that a task whose
// onExit is still running when the shutdown drain stops execution publishes
// the outcome it already reached at once rather than waiting for the onExit,
// so the status is out before a supervisor can kill the worker. The onExit
// still runs to its end in the session's directory: the session is cleaned up
// only after it.
func TestEnvironmentOutput_InterruptedOnExitPublishesAtOnce(t *testing.T) {
	skipOnWindows(t)
	tests := []struct {
		name      string
		interrupt func(*executor.Executor, *protocol.AssignMsg) <-chan struct{}
	}{
		{
			name: "shutdown",
			interrupt: func(exec *executor.Executor, _ *protocol.AssignMsg) <-chan struct{} {
				done := make(chan struct{})
				go func() {
					defer close(done)
					exec.DrainAndShutdown(0)
				}()
				return done
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec, nc, rec := newEnvOutputExecutor(t)
			marker := filepath.Join(t.TempDir(), "exited")
			msg := envOutputAssign("a-interrupt-"+tt.name, shAction("echo TASK"))
			// The onExit writes into its working directory, the session's, so
			// the marker exists only if the session outlived the onExit.
			msg.Environments[0].OnExit = shAction("echo EXIT-START; sleep 6; echo x > in-session && cp in-session '" + marker + "'")
			if err := exec.Dispatch(context.Background(), msg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			rec.waitFor(t, "line:stdout:EXIT-START", 10*time.Second)

			done := tt.interrupt(exec, msg)
			waitForTerminal(t, nc, 4*time.Second)
			if got := nc.lastStatus().Status; got != "succeeded" {
				t.Errorf("last status = %q; want succeeded, the outcome the task reached", got)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Error("the onExit finished before the status was published; want the status first")
			}
			assertFlushedOnceLastBeforeTerminal(t, rec)

			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("DrainAndShutdown did not return")
			}
			if _, err := os.Stat(marker); err != nil {
				t.Errorf("the onExit did not finish in the session's directory: %v", err)
			}
		})
	}
}

// TestEnvironmentOutput_CancelKeepsOnExitWait pins that a cancel never ends
// the wait for the environments' onExit actions, whether the task was still
// running when it came, or had finished, or the cancel is repeated (as the
// server's reconcile sweep repeats one for an attempt it has closed): the
// server ended the task when it sent the cancel, so the worker keeps the whole
// onExit output, flushed before its status.
func TestEnvironmentOutput_CancelKeepsOnExitWait(t *testing.T) {
	skipOnWindows(t)
	tests := []struct {
		name       string
		onRun      string
		cancelRun  bool
		wantStatus string
	}{
		{name: "canceled while running", onRun: "echo TASK; sleep 30", cancelRun: true, wantStatus: "canceled"},
		{name: "canceled after finishing", onRun: "echo TASK", wantStatus: "succeeded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec, nc, rec := newEnvOutputExecutor(t)
			msg := envOutputAssign("a-cancelwait", shAction(tt.onRun))
			msg.Environments[0].OnExit = shAction("echo EXIT-START; sleep 2; echo EXIT-END")
			if err := exec.Dispatch(context.Background(), msg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if tt.cancelRun {
				rec.waitFor(t, "line:stdout:TASK", 10*time.Second)
				if !exec.Cancel(msg.TaskID, msg.AttemptID) {
					t.Fatal("Cancel found no run")
				}
			}
			rec.waitFor(t, "line:stdout:EXIT-START", 10*time.Second)
			exec.Cancel(msg.TaskID, msg.AttemptID)
			exec.Cancel("", msg.AttemptID)
			waitForTerminal(t, nc, 15*time.Second)

			assertInOrder(t, rec.all(), []string{"line:stdout:EXIT-START", "line:stdout:EXIT-END", "flush"})
			assertFlushedOnceLastBeforeTerminal(t, rec)
			if got := nc.lastStatus().Status; got != tt.wantStatus {
				t.Errorf("last status = %q; want %q", got, tt.wantStatus)
			}
		})
	}
}

// TestEnvironmentOutput_ExitWaitBounded pins Config.EnvironmentExitWait: a
// finished task whose onExit outlasts it publishes its outcome when the wait
// runs out, and the onExit still runs to its end in the session's directory.
func TestEnvironmentOutput_ExitWaitBounded(t *testing.T) {
	skipOnWindows(t)
	rec := &envRecorder{}
	exec, nc, _ := buildTestExecutor(t, rec, fmtres.ExprLimits{}, executor.Config{
		EnvironmentOutput:   rec,
		EnvironmentExitWait: 500 * time.Millisecond,
	})
	rec.nc = nc
	marker := filepath.Join(t.TempDir(), "exited")
	msg := envOutputAssign("a-exitwait", shAction("echo TASK"))
	msg.Environments[0].OnExit = shAction("echo EXIT-START; sleep 6; echo x > in-session && cp in-session '" + marker + "'")
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	waitForTerminal(t, nc, 4*time.Second)
	if got := nc.lastStatus().Status; got != "succeeded" {
		t.Errorf("last status = %q; want succeeded", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the onExit finished before the status was published; want the status first")
	}
	assertInOrder(t, rec.all(), []string{"line:stdout:EXIT-START", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)

	exec.DrainAndShutdown(time.Minute)
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the onExit did not finish in the session's directory: %v", err)
	}
}
