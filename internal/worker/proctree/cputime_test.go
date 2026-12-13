// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin

package proctree

import (
	"bufio"
	"io"
	"os/exec"
	"path/filepath"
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
// reaped it. Lost time leaves a rise of a few milliseconds. The floor is well
// below a second because other test packages running at the same time can hold
// the child to half a core or less.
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
	if d := after - before; d < 200*time.Millisecond {
		t.Fatalf("the reaped child's CPU time was lost: %v then %v, a rise of %v; want at least 200ms", before, after, d)
	}
}

// TestCPUTime_UnitsMatchWallClock pins the clock-tick conversion: one busy
// process uses about one second of CPU time per second of wall clock. It is
// not parallel: it needs a whole core.
// On a Mac it also pins the timebase under Rosetta (GOARCH=amd64 on Apple
// silicon), where mach_timebase_info would give the wrong one.
func TestCPUTime_UnitsMatchWallClock(t *testing.T) {
	tree, _, _ := startSh(t, busyLoop)
	first, second := sampleDelta(t, tree, 300*time.Millisecond, 2*time.Second)
	if d := second - first; d < time.Second || d > 2500*time.Millisecond {
		t.Fatalf("a busy process used %v of CPU time over 2 s of wall clock; want 1s to 2.5s", d)
	}
}
