// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package proctree

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startPowerShell runs script (PowerShell source) as a supervised tree the way
// a task is launched, with stdin and stdout piped, and kills the tree when the
// test ends. The script is written to a file because Go's argument quoting and
// PowerShell's -Command parsing disagree about nested quotes.
func startPowerShell(t *testing.T, script string) (*Tree, io.WriteCloser, *bufio.Reader) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "task.ps1")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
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
		cmd.Process.Kill() //nolint:errcheck // already failing with a more useful error
		t.Fatalf("Supervise: %v", err)
	}
	t.Cleanup(func() {
		tree.Kill()    //nolint:errcheck // the tree may already be gone
		cmd.Wait()     //nolint:errcheck // reaping only; the exit status is a kill
		tree.Release() //nolint:errcheck // closing the job handle
	})
	return tree, stdin, bufio.NewReader(stdout)
}

// waitReady blocks until the script has printed "ready", which it does once
// PowerShell's own start-up is over, then settles the start-up's tail.
func waitReady(t *testing.T, out *bufio.Reader) {
	t.Helper()
	line, err := out.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("marker read = %q, err = %v; want %q", line, err, "ready")
	}
	time.Sleep(500 * time.Millisecond)
}

const (
	busyScript    = "'ready'\nwhile ($true) {}\n"
	blockedScript = "'ready'\nStart-Sleep 60\n"
)

func TestCPUTime_BusyProcessMoves(t *testing.T) {
	t.Parallel()
	tree, _, out := startPowerShell(t, busyScript)
	waitReady(t, out)
	first, second := sampleDelta(t, tree, 0, 500*time.Millisecond)
	if second <= first {
		t.Fatalf("a busy process's CPU time did not move: %v then %v", first, second)
	}
}

func TestCPUTime_BlockedProcessIsFlat(t *testing.T) {
	t.Parallel()
	tree, _, out := startPowerShell(t, blockedScript)
	waitReady(t, out)
	first, second := sampleDelta(t, tree, 0, 2*time.Second)
	if d := second - first; d < 0 || d >= 50*time.Millisecond {
		t.Fatalf("a blocked process used %v of CPU time over 2 s; want under 50ms (%v then %v)", d, first, second)
	}
}

// TestCPUTime_IncludesExitedChild: an idle parent runs a child that burns CPU
// for about a second and exits; the job object keeps that time once the child
// is gone.
func TestCPUTime_IncludesExitedChild(t *testing.T) {
	const script = `'ready'
$null = [Console]::In.ReadLine()
$child = '$end = (Get-Date).AddSeconds(1); while ((Get-Date) -lt $end) {}'
powershell -NoProfile -NonInteractive -Command $child
'done'
$null = [Console]::In.ReadLine()
`
	tree, stdin, out := startPowerShell(t, script)
	waitReady(t, out)
	before := cpuTime(t, tree)
	if _, err := io.WriteString(stdin, "go\r\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	line, err := out.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "done" {
		t.Fatalf("marker read = %q, err = %v; want %q", line, err, "done")
	}
	after := cpuTime(t, tree)
	if d := after - before; d < 500*time.Millisecond {
		t.Fatalf("the exited child's CPU time was lost: %v then %v, a rise of %v; want at least 500ms", before, after, d)
	}
	time.Sleep(time.Second)
	later := cpuTime(t, tree)
	if d := later - after; d < 0 || d >= 100*time.Millisecond {
		t.Fatalf("the tree's CPU time moved by %v with only an idle parent left; want under 100ms (%v then %v)", d, after, later)
	}
}

// TestCPUTime_UnitsMatchWallClock pins the 100 ns conversion: one busy process
// uses about one second of CPU time per second of wall clock. Like
// TestCPUTime_IncludesExitedChild it is not parallel: it needs a whole core.
func TestCPUTime_UnitsMatchWallClock(t *testing.T) {
	tree, _, out := startPowerShell(t, busyScript)
	waitReady(t, out)
	first, second := sampleDelta(t, tree, time.Second, 2*time.Second)
	if d := second - first; d < time.Second || d > 2500*time.Millisecond {
		t.Fatalf("a busy process used %v of CPU time over 2 s of wall clock; want 1s to 2.5s", d)
	}
}

// TestCPUTime_FailsAfterRelease checks that a read of a tree's CPU time racing
// its release either completes first or fails, never touching a closed job
// handle, and that a read after the release fails.
func TestCPUTime_FailsAfterRelease(t *testing.T) {
	t.Parallel()
	tree, _, out := startPowerShell(t, blockedScript)
	waitReady(t, out)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				tree.CPUTime() //nolint:errcheck // racing the release; the race detector judges it
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	if err := tree.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	close(stop)
	<-done
	if _, err := tree.CPUTime(); err == nil {
		t.Fatal("CPUTime after Release succeeded, want an error")
	}
}
