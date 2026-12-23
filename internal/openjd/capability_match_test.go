// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
)

// unmatchedAmounts are the amounts the validator accepts that no worker
// reports, so a step needing any of one never runs.
var unmatchedAmounts = map[string]bool{"amount.worker.disk.scratch": true}

// TestSpecAmounts_AcceptedAreMatched pins that the validator and the scheduler
// agree on names: a worker that has everything takes a step needing one of any
// amount the validator accepts, other than the listed gaps.
func TestSpecAmounts_AcceptedAreMatched(t *testing.T) {
	w := store.Worker{ID: "w", CPUCount: 8, RAMMb: 8, GPUInfo: store.GPUInfo{Count: 8, VRAMMb: 8}}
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
		got := scheduler.WorkerEligible(w, store.Job{}, step, nil, nil)
		if want := !unmatchedAmounts[name]; got != want {
			t.Errorf("%s: matched = %v, want %v", name, got, want)
		}
	}
	if seen != 5 {
		t.Errorf("checked %d amounts, want 5", seen)
	}
}
