// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
)

// Memory readers.
//
// What a reader returns is the memory processes allocated for themselves,
// not shared code or the file cache:
//
//   - Linux: RssAnon plus VmSwap from /proc/<pid>/status (anonymous memory,
//     resident or swapped out). The kernel keeps no peak of it.
//   - macOS: the physical footprint from proc_pid_rusage, which Activity
//     Monitor shows as a process's Memory, and the process's lifetime maximum
//     of it.
//   - Windows: committed private memory (PrivateUsage) of each process of a
//     tree's job object, and the job's own peak (PeakJobMemoryUsed), which the
//     kernel tracks for every process the job has held.

// ErrGone is the error a reader wraps for a process that no longer exists.
var ErrGone = errors.New("proctree: no such process")

// ErrPartial is the error a reader wraps when it left out a process it could
// not read; what it returns is the sum of the others.
var ErrPartial = errors.New("proctree: not every process could be read")

// sumCommit adds up commit over pids. A process that has exited ([ErrGone])
// counts for nothing; any other failure is reported with [ErrPartial] beside
// the sum of the rest.
func sumCommit(pids []uint32, commit func(uint32) (uint64, error)) (cur uint64, err error) {
	for _, pid := range pids {
		n, cerr := commit(pid)
		switch {
		case cerr == nil:
			cur += n
		case !errors.Is(cerr, ErrGone) && err == nil:
			err = fmt.Errorf("%w: process %d: %w", ErrPartial, pid, cerr)
		}
	}
	return cur, err
}

// Proc is one process in a process listing ([Lister.List]).
type Proc struct {
	PID, PPID, PGID int
	// Start is the process's start time in an OS-specific unit. It tells a
	// process from a later one that reused its PID, and is only compared for
	// equality and order.
	Start uint64
	// fresh is set on a record read in the listing that returned it.
	fresh bool
}
