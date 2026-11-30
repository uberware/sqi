// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package proctree

import (
	"errors"
	"time"
)

// jobTimeUnit is the unit of the job object's accounting times: 100 ns.
const jobTimeUnit = 100 * time.Nanosecond

// CPUTime returns the user and kernel time used by every process the task's
// job object has held, including those that have exited. It fails once the
// tree has been released.
func (t *Tree) CPUTime() (time.Duration, error) {
	if t == nil || t.job == 0 {
		return 0, errors.New("proctree: the tree has no job object")
	}
	info, err := queryJobAccounting(t.job)
	if err != nil {
		return 0, err
	}
	return time.Duration(info.TotalUserTime+info.TotalKernelTime) * jobTimeUnit, nil
}
