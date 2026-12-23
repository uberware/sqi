// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"math"
	"testing"

	"github.com/uberware/sqi/internal/store"
)

func TestStepHostRequirements_Reserves(t *testing.T) {
	amount := func(name, minVal string) store.StepAmountRequirement {
		return store.StepAmountRequirement{Name: name, Min: &minVal}
	}
	maxOnly := "8192"
	tests := []struct {
		name         string
		req          *store.StepHostRequirements
		memory, gpus int
	}{
		{name: "no host requirements", req: nil},
		{name: "no amounts", req: &store.StepHostRequirements{}},
		{
			name: "memory and gpus among others",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				amount("amount.worker.vcpu", "4"),
				amount("amount.worker.memory", "1024"),
				amount("amount.worker.gpu", "2"),
				amount("amount.worker.gpu.memory", "8192"),
			}},
			memory: 1024, gpus: 2,
		},
		{
			name: "fractions round up",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				amount("amount.worker.memory", "1024.5"), amount("amount.worker.gpu", "0.5"),
			}},
			memory: 1025, gpus: 1,
		},
		{
			name: "max alone reserves nothing",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				{Name: "amount.worker.memory", Max: &maxOnly}, {Name: "amount.worker.gpu", Max: &maxOnly},
			}},
		},
		{
			name: "names ignore letter case",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				amount("AMOUNT.Worker.Memory", "10"), amount("amount.worker.GPU", "1"),
			}},
			memory: 10, gpus: 1,
		},
		{
			name: "larger of two entries",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				amount("amount.worker.memory", "10"), amount("amount.worker.memory", "30"), amount("amount.worker.memory", "20"),
			}},
			memory: 30,
		},
		{
			name: "not a positive finite number",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				amount("amount.worker.memory", "abc"), amount("amount.worker.memory", "NaN"),
				amount("amount.worker.memory", "Inf"), amount("amount.worker.gpu", "-1"),
			}},
		},
		{
			name: "huge values are clamped",
			req: &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
				amount("amount.worker.memory", "1e300"), amount("amount.worker.gpu", "99999999999"),
			}},
			memory: math.MaxInt32, gpus: math.MaxInt32,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.req.Reserves(); got != (store.Resources{MemoryMB: tc.memory, GPUs: tc.gpus}) {
				t.Errorf("Reserves() = %+v, want %d MB and %d GPUs", got, tc.memory, tc.gpus)
			}
		})
	}
}

func TestResources_Fits(t *testing.T) {
	tests := []struct {
		name       string
		free, need store.Resources
		want       int
	}{
		{"cores bound", store.Resources{Cores: 4, MemoryMB: 100, GPUs: 9}, store.Resources{Cores: 2, MemoryMB: 10, GPUs: 1}, 2},
		{"memory bound", store.Resources{Cores: 4, MemoryMB: 100}, store.Resources{Cores: 1, MemoryMB: 60}, 1},
		{"gpu bound", store.Resources{Cores: 9, GPUs: 2}, store.Resources{Cores: 1, GPUs: 1}, 2},
		{"exactly full", store.Resources{Cores: 1, MemoryMB: 60, GPUs: 1}, store.Resources{Cores: 1, MemoryMB: 60, GPUs: 1}, 1},
		{"an overdrawn part it does not need", store.Resources{Cores: 4, MemoryMB: -5, GPUs: -1}, store.Resources{Cores: 1}, 4},
		{"an overdrawn part it needs", store.Resources{Cores: 4, MemoryMB: -5}, store.Resources{Cores: 1, MemoryMB: 1}, 0},
		{"no cores left", store.Resources{MemoryMB: 100}, store.Resources{Cores: 1}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.free.Fits(tc.need); got != tc.want {
				t.Errorf("%+v.Fits(%+v) = %d, want %d", tc.free, tc.need, got, tc.want)
			}
		})
	}
}

func TestResources_Arithmetic(t *testing.T) {
	a := store.Resources{Cores: 8, MemoryMB: 100, GPUs: 2}
	b := store.Resources{Cores: 3, MemoryMB: 40, GPUs: 1}
	if got, want := a.Sub(b), (store.Resources{Cores: 5, MemoryMB: 60, GPUs: 1}); got != want {
		t.Errorf("Sub = %+v, want %+v", got, want)
	}
	if got, want := a.Add(b), (store.Resources{Cores: 11, MemoryMB: 140, GPUs: 3}); got != want {
		t.Errorf("Add = %+v, want %+v", got, want)
	}
	if got, want := b.Times(3), (store.Resources{Cores: 9, MemoryMB: 120, GPUs: 3}); got != want {
		t.Errorf("Times = %+v, want %+v", got, want)
	}
}

func TestWorkerCommitment_Held(t *testing.T) {
	c := store.WorkerCommitment{DeclaredCores: 3, UndeclaredTasks: 2, MemoryMB: 500, GPUs: 1}
	for machine, cores := range map[int]int{8: 19, 1: 5, 0: 5, -1: 5} {
		if got, want := c.Held(machine), (store.Resources{Cores: cores, MemoryMB: 500, GPUs: 1}); got != want {
			t.Errorf("Held(%d) = %+v, want %+v", machine, got, want)
		}
	}
}

func TestWorker_Resources(t *testing.T) {
	w := store.Worker{CPUCount: 8, RAMMb: 4096, GPUInfo: store.GPUInfo{Count: 2, VRAMMb: 9}}
	if got, want := w.Resources(), (store.Resources{Cores: 8, MemoryMB: 4096, GPUs: 2}); got != want {
		t.Errorf("Resources = %+v, want %+v", got, want)
	}
	if got, want := (store.Worker{}).Resources(), (store.Resources{Cores: 1}); got != want {
		t.Errorf("a worker reporting nothing = %+v, want %+v", got, want)
	}
}

func TestReadyStep_TaskCost(t *testing.T) {
	memory, gpu := "3000", "1"
	needy := &store.StepHostRequirements{Amounts: []store.StepAmountRequirement{
		{Name: store.AmountMemory, Min: &memory}, {Name: store.AmountGPU, Min: &gpu},
	}}
	tests := []struct {
		name            string
		required, cores int
		req             *store.StepHostRequirements
		want            store.Resources
	}{
		{"undeclared takes the whole machine", 0, 4, nil, store.Resources{Cores: 4}},
		{"undeclared on a machine reporting no cores", 0, 0, nil, store.Resources{Cores: 1}},
		{"declared", 2, 4, nil, store.Resources{Cores: 2}},
		{"negative clamps to one", -3, 4, nil, store.Resources{Cores: 1}},
		{"with memory and a GPU", 2, 4, needy, store.Resources{Cores: 2, MemoryMB: 3000, GPUs: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row := store.ReadyStep{RequiredCores: tc.required, Step: store.Step{HostRequirements: tc.req}}
			if got := row.TaskCost(tc.cores); got != tc.want {
				t.Errorf("TaskCost(%d) = %+v, want %+v", tc.cores, got, tc.want)
			}
		})
	}
}
