// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin

package memwatch

import (
	"testing"

	"github.com/uberware/sqi/internal/worker/memhog"
)

// The detached hog holds 5 s on its own and is then gone; it is outside the
// tree's group, so the tree's kill does not reach it.
const daemonHold = memhog.EnvHold + "=5s"

func TestMeter_RealSetsidDaemonCountedAfterLauncherExits(t *testing.T) {
	s := realSampler(t)
	tree, cmd := startTree(t, 200, memhog.EnvSpawn+"=detach", memhog.EnvParentHold+"=1500ms", daemonHold)
	m := s.NewMeter()
	m.Add(tree)
	s.tick() // sees the daemon as the launcher's child
	if err := cmd.Wait(); err != nil {
		t.Fatalf("launcher: %v", err)
	}
	m.ActionExited(tree)
	m.mu.Lock()
	m.peak = 0 // only what is counted from here on
	m.mu.Unlock()
	s.tick()
	peak, ok := m.Close()
	if !ok || peak < 200*mib {
		t.Errorf("peak after the launcher exited = %d MiB (ok %v), want ≥ 200 MiB held by the daemon", peak/mib, ok)
	}
}

func TestMeter_RealTokenScanAdoptsDaemonNeverSeen(t *testing.T) {
	s := realSampler(t)
	tree, cmd := startTree(t, 200, memhog.EnvSpawn+"=detach", daemonHold)
	m := s.NewMeter()
	m.addGroup(tree, tree.Leader(), tree.Token()) // as Add, but the daemon already exists...
	if err := cmd.Wait(); err != nil {
		t.Fatalf("launcher: %v", err)
	}
	m.mu.Lock()
	m.peak, m.floor, m.measured = 0, 0, false // ...so forget the reading Add took while it was a child
	m.trees[tree].known = map[procKey]bool{}
	m.mu.Unlock()
	m.ActionExited(tree)
	s.tick()
	peak, ok := m.Close()
	if !ok || peak < 200*mib {
		t.Errorf("peak = %d MiB (ok %v), want ≥ 200 MiB from the adopted daemon", peak/mib, ok)
	}
}
