// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import "errors"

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

// Proc is one process in a process listing ([Lister.List]).
type Proc struct {
	PID, PPID, PGID int
	// Start is the process's start time in an OS-specific unit. It tells a
	// process from a later one that reused its PID, and is only compared for
	// equality and order.
	Start uint64
}
