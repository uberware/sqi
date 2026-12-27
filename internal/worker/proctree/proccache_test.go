// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// countingTable is a process table that counts each process's record reads.
type countingTable struct {
	pids  []int
	procs map[int]Proc
	reads map[int]int
	now   time.Time
}

func newCountingTable(pids ...int) *countingTable {
	c := &countingTable{procs: map[int]Proc{}, reads: map[int]int{}, now: time.Unix(1000, 0)}
	for _, pid := range pids {
		c.set(Proc{PID: pid, PPID: 1, PGID: pid, Start: uint64(pid)})
	}
	return c
}

func (c *countingTable) set(p Proc) {
	if !slices.Contains(c.pids, p.PID) {
		c.pids = append(c.pids, p.PID)
	}
	c.procs[p.PID] = p
}

func (c *countingTable) remove(pid int) {
	c.pids = slices.DeleteFunc(c.pids, func(p int) bool { return p == pid })
	delete(c.procs, pid)
}

func (c *countingTable) cache() *procCache {
	return &procCache{
		listPIDs: func() ([]int, error) { return slices.Clone(c.pids), nil },
		readProc: func(pid int) (Proc, error) {
			c.reads[pid]++
			p, ok := c.procs[pid]
			if !ok {
				return Proc{}, fmt.Errorf("process %d: %w", pid, ErrGone)
			}
			return p, nil
		},
		now: func() time.Time { return c.now },
	}
}

func pidsOf(procs []Proc) []int {
	out := make([]int, 0, len(procs))
	for _, p := range procs {
		out = append(out, p.PID)
	}
	slices.Sort(out)
	return out
}

func mustList(t *testing.T, c *procCache) []Proc {
	t.Helper()
	procs, err := c.list()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return procs
}

func TestProcCache_ReadsEachProcessOnceBetweenRefreshes(t *testing.T) {
	table := newCountingTable(10, 11)
	c := table.cache()
	for range 20 {
		mustList(t, c)
		table.now = table.now.Add(refreshAfter / 20)
	}
	if table.reads[10] != 1 || table.reads[11] != 1 {
		t.Errorf("reads = %v, want one each", table.reads)
	}
}

func TestProcCache_RefreshRereadsEveryProcess(t *testing.T) {
	table := newCountingTable(10)
	c := table.cache()
	mustList(t, c)
	// A process that called setsid since it was read is seen as it is now.
	table.set(Proc{PID: 10, PPID: 1, PGID: 99, Start: 10})
	table.now = table.now.Add(refreshAfter)
	got := mustList(t, c)
	if table.reads[10] != 2 || got[0].PGID != 99 {
		t.Errorf("reads = %d, PGID = %d after a refresh, want 2 and 99", table.reads[10], got[0].PGID)
	}
}

func TestProcCache_NewProcessesReadAndExitedDropped(t *testing.T) {
	table := newCountingTable(10, 11)
	c := table.cache()
	mustList(t, c)
	table.remove(11)
	table.set(Proc{PID: 12, PPID: 10, PGID: 10, Start: 12})
	if got := pidsOf(mustList(t, c)); !slices.Equal(got, []int{10, 12}) {
		t.Errorf("pids = %v, want [10 12]", got)
	}
	if table.reads[12] != 1 {
		t.Errorf("new process read %d times, want 1", table.reads[12])
	}
	// A PID that comes back after it was gone is read again: it is a new
	// process.
	table.set(Proc{PID: 11, PPID: 1, PGID: 11, Start: 50})
	got := mustList(t, c)
	if i := slices.IndexFunc(got, func(p Proc) bool { return p.PID == 11 }); i < 0 || got[i].Start != 50 {
		t.Errorf("returning pid 11 = %+v, want start 50", got)
	}
}

func TestProcCache_ProcessGoneBeforeItsReadIsSkipped(t *testing.T) {
	table := newCountingTable(10)
	table.pids = append(table.pids, 13) // listed, then gone before its record was read
	if got := pidsOf(mustList(t, table.cache())); !slices.Equal(got, []int{10}) {
		t.Errorf("pids = %v, want [10]", got)
	}
}

func TestProcCache_CurrentForgetsAReusedPID(t *testing.T) {
	start := uint64(1)
	c := &procCache{
		listPIDs: func() ([]int, error) { return []int{7}, nil },
		readProc: func(pid int) (Proc, error) { return Proc{PID: pid, Start: start}, nil },
		now:      func() time.Time { return time.Unix(100, 0) },
	}
	if _, err := c.list(); err != nil {
		t.Fatal(err)
	}
	// A record read in the listing needs no second read; a cached one does.
	first, err := c.list()
	if err != nil {
		t.Fatal(err)
	}
	if !c.current(first[0]) {
		t.Error("current = false for the process that was listed")
	}
	start = 2
	if c.current(first[0]) {
		t.Error("current = true after the PID was reused")
	}
	again, err := c.list()
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Start != 2 {
		t.Errorf("start = %d after the reuse was seen, want 2", again[0].Start)
	}
}

func TestProcCache_CurrentKeepsAProcessItCannotReread(t *testing.T) {
	var readErr error
	c := &procCache{
		listPIDs: func() ([]int, error) { return []int{7}, nil },
		readProc: func(pid int) (Proc, error) { return Proc{PID: pid, Start: 1}, readErr },
		now:      func() time.Time { return time.Unix(100, 0) },
	}
	if _, err := c.list(); err != nil {
		t.Fatal(err)
	}
	cached, err := c.list()
	if err != nil {
		t.Fatal(err)
	}
	// An exit is not a reuse: the process's children are still its own. Nor is
	// a failed read.
	for _, readErr = range []error{ErrGone, errors.New("too many open files")} {
		if !c.current(cached[0]) {
			t.Errorf("current = false after %v", readErr)
		}
	}
}

func TestProcCache_ForgetReadsAReusedPIDAgain(t *testing.T) {
	table := newCountingTable(10)
	c := table.cache()
	mustList(t, c)
	table.set(Proc{PID: 10, PPID: 2, PGID: 10, Start: 77})
	c.forget(10)
	if got := mustList(t, c); got[0].Start != 77 {
		t.Errorf("start = %d after forget, want the new process's 77", got[0].Start)
	}
}
