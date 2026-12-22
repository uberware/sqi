// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package proctree

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/memhog"
)

func TestJobMemory_SumsJobAndKeepsPeak(t *testing.T) {
	tree, _ := startMemhog(t, 256, memhog.EnvFree+"=1")
	cur, peak, err := tree.JobMemory()
	if err != nil {
		t.Fatalf("JobMemory: %v", err)
	}
	if peak < 256*mib {
		t.Errorf("peak = %d MiB, want ≥ 256", peak/mib)
	}
	if !raceEnabled && cur+64*mib > peak {
		t.Errorf("cur after free = %d MiB, want at least 64 MiB under the peak %d MiB", cur/mib, peak/mib)
	}
}

func TestJobMemory_CountsChild(t *testing.T) {
	tree, _ := startMemhog(t, 200, memhog.EnvSpawn+"=child")
	cur, _, err := tree.JobMemory()
	if err != nil {
		t.Fatalf("JobMemory: %v", err)
	}
	if cur < 200*mib {
		t.Errorf("cur = %d MiB, want ≥ 200 (the child's hold)", cur/mib)
	}
}

func TestRetain_KeepsJobQueryableAfterRelease(t *testing.T) {
	tree, _ := startMemhog(t, 1)
	tree.Retain()
	if err := tree.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, _, err := tree.JobMemory(); err != nil {
		t.Fatalf("JobMemory after Release of a retained tree: %v", err)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := tree.JobMemory(); err == nil {
		t.Error("JobMemory after Close succeeded")
	}
}

func TestRelease_UnretainedClosesJob(t *testing.T) {
	tree, _ := startMemhog(t, 1)
	if err := tree.Release(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tree.JobMemory(); err == nil {
		t.Error("JobMemory after Release succeeded")
	}
}

func TestClose_BeforeReleaseLeavesTheTreeRunning(t *testing.T) {
	tree, cmd := startMemhog(t, 1)
	t.Cleanup(func() { cmd.Process.Kill() }) //nolint:errcheck // cleanup
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }() //nolint:errcheck // only the exit matters
	tree.Retain()
	if err := tree.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-exited:
		t.Fatal("Close of a tree not yet released killed its processes")
	case <-time.After(time.Second):
	}
	if err := tree.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, _, err := tree.JobMemory(); err == nil {
		t.Error("JobMemory after Close and Release succeeded: the job handle is still open")
	}
	select {
	case <-exited:
		t.Fatal("Release after Close killed the tree's processes")
	case <-time.After(time.Second):
	}
}
