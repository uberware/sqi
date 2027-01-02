// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/commands"
	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/metrics"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
	"github.com/uberware/sqi/internal/worker/status"
)

// newMappedExecutor is newTestExecutor with the operator's worker.commands
// table configured.
func newMappedExecutor(t *testing.T, capture *captureOutput, table commands.Table) (*executor.Executor, *stubNATS) {
	t.Helper()
	return newMappedExecutorWith(t, capture, table, executor.Config{KillGracePeriod: 500 * time.Millisecond})
}

// newMappedExecutorWith is newMappedExecutor with the executor's settings given.
func newMappedExecutorWith(t *testing.T, capture *captureOutput, table commands.Table, cfg executor.Config) (*executor.Executor, *stubNATS) {
	t.Helper()
	nc := &stubNATS{}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr := session.NewManager(
		filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
		workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger,
		session.WithCommands(commands.NewResolver(table)),
	)
	statusPub := status.New(nc, status.Config{WorkerID: "test-worker"}, logger)
	return executor.New(statusPub, mgr, metrics.New(), capture, cfg, logger), nc
}

// mappedAssign runs mappedName with one job argument, as a task's onRun. The
// subprocess mode comes from the environment, so whatever executable the
// mapping points at behaves as the "args" child.
func mappedAssign(name string) *protocol.AssignMsg {
	return &protocol.AssignMsg{
		Version:   protocol.ProtocolVersion,
		Type:      protocol.TypeAssign,
		TaskID:    "task-mapped",
		AttemptID: "attempt-1",
		JobID:     "job-1",
		OnRun:     &protocol.Action{Command: name, Args: []string{"job-arg"}},
		Environments: []protocol.AssignEnvironment{
			{Name: "test-env", Variables: map[string]string{"SQI_TEST_SUBPROCESS": "args"}},
		},
	}
}

// mappedName is a command name no host has, so the only way a task can run it
// is through worker.commands.
const mappedName = "sqi-test-mapped-command"

func TestExecutor_RunsAMappedCommandWithItsLeadingArgs(t *testing.T) {
	capture := &captureOutput{}
	exec, nc := newMappedExecutor(t, capture, commands.Table{
		mappedName: {Path: testBinary(), Args: []string{"-test.run=^$", "mapped-arg"}},
	})

	if err := exec.Dispatch(context.Background(), mappedAssign(mappedName)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitForStatus(t, nc, 2, 20*time.Second)

	if got := nc.lastStatus().Status; got != "succeeded" {
		t.Fatalf("last status = %q, want succeeded; the mapped command did not run (%+v)", got, nc.lastStatus())
	}
	var out []string
	for _, l := range capture.all() {
		out = append(out, l.line)
	}
	// The mapping's args come first, the job's after.
	if want := "-test.run=^$|mapped-arg|job-arg"; !strings.Contains(strings.Join(out, "\n"), want) {
		t.Errorf("child output = %q, want a line %q", out, want)
	}
}

// The same assignment with no mapping must fail, which is what makes the test
// above prove the mapping is what started the process.
func TestExecutor_AnUnmappedUnknownCommandFails(t *testing.T) {
	exec, nc := newMappedExecutor(t, &captureOutput{}, nil)

	if err := exec.Dispatch(context.Background(), mappedAssign(mappedName)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitForStatus(t, nc, 2, 20*time.Second)

	if got := nc.lastStatus().Status; got != "failed" {
		t.Errorf("last status = %q, want failed for a command that exists nowhere", got)
	}
}

// writeTool writes a program called mappedName in a new directory and returns
// the directory and the program's path. On Windows it is a batch file.
func writeTool(t *testing.T, posix, windows string) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path, text := filepath.Join(dir, mappedName), posix
	if runtime.GOOS == "windows" {
		path, text = path+".bat", windows
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

// pathAssign runs mappedName as a task's onRun, in an environment that puts dir
// ahead of the worker's own PATH.
func pathAssign(dir string) *protocol.AssignMsg {
	msg := mappedAssign(mappedName)
	msg.OnRun.Args = nil
	msg.Environments = []protocol.AssignEnvironment{{
		Name:      "path",
		Variables: map[string]string{"PATH": dir + string(filepath.ListSeparator) + os.Getenv("PATH")},
	}}
	return msg
}

func TestExecutor_RunsACommandAnEnvironmentPutOnPath(t *testing.T) {
	dir, path := writeTool(t, "#!/bin/sh\necho from-the-environment\n", "@echo from-the-environment\r\n")
	note := `sqi: "` + mappedName + `" is ` + path + ", from the PATH an environment set"
	for _, tc := range []struct {
		name      string
		table     commands.Table
		wantNotes int
	}{
		{"unmapped", nil, 0},
		{"mapped", commands.Table{mappedName: {Path: testBinary(), Args: []string{"-test.run=^$"}}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, env := &captureOutput{}, &captureOutput{}
			exec, nc := newMappedExecutorWith(t, task, tc.table, executor.Config{EnvironmentOutput: env})
			if err := exec.Dispatch(context.Background(), pathAssign(dir)); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			waitForStatus(t, nc, 2, 20*time.Second)

			if got := nc.lastStatus(); got.Status != "succeeded" {
				t.Fatalf("last status = %+v, want succeeded", got)
			}
			if out := task.all(); len(out) != 1 || strings.TrimSpace(out[0].line) != "from-the-environment" {
				t.Errorf("task output = %q, want the line of the environment's program", out)
			}
			notes := env.all()
			if len(notes) != tc.wantNotes {
				t.Fatalf("environment output = %q, want %d note(s)", notes, tc.wantNotes)
			}
			for _, n := range notes {
				// The extension's case comes from PATHEXT on Windows.
				if n.stream != "stderr" || !strings.HasPrefix(strings.ToLower(n.line), strings.ToLower(note)) {
					t.Errorf("note = %q, want it on stderr and starting with %s", n, note)
				}
			}
		})
	}
}

// A command that is on neither PATH fails the task before it is reported as
// running, and the reason names the PATH that was searched.
func TestExecutor_ACommandNotOnTheSessionPathFails(t *testing.T) {
	exec, nc := newMappedExecutor(t, &captureOutput{}, nil)
	dir := t.TempDir()
	if err := exec.Dispatch(context.Background(), pathAssign(dir)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitForStatus(t, nc, 1, 20*time.Second)

	got := nc.lastStatus()
	if want := `command "` + mappedName + `" not found on the session's PATH (` + dir; got.Status != "failed" || !strings.Contains(got.Message, want) {
		t.Errorf("last status = %q, message %q; want failed and %s", got.Status, got.Message, want)
	}
}

// The path a command was found at can hold a redacted value, which the reason
// for a failed start must not show.
func TestExecutor_StartFailureHidesARedactedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	exec, nc := newMappedExecutor(t, &captureOutput{}, nil)
	dir, _ := writeTool(t, "#!/sqi-test-no-such-interpreter\n", "")
	msg := pathAssign(dir)
	msg.Environments[0].Variables = nil
	msg.Environments[0].OnEnter = shAction("echo 'openjd_redacted_env: PATH=" + dir + ":/usr/bin:/bin'")
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitForStatus(t, nc, 2, 20*time.Second)

	got := nc.lastStatus()
	if got.Status != "failed" || !strings.Contains(got.Message, `start "<redacted>/`+mappedName+`"`) {
		t.Errorf("last status = %q, message %q; want a failed start with its directory redacted", got.Status, got.Message)
	}
	if strings.Contains(got.Message, dir) {
		t.Errorf("message %q shows a directory of the redacted PATH", got.Message)
	}
}
