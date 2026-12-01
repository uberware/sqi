// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/stall"
)

// stallInterval is the sampling interval of the stall tests: with a stall
// timeout of 1 s, ten quiet samples in a row make a stall.
const stallInterval = 100 * time.Millisecond

// script is an action that runs posix under sh on Linux and macOS and windows
// under PowerShell on Windows.
func script(posix, windows string) *protocol.Action {
	if runtime.GOOS == "windows" {
		return &protocol.Action{Command: "powershell", Args: []string{"-NoProfile", "-NonInteractive", "-Command", windows}}
	}
	return &protocol.Action{Command: "sh", Args: []string{"-c", posix}}
}

// needsCPUAccounting skips a test that needs the stall watcher to read the
// tree's CPU time, which macOS does not provide yet: there the watcher fails
// open and nothing stalls.
func needsCPUAccounting(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "darwin" {
		t.Skip("the process tree's CPU time is not read on macOS yet")
	}
}

// runActionStall runs action through runAction, sampling its stall watch every
// stallInterval, in the background, and returns the channel its error arrives
// on.
func runActionStall(t *testing.T, action *protocol.Action, handler func(stream, line string) string) <-chan error {
	t.Helper()
	dir := t.TempDir()
	result := make(chan error, 1)
	go func() {
		result <- runAction(context.Background(), action, dir, nil, nil, nil, "", nopLogger(), stallInterval, handler)
	}()
	return result
}

// TestRunAction_OnEnterStalls checks that an action that sits idle and silent
// is stopped, and that its error ends with the stall's reason and matches
// [stall.ErrStalled].
func TestRunAction_OnEnterStalls(t *testing.T) {
	needsCPUAccounting(t)
	action := script("sleep 30", "Start-Sleep 30")
	action.StallTimeoutSeconds = 1

	start := time.Now()
	err := awaitRunAction(t, runActionStall(t, action, nil), 20*time.Second)

	if !errors.Is(err, stall.ErrStalled) {
		t.Fatalf("runAction error = %v, want one wrapping stall.ErrStalled", err)
	}
	if want := protocol.StallReason(time.Second); !strings.HasSuffix(err.Error(), want) {
		t.Errorf("runAction error = %q, want it to end with %q", err, want)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("the stall took %v to end the action", elapsed)
	}
}

// TestRunAction_NoStallTimeoutNeverStalls checks that an action without a stall
// timeout is left alone however quiet it is.
func TestRunAction_NoStallTimeoutNeverStalls(t *testing.T) {
	action := script("sleep 2", "Start-Sleep 2")
	if err := awaitRunAction(t, runActionStall(t, action, nil), 20*time.Second); err != nil {
		t.Fatalf("runAction: %v", err)
	}
}

// TestAwaitAction_ExitedActionNeverStalled checks that an action that has
// exited is never stopped for a stall that fires at the same moment: its exit
// is reported. A nil tree makes any stop panic.
func TestAwaitAction_ExitedActionNeverStalled(t *testing.T) {
	for range 200 {
		exited := make(chan struct{})
		close(exited)
		stalled := make(chan struct{})
		close(stalled)
		done := make(chan actionOutcome, 1)
		done <- actionOutcome{}

		action := &protocol.Action{Command: "x", StallTimeoutSeconds: 1}
		if _, stopErr := awaitAction(context.Background(), action, nil, exited, stalled, done, nopLogger()); stopErr != nil {
			t.Fatalf("awaitAction stop error = %v, want none for an action that exited", stopErr)
		}
	}
}

// TestAwaitAction_CancelBeatsStall checks that a canceled context takes
// precedence over a stall that fires with it.
func TestAwaitAction_CancelBeatsStall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stalled := make(chan struct{})
	close(stalled)
	for range 6 {
		action := script("sleep 30", "Start-Sleep 30")
		action.StallTimeoutSeconds = 1
		out, tree, err := startContainedAction(action, t.TempDir(), nil, nil, nil, "", nopLogger())
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		done := make(chan actionOutcome, 1)
		go func() { done <- readAction(out, &stall.Activity{}, nil) }()

		_, stopErr := awaitAction(ctx, action, tree, out.Exited(), stalled, done, nopLogger())
		if relErr := tree.Release(); relErr != nil {
			t.Errorf("release: %v", relErr)
		}
		if !errors.Is(stopErr, context.Canceled) || errors.Is(stopErr, stall.ErrStalled) {
			t.Fatalf("awaitAction stop error = %v, want the cancel and not a stall", stopErr)
		}
	}
}

// TestResolveAction_KeepsStallTimeout checks that the stall timeout survives
// every way an environment action is resolved: the worker.commands mapping, and
// the base-spec and EXPR format-string resolution of onEnter.
func TestResolveAction_KeepsStallTimeout(t *testing.T) {
	const want = 7
	t.Run("commands mapping", func(t *testing.T) {
		mgr := newMappedManager(t, mappedTable())
		s, err := mgr.Create(context.Background(), &protocol.AssignMsg{JobID: "j"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		defer mgr.Cleanup(context.Background(), s, false)
		got := s.ResolveAction(&protocol.Action{Command: mappedName, StallTimeoutSeconds: want})
		if got.Command == mappedName {
			t.Fatal("the command was not mapped, so the copy path was not exercised")
		}
		if got.StallTimeoutSeconds != want {
			t.Errorf("ResolveAction StallTimeoutSeconds = %d, want %d", got.StallTimeoutSeconds, want)
		}
	})
	for _, expr := range []bool{false, true} {
		name := "base-spec onEnter"
		if expr {
			name = "EXPR onEnter"
		}
		t.Run(name, func(t *testing.T) {
			mgr := NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
				workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
			s, err := mgr.Create(context.Background(), &protocol.AssignMsg{JobID: "j", EXPR: expr})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			defer mgr.Cleanup(context.Background(), s, false)
			enter := noopAction()
			enter.StallTimeoutSeconds = want
			resolved, _, _, err := s.resolveEnvEntry(protocol.AssignEnvironment{Name: "env", OnEnter: enter})
			if err != nil {
				t.Fatalf("resolveEnvEntry: %v", err)
			}
			if resolved.StallTimeoutSeconds != want {
				t.Errorf("resolved onEnter StallTimeoutSeconds = %d, want %d", resolved.StallTimeoutSeconds, want)
			}
		})
	}
}
