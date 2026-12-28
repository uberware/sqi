// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"time"
)

// MemorySupported reports whether this platform can read a tree's memory.
const MemorySupported = true

// NewLister returns a lister that reads a process's /proc/<pid>/stat when it
// first appears, and every process's again each refreshAfter (see
// procCache), which spares a host with thousands of processes a file read per
// process on every sample.
func NewLister() *Lister {
	c := &procCache{listPIDs: listPIDs, readProc: readProc, now: time.Now}
	return &Lister{list: c.list, current: c.current, forget: c.forget}
}

func listPIDs() ([]int, error) {
	pids, err := listProcs()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return pids, nil
}

// readProc reads one process's record, its start time in clock ticks since
// boot. A process that has exited, or that this worker may not see, is
// [ErrGone].
func readProc(pid int) (Proc, error) {
	fields, err := readStat(pid)
	if err != nil {
		if goneOrHidden(err) {
			return Proc{}, fmt.Errorf("process %d: %w: %w", pid, ErrGone, err)
		}
		return Proc{}, fmt.Errorf("process %d: %w", pid, err)
	}
	p, err := parseProc(pid, fields)
	if err != nil {
		return Proc{}, fmt.Errorf("process %d: %w", pid, err)
	}
	return p, nil
}

func parseProc(pid int, fields []string) (Proc, error) {
	if len(fields) <= statStartTime {
		return Proc{}, errors.New("malformed stat")
	}
	ppid, err1 := strconv.Atoi(fields[statPPID])
	pgid, err2 := strconv.Atoi(fields[statPGRP])
	start, err3 := strconv.ParseUint(fields[statStartTime], 10, 64)
	if err := errors.Join(err1, err2, err3); err != nil {
		return Proc{}, fmt.Errorf("malformed stat: %w", err)
	}
	return Proc{PID: pid, PPID: ppid, PGID: pgid, Start: start}, nil
}

// ProcMemory returns process pid's anonymous memory, resident or swapped, in
// bytes. Linux keeps no lifetime peak of it, so lifetimePeak is 0. A process
// that has exited answers an error wrapping [ErrGone].
func ProcMemory(pid int) (cur, lifetimePeak uint64, err error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return 0, 0, fmt.Errorf("process %d: %w", pid, ErrGone)
		}
		return 0, 0, err
	}
	kb, err := parseStatusMemory(b)
	if err != nil {
		return 0, 0, fmt.Errorf("process %d: %w", pid, err)
	}
	return kb * 1024, 0, nil
}

// parseStatusMemory sums the RssAnon and VmSwap lines of a status file, in kB.
// A kernel thread or zombie has neither and reads 0.
func parseStatusMemory(status []byte) (uint64, error) {
	var kb uint64
	sc := bufio.NewScanner(bytes.NewReader(status))
	for sc.Scan() {
		line := sc.Bytes()
		var rest []byte
		switch {
		case bytes.HasPrefix(line, []byte("RssAnon:")):
			rest = line[len("RssAnon:"):]
		case bytes.HasPrefix(line, []byte("VmSwap:")):
			rest = line[len("VmSwap:"):]
		default:
			continue
		}
		f := bytes.Fields(rest)
		if len(f) != 2 || string(f[1]) != "kB" {
			return 0, fmt.Errorf("malformed status line %q", line)
		}
		n, err := strconv.ParseUint(string(f[0]), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("malformed status line %q: %w", line, err)
		}
		kb += n
	}
	return kb, sc.Err()
}

func goneOrHidden(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, fs.ErrPermission)
}
