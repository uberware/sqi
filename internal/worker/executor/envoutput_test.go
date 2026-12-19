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
	if n := strings.Count(strings.Join(events, "\n"), "flush"); n != 1 {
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

// TestEnvironmentOutput_OrderedBeforeSucceeded pins the task log's order for
// a succeeded task: environment entry, task, environment exit, one flush, and
// only then the terminal status.
func TestEnvironmentOutput_OrderedBeforeSucceeded(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	dispatchAndWait(t, exec, nc, envOutputAssign("a-ok", shAction("echo TASK")))

	assertInOrder(t, rec.all(), []string{"line:stdout:ENTER", "line:stdout:TASK", "line:stdout:EXIT", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)
	if got := nc.lastStatus().Status; got != "succeeded" {
		t.Errorf("last status = %q; want succeeded", got)
	}
}

// TestEnvironmentOutput_OrderedBeforeFailed pins the same order for a task
// whose process fails.
func TestEnvironmentOutput_OrderedBeforeFailed(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	dispatchAndWait(t, exec, nc, envOutputAssign("a-fail", shAction("echo TASK; exit 2")))

	assertInOrder(t, rec.all(), []string{"line:stdout:ENTER", "line:stdout:TASK", "line:stdout:EXIT", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)
	if got := nc.lastStatus().Status; got != "failed" {
		t.Errorf("last status = %q; want failed", got)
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
	deadline := time.Now().Add(10 * time.Second)
	for !rec.has("line:stdout:TASK") {
		if time.Now().After(deadline) {
			t.Fatalf("task never printed TASK; events %q", rec.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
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

// TestEnvironmentOutput_PreExecFailureRunsOnExitFirst pins that a task that
// fails before its process starts (its onRun will not resolve) still exits
// its environments and flushes their output before failed is published.
func TestEnvironmentOutput_PreExecFailureRunsOnExitFirst(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	dispatchAndWait(t, exec, nc, envOutputAssign("a-preexec", shAction("echo TASK {{Task.Param.Missing}}")))

	events := rec.all()
	assertInOrder(t, events, []string{"line:stdout:ENTER", "line:stdout:EXIT", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)
	for _, ev := range events {
		if strings.Contains(ev, "TASK") {
			t.Errorf("the task's command ran: %q", ev)
		}
	}
	if got := nc.lastStatus().Status; got != "failed" {
		t.Errorf("last status = %q; want failed", got)
	}
}

// TestEnvironmentOutput_FailedEnterFlushedBeforeFailure pins that when an
// onEnter fails, the output of the environments entered so far, the failing
// action's own output and the onExit run for what was entered reach the log
// before the setup failure is published.
func TestEnvironmentOutput_FailedEnterFlushedBeforeFailure(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-enterfail", shAction("echo TASK"))
	msg.Environments = []protocol.AssignEnvironment{
		{Name: "one", OnEnter: shAction("echo enter-1"), OnExit: shAction("echo exit-1")},
		{Name: "two", OnEnter: shAction("echo enter-2; exit 3")},
	}
	dispatchAndWait(t, exec, nc, msg)

	assertInOrder(t, rec.all(), []string{"line:stdout:enter-1", "line:stdout:enter-2", "line:stdout:exit-1", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)
	if got := nc.lastStatus().Status; got != "failed" {
		t.Errorf("last status = %q; want failed", got)
	}
}

// TestEnvironmentOutput_OnExitFailureKeepsSucceeded pins that an onExit that
// fails is logged and leaves a succeeded task succeeded.
func TestEnvironmentOutput_OnExitFailureKeepsSucceeded(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-exitfail", shAction("echo TASK"))
	msg.Environments[0].OnExit = shAction("echo EXIT; exit 4")
	dispatchAndWait(t, exec, nc, msg)

	assertInOrder(t, rec.all(), []string{"line:stdout:TASK", "line:stdout:EXIT", "flush"})
	assertFlushedOnceLastBeforeTerminal(t, rec)
	if got := nc.lastStatus().Status; got != "succeeded" {
		t.Errorf("last status = %q; want succeeded", got)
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
// goes away during it. The onExit still runs, but its output is not added to
// the log of an attempt already flushed and handed back.
func TestEnvironmentOutput_ShutdownHandBackPublishesBeforeOnExit(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	marker := filepath.Join(t.TempDir(), "exited")
	msg := envOutputAssign("a-handback", shAction("echo TASK; sleep 30"))
	msg.Environments[0].OnExit = shAction("sleep 1; echo EXIT; touch '" + marker + "'")
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !rec.has("line:stdout:TASK") {
		if time.Now().After(deadline) {
			t.Fatalf("task never printed TASK; events %q", rec.all())
		}
		time.Sleep(10 * time.Millisecond)
	}

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		exec.DrainAndShutdown(0)
	}()

	handedBack := func() bool {
		for _, st := range nc.statusMsgs() {
			if st.AttemptID == msg.AttemptID && st.HandBack == protocol.MessageWorkerShutdown {
				return true
			}
		}
		return false
	}
	deadline = time.Now().Add(10 * time.Second)
	for !handedBack() {
		if time.Now().After(deadline) {
			t.Fatalf("no worker_shutdown hand-back; statuses %v", nc.statusMsgs())
		}
		time.Sleep(10 * time.Millisecond)
	}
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
	if rec.has("line:stdout:EXIT") {
		t.Errorf("onExit output was handed to the log after the attempt's flush: %q", rec.all())
	}
	if n := strings.Count(strings.Join(rec.all(), "\n"), "flush"); n != 1 {
		t.Errorf("flushed %d times; want 1", n)
	}
}
