// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package proctree

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows starts a packaged app, such as the Microsoft Store's Python, outside
// its parent's job object. These tests get the same from any program by
// letting the tree's job break its processes' children away silently.

const (
	holdMiB = 400
	// holder holds holdMiB of memory, then waits.
	holder = `$a = New-Object byte[] 400MB; Start-Sleep 60`
)

// escape is a tree whose root started a child, outside its job unless the test
// asked otherwise.
type escape struct {
	tree  *Tree
	stdin io.WriteCloser
	procs []windows.Handle // the root's child, then anything that child started
}

// startEscape starts an escape whose child is holder, or with middle one that
// starts holder as a process of its own and waits, and waits until holder
// holds its memory.
func startEscape(t *testing.T, middle bool) escape {
	t.Helper()
	body := holder
	if middle {
		body = `Start-Process powershell -NoNewWindow -ArgumentList '-NoProfile','-Command','"` + holder + `"'; Start-Sleep 60`
	}
	e := startOutside(t, body)
	if middle {
		pid, err := windows.GetProcessId(e.procs[0])
		if err != nil {
			t.Fatalf("process ID: %v", err)
		}
		e.procs = append(e.procs, openForTest(t, waitChild(t, pid, "powershell.exe")))
		requireOutside(t, e.tree, e.procs[1])
	}
	waitCommit(t, e.procs[len(e.procs)-1])
	return e
}

// startOutside starts an escape whose child runs body.
func startOutside(t *testing.T, body string) escape {
	t.Helper()
	e := startChild(t, body, true)
	requireOutside(t, e.tree, e.procs[0])
	return e
}

// startChild runs a PowerShell root that starts a child running body, outside
// its job if leaves, and waits for a line on stdin before it exits.
func startChild(t *testing.T, body string, leaves bool) escape {
	t.Helper()
	child := filepath.Join(t.TempDir(), "child.ps1")
	if err := os.WriteFile(child, []byte(body), 0o600); err != nil {
		t.Fatalf("write child script: %v", err)
	}
	script := "'ready'\n" +
		"$null = [Console]::In.ReadLine()\n" +
		"$c = Start-Process powershell -PassThru -NoNewWindow -ArgumentList '-NoProfile','-ExecutionPolicy','Bypass','-File','\"" + child + "\"'\n" +
		"\"$($c.Id)\"\n" +
		"$null = [Console]::In.ReadLine()\n"
	tree, stdin, out := startPowerShell(t, script)
	waitReady(t, out)
	if leaves {
		breakAway(t, tree)
	}
	if _, err := io.WriteString(stdin, "go\r\n"); err != nil {
		t.Fatalf("write go: %v", err)
	}
	line, err := out.ReadString('\n')
	if err != nil {
		t.Fatalf("read the child's PID: %v", err)
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32)
	if err != nil {
		t.Fatalf("child PID %q: %v", line, err)
	}
	return escape{tree: tree, stdin: stdin, procs: []windows.Handle{openForTest(t, uint32(pid))}}
}

func requireOutside(t *testing.T, tree *Tree, h windows.Handle) {
	t.Helper()
	if inJob(h, tree.job) {
		t.Fatal("the process is in the tree's job; the test needs one that left it")
	}
}

// exitRoot lets the root exit and waits for it.
func (e escape) exitRoot(t *testing.T) {
	t.Helper()
	root := openForTest(t, uint32(e.tree.proc.Process.Pid))
	if _, err := io.WriteString(e.stdin, "exit\r\n"); err != nil {
		t.Fatalf("write exit: %v", err)
	}
	waitExit(t, root, "the root")
}

func breakAway(t *testing.T, tree *Tree) {
	t.Helper()
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
	if _, err := windows.SetInformationJobObject(tree.job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		t.Fatalf("allow breakaway: %v", err)
	}
}

// openForTest opens pid and kills it when the test ends, so a failing test
// leaves nothing behind. The open handle keeps the PID from being reused.
func openForTest(t *testing.T, pid uint32) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatalf("open process %d: %v", pid, err)
	}
	t.Cleanup(func() {
		windows.TerminateProcess(h, 1) //nolint:errcheck // already exited is fine
		windows.CloseHandle(h)         //nolint:errcheck // cleanup
	})
	return h
}

func waitChild(t *testing.T, parent uint32, exe string) uint32 {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
		if err != nil {
			t.Fatalf("list processes: %v", err)
		}
		entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
		for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
			if entry.ParentProcessID == parent && strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), exe) {
				windows.CloseHandle(snap) //nolint:errcheck // done with it
				return entry.ProcessID
			}
		}
		windows.CloseHandle(snap) //nolint:errcheck // done with it
	}
	t.Fatalf("process %d started no %s", parent, exe)
	return 0
}

// waitCommit waits until process h has committed holdMiB.
func waitCommit(t *testing.T, h windows.Handle) {
	t.Helper()
	pid, err := windows.GetProcessId(h)
	if err != nil {
		t.Fatalf("process ID: %v", err)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if n, err := processCommit(pid); err == nil && n >= holdMiB*mib {
			return
		}
	}
	t.Fatalf("process %d never held %d MiB", pid, holdMiB)
}

func waitExit(t *testing.T, h windows.Handle, what string) {
	t.Helper()
	if s, err := windows.WaitForSingleObject(h, 10_000); s != windows.WAIT_OBJECT_0 {
		t.Fatalf("%s was still running after 10s (%v)", what, err)
	}
}

func jobMemoryAtLeastHeld(t *testing.T, tree *Tree, when string) {
	t.Helper()
	cur, _, err := tree.JobMemory()
	if err != nil {
		t.Fatalf("JobMemory %s: %v", when, err)
	}
	if cur < holdMiB*mib {
		t.Errorf("JobMemory %s: cur = %d MiB, want ≥ %d held outside the job", when, cur/mib, holdMiB)
	}
}

func TestJobMemory_CountsAProcessThatLeftTheJob(t *testing.T) {
	e := startEscape(t, false)
	jobMemoryAtLeastHeld(t, e.tree, "with the root running")
	e.exitRoot(t)
	jobMemoryAtLeastHeld(t, e.tree, "after the root exited")
}

// The process between the root and the holder exits after it has been seen:
// the holder is still the tree's.
func TestJobMemory_KeepsAProcessWhoseParentExited(t *testing.T) {
	e := startEscape(t, true)
	jobMemoryAtLeastHeld(t, e.tree, "with the whole chain running")
	if err := windows.TerminateProcess(e.procs[0], 1); err != nil {
		t.Fatalf("stop the middle process: %v", err)
	}
	waitExit(t, e.procs[0], "the middle process")
	jobMemoryAtLeastHeld(t, e.tree, "after the middle process exited")
}

func TestKill_StopsProcessesThatLeftTheJob(t *testing.T) {
	for _, rootExits := range []bool{false, true} {
		t.Run(fmt.Sprintf("rootExits=%v", rootExits), func(t *testing.T) {
			e := startEscape(t, true)
			if rootExits {
				e.exitRoot(t)
			}
			if err := e.tree.Kill(); err != nil {
				t.Fatalf("Kill: %v", err)
			}
			for i, h := range e.procs {
				if (held{h: h}).running() {
					t.Errorf("process %d of the chain that left the job survived Kill", i)
				}
			}
		})
	}
}

func TestAlive_CountsAProcessThatLeftTheJob(t *testing.T) {
	e := startEscape(t, false)
	e.exitRoot(t)
	if !e.tree.Alive() {
		t.Fatal("Alive = false while a process that left the job is running")
	}
	if err := e.tree.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); e.tree.Alive(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Alive = true 10s after Kill")
		}
	}
}

// Release kills nothing, and a retained tree still reads what left the job.
func TestRelease_LeavesAProcessThatLeftTheJobRunning(t *testing.T) {
	e := startEscape(t, false)
	e.tree.Retain()
	if err := e.tree.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !(held{h: e.procs[0]}).running() {
		t.Fatal("Release killed a process that left the job")
	}
	jobMemoryAtLeastHeld(t, e.tree, "after Release of a retained tree")
	if err := e.tree.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !(held{h: e.procs[0]}).running() {
		t.Error("Close killed a process that left the job")
	}
}

// Adoption opens each process after the listing that named it, by when its ID
// may belong to another process. Nothing the tree did not start may be
// adopted: Kill would end it.
func TestAdopt_TakesOnlyWhatAHeldProcessStarted(t *testing.T) {
	first := startPing(t)
	second := startPing(t)
	self := uint32(os.Getpid())
	adopted := func(parent, child uint32, shift int64) bool {
		p, err := openHeld(parent)
		if err != nil {
			t.Fatalf("open parent: %v", err)
		}
		p.created += shift
		tree := &Tree{procs: map[uint32]held{parent: p}}
		defer tree.closeHeldLocked()
		tree.adoptLocked(map[uint32]uint32{child: parent})
		_, ok := tree.procs[child]
		return ok
	}
	if !adopted(self, second, 0) {
		t.Error("a child of a held process was not adopted")
	}
	// The listing names first as second's parent; the test started second.
	if adopted(first, second, 0) {
		t.Error("adopted a process that another one started")
	}
	// The held process is newer than the child, so the child's parent had the
	// ID before it did.
	if adopted(self, first, int64(time.Hour)) {
		t.Error("adopted a process older than the one holding its parent's ID")
	}
}

// startPing starts a process of the test's own, outside any tree.
func startPing(t *testing.T) uint32 {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ping", "-n", "60", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start ping: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill() //nolint:errcheck // cleanup
		cmd.Wait()         //nolint:errcheck // reaping only
	})
	return uint32(cmd.Process.Pid)
}

// busy uses a core until it is killed.
const busy = `while ($true) {}`

func TestCPUTime_CountsAProcessThatLeftTheJob(t *testing.T) {
	e := startOutside(t, busy)
	// The child's own start-up is CPU time too; let it pass.
	first, second := sampleDelta(t, e.tree, 2*time.Second, 2*time.Second)
	if d := second - first; d < 500*time.Millisecond {
		t.Errorf("CPU time of a busy process outside the job grew by %v over 2s, want ≥ 500ms", d)
	}
}

// A reading never goes backwards: what an escaped process used stays counted
// after it exits and is let go.
func TestCPUTime_KeepsTheTimeOfAnEscapedProcessThatExited(t *testing.T) {
	e := startOutside(t, busy)
	time.Sleep(3 * time.Second)
	before := cpuTime(t, e.tree)
	if err := windows.TerminateProcess(e.procs[0], 1); err != nil {
		t.Fatalf("stop the child: %v", err)
	}
	waitExit(t, e.procs[0], "the child")
	used := held{h: e.procs[0]}.cpuTime()
	for i := range 2 {
		// The root is idle, so a reading far above the one before the child
		// stopped has counted the child twice.
		if got := cpuTime(t, e.tree); got < before || got < used || got > before+time.Second {
			t.Errorf("reading %d after the child exited = %v, want %v (before) to 1s more, and at least %v (the child's)", i, got, before, used)
		}
	}
}

// A process of the job is counted by the job alone, while it runs and after it
// exits and is let go.
func TestCPUTime_CountsAProcessOfTheJobOnce(t *testing.T) {
	e := startChild(t, busy, false)
	tree, child := e.tree, e.procs[0]
	if !inJob(child, tree.job) {
		t.Fatal("the child left the tree's job; the test needs one in it")
	}
	time.Sleep(3 * time.Second)
	atMostTheJobs := func(when string) {
		t.Helper()
		got := cpuTime(t, tree)
		info, err := queryJobAccounting(tree.job)
		if err != nil {
			t.Fatalf("job accounting: %v", err)
		}
		if job := time.Duration(info.TotalUserTime+info.TotalKernelTime) * jobTimeUnit; got > job {
			t.Errorf("CPUTime %s = %v, more than the job's own %v", when, got, job)
		}
	}
	atMostTheJobs("with the child running")
	if err := windows.TerminateProcess(child, 1); err != nil {
		t.Fatalf("stop the child: %v", err)
	}
	waitExit(t, child, "the child")
	atMostTheJobs("as the child is let go")
	atMostTheJobs("after the child was let go")
}
