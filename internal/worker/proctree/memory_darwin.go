// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
	"syscall"
)

// MemorySupported reports whether this platform can read a tree's memory.
const MemorySupported = true

// NewLister returns a lister that reads every process, with its parent,
// group and start time (microseconds since the epoch), from one kern.proc.all
// sysctl.
func NewLister() *Lister { return &Lister{list: listKinfo} }

func listKinfo() ([]Proc, error) {
	procs, err := kinfoProcs("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	out := make([]Proc, 0, len(procs))
	for i := range procs {
		kp := &procs[i]
		out = append(out, Proc{
			PID:   int(kp.Proc.P_pid),
			PPID:  int(kp.Eproc.Ppid),
			PGID:  int(kp.Eproc.Pgid),
			Start: uint64(startMicros(kp)), //nolint:gosec // G115: the kernel's start time is after the epoch
		})
	}
	return out, nil
}

// ProcMemory returns process pid's physical footprint and its lifetime maximum,
// in bytes. A process that has exited answers an error wrapping [ErrGone];
// another account's process answers EPERM unless the worker is root.
func ProcMemory(pid int) (cur, lifetimePeak uint64, err error) {
	ri, err := procPidRusageV4(pid)
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return 0, 0, fmt.Errorf("process %d: %w", pid, ErrGone)
		}
		return 0, 0, fmt.Errorf("process %d: %w", pid, err)
	}
	return ri.PhysFootprint, ri.LifetimeMaxPhysFootprint, nil
}
