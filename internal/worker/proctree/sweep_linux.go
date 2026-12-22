// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// unreadableHint is the sweep's advice when a process's environment cannot be
// read.
const unreadableHint = "a worker running tasks as other accounts needs CAP_SYS_PTRACE to read their environment"

// listProcs returns the numeric entries of /proc.
func listProcs() ([]int, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(ents))
	for _, e := range ents {
		if pid, err := strconv.Atoi(e.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// Indexes into readStat's fields, which start at the state (field 3 of
// proc(5)'s stat).
const (
	statState     = 0
	statPPID      = 1
	statPGRP      = 2
	statUTime     = 11
	statSTime     = 12
	statCUTime    = 13
	statCSTime    = 14
	statStartTime = 19
)

// readStat returns the fields of /proc/<pid>/stat after the command, which is
// in parentheses and may itself hold spaces and parentheses: state, ppid,
// pgrp, and so on. Index them with the stat constants.
func readStat(pid int) ([]string, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil, err
	}
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return nil, errors.New("malformed stat")
	}
	return strings.Fields(string(stat[i+1:])), nil
}

// inspectProc reads a process's state and group from /proc/<pid>/stat and its
// initial environment from /proc/<pid>/environ. Another account's environment
// needs CAP_SYS_PTRACE even for root; without it the process is reported
// unreadable rather than as an error.
func inspectProc(pid int) (procInfo, error) {
	fields, err := readStat(pid)
	if err != nil {
		return procInfo{}, err
	}
	if len(fields) <= statPGRP {
		return procInfo{}, errors.New("malformed stat")
	}
	pgid, err := strconv.Atoi(fields[statPGRP])
	if err != nil {
		return procInfo{}, fmt.Errorf("malformed stat: %w", err)
	}
	info := procInfo{pgid: pgid, zombie: fields[statState] == "Z"}
	if info.zombie {
		return info, nil
	}
	env, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	switch {
	case errors.Is(err, os.ErrPermission):
		info.envUnreadable = true
		return info, nil
	case err != nil:
		return procInfo{}, err
	}
	info.token = envToken(strings.Split(string(env), "\x00"))
	return info, nil
}

// processStart reports nothing here: Linux exposes every environment the
// worker may read, so no process is ever identified by its group.
func processStart(int) (int64, bool) { return 0, false }

func leaderStartTime(int) int64 { return 0 }
