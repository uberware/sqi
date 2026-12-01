// SPDX-License-Identifier: AGPL-3.0-or-later

package stall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeCPU returns a scripted sequence of readings. Past the end of the script it
// repeats the last one.
type fakeCPU struct {
	mu     sync.Mutex
	script []reading
	next   int
}

type reading struct {
	cpu time.Duration
	err error
}

func (f *fakeCPU) CPUTime() (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.next
	if i >= len(f.script) {
		i = len(f.script) - 1
	} else {
		f.next++
	}
	return f.script[i].cpu, f.script[i].err
}

func cpus(ds ...time.Duration) *fakeCPU {
	f := &fakeCPU{}
	for _, d := range ds {
		f.script = append(f.script, reading{cpu: d})
	}
	return f
}

// rising builds n+1 readings (the baseline plus n samples) that grow by step each.
func rising(n int, step time.Duration) *fakeCPU {
	ds := make([]time.Duration, n+1)
	for i := range ds {
		ds[i] = time.Duration(i) * step
	}
	return cpus(ds...)
}

// recorder is a slog.Handler that keeps every record.
type recorder struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (*recorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec)
	return nil
}

func (r *recorder) WithAttrs([]slog.Attr) slog.Handler { return r }

func (r *recorder) WithGroup(string) slog.Handler { return r }

func (r *recorder) messages(level slog.Level) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, rec := range r.recs {
		if rec.Level == level {
			out = append(out, rec.Message)
		}
	}
	return out
}

func (r *recorder) attrs(msg string) map[string]slog.Value {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]slog.Value{}
	for _, rec := range r.recs {
		if rec.Message != msg {
			continue
		}
		rec.Attrs(func(a slog.Attr) bool {
			out[a.Key] = a.Value
			return true
		})
	}
	return out
}

// harness drives a watcher tick by tick and waits for each tick to be handled.
type harness struct {
	t         *testing.T
	ticks     chan time.Time
	processed chan struct{}
	stalled   <-chan struct{}
	exited    chan struct{}
	cancel    context.CancelFunc
	log       *recorder
}

func start(t *testing.T, cfg Config, cpu CPUSource, act *Activity) *harness {
	t.Helper()
	h := &harness{
		t:         t,
		ticks:     make(chan time.Time),
		processed: make(chan struct{}, 1),
		exited:    make(chan struct{}),
		log:       &recorder{},
	}
	cfg.Ticks = h.ticks
	cfg.Logger = slog.New(h.log)
	cfg.afterTick = func() { h.processed <- struct{}{} }
	cfg.onExit = func() { close(h.exited) }
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	t.Cleanup(cancel)
	h.stalled = Watch(ctx, cfg, cpu, act)
	return h
}

// tick delivers one tick and returns once the watcher has finished handling it.
func (h *harness) tick() {
	h.t.Helper()
	h.tickAt(time.Now())
}

func (h *harness) tickAt(at time.Time) {
	h.t.Helper()
	h.ticks <- at
	<-h.processed
}

func (h *harness) fired() bool {
	select {
	case <-h.stalled:
		return true
	default:
		return false
	}
}

func (h *harness) wantOpen(after string) {
	h.t.Helper()
	if h.fired() {
		h.t.Fatalf("stalled too early: %s", after)
	}
}

func (h *harness) wantFired(after string) {
	h.t.Helper()
	if !h.fired() {
		h.t.Fatalf("did not stall: %s", after)
	}
}

func TestWatch_FiresAfterConsecutiveFlatSamples(t *testing.T) {
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, cpus(5*time.Second), &Activity{})
	h.tick() // baseline
	h.wantOpen("baseline")
	h.tick()
	h.tick()
	h.wantOpen("2 flat samples")
	h.tick()
	h.wantFired("3 flat samples")
}

func TestWatch_CPUChangeResets(t *testing.T) {
	s := 5 * time.Second
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second},
		cpus(s, s, s, s+300*time.Millisecond), &Activity{})
	h.tick() // baseline
	h.tick() // flat 1
	h.tick() // flat 2
	h.tick() // moved
	h.tick() // flat 1
	h.tick() // flat 2
	h.wantOpen("2 flat after the move")
	h.tick() // flat 3
	h.wantFired("3 flat after the move")
}

func TestWatch_BelowOnePercentIsFlat(t *testing.T) {
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, rising(10, 299*time.Millisecond), &Activity{})
	h.tick() // baseline
	h.tick()
	h.tick()
	h.wantOpen("2 samples")
	h.tick()
	h.wantFired("3 samples under 1%")
}

func TestWatch_OnePercentIsMoved(t *testing.T) {
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, rising(10, 300*time.Millisecond), &Activity{})
	for range 11 {
		h.tick()
		h.wantOpen("exactly 1% per sample")
	}
}

func TestWatch_ThresholdScalesWithInterval(t *testing.T) {
	tests := []struct {
		name string
		step time.Duration
		want bool
	}{
		{"10ms per 1s tick is moved", 10 * time.Millisecond, false},
		{"9ms per 1s tick is flat", 9 * time.Millisecond, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := start(t, Config{Timeout: 3 * time.Second, Interval: time.Second}, rising(10, tc.step), &Activity{})
			for range 11 {
				h.tick()
				if h.fired() {
					break
				}
			}
			if got := h.fired(); got != tc.want {
				t.Fatalf("fired = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWatch_CPUDecreaseCountsAsMoved(t *testing.T) {
	s := time.Second
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second},
		cpus(10*s, 10*s, 7*s, 7*s, 7*s, 7*s), &Activity{})
	h.tick() // baseline 10s
	h.tick() // 10s: flat 1
	h.tick() // 7s: decrease, moved
	h.tick() // flat 1
	h.tick() // flat 2
	h.wantOpen("2 flat after the decrease")
	h.tick() // flat 3
	h.wantFired("3 flat after the decrease")
}

func TestWatch_OutputResets(t *testing.T) {
	act := &Activity{}
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, cpus(5*time.Second), act)
	h.tick() // baseline
	h.tick() // flat 1
	if _, err := act.Reader(strings.NewReader("x")).Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	h.tick() // output: moved
	h.tick() // flat 1
	h.tick() // flat 2
	h.wantOpen("2 flat after output")
	h.tick() // flat 3
	h.wantFired("3 flat after output")
}

func TestActivity_CountsBytesWithoutNewline(t *testing.T) {
	var act Activity
	r := act.Reader(strings.NewReader("frame=  10\r"))
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	if got := act.Bytes(); got != 11 {
		t.Fatalf("Bytes = %d, want 11", got)
	}
}

func TestWatch_ReadErrorsNeverStall(t *testing.T) {
	cpu := &fakeCPU{script: []reading{{err: syscall.EPERM}}}
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, cpu, &Activity{})
	for range 10 {
		h.tick()
		h.wantOpen("read error")
	}
	if got := h.log.messages(slog.LevelWarn); len(got) != 1 {
		t.Fatalf("WARN lines = %q, want exactly one", got)
	}
	if got := h.log.messages(slog.LevelDebug); len(got) != 10 {
		t.Fatalf("DEBUG lines = %d, want one per failed read (10)", len(got))
	}
}

func TestWatch_OneTickAfterLongGapIsOneSample(t *testing.T) {
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, cpus(5*time.Second), &Activity{})
	base := time.Now()
	h.tickAt(base)                       // baseline
	h.tickAt(base.Add(30 * time.Second)) // flat 1
	h.tickAt(base.Add(2 * time.Hour))    // flat 2, however late
	h.wantOpen("a late tick is one sample")
	h.tickAt(base.Add(2*time.Hour + 30*time.Second)) // flat 3
	h.wantFired("third sample")
}

func TestWatch_FiringLogsDiagnostics(t *testing.T) {
	s := time.Second
	h := start(t, Config{
		Timeout: 90 * time.Second, Interval: 30 * time.Second,
		Attrs: []slog.Attr{slog.String("task_id", "t1")},
	}, cpus(s, s+250*time.Millisecond), &Activity{})
	for range 4 { // baseline, then three flat samples
		h.tick()
	}
	h.wantFired("flat run")
	const msg = "stall: no CPU time or output"
	if got := h.log.messages(slog.LevelWarn); len(got) != 1 || got[0] != msg {
		t.Fatalf("WARN lines = %q", got)
	}
	attrs := h.log.attrs(msg)
	if got := attrs["task_id"].String(); got != "t1" {
		t.Errorf("task_id = %q", got)
	}
	if got := attrs["timeout"].Duration(); got != 90*time.Second {
		t.Errorf("timeout = %v", got)
	}
	if got := attrs["max_cpu_delta"].Duration(); got != 250*time.Millisecond {
		t.Errorf("max_cpu_delta = %v, want 250ms", got)
	}
	if _, ok := attrs["last_active"]; !ok {
		t.Error("last_active missing")
	}
}

func TestWatch_ZeroTimeoutNeverFires(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		if ch := Watch(context.Background(), Config{Timeout: timeout}, cpus(0), &Activity{}); ch != nil {
			t.Fatalf("Timeout %v: channel = %v, want nil", timeout, ch)
		}
	}
}

func TestWatch_StopsOnContextDone(t *testing.T) {
	h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, cpus(0), &Activity{})
	h.tick()
	h.cancel()
	select {
	case <-h.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("watcher goroutine did not exit after the context ended")
	}
	h.wantOpen("canceled")
}

// TestWatch_UnsupportedPlatformEndsTheWatch checks that a CPU source that
// cannot read CPU time on this platform ends the watch at its first read,
// without firing, and that the one INFO line saying so is logged once per
// process, not once per watch.
func TestWatch_UnsupportedPlatformEndsTheWatch(t *testing.T) {
	saved := unsupportedOnce
	unsupportedOnce = new(sync.Once)
	t.Cleanup(func() { unsupportedOnce = saved })

	const msg = "stall detection unavailable on this platform"
	var infos []string
	for i := range 2 {
		cpu := &fakeCPU{script: []reading{{err: fmt.Errorf("read: %w", errors.ErrUnsupported)}}}
		h := start(t, Config{Timeout: 90 * time.Second, Interval: 30 * time.Second}, cpu, &Activity{})
		h.tick()
		select {
		case <-h.exited:
		case <-time.After(10 * time.Second):
			t.Fatalf("watch %d kept running on an unsupported platform", i)
		}
		h.wantOpen("unsupported platform")
		if got := h.log.messages(slog.LevelWarn); len(got) != 0 {
			t.Errorf("watch %d logged WARN lines %q", i, got)
		}
		infos = append(infos, h.log.messages(slog.LevelInfo)...)
		if i == 0 {
			if got := h.log.attrs(msg)["os"].String(); got != runtime.GOOS {
				t.Errorf("os = %q, want %q", got, runtime.GOOS)
			}
		}
	}
	if len(infos) != 1 || infos[0] != msg {
		t.Fatalf("INFO lines across two watches = %q, want %q once", infos, msg)
	}
}

// TestError_ReadsAsItsReasonAndMatchesErrStalled checks that a stall error
// prints its reason alone and still matches ErrStalled when wrapped.
func TestError_ReadsAsItsReasonAndMatchesErrStalled(t *testing.T) {
	const reason = "stalled: no CPU time or output for 1s"
	err := fmt.Errorf("command %q: %w", "sh", Error(reason))
	if got, want := err.Error(), `command "sh": `+reason; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if !errors.Is(err, ErrStalled) {
		t.Error("a wrapped stall error does not match ErrStalled")
	}
	if errors.Is(fmt.Errorf("x: %w", errors.New(reason)), ErrStalled) {
		t.Error("an unrelated error with the same text matches ErrStalled")
	}
}
