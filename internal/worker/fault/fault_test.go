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
