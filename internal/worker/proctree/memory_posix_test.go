// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin

package proctree

import (
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/uberware/sqi/internal/worker/memhog"
)

func TestLister_IncludesSelfWithParentAndGroup(t *testing.T) {
	procs, err := NewLister().List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, p := range procs {
		if p.PID != os.Getpid() {
			continue
		}
		if p.PPID != os.Getppid() {
			t.Errorf("PPID = %d, want %d", p.PPID, os.Getppid())
		}
		if p.PGID != syscall.Getpgrp() {
			t.Errorf("PGID = %d, want %d", p.PGID, syscall.Getpgrp())
		}
		if p.Start == 0 {
			t.Error("Start = 0")
		}
		return
	}
	t.Fatalf("own pid %d not listed among %d processes", os.Getpid(), len(procs))
}

func TestLister_StartIsStablePerProcess(t *testing.T) {
	a, err := NewLister().List()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewLister().List()
	if err != nil {
		t.Fatal(err)
	}
	start := func(ps []Proc) uint64 {
		for _, p := range ps {
			if p.PID == os.Getpid() {
				return p.Start
			}
		}
		return 0
	}
	if start(a) != start(b) {
		t.Errorf("own Start changed between listings: %d then %d", start(a), start(b))
	}
}

func TestProcMemory_SeesAllocation(t *testing.T) {
	_, cmd := startMemhog(t, 256)
	cur, peak, err := ProcMemory(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("ProcMemory: %v", err)
	}
	if cur < 256*mib || (!raceEnabled && cur > 320*mib) {
		t.Errorf("cur = %d MiB, want 256–320 MiB", cur/mib)
	}
	if lifetimePeakSupported && peak < cur {
		t.Errorf("lifetime peak %d < current %d", peak, cur)
	}
}

func TestProcMemory_LifetimePeakSurvivesFree(t *testing.T) {
	if !lifetimePeakSupported {
		t.Skip("this OS keeps no per-process private-memory peak")
	}
	_, cmd := startMemhog(t, 256, memhog.EnvFree+"=1")
	cur, peak, err := ProcMemory(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("ProcMemory: %v", err)
	}
	if peak < 256*mib {
		t.Errorf("lifetime peak = %d MiB, want ≥ 256", peak/mib)
	}
	if !raceEnabled && cur+64*mib > peak {
		t.Errorf("cur after free = %d MiB, want at least 64 MiB under the peak %d MiB", cur/mib, peak/mib)
	}
}

func TestProcMemory_ExitedProcessIsNotExist(t *testing.T) {
	_, _, err := ProcMemory(1 << 30)
	if !errors.Is(err, ErrGone) {
		t.Errorf("ProcMemory(no such pid) error = %v, want a not-exist error", err)
	}
}

func TestProcToken_ReadsMarkedEnv(t *testing.T) {
	tree, cmd := startMemhog(t, 1)
	token, readable, err := ProcToken(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("ProcToken: %v", err)
	}
	if !readable {
		t.Skip("this kernel withholds the helper's environment")
	}
	if token == "" || token != tree.Token() {
		t.Errorf("ProcToken = %q, tree.Token() = %q", token, tree.Token())
	}
}

func TestTree_Leader(t *testing.T) {
	tree, cmd := startMemhog(t, 1)
	if tree.Leader() != cmd.Process.Pid {
		t.Errorf("Leader = %d, want %d", tree.Leader(), cmd.Process.Pid)
	}
}
