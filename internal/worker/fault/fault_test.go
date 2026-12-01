// SPDX-License-Identifier: AGPL-3.0-or-later

package fault_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/uberware/sqi/internal/worker/fault"
)

func TestFault_WorkerSurvivesWrapping(t *testing.T) {
	e := errors.New("disk full")
	w := fault.Worker(e)
	if !fault.IsWorker(fmt.Errorf("x: %w", w)) {
		t.Error("IsWorker through wrapping = false, want true")
	}
	if fault.IsWorker(e) {
		t.Error("IsWorker(plain) = true, want false")
	}
	if fault.IsAmbiguous(w) {
		t.Error("IsAmbiguous(Worker(e)) = true, want false")
	}
	if fault.Worker(nil) != nil {
		t.Error("Worker(nil) != nil")
	}
	if !errors.Is(w, e) {
		t.Error("errors.Is(Worker(e), e) = false, want true")
	}
	if w.Error() != e.Error() {
		t.Errorf("Error() = %q, want %q", w.Error(), e.Error())
	}
}

// TestFault_AmbiguousIsAWorkerFault checks that an ambiguous fault is reported
// as the worker's, is told apart from a certain one, and survives wrapping.
func TestFault_AmbiguousIsAWorkerFault(t *testing.T) {
	e := errors.New(`start "nuke": executable file not found`)
	a := fault.Ambiguous(e)
	wrapped := fmt.Errorf("x: %w", a)
	if !fault.IsWorker(wrapped) {
		t.Error("IsWorker(Ambiguous(e)) = false, want true")
	}
	if !fault.IsAmbiguous(wrapped) {
		t.Error("IsAmbiguous through wrapping = false, want true")
	}
	if fault.IsAmbiguous(e) {
		t.Error("IsAmbiguous(plain) = true, want false")
	}
	if fault.Ambiguous(nil) != nil {
		t.Error("Ambiguous(nil) != nil")
	}
	if !errors.Is(a, e) {
		t.Error("errors.Is(Ambiguous(e), e) = false, want true")
	}
	if a.Error() != e.Error() {
		t.Errorf("Error() = %q, want %q", a.Error(), e.Error())
	}
}
