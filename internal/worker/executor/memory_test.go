// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/memhog"
	"github.com/uberware/sqi/internal/worker/memwatch"
	"github.com/uberware/sqi/internal/worker/protocol"
)

const mib = 1 << 20

// memhogAction runs this test binary as a memory hog configured by settings
// ("KEY=value", see internal/worker/memhog).
func memhogAction(settings ...string) *protocol.Action {
	return &protocol.Action{Command: testBinary(), Args: append([]string{"memhog"}, settings...)}
}

// newMeteredExecutor returns an executor with a running memory sampler that
// ticks every 100 ms.
func newMeteredExecutor(t *testing.T) (*executor.Executor, *stubNATS) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	t.Cleanup(ticker.Stop)
	sampler := memwatch.New(memwatch.Config{Ticks: ticker.C})
	if sampler == nil {
		t.Skip("no memory sampler on this platform")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go sampler.Run(ctx)
	exec, nc, _ := newTestExecutorConfig(t, executor.Config{Memory: sampler})
	return exec, nc
}

func memhogAssign(onRun *protocol.Action, envs ...protocol.AssignEnvironment) *protocol.AssignMsg {
	return &protocol.AssignMsg{
		Version:      protocol.ProtocolVersion,
		Type:         protocol.TypeAssign,
		TaskID:       "task-memhog",
		AttemptID:    "attempt-1",
		JobID:        "job-1",
		OnRun:        onRun,
		Environments: envs,
	}
}

// terminalPeak waits for the terminal status and returns its peak in MiB,
// failing when it carries none.
func terminalPeak(t *testing.T, nc *stubNATS) (status string, peakMiB int64) {
	t.Helper()
	waitForTerminal(t, nc, 60*time.Second)
	last := nc.lastStatus()
	if last.PeakMemoryBytes == nil {
		t.Fatalf("terminal %q carries no peak memory", last.Status)
	}
	return last.Status, *last.PeakMemoryBytes / mib
}

func TestExecutor_TerminalReportCarriesTaskPeak(t *testing.T) {
	exec, nc := newMeteredExecutor(t)
	msg := memhogAssign(memhogAction(memhog.EnvMB+"=256", memhog.EnvHold+"=1500ms"))
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	st, peak := terminalPeak(t, nc)
	if st != "succeeded" || peak < 256 {
		t.Errorf("terminal %q peak = %d MiB, want succeeded with ≥ 256", st, peak)
	}
}

func TestExecutor_PeakIncludesEnvironmentDaemon(t *testing.T) {
	exec, nc := newMeteredExecutor(t)
	stop := filepath.Join(t.TempDir(), "stop")
	t.Cleanup(func() {
		if err := memhog.Stop(stop, 10*time.Second); err != nil {
			t.Error(err)
		}
	})
	env := protocol.AssignEnvironment{
		Name: "daemon",
		// The onEnter launcher starts a 200 MiB hog in a session of its own
		// (POSIX) and exits once it is ready, as a background service does.
		OnEnter: memhogAction(memhog.EnvMB+"=200", memhog.EnvSpawn+"=detach", memhog.EnvHold+"=30s", memhog.EnvStop+"="+stop),
	}
	msg := memhogAssign(memhogAction(memhog.EnvMB+"=100", memhog.EnvHold+"=1500ms"), env)
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	st, peak := terminalPeak(t, nc)
	if st != "succeeded" || peak < 300 {
		t.Errorf("terminal %q peak = %d MiB, want succeeded with ≥ 300 (daemon 200 + task 100)", st, peak)
	}
}

func TestExecutor_SetupFailureCarriesPeak(t *testing.T) {
	exec, nc := newMeteredExecutor(t)
	env := protocol.AssignEnvironment{
		Name:    "scene-load",
		OnEnter: memhogAction(memhog.EnvMB+"=200", memhog.EnvHold+"=1500ms", memhog.EnvExit+"=1"),
	}
	msg := memhogAssign(memhogAction(memhog.EnvMB+"=1"), env)
	// Dispatch returns the setup failure after it has reported it.
	if err := exec.Dispatch(context.Background(), msg); err == nil {
		t.Fatal("Dispatch succeeded although the environment's onEnter failed")
	}
	st, peak := terminalPeak(t, nc)
	if st != "failed" || peak < 200 {
		t.Errorf("terminal %q peak = %d MiB, want failed with ≥ 200", st, peak)
	}
}

func TestExecutor_NoSamplerNoPeak(t *testing.T) {
	exec, nc, _ := newTestExecutorConfig(t, executor.Config{})
	msg := memhogAssign(memhogAction(memhog.EnvMB+"=8", memhog.EnvHold+"=200ms"))
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	waitForTerminal(t, nc, 30*time.Second)
	if last := nc.lastStatus(); last.PeakMemoryBytes != nil {
		t.Errorf("PeakMemoryBytes = %d, want nil without a sampler", *last.PeakMemoryBytes)
	}
}

func TestExecutor_TaskMemoryWhileRunning(t *testing.T) {
	exec, nc := newMeteredExecutor(t)
	if got := exec.TaskMemory(); len(got) != 0 {
		t.Errorf("TaskMemory with no task = %v, want empty", got)
	}
	msg := memhogAssign(memhogAction(memhog.EnvMB+"=128", memhog.EnvHold+"=4s"))
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for exec.TaskMemory()[msg.TaskID] < 128*mib {
		if time.Now().After(deadline) {
			t.Fatalf("TaskMemory = %v, want ≥ 128 MiB for %s", exec.TaskMemory(), msg.TaskID)
		}
		time.Sleep(50 * time.Millisecond)
	}
	waitForTerminal(t, nc, 60*time.Second)
}

// recordingContainers answers 4 GiB for any directory it is asked about.
type recordingContainers struct{ dirs chan string }

func (c recordingContainers) source(dir string) func(context.Context) uint64 {
	select {
	case c.dirs <- dir:
	default:
	}
	return func(context.Context) uint64 { return 4096 * mib }
}

func TestExecutor_ContainersOfTheSessionDirectoryAreCounted(t *testing.T) {
	containers := recordingContainers{dirs: make(chan string, 1)}
	sampler := memwatch.New(memwatch.Config{Containers: containers.source})
	if sampler == nil {
		t.Skip("no memory sampler on this platform")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go sampler.Run(ctx)
	exec, nc, _ := newTestExecutorConfig(t, executor.Config{Memory: sampler})
	msg := memhogAssign(memhogAction(memhog.EnvMB+"=1", memhog.EnvHold+"=3s"))
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if _, peak := terminalPeak(t, nc); peak < 4096 {
		t.Errorf("peak = %d MiB, want the containers' 4096 in it", peak)
	}
	select {
	case dir := <-containers.dirs:
		if !strings.Contains(dir, "sessions") {
			t.Errorf("asked about %q, want the session directory", dir)
		}
	default:
		t.Error("the containers were never asked about")
	}
}
