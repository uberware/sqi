// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/workerhealth"
)

// terminals counts the terminal reports rec holds.
func (r *ackRecorder) terminals() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, m := range r.msgs {
		if m.Status != "running" {
			n++
		}
	}
	return n
}

// TestExecutor_AmbiguousFaultsLeaveTheMonitorAlone drives the real health
// monitor through the executor: a task whose command does not exist is
// reported to the server as a worker fault, but it neither counts toward
// health.fault_limit nor ends a run of faults that do count.
func TestExecutor_AmbiguousFaultsLeaveTheMonitorAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rows launch POSIX commands")
	}
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A stage-in that cannot create its scratch directory is a counted fault.
	cfg := Config{StagingScratchDir: filepath.Join(blocker, "scratch"), StagingSyncCommand: "cp"}
	stageInFails := func(n int) *protocol.AssignMsg {
		m := faultAssign(&protocol.Action{Command: "true"})
		m.AttemptID = "attempt-stage-" + string(rune('a'+n))
		m.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}}
		return m
	}
	missingCommand := func(n int) *protocol.AssignMsg {
		m := faultAssign(&protocol.Action{Command: "/no/such/binary"})
		m.AttemptID = "attempt-missing-" + string(rune('a'+n))
		return m
	}

	run := func(t *testing.T, msgs ...*protocol.AssignMsg) *workerhealth.Monitor {
		t.Helper()
		mon := workerhealth.New(workerconfig.HealthConfig{FaultLimit: 2, FaultCooldown: time.Hour}, nil, nil, nil)
		c := cfg
		c.FaultObserver = mon
		e, rec := faultTestExecutor(t, c, DiscardOutput{})
		for i, m := range msgs {
			if err := e.Dispatch(context.Background(), m); err != nil {
				t.Logf("Dispatch: %v", err)
			}
			deadline := time.Now().Add(15 * time.Second)
			for rec.terminals() < i+1 {
				if time.Now().After(deadline) {
					t.Fatalf("no terminal status for dispatch %d", i)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for _, m := range rec.msgs {
			if m.Status == "failed" && m.Fault != protocol.FaultWorker {
				t.Fatalf("terminal %+v: want fault %q on every failure", m, protocol.FaultWorker)
			}
		}
		return mon
	}

	t.Run("missing commands never trip the limit", func(t *testing.T) {
		mon := run(t, missingCommand(0), missingCommand(1), missingCommand(2), missingCommand(3))
		if got := mon.Reason(); got != "" {
			t.Fatalf("Reason() = %q, want healthy", got)
		}
	})
	t.Run("a missing command does not end a run of counted faults", func(t *testing.T) {
		mon := run(t, stageInFails(0), missingCommand(0), stageInFails(1))
		if got := mon.Reason(); got == "" {
			t.Fatal("Reason() = healthy, want the fault limit reached by the two stage-in faults")
		}
	})
}

// TestObserveOutcome_HandBackIgnored drives the real health monitor: a
// hand-back, for shutdown or for ill health, neither counts as a fault nor
// ends a run of faults. After two faults with a limit of three, the hand-back
// leaves the worker healthy, and one more fault reaches the limit.
func TestObserveOutcome_HandBackIgnored(t *testing.T) {
	counted := fault.Worker(errors.New("stage-in failed"))
	for _, message := range []string{protocol.MessageWorkerUnhealthy, protocol.MessageWorkerShutdown} {
		t.Run(message, func(t *testing.T) {
			mon := workerhealth.New(workerconfig.HealthConfig{FaultLimit: 3, FaultCooldown: time.Hour}, nil, nil, nil)
			e := &Executor{cfg: Config{FaultObserver: mon}}
			e.observeOutcome("failed", "stage-in failed", counted)
			e.observeOutcome("failed", "stage-in failed", counted)
			e.observeOutcome(handBackOutcome(message))
			if got := mon.Reason(); got != "" {
				t.Fatalf("Reason() after the hand-back = %q, want healthy (a hand-back is not a fault)", got)
			}
			e.observeOutcome("failed", "stage-in failed", counted)
			if got := mon.Reason(); got == "" {
				t.Fatal("Reason() = healthy, want the limit reached: the hand-back must not end the run of faults")
			}
		})
	}
}
