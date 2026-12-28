// SPDX-License-Identifier: AGPL-3.0-or-later

package capacity

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// needing returns it with a step needing memoryMB and gpus (0 for none).
func needing(it DemandItem, memoryMB, gpus int) DemandItem {
	r := &store.StepHostRequirements{}
	if memoryMB > 0 {
		r.Amounts = append(r.Amounts, store.StepAmountRequirement{Name: store.AmountMemory, Min: new(strconv.Itoa(memoryMB))})
	}
	if gpus > 0 {
		r.Amounts = append(r.Amounts, store.StepAmountRequirement{Name: store.AmountGPU, Min: new(strconv.Itoa(gpus))})
	}
	it.Demand.Step.HostRequirements = r
	return it
}

// having returns w reporting memoryMB and gpus.
func having(w store.Worker, memoryMB, gpus int) store.Worker {
	w.RAMMb, w.GPUInfo.Count = memoryMB, gpus
	return w
}

// profiled returns g with a profile of memoryMB and gpus.
func profiled(g store.CapacityGroup, memoryMB, gpus int) store.CapacityGroup {
	g.Profile.RAMMb, g.Profile.GPUCount = memoryMB, gpus
	return g
}

// TestEvaluate_AbsorbStopsAtMemoryAndGPUs pins that a worker with free cores
// absorbs only the work its free memory and GPUs hold, so the rest still asks
// for a machine.
func TestEvaluate_AbsorbStopsAtMemoryAndGPUs(t *testing.T) {
	cloud := profiled(sized("cloud", 1, 16, 0, 100, 100), 160, 16)
	holding := func(w store.Worker, r store.Resources) Member { return Member{Worker: w, Committed: r} }
	big := having(worker("w1", 16), 160, 2)
	for _, tc := range []struct {
		name   string
		other  Member
		demand []DemandItem
		want   brief
	}{
		{"memory all held", holding(big, store.Resources{Cores: 1, MemoryMB: 160}), []DemandItem{needing(item("a", "q1", 1, 4, ""), 10, 0)}, brief{4, 1, nil}},
		{"memory for one", holding(big, store.Resources{Cores: 1, MemoryMB: 145}), []DemandItem{needing(item("a", "q1", 1, 4, ""), 10, 0)}, brief{3, 1, nil}},
		{"gpus for two", idle(big, time.Hour), []DemandItem{needing(item("a", "q1", 1, 5, ""), 0, 1)}, brief{3, 1, nil}},
		{"memory overdrawn, none needed", holding(big, store.Resources{Cores: 1, MemoryMB: 200}), []DemandItem{item("a", "q1", 1, 4, "")}, brief{0, 0, nil}},
		{
			"memory spent once across items", idle(big, time.Hour),
			[]DemandItem{needing(item("a", "q1", 1, 1, ""), 120, 0), needing(item("b", "q1", 1, 1, ""), 120, 0)},
			brief{12, 1, nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertBriefs(t, Evaluate(snapshot([]store.CapacityGroup{cloud}, nil, []Member{tc.other}, tc.demand...)), tc.want)
		})
	}
}

// TestEvaluate_ChargesTheShareOfAMachine pins what one task counts for in a
// group's demand: its cores, or its share of the machine's memory or GPUs when
// that is larger, rounded up and at most one machine.
func TestEvaluate_ChargesTheShareOfAMachine(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cores, ready  int
		memoryMB, gpu int
		want          brief
	}{
		{"memory dominates: two to a machine", 4, 4, 64, 0, brief{4 * 32, 2, nil}},
		{"gpus dominate: four to a machine", 1, 4, 0, 1, brief{4 * 16, 1, nil}},
		{"cores dominate", 32, 4, 16, 1, brief{4 * 32, 2, nil}},
		{"a share rounds up", 1, 1, 1, 0, brief{1, 1, nil}},
		{"a third of the memory rounds up", 1, 3, 43, 0, brief{3 * 22, 2, nil}},
		{"undeclared cores stay one machine", 0, 2, 64, 1, brief{2 * 64, 2, nil}},
		{"more than the machine has is not its work", 1, 4, 129, 0, brief{0, 0, nil}},
		{"nothing stated", 4, 16, 0, 0, brief{64, 1, nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := profiled(sized("cloud", 1, 64, 0, 100, 100), 128, 4)
			assertBriefs(t, Evaluate(snapshot([]store.CapacityGroup{g}, nil, nil, needing(item("a", "q1", tc.cores, tc.ready, ""), tc.memoryMB, tc.gpu))), tc.want)
		})
	}
}

// TestEvaluate_NamedGroupSharesUseCapableMembers pins that a named group
// measures memory and GPU needs against the members that could be woken for the
// work, so machines without GPUs do not make the ones with them look smaller.
func TestEvaluate_NamedGroupSharesUseCapableMembers(t *testing.T) {
	var members []Member
	for i := range 8 {
		gpus := 0
		if i < 2 {
			gpus = 4
		}
		members = append(members, sleeper(having(worker(fmt.Sprintf("m%d", i), 16), 64, gpus), time.Hour))
	}
	groups := []store.CapacityGroup{named("onprem", 10, 0, 8, 8), profiled(sized("cloud", 1, 16, 0, 50, 50), 64, 4)}
	got := Evaluate(snapshot(groups, map[string][]Member{"onprem": members}, nil, needing(item("a", "q1", 1, 8, ""), 0, 1)))
	assertBriefs(t, got, brief{32, 2, nil}, brief{0, 0, nil})
	assertWake(t, got[0], "m0", "m1") // the two GPU machines
}

// TestEvaluate_NamedGroupWakesItsOneBigMachine pins that a task needing more
// cores than the group's average machine still wakes a machine that can hold it.
func TestEvaluate_NamedGroupWakesItsOneBigMachine(t *testing.T) {
	members := []Member{sleeper(worker("big", 64), time.Hour)}
	for i := range 3 {
		members = append(members, sleeper(worker(fmt.Sprintf("small%d", i), 4), time.Hour))
	}
	got := Evaluate(snapshot(
		[]store.CapacityGroup{named("lan", 10, 0, 4, 4)},
		map[string][]Member{"lan": members}, nil, item("a", "q1", 32, 1, ""),
	))
	assertWake(t, got[0], "big")
	if got[0].DesiredMachines != 1 {
		t.Errorf("desired = %d, want 1", got[0].DesiredMachines)
	}
}
