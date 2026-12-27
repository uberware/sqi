// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package executor_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/metrics"
	"github.com/uberware/sqi/internal/worker/openjd"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
	"github.com/uberware/sqi/internal/worker/status"
)

// TestExecutor_StopsTheContainersOfAStoppedTask: every way the worker stops a
// task's process also stops the containers it named, after the process (a
// `docker run` still alive could start another) and before the status is sent.
func TestExecutor_StopsTheContainersOfAStoppedTask(t *testing.T) {
	cancelTask := func(e *executor.Executor, msg *protocol.AssignMsg) { e.Cancel(msg.TaskID, msg.AttemptID) }
	for _, tt := range []struct {
		name  string
		edit  func(*protocol.Action)
		then  string // shell run after the task has started
		stop  func(*executor.Executor, *protocol.AssignMsg)
		stops int
	}{
		{name: "cancel", then: "sleep 30", stop: cancelTask, stops: 1},
		{
			name: "timeout", then: "sleep 30", stops: 1,
			edit: func(a *protocol.Action) { a.TimeoutSeconds = 1 },
		},
		{
			name: "stall", then: "sleep 30", stops: 1,
			edit: func(a *protocol.Action) { a.StallTimeoutSeconds = 1 },
		},
		{name: "openjd_fail", then: "echo 'openjd_fail: boom'; sleep 30", stops: 1},
		{
			name: "shutdown", then: "sleep 30", stops: 1,
			stop: func(e *executor.Executor, _ *protocol.AssignMsg) { e.DrainAndShutdown(0) },
		},
		{name: "succeeded", then: "exit 0"},
		{name: "failed", then: "exit 3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			nc := &stubNATS{}

			var mu sync.Mutex
			var watched, stops int
			watch := func(string) func() {
				mu.Lock()
				defer mu.Unlock()
				watched++
				if _, err := os.Stat(pidFile); err == nil {
					t.Error("the containers were noted after the task started")
				}
				return func() {
					mu.Lock()
					defer mu.Unlock()
					stops++
					b, err := os.ReadFile(pidFile)
					if err != nil {
						t.Errorf("read pid: %v", err)
						return
					}
					pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
					if err != nil {
						t.Errorf("parse pid %q: %v", b, err)
						return
					}
					// Waits: a killed process counts in its group until it is reaped.
					if !groupGone(pid, 5*time.Second) {
						t.Error("the containers were stopped while the task's processes ran")
					}
					if got := nc.statuses(); len(got) > 1 {
						t.Errorf("the containers were stopped after the status %v", got)
					}
				}
			}

			logger := slog.New(slog.DiscardHandler)
			mgr := session.NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
				workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, logger, session.WithContainers(watch))
			e := executor.New(status.New(nc, status.Config{WorkerID: "test-worker"}, logger), mgr, metrics.New(),
				openjd.New(executor.DiscardOutput{}, nc, "test-worker", logger),
				executor.Config{KillGracePeriod: 500 * time.Millisecond, StallSampleInterval: 100 * time.Millisecond}, logger)
			t.Cleanup(func() { e.DrainAndShutdown(0) })

			// Renamed into place, so the file is whole once it exists.
			action := shAction("echo $$ > '" + pidFile + ".tmp'; mv '" + pidFile + ".tmp' '" + pidFile + "'; " + tt.then)
			if tt.edit != nil {
				tt.edit(action)
			}
			msg := &protocol.AssignMsg{
				Version: protocol.ProtocolVersion, Type: protocol.TypeAssign,
				TaskID: "task-1", AttemptID: "attempt-1", JobID: "job-1", OnRun: action,
			}
			if err := e.Dispatch(context.Background(), msg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if tt.stop != nil {
				waitForMarker(t, pidFile, 10*time.Second)
				tt.stop(e, msg)
			}
			waitForTerminal(t, nc, 30*time.Second)

			mu.Lock()
			defer mu.Unlock()
			if watched != 1 || stops != tt.stops {
				t.Errorf("watched %d, stopped %d; want 1, %d", watched, stops, tt.stops)
			}
		})
	}
}

// groupGone reports whether process group pgid is empty within d.
func groupGone(pgid int, d time.Duration) bool {
	for deadline := time.Now().Add(d); syscall.Kill(-pgid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}
