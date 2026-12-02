// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// CPUTimeSupported reports whether [Tree.CPUTime] can read a tree's CPU time
// on this platform.
const CPUTimeSupported = true

// CPUTime returns the user and system time used by every process in the task's
// process group, plus the time of the children each has waited for, so a
// short-lived child that has been reaped stays counted. A member that exits
// while the group is being read is skipped.
func (t *Tree) CPUTime() (time.Duration, error) {
	if t == nil || t.proc == nil || t.proc.Process == nil {
		return 0, errors.New("proctree: the tree has no process")
	}
	freq, err := tbFrequency()
	if err != nil {
		return 0, err
	}
	leader := t.proc.Process.Pid
	pids, err := listGroup(leader)
	if err != nil {
		return 0, fmt.Errorf("list process group %d: %w", leader, err)
	}
	ticks, err := groupRusage(leader, pids, procPidRusage)
	if err != nil {
		return 0, err
	}
	return ticksToDuration(ticks, freq), nil
}

// listGroup returns the IDs of the processes in process group pgid, from
// kern.proc.pgrp.
func listGroup(pgid int) ([]int, error) {
	// As in listProcs: a process started between the sysctl's sizing and its
	// read can overflow the buffer (ENOMEM), so try once more.
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if errors.Is(err, unix.ENOMEM) {
		procs, err = unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	}
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(procs))
	for i := range procs {
		if pid := int(procs[i].Proc.P_pid); pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// groupRusage sums read's Mach ticks over the members of process group
// leader listed in pids.
//
// A member that has exited since the listing (ESRCH) is skipped, and so is one
// the worker may not read (EPERM): as on Linux, that is a member that switched
// itself to another account, and its time is not counted. A task isolated to
// another account is read by a root worker, from whom macOS hides nothing. A
// group with no readable member is an error rather than a reading of zero, so
// the caller treats the sample as unknown instead of as a task using no CPU.
func groupRusage(leader int, pids []int, read func(pid int) (uint64, error)) (uint64, error) {
	var ticks uint64
	members := 0
	for _, pid := range pids {
		n, err := read(pid)
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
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

// ticksToDuration converts Mach ticks at freq ticks a second to a Duration,
// through a 128-bit product so a long-lived tree's count cannot overflow,
// saturating at the largest Duration. A zero freq yields 0.
func ticksToDuration(ticks, freq uint64) time.Duration {
	if freq == 0 {
		return 0
	}
	hi, lo := bits.Mul64(ticks, uint64(time.Second))
	if hi >= freq {
		return math.MaxInt64 // the quotient does not fit in 64 bits
	}
	ns, _ := bits.Div64(hi, lo, freq)
	if ns > math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(ns)
}
