// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration && unix

package integration

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/memhog"
	"github.com/uberware/sqi/internal/worker/memwatch"
	"github.com/uberware/sqi/internal/worker/proctree"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/session"
)

// TestIsolation_PeakMemoryCountsOtherAccount checks that an attempt's peak
// memory counts what its environment leaves running as the run-as-user
// account: the onEnter action, run as render-a, starts a 200 MiB holder in a
// session of its own and exits, so the worker (root) must find the holder in
// another account's process table and read its memory.
func TestIsolation_PeakMemoryCountsOtherAccount(t *testing.T) {
	requireRoot(t)
	if !proctree.MemorySupported {
		t.Skip("memory measurement is not supported on this platform")
	}
	hog := hogBinaryForOtherAccount(t)
	dataDir := isolatedDataDir(t)
	mgr := session.NewManager(filepath.Join(dataDir, "sessions"), false, newRealProvider(t),
		workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, testLogger())

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sampler := memwatch.New(memwatch.Config{Logger: testLogger()})
	go sampler.Run(ctx)
	meter := sampler.NewMeter()

	msg := &protocol.AssignMsg{
		JobID:     "job-" + t.Name(),
		TaskID:    "task-1",
		AttemptID: "attempt-1",
		Isolation: &protocol.IsolationSpec{User: renderAUser},
		Environments: []protocol.AssignEnvironment{{
			Name: "license-daemon",
			OnEnter: &protocol.Action{
				Command: hog,
				Args: []string{
					"memhog", memhog.EnvMB + "=200", memhog.EnvSpawn + "=detach", memhog.EnvHold + "=6s",
				},
			},
		}},
	}
	sess, err := mgr.Create(ctx, msg, session.WithMeter(meter))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { mgr.Cleanup(context.Background(), sess, true) })

	// The holder outlives the action; give the sampler a tick or two of it.
	time.Sleep(2 * memwatch.Interval)
	peak, ok := meter.Close()
	const mib = 1 << 20
	if !ok || peak < 200*mib {
		t.Errorf("peak = %d MiB (ok %v), want ≥ 200 MiB from the holder render-a's environment left running", peak/mib, ok)
	}
}

// hogBinaryForOtherAccount copies this test binary where render-a can run it,
// as a [memhog] helper.
func hogBinaryForOtherAccount(t *testing.T) string {
	t.Helper()
	dir := isolatedDataDir(t)
	dst := filepath.Join(dir, "memhog")
	src, err := os.Open(testBinary(t))
	if err != nil {
		t.Fatalf("open the test binary: %v", err)
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatalf("create the copy: %v", err)
	}
	if _, err := io.Copy(out, src); err != nil {
		t.Fatalf("copy the test binary: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close the copy: %v", err)
	}
	return dst
}
