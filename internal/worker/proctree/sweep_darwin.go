// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"slices"

	"golang.org/x/sys/unix"
)

// szomb is p_stat for a zombie (sys/proc.h SZOMB).
const szomb = 5

// unreadableHint is the sweep's advice when a process's environment cannot be
// read.
const unreadableHint = "macOS lets only root read another account's process arguments"

// listProcs returns every process ID from kern.proc.all.
func listProcs() ([]int, error) { return kinfoPIDs("kern.proc.all") }

// kinfoPIDs returns the IDs of the processes the kinfo_proc sysctl name
// (kern.proc.all, kern.proc.pgrp, …) lists for args.
func kinfoPIDs(name string, args ...int) ([]int, error) {
	procs, err := kinfoProcs(name, args...)
	if err != nil {
		return nil, err
	}
	pids := make([]int, len(procs))
	for i := range procs {
		pids[i] = int(procs[i].Proc.P_pid)
	}
	return pids, nil
}

// kinfoProcs returns the records, PID above 0, the kinfo_proc sysctl name
// lists for args.
func kinfoProcs(name string, args ...int) ([]unix.KinfoProc, error) {
	// The sysctl sizes its buffer, then reads; processes started in between
	// can overflow it (ENOMEM), so try once more.
	procs, err := unix.SysctlKinfoProcSlice(name, args...)
	if errors.Is(err, unix.ENOMEM) {
		procs, err = unix.SysctlKinfoProcSlice(name, args...)
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(procs, func(kp unix.KinfoProc) bool { return kp.Proc.P_pid <= 0 }), nil
}

// startMicros returns a process's start time in microseconds since the epoch.
func startMicros(kp *unix.KinfoProc) int64 {
	tv := kp.Proc.P_starttime
	return tv.Sec*1_000_000 + int64(tv.Usec)
}

// inspectProc reads a process's state and group from kern.proc.pid and its
// initial environment from kern.procargs2. A process whose arguments the
// worker may not read (EPERM, or the EINVAL macOS answers for another
// account's process) is reported unreadable rather than as an error.
func inspectProc(pid int) (procInfo, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return procInfo{}, err
	}
	info := procInfo{pgid: int(kp.Eproc.Pgid), zombie: kp.Proc.P_stat == szomb}
	if info.zombie {
		return info, nil
	}
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	switch {
	case errors.Is(err, unix.EPERM), errors.Is(err, unix.EINVAL):
		info.envUnreadable = true
		return info, nil
	case err != nil:
		return procInfo{}, err
	}
	env, err := parseProcArgs2(buf)
	if err != nil {
		return procInfo{}, err
	}
	info.token = envToken(env)
	// macOS 27 answers without an environment for Apple's own binaries. A
	// process the worker launched always had at least the token in it.
	info.envHidden = len(env) == 0
	return info, nil
}

// processStart returns a process's start time in microseconds since the epoch,
// from kern.proc.pid. The bool is false when there is no such process.
func processStart(pid int) (int64, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp.Proc.P_pid != int32(pid) { //nolint:gosec // G115: pid came from the kernel
		return 0, false
	}
	return startMicros(kp), true
}

// leaderStartTime is processStart, 0 when unknown: what a record stores.
func leaderStartTime(pid int) int64 {
	start, _ := processStart(pid)
	return start
}
