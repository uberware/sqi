// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/metrics"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
	"github.com/uberware/sqi/internal/worker/status"
)

// recordingApplier records whether applyCredential (the isolation.Apply seam
// in this package) was invoked, and captures both arguments it was called
// with. It does not delegate to the real isolation.Apply: a fake cannot
// verify switching the OS identity of a launched process, which needs a real
// OS (see make test-isolation and isolation.NewFake's doc). The test using it
// proves execProcess invokes Apply for the task-process launch site with the
// actual cmd and the session's own non-nil credential, so a launch site
// passing nil fails it.
type recordingApplier struct {
	mu     sync.Mutex
	called bool
	cmd    *exec.Cmd
	cred   *isolation.Credential
}

func (r *recordingApplier) record(cmd *exec.Cmd, cred *isolation.Credential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.called = true
	r.cmd = cmd
	r.cred = cred
}

// snapshot returns whether Apply was invoked and the cmd/cred it was invoked
// with, for the caller to assert against directly (e.g. that cred is not nil
// and is the session's own credential).
func (r *recordingApplier) snapshot() (called bool, cmd *exec.Cmd, cred *isolation.Credential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.called, r.cmd, r.cred
}

// testUID and testGID return a uid/gid a fake account can be given that
// session creation can chown its workdir to without privilege: normally the
// current process's own uid/gid (chowning a file to the uid it already has
// needs no privilege; see isolation.SecureWorkDir), but a fixed non-zero
// synthetic pair when the current process is root. isolation.CheckNotPrivileged
// refuses a uid-0 account, so os.Getuid() cannot be a fake account's UID when
// tests run as root (e.g. inside a CI container), and root can chown to any
// uid anyway. 65534 is the conventional "nobody" uid/gid on Linux; any fixed
// non-zero value would do.
func testUID() uint32 {
	if os.Getuid() == 0 {
		return 65534
	}
	return uint32(os.Getuid())
}

func testGID() uint32 {
	if os.Getuid() == 0 {
		return 65534
	}
	return uint32(os.Getgid())
}

// newTraversableSessionDataDir returns a fresh directory directly under /tmp
// (mode 1777 on every POSIX system), not t.TempDir(), which sits under 0700
// layers the testing package and OS create and that some sandboxed dev
// environments refuse to widen whatever the Unix ownership. It matches the
// external test package's newCredentialFailureSessionRoot and
// internal/worker/session's newTraversableSessionDataDir; it is duplicated
// because this file is in the internal `executor` test package (white-box,
// for the applyCredential seam), a different Go package from
// executor_test.go's `executor_test`. session.Manager.Create validates every
// ancestor of the session root for an isolated assignment; under /tmp that
// validation always succeeds, because every ancestor above the directory this
// helper creates (/tmp, and /) is traversable.
func newTraversableSessionDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sqi-executor-*") //nolint:usetesting // t.TempDir() is exactly what this must NOT use — see doc above
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatalf("chmod %q: %v", dir, err)
	}
	return dir
}

// discardNATS is a minimal natsPublisher that drops every message; the
// guard test below only cares about process launch, not published status.
type discardNATS struct{}

func (discardNATS) Publish(_ string, _ []byte) error { return nil }

func (discardNATS) PublishAcked(context.Context, string, []byte, string) error { return nil }

// TestTaskActionsCarryCredential is the guard test for launch site 2: the
// task's OnRun action, started in execProcess. Launch site 1 (the OpenJD
// environment onEnter/onExit action) is covered by
// TestEnvironmentActionsCarryCredential in
// internal/worker/session/isolation_test.go. Together these two tests prove
// that isolation.Apply is not missed at either job-code launch site.
func TestTaskActionsCarryCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test launches a POSIX binary directly")
	}

	applied := &recordingApplier{}
	orig := applyCredential
	applyCredential = func(cmd *exec.Cmd, cred *isolation.Credential) error {
		applied.record(cmd, cred)
		return nil
	}
	defer func() { applyCredential = orig }()

	logger := slog.New(slog.DiscardHandler)
	dataDir := newTraversableSessionDataDir(t)
	// A fake account resolved to a uid/gid session creation can chown to
	// without privilege (see testUID/testGID).
	uid, gid := testUID(), testGID()
	account := isolation.FakeAccount{UID: uid, GID: gid}
	provider := isolation.NewFake(map[string]isolation.FakeAccount{"render": account})
	mgr := session.NewManager(filepath.Join(dataDir, "sessions"), false, provider, workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger)

	msg := &protocol.AssignMsg{
		JobID:     "job-1",
		TaskID:    "task-1",
		AttemptID: "attempt-1",
		Isolation: &protocol.IsolationSpec{User: "render"},
	}
	sess, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("session Create: %v", err)
	}
	defer mgr.Cleanup(context.Background(), sess, false)

	statusPub := status.New(discardNATS{}, status.Config{WorkerID: "test-worker"}, logger)
	e := New(statusPub, mgr, metrics.New(), DiscardOutput{}, Config{}, logger)

	run := &taskRun{taskID: msg.TaskID, attemptID: msg.AttemptID, sess: sess, jobID: msg.JobID}
	result := e.execProcess(context.Background(), msg, sess, run, nil, &protocol.Action{Command: "true"}, e.outputHandler)
	if result.Err != nil {
		t.Fatalf("execProcess: %v", result.Err)
	}

	called, cmd, cred := applied.snapshot()
	if !called {
		t.Fatal("the task's OnRun action must run under the session credential, not the daemon")
	}
	if cmd == nil {
		t.Fatal("applyCredential was called with a nil *exec.Cmd")
	}
	if cred == nil {
		t.Fatal("applyCredential was called with a nil credential — a guard that discarded both arguments would not catch a launch site passing nil")
	}
	if cred != sess.Credential() {
		t.Error("applyCredential was called with a credential other than the session's own")
	}
}

// ackRecorder is a status.Transport that acknowledges every report and keeps
// it.
type ackRecorder struct {
	mu   sync.Mutex
	msgs []protocol.TaskStatusMsg
}

func (r *ackRecorder) PublishAcked(_ context.Context, _ string, data []byte, _ string) error {
	var m protocol.TaskStatusMsg
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	r.mu.Lock()
	r.msgs = append(r.msgs, m)
	r.mu.Unlock()
	return nil
}

func (r *ackRecorder) terminal() (protocol.TaskStatusMsg, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.msgs {
		if m.Status != "running" {
			return m, true
		}
	}
	return protocol.TaskStatusMsg{}, false
}

// TestCredentialFailureReportsItsEnd checks that a task whose run-as-user
// credential cannot be applied reports a real end: the terminal status's
// ended_ago_ms is measured from the result's EndedAt, so a result without one
// would measure from the zero time.
func TestCredentialFailureReportsItsEnd(t *testing.T) {
	orig := applyCredential
	applyCredential = func(*exec.Cmd, *isolation.Credential) error { return errors.New("no such account") }
	defer func() { applyCredential = orig }()

	logger := slog.New(slog.DiscardHandler)
	mgr := session.NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
		workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger)
	rec := &ackRecorder{}
	e := New(status.New(rec, status.Config{WorkerID: "test-worker"}, logger), mgr, metrics.New(), DiscardOutput{}, Config{}, logger)
	t.Cleanup(func() { e.DrainAndShutdown(0) })

	msg := &protocol.AssignMsg{
		Version: protocol.ProtocolVersion, Type: protocol.TypeAssign,
		JobID: "job-1", TaskID: "task-1", AttemptID: "attempt-1",
		OnRun: &protocol.Action{Command: "never-started"},
	}
	if err := e.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if m, ok := rec.terminal(); ok {
			if m.Status != "failed" || !strings.Contains(m.Message, "apply run-as-user credential") {
				t.Fatalf("terminal = %q %q, want failed on the credential", m.Status, m.Message)
			}
			if m.EndedAgoMs < 0 || m.EndedAgoMs > 60_000 {
				t.Errorf("EndedAgoMs = %d, want the few milliseconds since the failure", m.EndedAgoMs)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no terminal status")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestCredentialFailureResultHasTimes checks the processResult itself: the
// terminal publish takes its end from EndedAt.
func TestCredentialFailureResultHasTimes(t *testing.T) {
	orig := applyCredential
	applyCredential = func(*exec.Cmd, *isolation.Credential) error { return errors.New("no such account") }
	defer func() { applyCredential = orig }()

	logger := slog.New(slog.DiscardHandler)
	mgr := session.NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
		workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger)
	msg := &protocol.AssignMsg{JobID: "job-1", TaskID: "task-1", AttemptID: "attempt-1"}
	sess, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("session Create: %v", err)
	}
	defer mgr.Cleanup(context.Background(), sess, false)
	e := New(status.New(discardNATS{}, status.Config{WorkerID: "test-worker"}, logger), mgr, metrics.New(), DiscardOutput{}, Config{}, logger)

	run := &taskRun{taskID: msg.TaskID, attemptID: msg.AttemptID, sess: sess, jobID: msg.JobID}
	result := e.execProcess(context.Background(), msg, sess, run, nil, &protocol.Action{Command: "never-started"}, e.outputHandler)
	if result.Err == nil {
		t.Fatal("execProcess: want the credential error")
	}
	if result.StartedAt.IsZero() || result.EndedAt.IsZero() || result.EndedAt.Before(result.StartedAt) {
		t.Errorf("result times = %v .. %v, want both set, in order", result.StartedAt, result.EndedAt)
	}
}

// directRun is what execProcess needs to run one task directly: an executor,
// the task's session, its assignment and its run state.
type directRun struct {
	e    *Executor
	sess *session.Session
	msg  *protocol.AssignMsg
	run  *taskRun
}

// newDirectRun builds an executor and a session for task-1 / attempt-1 on a
// session manager with opts, logging to logger, for a test that calls
// execProcess itself. The session has entered envs.
func newDirectRun(t *testing.T, logger *slog.Logger, envs []protocol.AssignEnvironment, opts ...session.ManagerOption) directRun {
	t.Helper()
	mgr := session.NewManager(filepath.Join(t.TempDir(), "sessions"), false,
		isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger, opts...)
	msg := &protocol.AssignMsg{JobID: "job-1", TaskID: "task-1", AttemptID: "attempt-1", Environments: envs}
	sess, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("session Create: %v", err)
	}
	t.Cleanup(func() { mgr.Cleanup(context.Background(), sess, false) })
	e := New(status.New(discardNATS{}, status.Config{WorkerID: "test-worker"}, logger), mgr, metrics.New(), DiscardOutput{}, Config{}, logger)
	run := &taskRun{taskID: msg.TaskID, attemptID: msg.AttemptID, sess: sess, jobID: msg.JobID}
	return directRun{e: e, sess: sess, msg: msg, run: run}
}

// A cancel that arrives while the command is looked up is reported as the
// cancel, not as the worker failing to find the command.
func TestExecProcess_CanceledDuringTheLookupIsACancel(t *testing.T) {
	d := newDirectRun(t, slog.New(slog.DiscardHandler),
		[]protocol.AssignEnvironment{{Name: "path", Variables: map[string]string{"PATH": t.TempDir()}}})
	e, msg, sess, run := d.e, d.msg, d.sess, d.run
	action := &protocol.Action{Command: "sqi-test-absent-tool"}

	if result := e.execProcess(context.Background(), msg, sess, run, nil, action, e.outputHandler); result.Err == nil || result.Cause != stopNone {
		t.Fatalf("not canceled: execProcess = %+v, want the not-found error", result)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result := e.execProcess(ctx, msg, sess, run, nil, action, e.outputHandler); result.Err != nil || result.Cause != stopCancel || result.EndedAt.IsZero() {
		t.Errorf("canceled: execProcess = %+v, want cause stopCancel and no error", result)
	}
	// The timeout counts the lookup too.
	run.actionDeadline = time.Now().Add(-time.Second)
	if result := e.execProcess(context.Background(), msg, sess, run, nil, action, e.outputHandler); result.Err != nil || result.Cause != stopTimeout {
		t.Errorf("past the deadline: execProcess = %+v, want cause stopTimeout and no error", result)
	}
}

// TestExecProcess_DeadlinePassedStartsNothing pins that a task whose onRun
// timeout ran out before its process could start (after resolution, in the
// embedded-file writes or the log-check compile) is reported as timed out and
// never started: started with what was left of the timeout, a
// NOTIFY_THEN_TERMINATE action would still run for its whole notify period.
func TestExecProcess_DeadlinePassedStartsNothing(t *testing.T) {
	orig := applyCredential
	var startAttempted bool
	applyCredential = func(*exec.Cmd, *isolation.Credential) error {
		startAttempted = true
		return nil
	}
	defer func() { applyCredential = orig }()

	logger := slog.New(slog.DiscardHandler)
	mgr := session.NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
		workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger)
	msg := &protocol.AssignMsg{JobID: "job-1", TaskID: "task-1", AttemptID: "attempt-1"}
	sess, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("session Create: %v", err)
	}
	defer mgr.Cleanup(context.Background(), sess, false)
	e := New(status.New(discardNATS{}, status.Config{WorkerID: "test-worker"}, logger), mgr, metrics.New(), DiscardOutput{}, Config{}, logger)

	run := &taskRun{
		taskID: msg.TaskID, attemptID: msg.AttemptID, sess: sess, jobID: msg.JobID,
		actionDeadline: time.Now().Add(-time.Second),
	}
	result := e.execProcess(context.Background(), msg, sess, run, nil,
		&protocol.Action{Command: "true", TimeoutSeconds: 1}, e.outputHandler)
	if startAttempted {
		t.Error("the process was started after its timeout had passed")
	}
	if result.Cause != stopTimeout {
		t.Errorf("Cause = %v, want stopTimeout", result.Cause)
	}
	if result.Err != nil || result.PID != 0 || result.ExitCode != -1 {
		t.Errorf("result = {Err: %v, PID: %d, ExitCode: %d}, want no error, no PID, exit code -1",
			result.Err, result.PID, result.ExitCode)
	}
}
