// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package proctree

import (
	"bufio"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestKill_TerminatesProcessGroup: a shell forks a `sleep` child that
// outlives it and inherits the stdout pipe. Killing only the direct child
// would leave the grandchild alive holding the pipe write-end, so a reader
// would never see EOF and the caller would block until the sleep exits.
// Terminating the whole process group kills the grandchild too, closing the
// pipe promptly.
func TestKill_TerminatesProcessGroup(t *testing.T) {
	// Background the sleep so it is a distinct child that outlives the shell,
	// then echo a marker and wait. Reading the marker guarantees the `sleep`
	// grandchild exists before the kill; otherwise the kill could race the fork
	// and pass trivially.
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30 & echo started; wait")
	Configure(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "started" {
		t.Fatalf("marker read = %q, err = %v; want %q", line, err, "started")
	}

	tree, err := Supervise(cmd)
	if err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	// With the whole group dead, every inherited pipe write-end is closed, so
	// reading to EOF returns almost immediately. If the grandchild survived,
	// this read blocks until `sleep 30` exits and the 5 s guard fails.
	done := make(chan struct{})
	go func() {
		//nolint:errcheck // draining stdout to EOF; a read error also ends the copy and closes done
		io.Copy(io.Discard, br)
		close(done)
	}()

	select {
	case <-done:
		// EOF reached promptly: the process group was terminated.
	case <-time.After(5 * time.Second):
		t.Fatal("stdout did not reach EOF within 5s: grandchild process survived the kill")
	}

	cmd.Wait() //nolint:errcheck // process was killed; Wait only reaps the zombie, a non-nil error is expected
}

// TestKill_ReachesAChildBeingForked: a group signal can miss a process its
// group's leader is in the middle of forking, so Kill must leave no member
// wherever in the fork it lands.
func TestKill_ReachesAChildBeingForked(t *testing.T) {
	for i := range 200 {
		// The shell forks sleep straight after the marker, so the kill lands
		// around the fork; the growing pause moves it across.
		cmd := exec.CommandContext(t.Context(), "sh", "-c", "echo started; sleep 30")
		Configure(cmd)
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
		if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
			t.Fatalf("marker read: %v", err)
		}
		time.Sleep(time.Duration(i%40) * 50 * time.Microsecond)

		if err := tree.Kill(); err != nil {
			t.Fatalf("Kill: %v", err)
		}
		cmd.Process.Wait() //nolint:errcheck // killed; this only reaps the leader
		deadline := time.Now().Add(time.Second)
		for tree.Alive() {
			if time.Now().After(deadline) {
				tree.Kill() //nolint:errcheck // cleaning up the survivor
				t.Fatalf("run %d: a member of the group survived Kill", i)
			}
			time.Sleep(time.Millisecond)
		}
		stdout.Close()
	}
}
