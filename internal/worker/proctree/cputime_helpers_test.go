// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin || windows

package proctree

import (
	"testing"
	"time"
)

// cpuTime reads tree's CPU time, failing the test on an error.
func cpuTime(t *testing.T, tree *Tree) time.Duration {
	t.Helper()
	d, err := tree.CPUTime()
	if err != nil {
		t.Fatalf("CPUTime: %v", err)
	}
	return d
}

// checkCPUTimeUnits pins the unit conversion behind tree's CPU time. It lets
// tree, one busy process, use about a second, kills it, and compares the last
// reading with the CPU time the operating system reports for the exited
// process through another interface. How much of a core the process got does
// not matter, so a loaded machine cannot fail it, though one that gave the
// process less than the slack in 30 s would check nothing.
func checkCPUTimeUnits(t *testing.T, tree *Tree) {
	t.Helper()
	const slack = 250 * time.Millisecond // accounting granularity and a shell's helper threads
	deadline := time.Now().Add(30 * time.Second)
	read := time.Now()
	got := cpuTime(t, tree)
	for got < time.Second && read.Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		read = time.Now()
		got = cpuTime(t, tree)
	}
	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	tree.proc.Wait() //nolint:errcheck // the exit status is the kill
	after := time.Since(read)
	state := tree.proc.ProcessState
	if state == nil {
		t.Fatal("the killed process was not reaped")
	}
	used := state.UserTime() + state.SystemTime()
	t.Logf("read %v; the process had used %v when it exited, at most %v later", got, used, after)
	if got > used+slack || got < used-after-slack {
		t.Fatalf("CPUTime = %v, but the process had used %v when it exited, at most %v later", got, used, after)
	}
}

// sampleDelta waits settle, reads tree's CPU time, waits window and reads it
// again, returning both readings.
func sampleDelta(t *testing.T, tree *Tree, settle, window time.Duration) (first, second time.Duration) {
	t.Helper()
	time.Sleep(settle)
	first = cpuTime(t, tree)
	time.Sleep(window)
	return first, cpuTime(t, tree)
}
