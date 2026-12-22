// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin || windows

package memwatch

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/memhog"
	"github.com/uberware/sqi/internal/worker/proctree"
)

func TestMain(m *testing.M) {
	memhog.MaybeRun()
	os.Exit(m.Run())
}

// startTree starts a memory hog of mb MiB as a supervised, marked tree and
// returns once it reports ready. The tree is killed when the test ends.
func startTree(t *testing.T, mb int, extra ...string) (*proctree.Tree, *exec.Cmd) {
	t.Helper()
	cmd := memhog.Command(mb, extra...)
	cmd.Env = proctree.MarkEnv(cmd.Env)
	proctree.Configure(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tree, err := proctree.Supervise(cmd)
	if err != nil {
		cmd.Process.Kill() //nolint:errcheck // already failing with a more useful error
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tree.Kill()    //nolint:errcheck // cleanup
		cmd.Wait()     //nolint:errcheck // cleanup
		tree.Release() //nolint:errcheck // cleanup
	})
	if err := memhog.WaitLine(out, memhog.Ready, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	return tree, cmd
}

func realSampler(t *testing.T) *Sampler {
	t.Helper()
	s := New(Config{Ticks: make(chan time.Time)})
	if s == nil {
		t.Skip("no memory sampler on this platform")
	}
	return s
}

func TestMeter_RealGrandchildHoldingMemory(t *testing.T) {
	s := realSampler(t)
	tree, _ := startTree(t, 200, memhog.EnvSpawn+"=child")
	m := s.NewMeter()
	m.Add(tree)
	s.tick()
	peak, ok := m.Close()
	if !ok || peak < 200*mib {
		t.Errorf("peak = %d MiB (ok %v), want ≥ 200 MiB held by the child", peak/mib, ok)
	}
}
