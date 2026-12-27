// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package proctree

import (
	"errors"
	"time"
)

// CPUTimeSupported reports whether [Tree.CPUTime] can read a tree's CPU time
// on this platform.
const CPUTimeSupported = true

var errNoJob = errors.New("proctree: the tree has no job object")

// jobTimeUnit is the unit of the job object's accounting times: 100 ns.
const jobTimeUnit = 100 * time.Nanosecond

// CPUTime returns the user and kernel time used by every process the task's
// job object has held, including those that have exited, plus that of the
// processes followed out of the job (follow_windows.go). It fails once the
// job handle is closed, and a call that races Release either completes
// first or fails.
func (t *Tree) CPUTime() (time.Duration, error) {
	if t == nil {
		return 0, errNoJob
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return 0, errNoJob
	}
	info, err := queryJobAccounting(t.job)
	if err != nil {
		return 0, err
	}
	t.followLocked() //nolint:errcheck // what is already held is still counted
	job := time.Duration(info.TotalUserTime+info.TotalKernelTime) * jobTimeUnit
	return job + t.outsideCPUTimeLocked(), nil
}
