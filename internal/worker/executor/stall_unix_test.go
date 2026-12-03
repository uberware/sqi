// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package executor

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
)

// exited reports whether process pid no longer exists.
func exited(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// TestRunTask_StallDuringOutputDrainReportsExit checks that a task whose
// process group has finished is not reported as stalled while a process that
// left the group still holds its output, during the output drain.
func TestRunTask_StallDuringOutputDrainReportsExit(t *testing.T) {
	// perl leaves the group with setsid(2), because macOS ships no setsid(1),
	// and holds the task's stdout and stderr for longer than the drain delay.
	action := script(`perl -MPOSIX -e 'POSIX::setsid(); sleep 8' & sleep 2`, "")
	m, logs := raceStall(t, action, func(_ *Executor, end taskEnd) {
		deadline := time.After(10 * time.Second)
		select {
		case <-end.exited:
		case <-deadline:
			t.Error("the task did not exit")
			return
		}
		for end.alive() {
			select {
			case <-deadline:
				t.Error("the task's process group did not finish")
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		select {
		case <-end.done:
			t.Error("the output drain ended before the stall was acted on; the test checks nothing")
		default:
		}
	})
	if m.Status != "succeeded" || m.Stalled {
		t.Fatalf("terminal = %q %q (stalled %v), want succeeded", m.Status, m.Message, m.Stalled)
	}
	if strings.Contains(logs, "stall:") || strings.Contains(logs, "task stalled") {
		t.Errorf("a task that exited was logged as stalled:\n%s", logs)
	}
}
