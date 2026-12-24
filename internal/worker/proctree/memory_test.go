// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin || windows

package proctree

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/memhog"
)

func TestMain(m *testing.M) {
	memhog.MaybeRun()
	os.Exit(m.Run())
}

const mib = 1 << 20

// startMemhog runs this test binary as a memory hog of mb MiB, supervised as a
// task tree with a marked environment, and returns once it reports ready (and,
// with memhog.EnvFree set, freed). The tree is killed when the test ends.
func startMemhog(t *testing.T, mb int, extra ...string) (*Tree, *exec.Cmd) {
	t.Helper()
	cmd := memhog.Command(mb, extra...)
	cmd.Env = MarkEnv(cmd.Env)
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
		cmd.Process.Kill() //nolint:errcheck // already failing with a more useful error
		t.Fatalf("Supervise: %v", err)
	}
	t.Cleanup(func() {
		tree.Kill()    //nolint:errcheck // cleanup
		cmd.Wait()     //nolint:errcheck // cleanup
		tree.Release() //nolint:errcheck // cleanup
	})
	want := memhog.Ready
	if slices.Contains(extra, memhog.EnvFree+"=1") {
		want = memhog.Freed
	}
	if err := memhog.WaitLine(stdout, want, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	return tree, cmd
}

func TestMemorySupported(t *testing.T) {
	if !MemorySupported {
		t.Fatal("MemorySupported is false on a supported platform")
	}
}

func TestSumCommit_ReportsAProcessItCannotRead(t *testing.T) {
	cur, err := sumCommit([]uint32{1, 2, 3}, func(pid uint32) (uint64, error) {
		switch pid {
		case 2:
			return 0, fmt.Errorf("open: %w", ErrGone)
		case 3:
			return 0, errors.New("access is denied")
		}
		return 10, nil
	})
	if cur != 10 {
		t.Errorf("cur = %d, want 10", cur)
	}
	if !errors.Is(err, ErrPartial) || !strings.Contains(err.Error(), "process 3") {
		t.Errorf("err = %v, want ErrPartial naming process 3", err)
	}
	if _, err := sumCommit([]uint32{2}, func(uint32) (uint64, error) { return 0, ErrGone }); err != nil {
		t.Errorf("err for an exited process = %v, want nil", err)
	}
}
