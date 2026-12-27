// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package proctree

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

// MemorySupported reports whether this platform can read a tree's memory.
const MemorySupported = true

var procK32GetProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// processMemoryCounters is PROCESS_MEMORY_COUNTERS, which golang.org/x/sys/windows
// does not define. PagefileUsage is the process's commit charge.
type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

// JobMemory returns the committed private memory of the tree's processes now,
// summed (those in its job object and those followed out of it,
// follow_windows.go), and the job's peak of it, which the kernel tracks for
// every process the job has held. A process that exits while the tree is read
// is left out of cur. A process the worker may not read is left out too, and
// reported as [ErrPartial] beside the values, as is a failure to list the
// processes outside the job. It fails once the job handle is closed.
func (t *Tree) JobMemory() (cur, peak uint64, err error) {
	if t == nil {
		return 0, 0, errNoJob
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return 0, 0, errNoJob
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(t.job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil); err != nil {
		return 0, 0, fmt.Errorf("query job object limits: %w", err)
	}
	pids, followErr := t.followLocked()
	if pids == nil && followErr != nil {
		return 0, 0, followErr
	}
	pids = slices.AppendSeq(pids, maps.Keys(t.runningLocked(true)))
	cur, err = sumCommit(pids, processCommit)
	if err == nil && followErr != nil {
		err = fmt.Errorf("%w: %w", ErrPartial, followErr)
	}
	return cur, uint64(limits.PeakJobMemoryUsed), err
}

// jobPIDs lists the processes in job, growing the buffer until they fit.
func jobPIDs(job windows.Handle) ([]uint32, error) {
	for n := 64; ; n *= 4 {
		// JOBOBJECT_BASIC_PROCESS_ID_LIST: two DWORD counts, then ULONG_PTR ids.
		buf := make([]uintptr, 1+n)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf)*int(unsafe.Sizeof(buf[0]))), nil) //nolint:gosec // G115: the buffer is small
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list job object processes: %w", err)
		}
		inList := *(*uint32)(unsafe.Add(unsafe.Pointer(&buf[0]), 4))
		pids := make([]uint32, 0, inList)
		for _, id := range buf[1 : 1+int(inList)] {
			pids = append(pids, uint32(id)) //nolint:gosec // G115: PIDs fit in a DWORD
		}
		return pids, nil
	}
}

// processCommit returns process pid's commit charge. One that has exited
// answers an error wrapping [ErrGone].
func processCommit(pid uint32) (uint64, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return 0, ErrGone
	}
	if err != nil {
		return 0, fmt.Errorf("open: %w", err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort close of a handle we are done with
	var pmc processMemoryCounters
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	r, _, callErr := procK32GetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB))
	if r == 0 {
		return 0, fmt.Errorf("get process memory info: %w", callErr)
	}
	return uint64(pmc.PagefileUsage), nil
}

// Retain keeps the job handle open through [Tree.Release], so the tree's
// memory can still be read after its first process exits; [Tree.Close] closes
// it. Release still clears kill-on-close, so nothing is killed when the worker
// closes the handle or exits.
func (t *Tree) Retain() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.retained = true
	t.mu.Unlock()
}

// Close closes a retained tree's job handle. On a tree not yet released it
// only undoes [Tree.Retain], so [Tree.Release] still clears kill-on-close
// before it closes the handle and the tree's processes keep running. It is
// idempotent and does nothing for a tree that was not retained or is already
// closed.
func (t *Tree) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return nil
	}
	if !t.released {
		t.retained = false
		return nil
	}
	return t.closeLocked()
}
