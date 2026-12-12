// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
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

type observedOutcome struct {
	workerFault bool
	reason      string
}

type recordingObserver struct {
	mu   sync.Mutex
	seen []observedOutcome
}

func (r *recordingObserver) ObserveOutcome(workerFault bool, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, observedOutcome{workerFault, reason})
}

func (r *recordingObserver) all() []observedOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]observedOutcome(nil), r.seen...)
}

// waitObserved returns what r has seen once it holds at least n outcomes, or
// what it holds after a few seconds. The executor reports an outcome just after
// it publishes the terminal status, so a test that has seen the status must
// wait for the outcome.
func (r *recordingObserver) waitObserved(n int) []observedOutcome {
	deadline := time.Now().Add(5 * time.Second)
	for {
		seen := r.all()
		if len(seen) >= n || time.Now().After(deadline) {
			return seen
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// failReasonOutput is an output handler whose every task has self-reported
// failure with `openjd_fail: <reason>`.
type failReasonOutput struct {
	DiscardOutput

	reason string
}

func (failReasonOutput) RegisterTask(string, string, string, string, context.CancelFunc) {}
func (failReasonOutput) Deregister(string)                                               {}
func (o failReasonOutput) TakeFailReason(string) (string, bool)                          { return o.reason, true }

func faultTestExecutor(t *testing.T, cfg Config, handler OutputHandler, mgrOpts ...session.ManagerOption) (*Executor, *ackRecorder) {
	t.Helper()
	return faultTestExecutorLogging(t, cfg, handler, slog.New(slog.DiscardHandler), mgrOpts...)
}

// faultTestExecutorLogging is faultTestExecutor with the executor's logger
// supplied.
func faultTestExecutorLogging(t *testing.T, cfg Config, handler OutputHandler, logger *slog.Logger, mgrOpts ...session.ManagerOption) (*Executor, *ackRecorder) {
	t.Helper()
	// An isolated row needs a session root every account can traverse, which
	// newTraversableSessionDataDir makes under /tmp. Windows has no /tmp, and
	// its rows run no isolated assignment.
	dataDir := t.TempDir()
	if runtime.GOOS != "windows" {
		dataDir = newTraversableSessionDataDir(t)
	}
	mgr := session.NewManager(filepath.Join(dataDir, "sessions"), false, isolation.NewFake(nil),
		workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger, mgrOpts...)
	rec := &ackRecorder{}
	e := New(status.New(rec, status.Config{WorkerID: "test-worker"}, logger), mgr, metrics.New(), handler, cfg, logger)
	t.Cleanup(func() { e.DrainAndShutdown(0) })
	return e, rec
}

func waitTerminal(t *testing.T, rec *ackRecorder) protocol.TaskStatusMsg {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if m, ok := rec.terminal(); ok {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatal("no terminal status")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func faultAssign(run *protocol.Action) *protocol.AssignMsg {
	return &protocol.AssignMsg{
		Version: protocol.ProtocolVersion, Type: protocol.TypeAssign,
		JobID: "job-1", TaskID: "task-1", AttemptID: "attempt-1", OnRun: run,
	}
}

// TestExecutor_FailureFault checks that the failures that are the worker's own
// carry fault "worker" on the terminal report, and the job's do not.
func TestExecutor_FailureFault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rows launch POSIX commands")
	}
	sh := func(script string) *protocol.Action {
		return &protocol.Action{Command: "sh", Args: []string{"-c", script}}
	}
	stageLocally := []protocol.PathDelivery{{Kind: "stage_locally"}}

	tests := []struct {
		name       string
		cfg        func(t *testing.T) Config
		handler    OutputHandler
		stubApply  bool
		msg        func() *protocol.AssignMsg
		wantStatus string
		wantFault  string
		// ambiguous is a worker fault the job may have caused: reported as
		// the worker's, but not told to the observer.
		ambiguous bool
		// wantMsg, when set, is text the terminal message must contain, to
		// show the row failed where it meant to.
		wantMsg string
	}{
		{
			name: "isolation resolve fails (worker, ambiguous)",
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.Isolation = &protocol.IsolationSpec{User: "no-such-account"}
				return m
			},
			wantStatus: "failed", wantFault: protocol.FaultWorker, ambiguous: true,
		},
		{
			name:       "apply credential fails (worker, ambiguous)",
			stubApply:  true,
			msg:        func() *protocol.AssignMsg { return faultAssign(sh("true")) },
			wantStatus: "failed", wantFault: protocol.FaultWorker, ambiguous: true,
		},
		{
			name:       "process start fails (worker, ambiguous)",
			msg:        func() *protocol.AssignMsg { return faultAssign(&protocol.Action{Command: "/no/such/binary"}) },
			wantStatus: "failed", wantFault: protocol.FaultWorker, ambiguous: true,
		},
		{
			name: "onEnter start fails (worker, ambiguous)",
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.Environments = []protocol.AssignEnvironment{{Name: "env", OnEnter: &protocol.Action{Command: "/no/such/binary"}}}
				return m
			},
			wantStatus: "failed", wantFault: protocol.FaultWorker, ambiguous: true,
		},
		{
			name: "staging not configured (worker)",
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.PathDeliveries = stageLocally
				return m
			},
			wantStatus: "failed", wantFault: protocol.FaultWorker,
		},
		{
			name: "stage-in fails (worker)",
			cfg: func(t *testing.T) Config {
				blocker := filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(blocker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return Config{StagingScratchDir: filepath.Join(blocker, "scratch"), StagingSyncCommand: "cp"}
			},
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.PathDeliveries = stageLocally
				return m
			},
			wantStatus: "failed", wantFault: protocol.FaultWorker,
		},
		{
			// An onEnter action leaves a non-empty directory where the
			// rewritten path_mapping.json must go, so writing it fails.
			name: "translation_file write fails (worker)",
			cfg:  func(*testing.T) Config { return Config{StagingDefaults: true} },
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "translation_file"}}
				m.Staging = []protocol.StageEntry{{Path: filepath.Join(os.TempDir(), "sqi-fault-test-out", "frame.exr"), Direction: "OUT"}}
				m.Environments = []protocol.AssignEnvironment{{Name: "env", OnEnter: sh("rm -f path_mapping.json && mkdir -p path_mapping.json/x")}}
				return m
			},
			wantStatus: "failed", wantFault: protocol.FaultWorker, wantMsg: "path_mapping.json",
		},
		{
			name: "log-check verdict fails (job)",
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("echo ERROR boom"))
				m.LogChecks = &protocol.LogChecks{FailOn: []string{"ERROR"}}
				return m
			},
			wantStatus: "failed", wantMsg: "log line matched failOn pattern",
		},
		{
			// The OUT entry has no file, so copying it back fails.
			name: "stage-out fails (job)",
			cfg:  func(*testing.T) Config { return Config{StagingDefaults: true} },
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.PathDeliveries = stageLocally
				m.Staging = []protocol.StageEntry{{Path: filepath.Join(os.TempDir(), "sqi-fault-test-out", "frame.exr"), Direction: "OUT"}}
				return m
			},
			wantStatus: "failed", wantMsg: "staging",
		},
		{
			name:       "empty command (job)",
			msg:        func() *protocol.AssignMsg { return faultAssign(&protocol.Action{}) },
			wantStatus: "failed",
		},
		{
			name: "bad log-check pattern (job)",
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.LogChecks = &protocol.LogChecks{FailOn: []string{"("}}
				return m
			},
			wantStatus: "failed",
		},
		{
			name:       "unstaged object-store path (job)",
			msg:        func() *protocol.AssignMsg { return faultAssign(sh("cat s3://bucket/key")) },
			wantStatus: "failed",
		},
		{
			name:       "format resolution fails (job)",
			msg:        func() *protocol.AssignMsg { return faultAssign(sh("echo {{Param.Nope}}")) },
			wantStatus: "failed",
		},
		{
			name:       "non-zero exit (job)",
			msg:        func() *protocol.AssignMsg { return faultAssign(sh("exit 3")) },
			wantStatus: "failed",
		},
		{
			name:       "openjd_fail (job)",
			handler:    failReasonOutput{reason: "nope"},
			msg:        func() *protocol.AssignMsg { return faultAssign(sh("true")) },
			wantStatus: "failed",
		},
		{
			name: "timeout (job)",
			msg: func() *protocol.AssignMsg {
				a := sh("sleep 30")
				a.TimeoutSeconds = 1
				return faultAssign(a)
			},
			wantStatus: "failed",
		},
		{
			name: "onEnter exits non-zero (job)",
			msg: func() *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.Environments = []protocol.AssignEnvironment{{Name: "env", OnEnter: sh("exit 1")}}
				return m
			},
			wantStatus: "failed",
		},
		{
			name:       "success",
			msg:        func() *protocol.AssignMsg { return faultAssign(sh("true")) },
			wantStatus: "succeeded",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.stubApply {
				orig := applyCredential
				applyCredential = func(*exec.Cmd, *isolation.Credential) error { return errors.New("no such account") }
				defer func() { applyCredential = orig }()
			}
			var cfg Config
			if tt.cfg != nil {
				cfg = tt.cfg(t)
			}
			obs := &recordingObserver{}
			cfg.FaultObserver = obs
			var handler OutputHandler = DiscardOutput{}
			if tt.handler != nil {
				handler = tt.handler
			}
			e, rec := faultTestExecutor(t, cfg, handler)

			if err := e.Dispatch(context.Background(), tt.msg()); err != nil {
				t.Logf("Dispatch: %v", err)
			}
			m := waitTerminal(t, rec)
			if m.Status != tt.wantStatus || m.Fault != tt.wantFault {
				t.Fatalf("terminal = status %q fault %q (%q), want %q / %q", m.Status, m.Fault, m.Message, tt.wantStatus, tt.wantFault)
			}
			if !strings.Contains(m.Message, tt.wantMsg) {
				t.Fatalf("terminal message = %q, want it to contain %q", m.Message, tt.wantMsg)
			}
			if tt.ambiguous {
				seen := obs.all()
				if len(seen) != 0 {
					t.Fatalf("observer saw %+v for an ambiguous fault, want nothing", seen)
				}
				return
			}
			seen := obs.waitObserved(1)
			if len(seen) != 1 {
				t.Fatalf("observer saw %d outcomes, want 1: %+v", len(seen), seen)
			}
			if got, want := seen[0].workerFault, tt.wantFault == protocol.FaultWorker; got != want {
				t.Errorf("observer workerFault = %v, want %v", got, want)
			}
			if seen[0].reason != m.Message {
				t.Errorf("observer reason = %q, want %q", seen[0].reason, m.Message)
			}
		})
	}
}

// TestExecutor_FailureFault_ShutdownNotObserved checks that a run refused for
// shutdown, which is the worker giving the attempt back, is not an outcome.
func TestExecutor_FailureFault_ShutdownNotObserved(t *testing.T) {
	obs := &recordingObserver{}
	e, rec := faultTestExecutor(t, Config{FaultObserver: obs}, DiscardOutput{})
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.Dispatch(stopped, faultAssign(&protocol.Action{Command: "true"})); err == nil {
		t.Log("Dispatch accepted a stopped context")
	}
	m := waitTerminal(t, rec)
	if m.Message != "" || m.HandBack != protocol.MessageWorkerShutdown || m.Fault != "" {
		t.Fatalf("terminal = %+v, want a shutdown hand-back with no fault", m)
	}
	if seen := obs.all(); len(seen) != 0 {
		t.Errorf("observer saw %+v for a shutdown reclaim", seen)
	}
}

// TestExecutor_TaskFailReasonIsNeverAHandBack pins that a task whose
// `openjd_fail:` reason is a hand-back message is reported as an ordinary
// failure, not flagged as a hand-back, and counts as an outcome: otherwise the
// server would reclaim it for free and lease it again forever.
func TestExecutor_TaskFailReasonIsNeverAHandBack(t *testing.T) {
	for _, reason := range []string{protocol.MessageWorkerShutdown, protocol.MessageWorkerUnhealthy} {
		t.Run(reason, func(t *testing.T) {
			obs := &recordingObserver{}
			e, rec := faultTestExecutor(t, Config{FaultObserver: obs}, failReasonOutput{reason: reason})

			if err := e.Dispatch(context.Background(), faultAssign(&protocol.Action{Command: "true"})); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			m := waitTerminal(t, rec)
			if m.Status != "failed" || m.Message != reason || m.HandBack != "" {
				t.Fatalf("terminal = %s/%q hand-back %q, want failed/%q with no hand-back", m.Status, m.Message, m.HandBack, reason)
			}
			if seen := obs.waitObserved(1); len(seen) != 1 || seen[0].workerFault {
				t.Errorf("observer saw %+v, want one outcome that is not the worker's fault", seen)
			}
		})
	}
}

// unhealthyGate is a health gate that always reports one reason.
type unhealthyGate string

func (g unhealthyGate) Reason() string { return string(g) }

// TestExecutor_UnhealthyHandBack checks that an assignment refused because the
// worker is unhealthy is handed back with [protocol.MessageWorkerUnhealthy],
// that Dispatch returns [ErrHandedBack] so the lease loop does not log it
// again, and that the executor logs it once, as a warning.
func TestExecutor_UnhealthyHandBack(t *testing.T) {
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	e, rec := faultTestExecutorLogging(t, Config{HealthGate: unhealthyGate("disk full")}, DiscardOutput{}, logger)

	err := e.Dispatch(context.Background(), faultAssign(&protocol.Action{Command: "true"}))
	if !errors.Is(err, ErrHandedBack) {
		t.Fatalf("Dispatch error = %v, want ErrHandedBack", err)
	}
	m := waitTerminal(t, rec)
	if m.Status != "failed" || m.Message != "" || m.HandBack != protocol.MessageWorkerUnhealthy || m.Fault != "" {
		t.Fatalf("terminal = %s/%q hand-back %q fault %q, want a failed %q hand-back with no message or fault",
			m.Status, m.Message, m.HandBack, m.Fault, protocol.MessageWorkerUnhealthy)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("warnings logged = %d, want 1; logs:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "disk full") {
		t.Errorf("the warning does not name the reason; logs:\n%s", logs.String())
	}
}

// TestExecutor_PathSetupFailureIsLogged checks that a staging or path-mapping
// setup failure logs an error naming the task and attempt before the task is
// failed, as the other pre-execution failures do.
func TestExecutor_PathSetupFailureIsLogged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rows launch POSIX commands")
	}
	sh := func(script string) *protocol.Action {
		return &protocol.Action{Command: "sh", Args: []string{"-c", script}}
	}
	stageLocally := func() *protocol.AssignMsg {
		m := faultAssign(sh("true"))
		m.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}}
		return m
	}

	tests := []struct {
		name string
		cfg  func(t *testing.T) Config
		msg  func(t *testing.T) *protocol.AssignMsg
	}{
		{
			name: "staging not configured",
			cfg:  func(*testing.T) Config { return Config{} },
			msg:  func(*testing.T) *protocol.AssignMsg { return stageLocally() },
		},
		{
			name: "stage-in fails",
			cfg: func(t *testing.T) Config {
				blocker := filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(blocker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return Config{StagingScratchDir: filepath.Join(blocker, "scratch"), StagingSyncCommand: "cp"}
			},
			msg: func(*testing.T) *protocol.AssignMsg { return stageLocally() },
		},
		{
			name: "path-map rule has no destination",
			cfg:  func(*testing.T) Config { return Config{} },
			msg: func(*testing.T) *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.PathMap = []protocol.PathMapRule{{SourcePath: "/mnt/show"}}
				return m
			},
		},
		{
			// An onEnter action leaves a non-empty directory where the
			// rewritten path_mapping.json must go, so writing it fails.
			name: "translation_file write fails",
			cfg: func(t *testing.T) Config {
				return Config{StagingDefaults: true, StagingScratchDir: t.TempDir()}
			},
			msg: func(t *testing.T) *protocol.AssignMsg {
				m := faultAssign(sh("true"))
				m.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "translation_file"}}
				m.Staging = []protocol.StageEntry{{Path: filepath.Join(t.TempDir(), "out", "frame.exr"), Direction: "OUT"}}
				m.Environments = []protocol.AssignEnvironment{{Name: "env", OnEnter: sh("rm -f path_mapping.json && mkdir -p path_mapping.json/x")}}
				return m
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &lockedBuffer{}
			logger := slog.New(slog.NewTextHandler(logs, nil))
			e, rec := faultTestExecutorLogging(t, tt.cfg(t), DiscardOutput{}, logger)

			if err := e.Dispatch(context.Background(), tt.msg(t)); err != nil {
				t.Logf("Dispatch: %v", err)
			}
			if m := waitTerminal(t, rec); m.Status != "failed" {
				t.Fatalf("terminal status = %q (%q), want failed", m.Status, m.Message)
			}
			var line string
			for l := range strings.SplitSeq(logs.String(), "\n") {
				if strings.Contains(l, `msg="executor: staging or path-mapping setup failed — failing task"`) {
					line = l
				}
			}
			if line == "" {
				t.Fatalf("no setup-failure error logged; logs:\n%s", logs.String())
			}
			for _, want := range []string{"level=ERROR", "task_id=task-1", "attempt_id=attempt-1", "error="} {
				if !strings.Contains(line, want) {
					t.Errorf("setup-failure log line lacks %q: %s", want, line)
				}
			}
		})
	}
}
