// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

// Following processes that leave a tree's job object.
//
// Windows starts a packaged app, such as the Microsoft Store's Python, outside
// its parent's job, even when the job allows no breakaway. So a [Tree] also
// follows parent process IDs: it holds a handle to each of its processes,
// which keeps that process's ID from being given to another, and a listed
// process whose parent is one of them, and which is no older than that parent,
// is the tree's too.
//
// A process is found by a look taken while its parent is held: every
// [Tree.JobMemory] and [Tree.CPUTime] looks, as do [Tree.Kill], [Tree.Notify]
// and, once the job is empty, [Tree.Alive]. One whose parent started and exited
// between two looks is missed. If the worker itself exits, followed processes
// keep running: the job's kill-on-close does not reach them. A process's age is
// its wall-clock creation time, so a clock set far back could make an unrelated
// process look younger than the held process that has its parent's ID.

package proctree

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// killRounds bounds how often Kill looks for processes started while it
	// was killing the ones it knew.
	killRounds = 5
	// killWait is how long a round waits for what it killed to exit.
	killWait = time.Second
)

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// held is a process of a tree, held open.
type held struct {
	h       windows.Handle
	created int64
	// outside records that the process was not in the job when it was first
	// held, so the job's accounting does not include it.
	outside bool
}

// cpuTime returns the user and kernel time the process has used, which stays
// readable after it exits, and 0 if it cannot be read.
func (p held) cpuTime() time.Duration {
	_, cpu, _ := processTimes(p.h) //nolint:errcheck // an unreadable time is 0
	return cpu
}

// processTimes returns when the process open as h was created, in nanoseconds,
// and the user and kernel time it has used.
func processTimes(h windows.Handle) (created int64, cpu time.Duration, err error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, 0, err
	}
	// Kernel and user are spans, which Filetime.Nanoseconds does not read.
	ticks := func(f windows.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
	return creation.Nanoseconds(), time.Duration(ticks(kernel)+ticks(user)) * jobTimeUnit, nil
}

// running reports whether the process has not exited.
func (p held) running() bool {
	s, _ := windows.WaitForSingleObject(p.h, 0) //nolint:errcheck // a failed wait reads as running
	return s != windows.WAIT_OBJECT_0
}

// openHeld opens process pid, without the right to kill it if that is refused.
func openHeld(pid uint32) (held, error) {
	const look = windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.SYNCHRONIZE
	h, err := windows.OpenProcess(look|windows.PROCESS_TERMINATE, false, pid)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = windows.OpenProcess(look, false, pid)
	}
	if err != nil {
		return held{}, err
	}
	return newHeld(h)
}

// newHeld takes ownership of h, closing it on an error.
func newHeld(h windows.Handle) (held, error) {
	created, _, err := processTimes(h)
	if err != nil {
		windows.CloseHandle(h) //nolint:errcheck // already returning a more useful error
		return held{}, err
	}
	return held{h: h, created: created}, nil
}

func inJob(h, job windows.Handle) bool {
	var in int32
	r, _, _ := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&in))) //nolint:errcheck // a failed call reads as not in the job
	return r != 0 && in != 0
}

// followLocked takes a look: it holds every process of the job and every
// process started by one it holds, and lets go of those that have exited. It
// returns the job's process IDs, which are nil only if the job cannot be read.
func (t *Tree) followLocked() (jobbed []uint32, err error) {
	jobbed, err = jobPIDs(t.job)
	if err != nil {
		return nil, err
	}
	for _, pid := range jobbed {
		if _, ok := t.procs[pid]; ok {
			continue
		}
		p, err := openHeld(pid)
		if err != nil {
			continue // exited, or not ours to open
		}
		if !inJob(p.h, t.job) {
			windows.CloseHandle(p.h) //nolint:errcheck // the ID was reused since the job was listed
			continue
		}
		t.procs[pid] = p
	}
	// Those already exited are let go only after the listing below, which
	// holds everything they ever started.
	var exited []uint32
	for pid, p := range t.procs {
		if !p.running() {
			exited = append(exited, pid)
		}
	}
	if len(t.procs) == 0 {
		return jobbed, nil
	}
	table, err := parentTable()
	if err != nil {
		return jobbed, err
	}
	t.adoptLocked(table)
	for _, pid := range exited {
		p := t.procs[pid]
		if p.outside {
			t.exitedCPU += p.cpuTime()
		}
		windows.CloseHandle(p.h) //nolint:errcheck // best-effort close of a handle we are done with
		delete(t.procs, pid)
	}
	return jobbed, nil
}

// adoptLocked holds every process of table started by one already held, and
// by those in turn.
func (t *Tree) adoptLocked(table map[uint32]uint32) {
	for more := true; more; {
		more = false
		for pid, ppid := range table {
			parent, ok := t.procs[ppid]
			if _, known := t.procs[pid]; known || !ok {
				continue
			}
			p, err := openHeld(pid)
			if err != nil {
				continue // exited, or not ours to open
			}
			// The ID may have passed to another process since the listing, and
			// a parent ID may have been the held one's before it was.
			if parentOf(p.h) != ppid || p.created < parent.created {
				windows.CloseHandle(p.h) //nolint:errcheck // not part of the tree
				continue
			}
			p.outside = !inJob(p.h, t.job)
			t.procs[pid] = p
			more = true
		}
	}
}

// parentOf returns the ID of the process that started the one open as h, and 0
// if it cannot be read.
func parentOf(h windows.Handle) uint32 {
	var info windows.PROCESS_BASIC_INFORMATION
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation,
		unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return 0
	}
	return uint32(info.InheritedFromUniqueProcessId) //nolint:gosec // G115: PIDs fit in a DWORD
}

// parentTable lists every process's parent process ID.
func parentTable() (map[uint32]uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	defer windows.CloseHandle(snap) //nolint:errcheck // best-effort close of a handle we are done with
	table := map[uint32]uint32{}
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		table[entry.ProcessID] = entry.ParentProcessID
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return table, nil
}

// runningLocked returns the held processes that have not exited, by ID: all of
// them, or only those outside the job.
func (t *Tree) runningLocked(outsideOnly bool) map[uint32]held {
	running := map[uint32]held{}
	for pid, p := range t.procs {
		if (p.outside || !outsideOnly) && p.running() {
			running[pid] = p
		}
	}
	return running
}

// killFollowedLocked kills every process the tree holds that is still running,
// looking again after each round for any started meanwhile. With jobKilled the
// job's own processes are left to the job: Windows is ending them, and waiting
// for them would hold up every other reader of the tree.
func (t *Tree) killFollowedLocked(jobKilled bool) error {
	for range killRounds {
		t.followLocked() //nolint:errcheck // what is already held is still killed
		running := t.runningLocked(jobKilled)
		if len(running) == 0 {
			return nil
		}
		for _, p := range running {
			// Fails for one that is exiting already; the wait below tells.
			windows.TerminateProcess(p.h, 1) //nolint:errcheck // checked by waiting
		}
		deadline := time.Now().Add(killWait)
		for _, p := range running {
			ms := max(time.Until(deadline).Milliseconds(), 0)
			windows.WaitForSingleObject(p.h, uint32(ms)) //nolint:errcheck,gosec // checked by the next look; G115: at most killWait
		}
	}
	if n := len(t.runningLocked(jobKilled)); n > 0 {
		return fmt.Errorf("%d processes of the tree were still running after being killed", n)
	}
	return nil
}

// closeHeldLocked lets go of every held process.
func (t *Tree) closeHeldLocked() {
	for _, p := range t.procs {
		windows.CloseHandle(p.h) //nolint:errcheck // best-effort close of a handle we are done with
	}
	t.procs = nil
}

// outsideCPUTimeLocked returns the CPU time used by the processes followed out
// of the job, those let go since they exited included.
func (t *Tree) outsideCPUTimeLocked() time.Duration {
	total := t.exitedCPU
	for _, p := range t.procs {
		if p.outside {
			total += p.cpuTime()
		}
	}
	return total
}
