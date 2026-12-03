// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/loadtest/marker"
)

// startInGroup starts the no-op in a process group of its own, as a worker
// starts a task, and kills that group when the test ends.
func startInGroup(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	cmd.Env = append(os.Environ(), "SQILOAD_INCARNATION=0.0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start noop: %v", err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		syscall.Kill(-pgid, syscall.SIGKILL) //nolint:errcheck // ESRCH when the group already ended
	})
}

func TestNoop_SilentChildSurvivesParentKill(t *testing.T) {
	bin := noopBin(t)
	config, markers := writeConfig(t, marker.NoopClass{DurationMS: 5000, SilentChild: true})
	cmd := exec.CommandContext(t.Context(), bin, taskArgs(config)...)
	startInGroup(t, cmd)
	waitExec(t, markers, marker.RoleSilent, 2*time.Second)

	time.Sleep(500 * time.Millisecond)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill the task's main process: %v", err)
	}
	killed := time.Now()
	cmd.Wait() //nolint:errcheck // killed on purpose

	// Alive is a LastSeen refreshed a second after the kill. It is polled
	// rather than read at an instant, so one refresh late on a busy machine
	// does not read as a dead child; the class's 5s keeps the child running
	// past the poll.
	var silent marker.Exec
	for deadline := killed.Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		silent, _ = execByRole(t, markers, marker.RoleSilent)
		if silent.End != nil {
			t.Fatalf("silent child ended at %s, %s after its parent was killed; want it still running", silent.End, silent.End.Sub(killed))
		}
		if silent.LastSeen.After(killed.Add(time.Second)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("silent child last seen %s after its parent was killed, polled for 3s; want it alive a second after", silent.LastSeen.Sub(killed))
		}
	}
	main, _ := execByRole(t, markers, marker.RoleMain)
	if main.End != nil {
		t.Errorf("the killed main process recorded an end: %+v", main)
	}
}

func TestNoop_ChattyChildDiesOnBrokenPipe(t *testing.T) {
	bin := noopBin(t)
	config, markers := writeConfig(t, marker.NoopClass{DurationMS: 3000, ChattyChild: true})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, taskArgs(config)...)
	cmd.Stdout = w
	startInGroup(t, cmd)
	w.Close()
	go io.Copy(io.Discard, r) //nolint:errcheck // drains until the read end closes
	waitExec(t, markers, marker.RoleChatty, 2*time.Second)

	time.Sleep(500 * time.Millisecond)
	r.Close() // the dead worker's end of the task's stdout

	// Within a second the chatty child has died of SIGPIPE, so its LastSeen
	// stops advancing.
	time.Sleep(time.Second)
	before, _ := execByRole(t, markers, marker.RoleChatty)
	time.Sleep(600 * time.Millisecond)
	after, _ := execByRole(t, markers, marker.RoleChatty)
	if !after.LastSeen.Equal(before.LastSeen) {
		t.Errorf("chatty child's LastSeen advanced from %s to %s after its stdout broke", before.LastSeen, after.LastSeen)
	}
	cmd.Wait() //nolint:errcheck // the main process may die of the broken pipe too
	if chatty, _ := execByRole(t, markers, marker.RoleChatty); chatty.End != nil {
		t.Errorf("chatty child recorded an end %s; want it killed by SIGPIPE", chatty.End)
	}
}

// execByRole returns the one exec of role in dir.
func execByRole(t *testing.T, dir, role string) (marker.Exec, bool) {
	t.Helper()
	execs, _, err := marker.ReadAll(dir)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	var found []marker.Exec
	for _, e := range execs {
		if e.Role == role {
			found = append(found, e)
		}
	}
	if len(found) > 1 {
		t.Fatalf("%d %s execs, want at most one: %+v", len(found), role, found)
	}
	if len(found) == 0 {
		return marker.Exec{}, false
	}
	return found[0], true
}

// waitExec waits up to timeout for the exec of role to appear.
func waitExec(t *testing.T, dir, role string, timeout time.Duration) marker.Exec {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if e, ok := execByRole(t, dir, role); ok {
			return e
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no %s exec in %s after %s", role, dir, timeout)
	return marker.Exec{}
}

func TestNoop_ScratchBytesFailsOnWriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	bin := noopBin(t)
	config, markers := writeConfig(t, marker.NoopClass{DurationMS: 2000, LogEveryMS: 200, ScratchBytes: 4096, ChattyChild: true})
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) }) //nolint:errcheck // so TempDir can remove it
	cmd := exec.CommandContext(t.Context(), bin, taskArgs(config)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "SQILOAD_INCARNATION=0.0")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("noop = %v, want exit code 1", err)
	}
	if !strings.Contains(stderr.String(), "scratch write failed") {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), "scratch write failed")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("noop took %s to fail; it should fail at once, not after its 2s duration", elapsed)
	}
	execs, _, err := marker.ReadAll(markers)
	if err != nil {
		t.Fatal(err)
	}
	var main *marker.Exec
	for i := range execs {
		if execs[i].Role == marker.RoleMain {
			main = &execs[i]
		}
	}
	if main == nil || main.End == nil || main.ExitCode != 1 {
		t.Errorf("main marker = %+v, want an end with exit code 1", main)
	}
}
