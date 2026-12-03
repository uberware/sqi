// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"time"
)

// CPUTimeSupported reports whether [Tree.CPUTime] can read a tree's CPU time
// on this platform.
const CPUTimeSupported = true

// CPUTime returns the user and system time used by every process in the task's
// process group, plus the time of the children each has waited for, so a
// short-lived child that has been reaped stays counted until the process that
// reaped it calls exec, which resets its children's time: the total can fall,
// which the stall watcher counts as activity. A member that exits while the
// group is being read is skipped.
func (t *Tree) CPUTime() (time.Duration, error) {
	if t == nil || t.proc == nil || t.proc.Process == nil {
		return 0, errors.New("proctree: the tree has no process")
	}
	freq, err := tbFrequency()
	if err != nil {
		return 0, err
	}
	leader := t.proc.Process.Pid
	pids, err := kinfoPIDs("kern.proc.pgrp", leader)
	if err != nil {
		return 0, fmt.Errorf("list process group %d: %w", leader, err)
	}
	ticks, err := groupRusage(leader, pids, procPidRusage)
	if err != nil {
		return 0, err
	}
	return ticksToDuration(ticks, freq), nil
}

// groupRusage sums read's Mach ticks over the members of process group
// leader listed in pids.
//
// A member that has exited since the listing (ESRCH) is skipped, and so is one
// the worker may not read (EPERM): as on Linux, that is a member that switched
// itself to another account, and its time is not counted. (EPERM matches
// fs.ErrPermission, as Linux's EACCES does.) A task isolated to
// another account is read by a root worker, from whom macOS hides nothing. A
// group with no readable member is an error rather than a reading of zero, so
// the caller treats the sample as unknown instead of as a task using no CPU.
func groupRusage(leader int, pids []int, read func(pid int) (uint64, error)) (uint64, error) {
	var ticks uint64
	members := 0
	for _, pid := range pids {
		n, err := read(pid)
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, fs.ErrPermission) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("process %d: %w", pid, err)
		}
		members++
		ticks += n
	}
	if members == 0 {
		return 0, fmt.Errorf("process group %d: no process of the group was readable", leader)
	}
	return ticks, nil
}

// ticksToDuration converts Mach ticks at freq ticks a second (non-zero) to a
// Duration, whole seconds and remainder apart so the product cannot overflow.
func ticksToDuration(ticks, freq uint64) time.Duration {
	whole, rem := ticks/freq, ticks%freq
	return time.Duration(whole)*time.Second + time.Duration(rem*uint64(time.Second)/freq) //nolint:gosec // G115: rem < freq ≤ 1e9 (Intel; 2.4e7 on Apple silicon), so the product fits
}
