// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux

package proctree

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startSh runs script under /bin/sh as a supervised tree the way a task is
// launched, with stdin and stdout piped, and kills the tree when the test ends.
func startSh(t *testing.T, script string, args ...string) (*Tree, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", append([]string{"-c", script, "sh"}, args...)...)
	Configure(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	tree, err := Supervise(cmd)
	if err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	t.Cleanup(func() {
		tree.Kill() //nolint:errcheck // the tree may already be gone
		cmd.Wait()  //nolint:errcheck // reaping only; the exit status is a kill
	})
	return tree, stdin, bufio.NewReader(stdout)
}

const busyLoop = "while :; do :; done"

func TestCPUTime_BusyProcessMoves(t *testing.T) {
	t.Parallel()
	tree, _, _ := startSh(t, busyLoop)
	first, second := sampleDelta(t, tree, 200*time.Millisecond, 500*time.Millisecond)
	if second <= first {
		t.Fatalf("a busy process's CPU time did not move: %v then %v", first, second)
	}
}

// TestCPUTime_BlockedProcessIsFlat: a shell blocked opening a FIFO nobody
// writes to is the stand-in for a task hung on a dead mount.
func TestCPUTime_BlockedProcessIsFlat(t *testing.T) {
	t.Parallel()
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	tree, _, _ := startSh(t, `cat < "$1"`, fifo)
	first, second := sampleDelta(t, tree, 300*time.Millisecond, 2*time.Second)
	if d := second - first; d < 0 || d >= 20*time.Millisecond {
		t.Fatalf("a blocked process used %v of CPU time over 2 s; want under 20ms (%v then %v)", d, first, second)
	}
}

// TestCPUTime_SumsWholeGroup: the leader is idle, waiting for its child.
func TestCPUTime_SumsWholeGroup(t *testing.T) {
	t.Parallel()
	tree, _, _ := startSh(t, `sh -c "`+busyLoop+`" & wait`)
	first, second := sampleDelta(t, tree, 300*time.Millisecond, 500*time.Millisecond)
	if second <= first {
		t.Fatalf("the group's CPU time did not move while a child was busy: %v then %v", first, second)
	}
}

// TestCPUTime_IncludesReapedChild: an idle shell runs a child that burns CPU
// for about a second and exits; the time must stay counted once the shell has
// reaped it.
func TestCPUTime_IncludesReapedChild(t *testing.T) {
	tree, stdin, stdout := startSh(t, `read go; sh -c "`+busyLoop+`" & p=$!; sleep 1; kill $p; wait $p; echo done; read quit`)
	time.Sleep(200 * time.Millisecond)
	before := cpuTime(t, tree)
	if _, err := io.WriteString(stdin, "go\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	line, err := stdout.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "done" {
		t.Fatalf("marker read = %q, err = %v; want %q", line, err, "done")
	}
	after := cpuTime(t, tree)
	if d := after - before; d < 500*time.Millisecond {
		t.Fatalf("the reaped child's CPU time was lost: %v then %v, a rise of %v; want at least 500ms", before, after, d)
	}
}

// TestCPUTime_UnitsMatchWallClock pins the clock-tick conversion: one busy
// process uses about one second of CPU time per second of wall clock. Like
// TestCPUTime_IncludesReapedChild it is not parallel: it needs a whole core.
func TestCPUTime_UnitsMatchWallClock(t *testing.T) {
	tree, _, _ := startSh(t, busyLoop)
	first, second := sampleDelta(t, tree, 300*time.Millisecond, 2*time.Second)
	if d := second - first; d < time.Second || d > 2500*time.Millisecond {
		t.Fatalf("a busy process used %v of CPU time over 2 s of wall clock; want 1s to 2.5s", d)
	}
}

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
