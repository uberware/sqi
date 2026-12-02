// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"syscall"
	"time"
)

// CPUTimeSupported reports whether [Tree.CPUTime] can read a tree's CPU time
// on this platform.
const CPUTimeSupported = true

// userHZ is the unit of the times in /proc/<pid>/stat: 100 ticks a second.
// The kernel ABI fixes it whatever CONFIG_HZ the kernel was built with.
const userHZ = 100

// CPUTime returns the user and system time used by every process in the task's
// process group, plus the time of the children each has waited for, so a
// short-lived child that has been reaped stays counted. A member that exits
// while the group is being read is skipped.
func (t *Tree) CPUTime() (time.Duration, error) {
	if t == nil || t.proc == nil || t.proc.Process == nil {
		return 0, errors.New("proctree: the tree has no process")
	}
	pids, err := listProcs()
	if err != nil {
		return 0, fmt.Errorf("list processes: %w", err)
	}
	ticks, err := groupTicks(t.proc.Process.Pid, pids, readStat)
	if err != nil {
		return 0, err
	}
	return time.Duration(ticks) * time.Second / userHZ, nil
}

// groupTicks sums the user, system and waited-for children's times, in clock
// ticks, of the processes among pids whose process group is leader, reading
// each one's stat fields with read.
//
// A process whose stat cannot be read for lack of permission is skipped, as
// one that has exited is. Under hidepid=1 or systemd's ProtectProc=noaccess,
// /proc denies a worker other accounts' processes, and none of those is a
// member: a task runs as the worker's account, or as another account only
// when the worker is root with CAP_SYS_PTRACE, from whom /proc hides nothing.
// Without that capability root is denied too, and a task isolated to another
// account cannot be read. The group then has no visible member, which is an
// error rather than a reading of zero, so the caller treats the sample as
// unknown instead of as a task using no CPU. The one member this misses on a
// host that hides processes is one that switches itself to another account:
// its time is not counted.
func groupTicks(leader int, pids []int, read func(pid int) ([]string, error)) (int64, error) {
	var ticks int64
	members := 0
	for _, pid := range pids {
		fields, err := read(pid)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, fs.ErrPermission) {
			continue // exited since the listing, or not readable by this worker
		}
		if err != nil {
			return 0, fmt.Errorf("process %d: %w", pid, err)
		}
		if len(fields) <= statCSTime {
			return 0, fmt.Errorf("process %d: malformed stat", pid)
		}
		if pgid, err := strconv.Atoi(fields[statPGRP]); err != nil || pgid != leader {
			continue
		}
		members++
		for _, i := range [...]int{statUTime, statSTime, statCUTime, statCSTime} {
			n, err := strconv.ParseInt(fields[i], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("process %d: malformed stat: %w", pid, err)
			}
			if n < 0 {
				return 0, fmt.Errorf("process %d: malformed stat: negative time %d", pid, n)
			}
			ticks += n
		}
	}
	if members == 0 {
		return 0, fmt.Errorf("process group %d: no process of the group was readable or visible in /proc", leader)
	}
	return ticks, nil
}
