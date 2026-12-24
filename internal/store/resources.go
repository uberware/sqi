// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"math"
	"strconv"
	"strings"
)

// The OpenJD amount capabilities a worker reports a value for, in lower case.
// Capability names compare case-insensitively.
const (
	// AmountVCPU is the number of CPU cores.
	AmountVCPU = "amount.worker.vcpu"
	// AmountMemory is system memory in MiB.
	AmountMemory = "amount.worker.memory"
	// AmountGPU is the number of GPUs.
	AmountGPU = "amount.worker.gpu"
	// AmountGPUMemory is the memory of each GPU in MiB, the lowest when they
	// differ. It selects workers and is not reserved.
	AmountGPUMemory = "amount.worker.gpu.memory"
	// AmountScratch is the disk installed for scratch use, in GiB. It selects
	// workers and is not reserved.
	AmountScratch = "amount.worker.disk.scratch"
)

// Reserves returns the memory and GPUs one task of a step with these
// requirements holds on its worker while assigned or running: the min of
// [AmountMemory] and of [AmountGPU], rounded up, and 0 where the step states
// none. A nil receiver reserves nothing. Cores is 0: a task's core reservation is
// its own ([ReadyStep.TaskCost], [WorkerCommitment.Held]).
//
// Of two entries for one amount the larger counts. A min that is not a positive
// finite number reserves nothing. A huge one, which no worker matches, is clamped
// so that sums over a worker's tasks cannot overflow.
func (r *StepHostRequirements) Reserves() Resources {
	var held Resources
	if r == nil {
		return held
	}
	for _, a := range r.Amounts {
		switch {
		case strings.EqualFold(a.Name, AmountMemory):
			held.MemoryMB = max(held.MemoryMB, reservedAmount(a.Min))
		case strings.EqualFold(a.Name, AmountGPU):
			held.GPUs = max(held.GPUs, reservedAmount(a.Min))
		}
	}
	return held
}

// reservedAmount is the whole number of units a minimum reserves.
func reservedAmount(minimum *string) int {
	if minimum == nil {
		return 0
	}
	f, err := strconv.ParseFloat(*minimum, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	return int(min(math.Ceil(f), math.MaxInt32))
}

// TaskCost returns what one of r's tasks holds, while assigned or running, of a
// machine with the given number of cores: the cores it declared, or all of the
// machine's when it declared none, and what its step reserves. It costs at least
// one core, so a machine reporting none still runs one task at a time.
func (r ReadyStep) TaskCost(machineCores int) Resources {
	cost := r.Step.HostRequirements.Reserves()
	cost.Cores = r.RequiredCores
	if cost.Cores == 0 {
		cost.Cores = machineCores
	}
	cost.Cores = max(cost.Cores, 1)
	return cost
}

// Resources is an amount of what a worker's tasks share: CPU cores, memory and
// GPUs. An amount left free is negative when a worker's tasks hold more than it
// reports.
type Resources struct {
	Cores    int
	MemoryMB int
	GPUs     int
}

// Resources returns what w's tasks share between them: everything it reports. A
// worker reporting no cores counts as having one, so it can still run one task;
// one reporting no memory or GPUs has none to give.
func (w Worker) Resources() Resources {
	return Resources{Cores: max(w.CPUCount, 1), MemoryMB: w.RAMMb, GPUs: w.GPUInfo.Count}
}

// Add returns r and o together.
func (r Resources) Add(o Resources) Resources {
	return Resources{Cores: r.Cores + o.Cores, MemoryMB: r.MemoryMB + o.MemoryMB, GPUs: r.GPUs + o.GPUs}
}

// Sub returns r less o.
func (r Resources) Sub(o Resources) Resources {
	return Resources{Cores: r.Cores - o.Cores, MemoryMB: r.MemoryMB - o.MemoryMB, GPUs: r.GPUs - o.GPUs}
}

// Times returns n times r.
func (r Resources) Times(n int) Resources {
	return Resources{Cores: r.Cores * n, MemoryMB: r.MemoryMB * n, GPUs: r.GPUs * n}
}

// Fits returns how many tasks needing need each fit in r together. A part of
// need that is 0 sets no limit, however little of it r has.
func (r Resources) Fits(need Resources) int {
	n := math.MaxInt
	for _, part := range [...]struct{ free, need int }{
		{r.Cores, need.Cores}, {r.MemoryMB, need.MemoryMB}, {r.GPUs, need.GPUs},
	} {
		if part.need > 0 {
			n = min(n, max(part.free, 0)/part.need)
		}
	}
	return n
}
