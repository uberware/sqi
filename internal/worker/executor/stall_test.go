// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
)

// stallInterval is the sampling interval of the stall tests: with a stall
// timeout of 1 s, ten quiet samples in a row make a stall.
const stallInterval = 100 * time.Millisecond

// script is a task that runs posix under sh on Linux and macOS and windows
// under PowerShell on Windows.
func script(posix, windows string) *protocol.Action {
	if runtime.GOOS == "windows" {
		return &protocol.Action{Command: "powershell", Args: []string{"-NoProfile", "-NonInteractive", "-Command", windows}}
	}
	return &protocol.Action{Command: "sh", Args: []string{"-c", posix}}
}

// Scripts that write one line and then burn CPU for about 3 s in silence.
const (
	burnPOSIX   = `echo burning; end=$(( $(date +%s) + 3 )); while [ "$(date +%s)" -lt "$end" ]; do :; done`
	burnWindows = `echo burning; $end = (Get-Date).AddSeconds(3); while ((Get-Date) -lt $end) {}`
)

// stallExecutor is an executor sampling the stall watcher every stallInterval,
// with the given hooks, and the recorder of its status reports.
func stallExecutor(t *testing.T, handler OutputHandler, hooks *stallHooks) (*Executor, *ackRecorder, *recordingObserver) {
	t.Helper()
	obs := &recordingObserver{}
	e, rec := faultTestExecutor(t, Config{StallSampleInterval: stallInterval, FaultObserver: obs}, handler,
		session.WithStallSampleInterval(stallInterval))
	e.stallHooks = hooks
	return e, rec, obs
}

// runStallTask dispatches action as task-1 / attempt-1 and returns its
// terminal status.
func runStallTask(t *testing.T, e *Executor, rec *ackRecorder, action *protocol.Action) protocol.TaskStatusMsg {
	t.Helper()
	if err := e.Dispatch(context.Background(), faultAssign(action)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return waitTerminal(t, rec)
}

// TestRunTask_SilentIdleTaskStalls checks that a task that sits idle and
// silent is killed, with its whole tree, and failed as stalled and the job's
// fault.
func TestRunTask_SilentIdleTaskStalls(t *testing.T) {
	out := &recordingHandler{}
	// The test ticks the stall watch itself, and only once the PID is out: a
	// task slow to start (PowerShell on a loaded runner) could otherwise be
	// stopped as stalled before it printed it.
	ticks := make(chan time.Time)
	fired := make(chan struct{})
	e, rec, obs := stallExecutor(t, out, &stallHooks{ticks: ticks, fired: func(taskEnd) { close(fired) }})
	logs := &lockedBuffer{}
	e.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// The task prints the PID of its sleeping child (on Windows, its own) and
	// then does nothing.
	action := script(`sleep 30 & echo "$!"; wait`, `$PID; Start-Sleep 30`)
	action.StallTimeoutSeconds = 1

	if err := e.Dispatch(context.Background(), faultAssign(action)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitFirstLine(t, out, 30*time.Second)
	// Timed from the first line, so a slow start does not count. Without the
	// stall the task would run its 30 s sleep from here.
	start := time.Now()
	fireStall(t, ticks, fired)
	m := waitTerminal(t, rec)

	if want := protocol.StallReason(time.Second); m.Status != "failed" || m.Message != want {
		t.Fatalf("terminal = %q %q, want failed %q", m.Status, m.Message, want)
	}
	if !m.Stalled || m.Fault != "" {
		t.Errorf("terminal Stalled = %v, Fault = %q; want true and the job's fault", m.Stalled, m.Fault)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("the stall took %v to end the task", elapsed)
	}
	if seen := obs.all(); len(seen) != 1 || seen[0].workerFault {
		t.Errorf("observer saw %+v, want one outcome that is not the worker's fault", seen)
	}

	wantPrintedPIDGone(t, out)

	var stallLines []string
	for l := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(l, "stall: no CPU time or output") {
			stallLines = append(stallLines, l)
		}
	}
	if len(stallLines) != 1 {
		t.Fatalf("stall WARN lines = %q, want exactly one", stallLines)
	}
	for _, want := range []string{"task_id=task-1", "attempt_id=attempt-1", "command=", "timeout=1s", "max_cpu_delta=", "last_active="} {
		if !strings.Contains(stallLines[0], want) {
			t.Errorf("stall WARN %q lacks %q", stallLines[0], want)
		}
	}
	if !pidAttr.MatchString(stallLines[0]) {
		t.Errorf("stall WARN %q lacks the task's pid", stallLines[0])
	}
}

// TestRunTask_StallLogsHideARedactedCommand checks that the stall watch's log
// lines hide a value the task registered after it started, when the task's own
// command holds that value.
func TestRunTask_StallLogsHideARedactedCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the task is a shell script file")
	}
	tool := filepath.Join(t.TempDir(), "hunter2-tool")
	const body = "#!/bin/sh\necho 'openjd_redacted_env: PW=hunter2'\nexec sleep 30\n"
	if err := os.WriteFile(tool, []byte(body), 0o755); err != nil { //nolint:gosec // the task has to run it
		t.Fatal(err)
	}
	out := &recordingHandler{}
	ticks := make(chan time.Time)
	fired := make(chan struct{})
	e, rec, _ := stallExecutor(t, out, &stallHooks{ticks: ticks, fired: func(taskEnd) { close(fired) }})
	logs := &lockedBuffer{}
	e.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	if err := e.Dispatch(context.Background(), faultAssign(&protocol.Action{Command: tool, StallTimeoutSeconds: 1})); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitFirstLine(t, out, 30*time.Second)
	fireStall(t, ticks, fired)
	waitTerminal(t, rec)

	for _, msg := range []string{"stall: quiet for the whole timeout", "stall: no CPU time or output"} {
		found := false
		for l := range strings.SplitSeq(logs.String(), "\n") {
			if !strings.Contains(l, msg) {
				continue
			}
			found = true
			if strings.Contains(l, "hunter2") || !strings.Contains(l, "<redacted>-tool") {
				t.Errorf("the command is not redacted in %q", l)
			}
		}
		if !found {
			t.Errorf("no log line %q", msg)
		}
	}
}

// waitFirstLine waits up to d for the task to print a line.
func waitFirstLine(t *testing.T, out *recordingHandler, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		out.mu.Lock()
		n := len(out.lines)
		out.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task printed nothing within %v", d)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pidAttr matches a positive pid attribute in a slog text line.
var pidAttr = regexp.MustCompile(` pid=[1-9][0-9]*( |$)`)

// wantPrintedPIDGone checks that the process whose PID the task printed on its
// first output line is no longer running.
func wantPrintedPIDGone(t *testing.T, out *recordingHandler) {
	t.Helper()
	out.mu.Lock()
	lines := append([]string(nil), out.lines...)
	out.mu.Unlock()
	if len(lines) == 0 {
		t.Fatal("the task printed no PID")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil {
		t.Fatalf("first output line %q is not a PID: %v", lines[0], err)
	}
	if !processGone(pid, 5*time.Second) {
		t.Errorf("process %d of the stalled task is still running", pid)
	}
}

// processGone reports whether process pid has exited within d.
func processGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for !exited(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// TestRunTask_DescendantHoldingOutputStalls checks that a task whose launcher
// exits while an idle, silent child keeps its output open is stopped as
// stalled, with the child: the watch covers the tree until the whole tree has
// finished, not only until the top process exits.
func TestRunTask_DescendantHoldingOutputStalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PowerShell has no plain way to leave a child holding its output after it exits")
	}
	out := &recordingHandler{}
	e, rec, _ := stallExecutor(t, out, nil)
	action := script(`sleep 30 & echo "$!"; exit 0`, "")
	action.StallTimeoutSeconds = 1

	m := runStallTask(t, e, rec, action)

	if want := protocol.StallReason(time.Second); m.Status != "failed" || m.Message != want || !m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want failed %q as stalled", m.Status, m.Message, m.Stalled, want)
	}
	wantPrintedPIDGone(t, out)
}

// expectRuns runs action with a stall timeout of 1 s, watches it for 1.5 s from
// its first output line, and checks that it succeeds. The action must stay
// active for longer than that after the line. Its start and exit are not
// watched, because PowerShell starting on a loaded runner can sit idle and
// silent for longer than the timeout.
func expectRuns(t *testing.T, action *protocol.Action) {
	t.Helper()
	out := &recordingHandler{}
	ticker := time.NewTicker(stallInterval)
	ticker.Stop()
	e, rec, _ := stallExecutor(t, out, &stallHooks{ticks: ticker.C})
	action.StallTimeoutSeconds = 1
	if err := e.Dispatch(context.Background(), faultAssign(action)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitFirstLine(t, out, 30*time.Second)
	ticker.Reset(stallInterval)
	time.Sleep(1500 * time.Millisecond)
	ticker.Stop()
	m := waitTerminal(t, rec)
	if m.Status != "succeeded" || m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want succeeded", m.Status, m.Message, m.Stalled)
	}
}

// TestRunTask_BusySilentTaskRuns checks that a task burning CPU without a word
// does not stall. The line it prints first comes before the watch starts.
func TestRunTask_BusySilentTaskRuns(t *testing.T) {
	expectRuns(t, script(burnPOSIX, burnWindows))
}

// TestRunTask_ChattyIdleTaskRuns checks that an idle task writing a line every
// 200 ms does not stall.
func TestRunTask_ChattyIdleTaskRuns(t *testing.T) {
	expectRuns(t, script(
		`i=0; while [ "$i" -lt 15 ]; do sleep 0.2; echo tick; i=$((i+1)); done`,
		// Sleeping first loads Start-Sleep's module before the first line.
		`for ($i = 0; $i -lt 15; $i++) { Start-Sleep -Milliseconds 200; 'tick' }`,
	))
}

// TestRunTask_LauncherWithBusyChildRuns checks that a launcher waiting idle on
// a child that burns CPU does not stall: the watch covers the whole tree.
func TestRunTask_LauncherWithBusyChildRuns(t *testing.T) {
	a := script(`sh -c "$1"; exit $?`, `& powershell -NoProfile -NonInteractive -Command '`+burnWindows+`'; exit $LASTEXITCODE`)
	if runtime.GOOS != "windows" {
		a.Args = append(a.Args, "launcher", burnPOSIX)
	}
	expectRuns(t, a)
}

// TestRunTask_StallHonoursNotifyThenTerminate checks that a stall stops the
// task by its own cancelation method: under NOTIFY_THEN_TERMINATE the task's
// SIGTERM trap runs.
func TestRunTask_StallHonoursNotifyThenTerminate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a console task on Windows cannot trap the notify; it is killed")
	}
	out := &recordingHandler{}
	e, rec, _ := stallExecutor(t, out, nil)
	action := script(`trap 'echo trapped; exit 0' TERM; sleep 30 & wait`, "")
	action.StallTimeoutSeconds = 1
	action.Cancelation = &protocol.CancelationMethod{Mode: "NOTIFY_THEN_TERMINATE", NotifyPeriodSeconds: 10}

	m := runStallTask(t, e, rec, action)

	if m.Status != "failed" || !m.Stalled || m.Message != protocol.StallReason(time.Second) {
		t.Fatalf("terminal = %q %q (stalled %v), want failed as stalled", m.Status, m.Message, m.Stalled)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	if !strings.Contains(strings.Join(out.lines, "\n"), "trapped") {
		t.Errorf("output = %q, want the trap's line", out.lines)
	}
}

// TestRunTask_ShorterTimeoutWins checks that a task's onRun timeout shorter
// than its stall timeout ends it as a timeout.
func TestRunTask_ShorterTimeoutWins(t *testing.T) {
	e, rec, _ := stallExecutor(t, DiscardOutput{}, nil)
	action := script("sleep 30", "Start-Sleep 30")
	action.TimeoutSeconds = 1
	action.StallTimeoutSeconds = 5

	m := runStallTask(t, e, rec, action)

	if want := protocol.TimeoutReason(time.Second); m.Status != "failed" || m.Message != want || m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want failed %q", m.Status, m.Message, m.Stalled, want)
	}
}

// TestRunTask_ZeroStallTimeoutNeverStalls checks that a stall timeout of zero
// turns the watch off.
func TestRunTask_ZeroStallTimeoutNeverStalls(t *testing.T) {
	e, rec, _ := stallExecutor(t, DiscardOutput{}, nil)
	m := runStallTask(t, e, rec, script("sleep 3", "Start-Sleep 3"))
	if m.Status != "succeeded" || m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want succeeded", m.Status, m.Message, m.Stalled)
	}
}

// fireStall sends ticks until the stall watcher fires, which the hooks report
// on fired, and fails the test if it does not within 20 s.
func fireStall(t *testing.T, ticks chan<- time.Time, fired <-chan struct{}) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case <-fired:
			return
		case ticks <- time.Now():
			time.Sleep(10 * time.Millisecond)
		case <-deadline:
			t.Fatal("the stall watcher did not fire")
		}
	}
}

// lockedBuffer is a bytes.Buffer safe for concurrent writers.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// raceStall runs action with a stall timeout of 1 s, ticks its stall watch
// until it fires, and runs onFired when it does, before the executor acts on
// the stall. It returns the task's terminal status and what the executor
// logged at WARN and above.
func raceStall(t *testing.T, action *protocol.Action, onFired func(e *Executor, end taskEnd)) (protocol.TaskStatusMsg, string) {
	t.Helper()
	ticks := make(chan time.Time)
	fired := make(chan struct{})
	var e *Executor
	hooks := &stallHooks{
		ticks: ticks,
		fired: func(end taskEnd) {
			close(fired)
			onFired(e, end)
		},
	}
	e, rec, _ := stallExecutor(t, DiscardOutput{}, hooks)
	logs := &lockedBuffer{}
	e.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	action.StallTimeoutSeconds = 1
	if err := e.Dispatch(context.Background(), faultAssign(action)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	fireStall(t, ticks, fired)
	m := waitTerminal(t, rec)
	return m, logs.String()
}

// TestRunTask_ExitRacingStallReportsExit checks that a task that exits while
// the executor is acting on a stall reports its exit, not a stall.
func TestRunTask_ExitRacingStallReportsExit(t *testing.T) {
	// The stall has fired and the task is not stopped yet: let it exit.
	m, logs := raceStall(t, script("sleep 5", "Start-Sleep 5"), func(_ *Executor, end taskEnd) { <-end.done })
	if m.Status != "succeeded" || m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want succeeded", m.Status, m.Message, m.Stalled)
	}
	if strings.Contains(logs, "stall:") || strings.Contains(logs, "task stalled") {
		t.Errorf("a task that exited was logged as stalled:\n%s", logs)
	}
}

// TestRunTask_CancelBeatsStall checks that a cancel that arrives while the
// stall has fired ends the task as canceled.
func TestRunTask_CancelBeatsStall(t *testing.T) {
	m, logs := raceStall(t, script("sleep 30", "Start-Sleep 30"), func(e *Executor, _ taskEnd) {
		e.Cancel("task-1", "attempt-1")
	})
	if m.Status != "canceled" || m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want canceled", m.Status, m.Message, m.Stalled)
	}
	if strings.Contains(logs, "stall:") || strings.Contains(logs, "task stalled") {
		t.Errorf("a canceled task was logged as stalled:\n%s", logs)
	}
}

// TestRunTask_OnEnterStallMarksStalled checks that an environment's onEnter
// that stalls fails the task as stalled and the job's fault, before the task
// runs.
func TestRunTask_OnEnterStallMarksStalled(t *testing.T) {
	e, rec, obs := stallExecutor(t, DiscardOutput{}, nil)
	enter := script("sleep 30", "Start-Sleep 30")
	enter.StallTimeoutSeconds = 1
	msg := faultAssign(script("exit 0", "exit 0"))
	msg.Environments = []protocol.AssignEnvironment{{Name: "env", OnEnter: enter}}

	if err := e.Dispatch(context.Background(), msg); err != nil {
		// Dispatch returns the setup failure it has published.
		t.Logf("Dispatch: %v", err)
	}
	m := waitTerminal(t, rec)

	if m.Status != "failed" || !m.Stalled || m.Fault != "" {
		t.Fatalf("terminal = %q (stalled %v, fault %q), want failed, stalled and the job's fault", m.Status, m.Stalled, m.Fault)
	}
	if want := protocol.StallReason(time.Second); !strings.HasSuffix(m.Message, want) {
		t.Errorf("terminal message = %q, want it to end with %q", m.Message, want)
	}
	if seen := obs.all(); len(seen) != 1 || seen[0].workerFault {
		t.Errorf("observer saw %+v, want one outcome that is not the worker's fault", seen)
	}
}
