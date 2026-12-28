// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/gpualloc"
	"github.com/uberware/sqi/internal/worker/protocol"
)

const cudaVar = "CUDA_VISIBLE_DEVICES"

// newGPUExecutor returns an executor on a host with two NVIDIA GPUs, whose
// test processes print the device-selection variable they were started with.
func newGPUExecutor(t *testing.T) (*executor.Executor, *stubNATS, *captureOutput) {
	t.Helper()
	exec, nc, capture, _ := newGPUExecutorWith(t)
	return exec, nc, capture
}

// newGPUExecutorWith is [newGPUExecutor], also returning its allocator.
func newGPUExecutorWith(t *testing.T) (*executor.Executor, *stubNATS, *captureOutput, *gpualloc.Allocator) {
	t.Helper()
	t.Setenv("SQI_TEST_SUBPROCESS", "printenv")
	t.Setenv("SQI_TEST_PRINT_VAR", cudaVar)
	unset := func(string) (string, bool) { return "", false }
	capture := &captureOutput{}
	gpus := gpualloc.New("NVIDIA", 2, false, unset)
	exec, nc, _ := buildTestExecutor(t, capture, fmtres.ExprLimits{}, executor.Config{GPUs: gpus})
	return exec, nc, capture, gpus
}

func gpuAssign(attempt string, gpus int, envs ...protocol.AssignEnvironment) *protocol.AssignMsg {
	return &protocol.AssignMsg{
		Version:      protocol.ProtocolVersion,
		Type:         protocol.TypeAssign,
		TaskID:       "task-" + attempt,
		AttemptID:    attempt,
		JobID:        "job-1",
		GPUs:         gpus,
		OnRun:        &protocol.Action{Command: testBinary()},
		Environments: envs,
	}
}

// printed returns the lines the processes wrote, sorted.
func printed(capture *captureOutput) []string {
	var out []string
	for _, l := range capture.all() {
		out = append(out, l.line)
	}
	slices.Sort(out)
	return out
}

func run(t *testing.T, exec *executor.Executor, msg *protocol.AssignMsg) {
	t.Helper()
	if err := exec.Dispatch(context.Background(), msg); err != nil {
		t.Logf("Dispatch: %v", err)
	}
}

func TestExecutor_TaskIsGivenItsGPU(t *testing.T) {
	exec, nc, capture := newGPUExecutor(t)
	dispatchAndWait(t, exec, nc, gpuAssign("a1", 1))
	if got, want := printed(capture), []string{"0"}; !slices.Equal(got, want) {
		t.Errorf("printed %v, want %v", got, want)
	}
}

func TestExecutor_TaskWithoutGPUsIsNotLimited(t *testing.T) {
	t.Setenv(cudaVar, "")
	exec, nc, capture := newGPUExecutor(t)
	dispatchAndWait(t, exec, nc, gpuAssign("a1", 0))
	if got, want := printed(capture), []string{""}; !slices.Equal(got, want) {
		t.Errorf("printed %v, want %v", got, want)
	}
}

func TestExecutor_JobVariableOverridesAssignedGPU(t *testing.T) {
	exec, nc, capture := newGPUExecutor(t)
	dispatchAndWait(t, exec, nc, gpuAssign("a1", 1, protocol.AssignEnvironment{Name: "own", Variables: map[string]string{cudaVar: "7"}}))
	if got, want := printed(capture), []string{"7"}; !slices.Equal(got, want) {
		t.Errorf("printed %v, want %v", got, want)
	}
}

func TestExecutor_RunningTasksGetDifferentGPUs(t *testing.T) {
	t.Setenv("SQI_TEST_SLEEP", "1s")
	exec, nc, capture := newGPUExecutor(t)
	run(t, exec, gpuAssign("a1", 1))
	run(t, exec, gpuAssign("a2", 1))
	waitForTerminals(t, nc, 2, 15*time.Second)
	if got, want := printed(capture), []string{"0", "1"}; !slices.Equal(got, want) {
		t.Errorf("printed %v, want %v", got, want)
	}
	// Both finished, so the next task starts from the first device again.
	run(t, exec, gpuAssign("a3", 1))
	waitForTerminals(t, nc, 3, 15*time.Second)
	if got := printed(capture); !slices.Equal(got, []string{"0", "0", "1"}) {
		t.Errorf("after both ended, printed %v", got)
	}
}

func TestExecutor_GPUReleasedWhenSetupFails(t *testing.T) {
	exec, nc, capture := newGPUExecutor(t)
	broken := protocol.AssignEnvironment{Name: "broken", OnEnter: &protocol.Action{Command: "sqi-test-no-such-command"}}
	run(t, exec, gpuAssign("a1", 1, broken))
	waitForTerminal(t, nc, 15*time.Second)
	run(t, exec, gpuAssign("a2", 1))
	waitForTerminals(t, nc, 2, 15*time.Second)
	if got, want := printed(capture), []string{"0"}; !slices.Equal(got, want) {
		t.Errorf("printed %v, want %v", got, want)
	}
}

// A canceled task's replacement is leased at once, so it must be given the
// canceled task's card and not one that a live task holds.
func TestExecutor_CancelFreesTheTasksGPU(t *testing.T) {
	t.Setenv("SQI_TEST_SLEEP", "2s")
	exec, nc, _, gpus := newGPUExecutorWith(t)
	run(t, exec, gpuAssign("a1", 1))
	run(t, exec, gpuAssign("a2", 1))
	waitForStatus(t, nc, 2, 10*time.Second)
	if !exec.Cancel("task-a2", "") {
		t.Fatal("Cancel did not find the task")
	}
	env, hold := gpus.Take(1)
	hold.Release()
	if got := env[cudaVar]; got != "1" {
		t.Errorf("next task gets %q, want the canceled task's card %q", got, "1")
	}
	waitForTerminals(t, nc, 2, 15*time.Second)
}

// The server frees a task's GPUs on its terminal status, so they are free on
// the worker by the time it is published.
func TestExecutor_GPUFreedBeforeTerminalStatus(t *testing.T) {
	exec, nc, _, gpus := newGPUExecutorWith(t)
	var next string
	nc.onStatus = func(msg protocol.TaskStatusMsg) {
		if msg.Status == "running" {
			return
		}
		env, hold := gpus.Take(1)
		hold.Release()
		next = env[cudaVar]
	}
	dispatchAndWait(t, exec, nc, gpuAssign("a1", 1))
	if next != "0" {
		t.Errorf("at the terminal status the next task gets %q, want %q", next, "0")
	}
}

// A canceled task's process may still be stopping, with its memory still
// allocated, so its card is passed over while another is idle.
func TestExecutor_IdleGPUPreferredToACanceledTasks(t *testing.T) {
	t.Setenv("SQI_TEST_SLEEP", "2s")
	exec, nc, _, gpus := newGPUExecutorWith(t)
	run(t, exec, gpuAssign("a1", 1))
	waitForStatus(t, nc, 1, 10*time.Second)
	if !exec.Cancel("task-a1", "") {
		t.Fatal("Cancel did not find the task")
	}
	env, _ := gpus.Take(1)
	if got := env[cudaVar]; got != "1" {
		t.Errorf("next task gets %q, want the idle card %q", got, "1")
	}
	waitForTerminals(t, nc, 1, 15*time.Second)
}
