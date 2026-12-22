// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package memwatch

import (
	"testing"

	"github.com/uberware/sqi/internal/worker/memhog"
)

func TestMeter_RealBackgroundChildCountedAfterLauncherExits(t *testing.T) {
	s := realSampler(t)
	tree, cmd := startTree(t, 200, memhog.EnvSpawn+"=detach", memhog.EnvHold+"=5s")
	m := s.NewMeter()
	m.Add(tree)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("launcher: %v", err)
	}
	if err := tree.Release(); err != nil {
		t.Fatal(err)
	}
	m.ActionExited(tree)
	m.mu.Lock()
	m.peak, m.floor = 0, 0
	m.mu.Unlock()
	s.tick()
	m.mu.Lock()
	got := m.peak
	m.mu.Unlock()
	if got < 200*mib {
		t.Errorf("job total after the launcher exited = %d MiB, want ≥ 200 MiB", got/mib)
	}
	m.Close()
}
