// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package session

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/stall"
)

// TestRunAction_OnEnterStallKillsTheWholeTree checks that a stall stops every
// process the action started, not only the one it ran.
func TestRunAction_OnEnterStallKillsTheWholeTree(t *testing.T) {
	needsCPUAccounting(t)
	lowerDrainDelay(t)
	rec := newChildRecorder(t)
	action := shAction(backgroundSleep, 0, nil)
	action.StallTimeoutSeconds = 1

	err := awaitRunAction(t, runActionStall(t, action, rec.handle), 20*time.Second)

	if !errors.Is(err, stall.ErrStalled) {
		t.Fatalf("runAction error = %v, want one wrapping stall.ErrStalled", err)
	}
	if pid := rec.pid(t); !processGone(pid, 5*time.Second) {
		t.Errorf("background child %d survived the stall", pid)
	}
}

// TestRunAction_OnEnterServiceSurvives checks that an onEnter that starts a
// silent background service and exits at once succeeds, and that its service is
// not killed for being quiet: the watch ends with the action's own exit.
func TestRunAction_OnEnterServiceSurvives(t *testing.T) {
	needsCPUAccounting(t)
	lowerDrainDelay(t)
	rec := newChildRecorder(t)
	action := shAction("sleep 300 & echo child=$!", 0, nil)
	action.StallTimeoutSeconds = 1

	if err := awaitRunAction(t, runActionStall(t, action, rec.handle), 20*time.Second); err != nil {
		t.Fatalf("runAction: %v", err)
	}
	pid := rec.pid(t)

	// Well past the stall timeout, the watch having ended with the action.
	time.Sleep(2 * time.Second)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("the service %d is gone after the action returned: %v", pid, err)
	}
}
