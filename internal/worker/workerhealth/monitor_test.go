// SPDX-License-Identifier: AGPL-3.0-or-later

package workerhealth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
)

// fakeClock is a settable clock for the fault cooldown.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// hungStat is a StatFunc that blocks until released, counting its calls.
type hungStat struct {
	calls   atomic.Int32
	release chan struct{}
	once    sync.Once
}

func newHungStat(t *testing.T) *hungStat {
	t.Helper()
	h := &hungStat{release: make(chan struct{})}
	// The abandoned check is left behind on purpose; unblock it when the
	// test ends so it does not outlive the test.
	t.Cleanup(h.unblock)
	return h
}

func (h *hungStat) stat(string) error {
	h.calls.Add(1)
	<-h.release
	return nil
}

func (h *hungStat) unblock() { h.once.Do(func() { close(h.release) }) }

func pathConfig(paths ...string) workerconfig.HealthConfig {
	return workerconfig.HealthConfig{
		RequiredPaths: paths,
		CheckInterval: 20 * time.Millisecond,
		CheckTimeout:  200 * time.Millisecond,
	}
}

// waitFor polls cond until it holds or d passes.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// runMonitor starts m.Run and stops it when the test ends, failing the test if
// Run does not return.
func runMonitor(t *testing.T, m *Monitor) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after its context was canceled")
		}
	})
}

func TestMonitor_HungStatTimesOut(t *testing.T) {
	h := newHungStat(t)
	cfg := pathConfig("/mnt/projects")
	m := New(cfg, h.stat, nil, nil)

	start := time.Now()
	runMonitor(t, m)
	want := "/mnt/projects: stat timed out after 200ms"
	waitFor(t, 2*time.Second, "the timeout verdict", func() bool { return m.Reason() == want })
	if elapsed := time.Since(start); elapsed > cfg.CheckTimeout+time.Second {
		t.Errorf("timeout reported after %v, want within %v", elapsed, cfg.CheckTimeout+time.Second)
	}
}

func TestMonitor_HungStatDoesNotPileUp(t *testing.T) {
	h := newHungStat(t)
	cfg := pathConfig("/mnt/projects")
	cfg.CheckTimeout = 30 * time.Millisecond
	m := New(cfg, h.stat, nil, nil)
	rounds := make(chan struct{}, 16)
	m.onRound = func() { rounds <- struct{}{} }

	runMonitor(t, m)
	for i := range 3 {
		select {
		case <-rounds:
		case <-time.After(5 * time.Second):
			t.Fatalf("check round %d did not run", i+1)
		}
	}
	if n := h.calls.Load(); n != 1 {
		t.Fatalf("stat started %d times over three intervals with a hung check, want 1", n)
	}
	if got, want := m.Reason(), "/mnt/projects: stat timed out after 30ms"; got != want {
		t.Errorf("Reason() = %q, want %q", got, want)
	}
}

// slowStat is a StatFunc whose first call blocks until released and returns
// firstErr; every later call returns at once with nil.
type slowStat struct {
	calls    atomic.Int32
	returned chan struct{}
	release  chan struct{}
	once     sync.Once
	firstErr error
}

func (s *slowStat) unblock() { s.once.Do(func() { close(s.release) }) }

func newSlowStat(t *testing.T, firstErr error) *slowStat {
	t.Helper()
	s := &slowStat{returned: make(chan struct{}), release: make(chan struct{}), firstErr: firstErr}
	t.Cleanup(s.unblock)
	return s
}

func (s *slowStat) stat(string) error {
	if s.calls.Add(1) > 1 {
		return nil
	}
	defer close(s.returned)
	<-s.release
	return s.firstErr
}

// awaitSettled waits for the first (late) check to return and record its
// result.
func (s *slowStat) awaitSettled(t *testing.T, m *Monitor) {
	t.Helper()
	s.unblock()
	select {
	case <-s.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the late check did not return")
	}
	waitFor(t, 2*time.Second, "the late check to be recorded", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return !m.paths[0].inFlight
	})
}

// TestMonitor_LateReturnDoesNotClearThePath: a check that overran
// CheckTimeout does not clear the path when it finally returns cleanly (a
// mount that is slow rather than hung would otherwise read healthy most of
// each interval); the next check that finishes in time does.
func TestMonitor_LateReturnDoesNotClearThePath(t *testing.T) {
	s := newSlowStat(t, nil)
	cfg := pathConfig("/mnt/projects")
	cfg.CheckTimeout = 30 * time.Millisecond
	m := New(cfg, s.stat, nil, nil)
	want := "/mnt/projects: stat timed out after 30ms"

	m.checkOnce(context.Background())
	if got := m.Reason(); got != want {
		t.Fatalf("Reason() = %q, want %q", got, want)
	}
	s.awaitSettled(t, m)
	if got := m.Reason(); got != want {
		t.Fatalf("Reason() after the late clean return = %q, want still %q", got, want)
	}
	m.checkOnce(context.Background())
	if got := m.Reason(); got != "" {
		t.Fatalf("Reason() after a check that finished in time = %q, want healthy", got)
	}
	if n := s.calls.Load(); n != 2 {
		t.Errorf("stat calls = %d, want 2", n)
	}
}

// TestMonitor_LateFailureIsRecorded: a check that overran CheckTimeout and
// then returns an error replaces the timeout with that error.
func TestMonitor_LateFailureIsRecorded(t *testing.T) {
	s := newSlowStat(t, errors.New("stale file handle"))
	cfg := pathConfig("/mnt/projects")
	cfg.CheckTimeout = 30 * time.Millisecond
	m := New(cfg, s.stat, nil, nil)

	m.checkOnce(context.Background())
	s.awaitSettled(t, m)
	if got, want := m.Reason(), "/mnt/projects: stale file handle"; got != want {
		t.Fatalf("Reason() = %q, want %q", got, want)
	}
}

func TestMonitor_Recovers(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	stat := func(string) error {
		if fail.Load() {
			return errors.New("no such file or directory")
		}
		return nil
	}
	m := New(pathConfig("/mnt/projects"), stat, nil, nil)

	m.checkOnce(context.Background())
	if got, want := m.Reason(), "/mnt/projects: no such file or directory"; got != want {
		t.Fatalf("Reason() = %q, want %q", got, want)
	}
	fail.Store(false)
	m.checkOnce(context.Background())
	if got := m.Reason(); got != "" {
		t.Fatalf("Reason() after the path passes = %q, want healthy", got)
	}
}

func TestMonitor_UncheckedPathIsNotHealthy(t *testing.T) {
	m := New(pathConfig("/mnt/projects"), func(string) error { return nil }, nil, nil)
	if got := m.Reason(); got == "" || !strings.HasPrefix(got, "/mnt/projects: ") {
		t.Fatalf("Reason() before the first check = %q, want the path named", got)
	}
	m.checkOnce(context.Background())
	if got := m.Reason(); got != "" {
		t.Fatalf("Reason() after a passing check = %q, want healthy", got)
	}
}

func TestMonitor_FirstFailingPathInOrder(t *testing.T) {
	stat := func(p string) error {
		if p == "/ok" {
			return nil
		}
		return errors.New("gone")
	}
	m := New(pathConfig("/ok", "/b", "/c"), stat, nil, nil)
	m.checkOnce(context.Background())
	if got, want := m.Reason(), "/b: gone"; got != want {
		t.Fatalf("Reason() = %q, want %q", got, want)
	}
}

func faultConfig() workerconfig.HealthConfig {
	return workerconfig.HealthConfig{FaultLimit: 3, FaultCooldown: 10 * time.Minute}
}

func TestMonitor_Faults(t *testing.T) {
	t.Run("three in a row", func(t *testing.T) {
		clk := newFakeClock()
		m := New(faultConfig(), nil, clk.Now, nil)
		m.ObserveOutcome(true, "a")
		m.ObserveOutcome(true, "b")
		if got := m.Reason(); got != "" {
			t.Fatalf("Reason() after two faults = %q, want healthy", got)
		}
		m.ObserveOutcome(true, "x")
		if got, want := m.Reason(), "3 worker faults in a row"; got != want {
			t.Fatalf("Reason() = %q, want %q", got, want)
		}
	})
	t.Run("a job outcome resets the count", func(t *testing.T) {
		m := New(faultConfig(), nil, newFakeClock().Now, nil)
		m.ObserveOutcome(true, "x")
		m.ObserveOutcome(true, "x")
		m.ObserveOutcome(false, "exit 1")
		m.ObserveOutcome(true, "x")
		m.ObserveOutcome(true, "x")
		if got := m.Reason(); got != "" {
			t.Fatalf("Reason() = %q, want healthy: the job failure in between resets the count", got)
		}
	})
	t.Run("a success resets the count", func(t *testing.T) {
		m := New(faultConfig(), nil, newFakeClock().Now, nil)
		m.ObserveOutcome(true, "x")
		m.ObserveOutcome(true, "x")
		m.ObserveOutcome(false, "")
		m.ObserveOutcome(true, "x")
		if got := m.Reason(); got != "" {
			t.Fatalf("Reason() = %q, want healthy", got)
		}
	})
	t.Run("healthy after the cooldown, counter at zero", func(t *testing.T) {
		clk := newFakeClock()
		m := New(faultConfig(), nil, clk.Now, nil)
		for range 3 {
			m.ObserveOutcome(true, "x")
		}
		clk.Advance(10*time.Minute - time.Second)
		if m.Reason() == "" {
			t.Fatal("healthy before the cooldown ended")
		}
		clk.Advance(time.Second)
		if got := m.Reason(); got != "" {
			t.Fatalf("Reason() after the cooldown = %q, want healthy", got)
		}
		m.ObserveOutcome(true, "y")
		m.ObserveOutcome(true, "y")
		if got := m.Reason(); got != "" {
			t.Fatalf("Reason() = %q after two faults following the cooldown, want healthy (counter restarts at 0)", got)
		}
		m.ObserveOutcome(true, "y")
		if got, want := m.Reason(), "3 worker faults in a row"; got != want {
			t.Fatalf("Reason() = %q, want %q", got, want)
		}
	})
	t.Run("counting restarts after the cooldown without a Reason call", func(t *testing.T) {
		clk := newFakeClock()
		m := New(faultConfig(), nil, clk.Now, nil)
		for range 3 {
			m.ObserveOutcome(true, "x")
		}
		m.ObserveOutcome(true, "during") // still in force: not counted
		clk.Advance(10 * time.Minute)
		for range 3 {
			m.ObserveOutcome(true, "after")
		}
		if got, want := m.Reason(), "3 worker faults in a row"; got != want {
			t.Fatalf("Reason() = %q, want %q", got, want)
		}
	})
	t.Run("the reason names the configured limit", func(t *testing.T) {
		cfg := faultConfig()
		cfg.FaultLimit = 1
		m := New(cfg, nil, newFakeClock().Now, nil)
		m.ObserveOutcome(true, "boom")
		if got, want := m.Reason(), "1 worker faults in a row"; got != want {
			t.Fatalf("Reason() = %q, want %q", got, want)
		}
	})
}

// TestMonitor_FaultReasonQuotesNoMessage: the fault verdict, which every
// caller who may read workers sees as health_reason, names only the count. A
// worker fault's message can carry another owner's paths, so it goes to the
// worker's own log line, which operators read through diagnostics.
func TestMonitor_FaultReasonQuotesNoMessage(t *testing.T) {
	var logs bytes.Buffer
	m := New(faultConfig(), nil, newFakeClock().Now, slog.New(slog.NewTextHandler(&logs, nil)))
	const secret = "/projects/alice/secret_shot/plugin.so: cannot open shared object file"
	for range 3 {
		m.ObserveOutcome(true, secret)
	}
	for name, got := range map[string]string{"Reason": m.Reason(), "ReportedReason": m.ReportedReason()} {
		if got != "3 worker faults in a row" {
			t.Errorf("%s() = %q, want %q", name, got, "3 worker faults in a row")
		}
	}
	line := logs.String()
	if !strings.Contains(line, "level=WARN") || !strings.Contains(line, "last_fault=") || !strings.Contains(line, secret) {
		t.Errorf("log = %q, want a WARN line carrying last_fault=%q", line, secret)
	}
}

func TestMonitor_PathFailureOutranksFaults(t *testing.T) {
	cfg := pathConfig("/mnt/projects")
	cfg.FaultLimit = 3
	cfg.FaultCooldown = 10 * time.Minute
	m := New(cfg, func(string) error { return errors.New("gone") }, newFakeClock().Now, nil)
	for range 3 {
		m.ObserveOutcome(true, "x")
	}
	m.checkOnce(context.Background())
	if got, want := m.Reason(), "/mnt/projects: gone"; got != want {
		t.Fatalf("Reason() = %q, want the path failure %q", got, want)
	}
}

func TestMonitor_Off(t *testing.T) {
	var calls atomic.Int32
	stat := func(string) error {
		calls.Add(1)
		return errors.New("never called")
	}
	m := New(workerconfig.HealthConfig{CheckInterval: time.Millisecond, CheckTimeout: time.Millisecond}, stat, nil, nil)
	for range 10 {
		m.ObserveOutcome(true, "x")
	}
	if got := m.Reason(); got != "" {
		t.Fatalf("Reason() = %q, want healthy with no paths and fault_limit 0", got)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return at once with nothing to check")
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("stat called %d times, want 0", n)
	}
}

func TestMonitor_RunReturnsAtOnceWithOnlyFaultCounting(t *testing.T) {
	m := New(faultConfig(), nil, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return at once with no paths to check")
	}
}

func TestDefaultStat(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "full")
	if err := os.Mkdir(full, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(full, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o750); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"empty directory", empty, false},
		{"directory with entries", full, false},
		{"missing", filepath.Join(dir, "missing"), true},
		{"a file, not a directory", file, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := DefaultStat(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("DefaultStat(%s) = %v, want error %v", tt.path, err, tt.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), tt.path) {
				t.Errorf("error %q repeats the path, which the reason already names", err)
			}
		})
	}
}

// TestMonitor_ReportedReasonBeforeFirstCheck pins that a required path not yet
// checked keeps the worker from taking work (Reason) but is not reported to
// the server as unhealthy (ReportedReason): it is not a fault, and reporting
// it would mark every worker unhealthy for a moment at each start.
func TestMonitor_ReportedReasonBeforeFirstCheck(t *testing.T) {
	failing := map[string]bool{"/b": true}
	stat := func(p string) error {
		if failing[p] {
			return errors.New("gone")
		}
		return nil
	}
	t.Run("unchecked is not reported", func(t *testing.T) {
		m := New(pathConfig("/a"), stat, newFakeClock().Now, nil)
		if m.Reason() == "" {
			t.Fatal("Reason() is healthy before the first check, want the lease gate closed")
		}
		if got := m.ReportedReason(); got != "" {
			t.Fatalf("ReportedReason() = %q before the first check, want none", got)
		}
	})
	t.Run("a fault verdict is reported while a path is unchecked", func(t *testing.T) {
		cfg := pathConfig("/a")
		cfg.FaultLimit, cfg.FaultCooldown = 1, time.Hour
		m := New(cfg, stat, newFakeClock().Now, nil)
		m.ObserveOutcome(true, "boom")
		if got, want := m.ReportedReason(), "1 worker faults in a row"; got != want {
			t.Fatalf("ReportedReason() = %q, want %q", got, want)
		}
	})
	t.Run("after the check, a failing path is reported", func(t *testing.T) {
		m := New(pathConfig("/a", "/b"), stat, newFakeClock().Now, nil)
		m.checkOnce(context.Background())
		if got, want := m.ReportedReason(), "/b: gone"; got != want {
			t.Fatalf("ReportedReason() = %q, want %q", got, want)
		}
		if got := m.Reason(); got != m.ReportedReason() {
			t.Fatalf("Reason() = %q differs from ReportedReason() once every path is checked", got)
		}
	})
}

// changedFired reports whether ch has been closed.
func changedFired(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestMonitor_ChangedOnPathFlip(t *testing.T) {
	var fail atomic.Bool
	stat := func(string) error {
		if fail.Load() {
			return errors.New("gone")
		}
		return nil
	}
	m := New(pathConfig("/mnt/projects"), stat, nil, nil)

	ch := m.Changed()
	m.checkOnce(context.Background())
	if !changedFired(ch) {
		t.Fatal("Changed() not closed by the first check")
	}
	ch = m.Changed()
	fail.Store(true)
	m.checkOnce(context.Background())
	if !changedFired(ch) {
		t.Fatal("Changed() not closed when the path failed")
	}
	ch = m.Changed()
	fail.Store(false)
	m.checkOnce(context.Background())
	if !changedFired(ch) {
		t.Fatal("Changed() not closed when the path recovered")
	}
}

func TestMonitor_ChangedOnTripAndCooldownEnd(t *testing.T) {
	clk := newFakeClock()
	m := New(faultConfig(), nil, clk.Now, nil)
	var armed time.Duration
	var fire func()
	m.afterFunc = func(d time.Duration, f func()) *time.Timer {
		armed, fire = d, f
		return nil
	}

	ch := m.Changed()
	m.ObserveOutcome(true, "a")
	m.ObserveOutcome(true, "b")
	if changedFired(ch) || fire != nil {
		t.Fatal("signaled or armed before the limit")
	}
	m.ObserveOutcome(true, "c")
	if !changedFired(ch) {
		t.Fatal("Changed() not closed when the verdict tripped")
	}
	if armed != 10*time.Minute || fire == nil {
		t.Fatalf("armed = %v (fire set: %v), want the 10m cooldown armed", armed, fire != nil)
	}

	ch = m.Changed()
	clk.Advance(10 * time.Minute)
	fire()
	if !changedFired(ch) {
		t.Fatal("Changed() not closed when the cooldown ended")
	}
	if got := m.Reason(); got != "" {
		t.Fatalf("Reason() after the cooldown = %q, want healthy", got)
	}

	// An early firing changes nothing.
	for range 3 {
		m.ObserveOutcome(true, "x")
	}
	ch = m.Changed()
	fire()
	if changedFired(ch) || m.Reason() == "" {
		t.Fatal("a cooldown timer firing early ended the verdict")
	}
}

func TestMonitor_NoChangeOnSameVerdict(t *testing.T) {
	m := New(pathConfig("/mnt/projects"), func(string) error { return errors.New("gone") }, nil, nil)
	m.checkOnce(context.Background())
	ch := m.Changed()
	m.checkOnce(context.Background())
	m.checkOnce(context.Background())
	if changedFired(ch) {
		t.Fatal("Changed() closed by a check that left the verdict as it was")
	}
}
