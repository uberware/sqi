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

// sampleDelta waits settle, reads tree's CPU time, waits window and reads it
// again, returning both readings.
func sampleDelta(t *testing.T, tree *Tree, settle, window time.Duration) (first, second time.Duration) {
	t.Helper()
	time.Sleep(settle)
	first = cpuTime(t, tree)
	time.Sleep(window)
	return first, cpuTime(t, tree)
}
