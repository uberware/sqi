// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// White-box tests for matcher.go's firstBlockedPool and stepMatchesWorker and
// lease.go's coresCost. The behavioral eligibility tests live in
// matcher_test.go.

import (
	"testing"

	"github.com/uberware/sqi/internal/store"
)

func TestFirstBlockedPool(t *testing.T) {
	pools := map[string]store.UsagePool{
		"seat":   {Name: "Seat", MaxConcurrent: 2},
		"render": {Name: "Render", MaxConcurrent: 1},
		"free":   {Name: "Free", MaxConcurrent: 0},
	}
	tests := []struct {
		name    string
		names   []string
		active  map[string]int
		want    string
		blocked bool
	}{
		{name: "no pools", names: nil, want: "", blocked: false},
		{name: "unconfigured pool", names: []string{"Missing"}, want: "missing", blocked: true},
		{name: "unconfigured name is lowercased", names: []string{"Unknown"}, want: "unknown", blocked: true},
		{name: "at capacity", names: []string{"Seat"}, active: map[string]int{"seat": 2}, want: "seat", blocked: true},
		{name: "under capacity", names: []string{"Seat"}, active: map[string]int{"seat": 1}, want: "", blocked: false},
		{name: "unlimited pool is never blocked", names: []string{"Free"}, active: map[string]int{"free": 99}, want: "", blocked: false},
		{
			name:    "first blocked of two is returned",
			names:   []string{"Seat", "Render"},
			active:  map[string]int{"seat": 2, "render": 1},
			want:    "seat",
			blocked: true,
		},
		{
			name:    "a pool with room does not hide a later blocked one",
			names:   []string{"Seat", "Render"},
			active:  map[string]int{"seat": 1, "render": 1},
			want:    "render",
			blocked: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, blocked := firstBlockedPool(tc.names, pools, tc.active)
			if got != tc.want || blocked != tc.blocked {
				t.Errorf("firstBlockedPool = (%q, %v), want (%q, %v)", got, blocked, tc.want, tc.blocked)
			}
		})
	}
}

func TestStepMatchesWorker_AgreesWithWorkerEligible(t *testing.T) {
	worker := store.Worker{
		ID: "w1", FarmID: "farm1", ComputeLocation: "onprem", OS: "linux",
		CPUCount: 16, RAMMb: 32768, Tags: map[string]string{},
	}
	job := store.Job{ID: "job1", FarmID: "farm1", QueueID: "q1"}
	minAmt := "64"
	tests := []struct {
		name   string
		worker func(store.Worker) store.Worker
		job    func(store.Job) store.Job
		step   store.Step
		want   matchRejection
	}{
		{name: "eligible", step: store.Step{}, want: rejectNone},
		{
			name:   "farm mismatch",
			worker: func(w store.Worker) store.Worker { w.FarmID = "other"; return w },
			want:   rejectFarm,
		},
		{
			name:   "queue affinity",
			worker: func(w store.Worker) store.Worker { w.QueueIDs = []string{"q2"}; return w },
			want:   rejectQueue,
		},
		{name: "compute location", step: store.Step{ComputeLocation: "cloud"}, want: rejectComputeLocation},
		{
			name: "amount not met",
			step: store.Step{HostRequirements: &store.StepHostRequirements{
				Amounts: []store.StepAmountRequirement{{Name: "amount.worker.vcpu", Min: &minAmt}},
			}},
			want: rejectAmountRequirement,
		},
		{
			name: "attribute not met",
			step: store.Step{HostRequirements: &store.StepHostRequirements{
				Attributes: []store.StepAttributeRequirement{{Name: "attr.worker.os.family", AnyOf: []string{"windows"}}},
			}},
			want: rejectAttributeRequirement,
		},
		{
			name: "usage pools are not this function's concern",
			step: store.Step{HostRequirements: &store.StepHostRequirements{UsagePools: []string{"unconfigured"}}},
			want: rejectNone,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, j := worker, job
			if tc.worker != nil {
				w = tc.worker(w)
			}
			if tc.job != nil {
				j = tc.job(j)
			}
			gotRej, gotOK := stepMatchesWorker(w, j.FarmID, j.QueueID, tc.step)
			if gotRej != tc.want || gotOK != (tc.want == rejectNone) {
				t.Errorf("stepMatchesWorker = (%v, %v), want (%v, %v)", gotRej, gotOK, tc.want, tc.want == rejectNone)
			}
			// With no usage pools in the step, workerEligible must agree.
			if tc.step.HostRequirements == nil || len(tc.step.HostRequirements.UsagePools) == 0 {
				wantRej, wantOK := workerEligible(w, j, tc.step, nil, nil)
				if gotRej != wantRej || gotOK != wantOK {
					t.Errorf("stepMatchesWorker = (%v, %v), workerEligible = (%v, %v)", gotRej, gotOK, wantRej, wantOK)
				}
			}
		})
	}
}

func TestCoresCost(t *testing.T) {
	tests := []struct {
		name     string
		required int
		cpus     int
		want     int
	}{
		{name: "undeclared takes the whole machine", required: 0, cpus: 4, want: 4},
		{name: "undeclared on a worker reporting no cores", required: 0, cpus: 0, want: 1},
		{name: "declared", required: 2, cpus: 4, want: 2},
		{name: "negative clamps to one", required: -3, cpus: 4, want: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := coresCost(tc.required, store.Worker{CPUCount: tc.cpus}); got != tc.want {
				t.Errorf("coresCost(%d, cpus=%d) = %d, want %d", tc.required, tc.cpus, got, tc.want)
			}
		})
	}
}
