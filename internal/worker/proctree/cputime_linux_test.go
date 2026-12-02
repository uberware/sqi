// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"io/fs"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// TestGroupTicks_SkipsUnreadableProcesses: under hidepid=1 every other
// account's process denies its stat with EACCES; the group's own members are
// still summed and the denied processes are skipped, not an error.
func TestGroupTicks_SkipsUnreadableProcesses(t *testing.T) {
	const leader = 100
	// stat returns the fields after the command for a process in group pgrp
	// with utime, stime, cutime and cstime of 1, 2, 3 and 4 ticks.
	stat := func(pgrp int) []string {
		f := make([]string, statCSTime+1)
		for i := range f {
			f[i] = "0"
		}
		f[statState], f[statPGRP] = "S", strconv.Itoa(pgrp)
		f[statUTime], f[statSTime], f[statCUTime], f[statCSTime] = "1", "2", "3", "4"
		return f
	}
	read := func(pid int) ([]string, error) {
		switch pid {
		case leader, 101:
			return stat(leader), nil
		case 102:
			return stat(7), nil // another group
		default: // another account's process
			return nil, &fs.PathError{Op: "open", Path: "/proc/" + strconv.Itoa(pid) + "/stat", Err: syscall.EACCES}
		}
	}
	got, err := groupTicks(leader, []int{1, leader, 50, 101, 102, 200}, read)
	if err != nil {
		t.Fatalf("groupTicks: %v", err)
	}
	if got != 20 {
		t.Fatalf("ticks = %d, want 20 (two members of 10 each)", got)
	}
}

// TestGroupTicks_OtherReadErrorsFail: a read error that is neither an exit
// nor a denial is reported, so the watcher treats the sample as unknown.
func TestGroupTicks_OtherReadErrorsFail(t *testing.T) {
	read := func(int) ([]string, error) { return nil, syscall.EIO }
	if _, err := groupTicks(1, []int{1}, read); !errors.Is(err, syscall.EIO) {
		t.Fatalf("groupTicks error = %v, want EIO", err)
	}
}

// TestGroupTicks_NoVisibleMemberIsAnError: a root worker without
// CAP_SYS_PTRACE is denied every other account's process, and under
// ProtectProc=invisible does not see them at all. Reading nothing is not the
// same as a task using no CPU, so the sample is an error and the watch fails
// open.
func TestGroupTicks_NoVisibleMemberIsAnError(t *testing.T) {
	const leader = 100
	denied := func(pid int) ([]string, error) {
		return nil, &fs.PathError{Op: "open", Path: "/proc/" + strconv.Itoa(pid) + "/stat", Err: syscall.EACCES}
	}
	otherGroup := func(int) ([]string, error) {
		f := make([]string, statCSTime+1)
		for i := range f {
			f[i] = "0"
		}
		f[statState], f[statPGRP] = "S", "7"
		return f, nil
	}
	tests := []struct {
		name string
		pids []int
		read func(pid int) ([]string, error)
	}{
		{"every process denied, leader included", []int{1, leader, 101}, denied},
		{"no process in the group", []int{1, 50, 101}, otherGroup},
		{"nothing listed", nil, denied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := groupTicks(leader, tt.pids, tt.read)
			if err == nil {
				t.Fatalf("groupTicks = %d, nil; want an error", got)
			}
			if !strings.Contains(err.Error(), "no process of the group") {
				t.Fatalf("error = %q, want it to say no process of the group was visible", err)
			}
		})
	}
}
