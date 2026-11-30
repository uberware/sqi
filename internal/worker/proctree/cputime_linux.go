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
	leader := t.proc.Process.Pid
	pids, err := listProcs()
	if err != nil {
		return 0, fmt.Errorf("list processes: %w", err)
	}
	var ticks uint64
	for _, pid := range pids {
		fields, err := readStat(pid)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // exited since the listing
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
		for _, i := range [...]int{statUTime, statSTime, statCUTime, statCSTime} {
			n, err := strconv.ParseUint(fields[i], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("process %d: malformed stat: %w", pid, err)
			}
			ticks += n
		}
	}
	return time.Duration(ticks) * time.Second / userHZ, nil
}
