// SPDX-License-Identifier: AGPL-3.0-or-later

package stall

import (
	"context"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"
)

// countingCPU is a CPUSource that counts its reads.
type countingCPU struct {
	mu    sync.Mutex
	reads int
}

func (c *countingCPU) CPUTime() (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return 0, nil
}

func (c *countingCPU) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// setSupported makes Start treat this platform's CPU time as readable or not
// for the rest of the test, and gives it a fresh once-per-process INFO line.
func setSupported(t *testing.T, supported bool) {
	t.Helper()
	savedSupported, savedOnce := cpuTimeSupported, unsupportedOnce
	cpuTimeSupported, unsupportedOnce = supported, new(sync.Once)
	t.Cleanup(func() { cpuTimeSupported, unsupportedOnce = savedSupported, savedOnce })
}

// startUntilExit starts a watch that is never ticked and returns its stop
// function and a channel closed when its goroutine ends.
func startUntilExit(t *testing.T, exited <-chan struct{}) (stop func(), done <-chan struct{}) {
	t.Helper()
	setSupported(t, true)
	ended := make(chan struct{})
	cfg := Config{Timeout: time.Hour, Interval: time.Second, Ticks: make(chan time.Time), onExit: func() { close(ended) }}
	stalled, stop := Start(context.Background(), cfg, &countingCPU{}, &Activity{}, exited)
	if stalled == nil {
		t.Fatal("Start returned no channel")
	}
	return stop, ended
}

func wantEnded(t *testing.T, done <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("the watch kept running after %s", why)
	}
}

// TestStart_NoTimeoutNeverFires checks that a zero or negative timeout starts
// nothing.
func TestStart_NoTimeoutNeverFires(t *testing.T) {
	setSupported(t, true)
	for _, timeout := range []time.Duration{0, -time.Second} {
		stalled, stop := Start(context.Background(), Config{Timeout: timeout}, &countingCPU{}, &Activity{}, make(chan struct{}))
		stop()
		if stalled != nil {
			t.Fatalf("Timeout %v: a watch with no timeout returned a channel", timeout)
		}
	}
}

// TestStart_StopEndsTheWatch checks that stop ends the watch goroutine.
func TestStart_StopEndsTheWatch(t *testing.T) {
	stop, done := startUntilExit(t, make(chan struct{}))
	stop()
	wantEnded(t, done, "stop")
}

// TestStart_ProcessExitEndsTheWatch checks that the watch ends when the process
// exits, not only when stop is called.
func TestStart_ProcessExitEndsTheWatch(t *testing.T) {
	exited := make(chan struct{})
	stop, done := startUntilExit(t, exited)
	defer stop()
	close(exited)
	wantEnded(t, done, "the process exited")
}

// TestStart_UnsupportedPlatformStartsNothing checks that where a tree's CPU
// time cannot be read, Start returns a channel that never fires and never
// reads the source, and that the one INFO line saying so is logged once per
// process, not once per watch.
func TestStart_UnsupportedPlatformStartsNothing(t *testing.T) {
	setSupported(t, false)
	const msg = "stall detection unavailable on this platform"
	log := &recorder{}
	cpu := &countingCPU{}
	for i := range 2 {
		cfg := threeSamples
		cfg.Logger = slog.New(log)
		stalled, stop := Start(context.Background(), cfg, cpu, &Activity{}, make(chan struct{}))
		stop()
		if stalled != nil {
			t.Fatalf("watch %d: an unsupported platform returned a channel", i)
		}
	}
	if got := cpu.count(); got != 0 {
		t.Errorf("the source was read %d times, want none", got)
	}
	if got := log.messages(slog.LevelWarn); len(got) != 0 {
		t.Errorf("WARN lines = %q, want none", got)
	}
	if got := log.messages(slog.LevelInfo); len(got) != 1 || got[0] != msg {
		t.Fatalf("INFO lines across two watches = %q, want %q once", got, msg)
	}
	if got := log.attrs(msg)["os"].String(); got != runtime.GOOS {
		t.Errorf("os = %q, want %q", got, runtime.GOOS)
	}
}
