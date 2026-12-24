// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
)

// TestSpecAmounts_AcceptedAreMatched pins that the validator and the scheduler
// agree on names: a worker that has everything takes a step needing one of any
// amount the validator accepts.
func TestSpecAmounts_AcceptedAreMatched(t *testing.T) {
	w := store.Worker{ID: "w", CPUCount: 8, RAMMb: 8, GPUInfo: store.GPUInfo{Count: 8, VRAMMb: 8}, ScratchGB: 8}
	one := "1"
	seen := 0
	for name := range openjd.SpecDefinedCapabilities {
		if !strings.HasPrefix(name, "amount.") {
			continue
		}
		seen++
		step := store.Step{HostRequirements: &store.StepHostRequirements{
			Amounts: []store.StepAmountRequirement{{Name: name, Min: &one}},
		}}
		if !scheduler.WorkerEligible(w, store.Job{}, step, nil, nil) {
			t.Errorf("%s: a worker that has it does not match", name)
		}
	}
	if seen != 5 {
		t.Errorf("checked %d amounts, want 5", seen)
	}
}
