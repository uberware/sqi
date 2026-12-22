// SPDX-License-Identifier: AGPL-3.0-or-later

// Package memhog is a test helper: a process that holds a known amount of
// memory, so tests of the worker's memory measurement have something real to
// measure. A test package's TestMain calls [MaybeRun] first; a test then
// re-executes its own test binary with [Env] set.
//
// The process allocates the requested MiB, writes every page so each one is
// private and resident, prints [Ready] on stdout and holds the memory until its
// hold time ends. Optional modes free the memory after [Ready], or start the
// hog in a child the parent waits for, or in a detached child (in its own
// session on POSIX) that keeps running after the parent exits.
package memhog

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// Environment variables that drive the helper.
const (
	// EnvMB is the number of MiB to hold. The helper runs only when it is set.
	EnvMB = "SQI_MEMHOG_MB"
	// EnvHold is how long to hold the memory (a time.Duration); default 30s.
	EnvHold = "SQI_MEMHOG_HOLD"
	// EnvFree, when "1", frees the memory after Ready, prints Freed, then holds.
	EnvFree = "SQI_MEMHOG_FREE"
	// EnvSpawn starts the hog in a child instead: "child" keeps it as an
	// ordinary child and waits for it; "detach" starts it in its own session
	// (POSIX setsid; on Windows an ordinary child) and exits after EnvParentHold.
	EnvSpawn = "SQI_MEMHOG_SPAWN"
	// EnvParentHold is how long a spawning parent stays after its child is
	// ready, for EnvSpawn=detach; default 0.
	EnvParentHold = "SQI_MEMHOG_PARENT_HOLD"
	// EnvStop names a file whose appearance ends the hold early; the helper
	// that sees it removes it, so the creator can wait for it to go.
	EnvStop = "SQI_MEMHOG_STOP"
	// EnvExit is the exit code once the hold ends; default 0.
	EnvExit = "SQI_MEMHOG_EXIT"
)

// Lines the helper prints on stdout.
const (
	Ready = "memhog ready"
	Freed = "memhog freed"
)

const mib = 1 << 20

// pageSize is the stride used to touch the allocation; 4 KiB is the smallest
// page size of every supported OS, so each page is written at least once.
const pageSize = 4096

// Env returns the environment entries that make a test binary run as a hog of
// mb MiB, followed by extra "KEY=value" entries.
func Env(mb int, extra ...string) []string {
	return append([]string{EnvMB + "=" + strconv.Itoa(mb)}, extra...)
}

// MaybeRun runs the helper and exits when [EnvMB] is set, and returns at once
// otherwise.
//
// A process started as "<test binary> memhog KEY=value..." takes those entries
// as its environment settings, so an action's arguments can configure it
// apart from the environment its session gives every action.
func MaybeRun() {
	if len(os.Args) > 1 && os.Args[1] == "memhog" {
		for _, kv := range os.Args[2:] {
			if k, v, ok := strings.Cut(kv, "="); ok {
				os.Setenv(k, v)
			}
		}
	}
	v, ok := os.LookupEnv(EnvMB)
	if !ok {
		return
	}
	mb, err := strconv.Atoi(v)
	if err != nil || mb < 0 {
		fmt.Fprintf(os.Stderr, "memhog: bad %s=%q\n", EnvMB, v)
		os.Exit(2)
	}
	if mode := os.Getenv(EnvSpawn); mode != "" {
		os.Exit(spawn(mode))
	}
	os.Exit(hog(mb))
}

func hog(mb int) int {
	buf := make([]byte, mb*mib)
	for i := 0; i < len(buf); i += pageSize {
		buf[i] = 1
	}
	fmt.Println(Ready)
	if os.Getenv(EnvFree) == "1" {
		buf = nil
		runtime.GC()
		debug.FreeOSMemory()
		fmt.Println(Freed)
	}
	hold(duration(EnvHold, 30*time.Second), os.Getenv(EnvStop))
	runtime.KeepAlive(buf)
	if s := os.Getenv(EnvExit); s != "" {
		code, err := strconv.Atoi(s)
		if err != nil {
			fmt.Fprintln(os.Stderr, "memhog:", EnvExit+":", err)
			return 2
		}
		return code
	}
	return 0
}

// spawn starts the hog as a child of this process, relays its Ready line and
// either waits for it ("child") or leaves it running and exits ("detach").
func spawn(mode string) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "memhog:", err)
		return 2
	}
	cmd := exec.Command(exe) //nolint:noctx // the test binary re-executing itself
	cmd.Env = withoutSpawn(os.Environ())
	cmd.Stderr = os.Stderr
	if mode == "detach" {
		// A daemon lets go of its launcher's output, as background services do,
		// so the launcher's reader sees the end of its output when it exits.
		cmd.Stderr = nil
		cmd.Dir = os.TempDir() // and leaves its launcher's working directory
		detach(cmd)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "memhog:", err)
		return 2
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "memhog:", err)
		return 2
	}
	line := make([]byte, len(Ready)+1)
	if _, err := io.ReadFull(out, line); err != nil {
		fmt.Fprintln(os.Stderr, "memhog: child:", err)
		return 2
	}
	fmt.Println(Ready)
	if mode == "detach" {
		time.Sleep(duration(EnvParentHold, 0))
		return 0
	}
	if err := cmd.Wait(); err != nil {
		return 1
	}
	return 0
}

// hold waits for d, or until the file stop exists (stop "" waits for d).
func hold(d time.Duration, stop string) {
	if stop == "" {
		time.Sleep(d)
		return
	}
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(stop); err == nil { //nolint:gosec // G703: the stop file the test named
			_ = os.Remove(stop) //nolint:gosec // G703: as above
			return
		}
	}
}

// Stop creates the stop file path, which ends the hold of a helper started with
// [EnvStop] set to path, and waits, at most timeout, until a helper has removed
// it. Only the first helper to see the file ends its hold.
func Stop(path string, timeout time.Duration) error {
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return err
	}
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return fmt.Errorf("memhog: no helper took the stop file %s", path)
}

func withoutSpawn(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, EnvSpawn+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func duration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// Command returns a command that re-executes this test binary as a hog of mb
// MiB, with extra "KEY=value" environment entries, and runs no tests.
func Command(mb int, extra ...string) *exec.Cmd {
	exe, err := os.Executable()
	cmd := exec.Command(exe, "-test.run=^$") //nolint:noctx // the test binary re-executing itself
	if err != nil {
		cmd.Err = err // Start returns it
	}
	cmd.Env = append(os.Environ(), Env(mb, extra...)...)
	return cmd
}

// WaitLine reads r until a line equal to want, and fails after timeout or at
// the end of r.
func WaitLine(r io.Reader, want string, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() {
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if strings.TrimSpace(line) == want {
				done <- nil
				return
			}
			if err != nil {
				done <- fmt.Errorf("waiting for %q: %w", want, err)
				return
			}
		}
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("timed out waiting for %q", want)
	}
}
