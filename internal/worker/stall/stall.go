// SPDX-License-Identifier: AGPL-3.0-or-later

// Package stall detects a task whose process tree has gone quiet: it has used
// next to no CPU and written no output for a whole timeout. [Start] samples the
// tree on a fixed interval and closes a channel when every sample in the
// timeout was quiet, leaving the kill to the caller. The channel delivers one
// [Stall] describing the quiet run; the caller logs it with [LogStopped] once
// it has committed to stopping the task, so a task that exits or is canceled
// as the watch fires is never reported stalled.
//
// A sample is quiet when the tree's CPU time grew by less than one percent of
// one core over the interval and no output arrived. The threshold is a
// fraction of the nominal interval, never of the time a tick actually carries,
// so a worker that slept through several intervals counts as one sample, not as
// the timeout having elapsed.
package stall

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// DefaultInterval is the sampling period when [Config.Interval] is zero.
const DefaultInterval = 30 * time.Second

// ErrStalled is matched by the errors a session returns when it stops a task
// whose [Start] channel closed.
var ErrStalled = errors.New("stalled")

// Error returns an error whose text is reason and that matches [ErrStalled],
// for a caller that states the stall in its own words.
func Error(reason string) error { return stalledError{reason: reason} }

type stalledError struct{ reason string }

func (e stalledError) Error() string { return e.reason }

func (stalledError) Is(target error) bool { return target == ErrStalled }

// Stall describes the quiet run that ended a watch.
type Stall struct {
	// Timeout is how long the tree had to stay quiet.
	Timeout time.Duration
	// MaxCPUDelta is the largest CPU growth over one interval during the run.
	MaxCPUDelta time.Duration
	// LastActive is when the tree last showed CPU time or output.
	LastActive time.Time
}

// LogStopped logs at WARN that the caller stopped a task or environment action
// because s fired, with attrs (task, attempt, command) and s's facts. The
// watcher itself only logs them at DEBUG, because the caller may still find the
// tree exited or its context ended.
func LogStopped(logger *slog.Logger, s Stall, attrs ...slog.Attr) {
	if logger == nil {
		logger = slog.Default()
	}
	all := make([]slog.Attr, 0, len(attrs)+3)
	all = append(all, attrs...)
	all = append(
		all,
		slog.Duration("timeout", s.Timeout),
		slog.Duration("max_cpu_delta", s.MaxCPUDelta),
		slog.Time("last_active", s.LastActive),
	)
	logger.LogAttrs(context.Background(), slog.LevelWarn, "stall: no CPU time or output", all...)
}

// busyDivisor sets the quiet threshold: a sample moved when CPU grew by at
// least Interval/busyDivisor, one percent of one core.
const busyDivisor = 100

// errorsBeforeWarning is the number of consecutive failed CPU reads after which
// the watcher logs once that it cannot see the tree's CPU.
const errorsBeforeWarning = 3

// CPUSource reads the total CPU time used by a task's process tree.
// *proctree.Tree satisfies it. The sum is not monotonic, because a member
// reaped outside the group drops out of it.
type CPUSource interface {
	CPUTime() (time.Duration, error)
}

// Config configures [Start].
type Config struct {
	// Timeout is how long the tree must stay quiet before it counts as
	// stalled. Zero or negative disables the watch.
	Timeout time.Duration
	// Interval is the sampling period. Zero means [DefaultInterval].
	Interval time.Duration
	// Ticks delivers the sampling ticks. Nil means a time.Ticker on Interval;
	// tests inject their own.
	Ticks <-chan time.Time
	// Logger receives the watcher's warnings. Nil means slog.Default.
	Logger *slog.Logger
	// Attrs are added to every log line (task, attempt, command).
	Attrs []slog.Attr

	// afterTick runs after each tick has been handled, and onExit when the
	// goroutine returns. Tests use them to synchronize without sleeping.
	afterTick func()
	onExit    func()
}

// watch samples the task's CPU and output on every tick and returns a channel
// that delivers one [Stall] and closes, when the tree has been quiet for
// cfg.Timeout. The
// goroutine exits when ctx ends, when exited closes, or after the channel
// closes. cfg's Interval and Logger must be set.
//
// The first tick records a baseline and is not a sample. Every later tick is
// one sample, however late it arrives.
func watch(ctx context.Context, cfg Config, cpu CPUSource, act *Activity, exited <-chan struct{}) <-chan Stall {
	stalled := make(chan Stall, 1)
	go run(ctx, cfg, newWatcher(cfg, cpu, act), exited, stalled)
	return stalled
}

func run(ctx context.Context, cfg Config, w *watcher, exited <-chan struct{}, stalled chan<- Stall) {
	if cfg.onExit != nil {
		defer cfg.onExit()
	}
	ticks := cfg.Ticks
	if ticks == nil {
		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-exited:
			return
		case <-ticks:
		}
		s, fired := w.tick()
		if fired {
			stalled <- s
			close(stalled)
		}
		if cfg.afterTick != nil {
			cfg.afterTick()
		}
		if fired {
			return
		}
	}
}

// watcher is the sampling state, owned by the one watch goroutine.
type watcher struct {
	cfg       Config
	cpu       CPUSource
	act       *Activity
	needed    int           // consecutive quiet samples that make a stall
	threshold time.Duration // CPU growth that makes a sample busy

	started    bool
	prevCPU    time.Duration
	cpuKnown   bool
	prevBytes  uint64
	quiet      int
	maxDelta   time.Duration // largest CPU growth among the current quiet run
	lastActive time.Time
	readErrs   int
	warned     bool
}

func newWatcher(cfg Config, cpu CPUSource, act *Activity) *watcher {
	needed := max(int((cfg.Timeout+cfg.Interval-1)/cfg.Interval), 1)
	return &watcher{
		cfg:        cfg,
		cpu:        cpu,
		act:        act,
		needed:     needed,
		threshold:  cfg.Interval / busyDivisor,
		lastActive: time.Now(),
	}
}

// tick handles one sampling tick and reports whether the tree has stalled,
// with the facts of the quiet run when it has.
func (w *watcher) tick() (Stall, bool) {
	cur, err := w.cpu.CPUTime()
	moved := w.observe(cur, err, w.act.Bytes())
	if !w.started {
		w.started = true
		return Stall{}, false
	}
	if moved {
		w.quiet = 0
		w.maxDelta = 0
		w.lastActive = time.Now()
		return Stall{}, false
	}
	w.quiet++
	if w.quiet < w.needed {
		return Stall{}, false
	}
	s := Stall{Timeout: w.cfg.Timeout, MaxCPUDelta: w.maxDelta, LastActive: w.lastActive}
	w.log(
		slog.LevelDebug,
		"stall: quiet for the whole timeout",
		slog.Duration("timeout", s.Timeout),
		slog.Duration("max_cpu_delta", s.MaxCPUDelta),
		slog.Time("last_active", s.LastActive),
	)
	return s, true
}

// observe folds one reading into the state and reports whether the tree showed
// activity since the previous one. A failed read is activity: a watcher that
// cannot see the tree must not kill it.
func (w *watcher) observe(cur time.Duration, err error, bytes uint64) bool {
	outputMoved := bytes != w.prevBytes
	w.prevBytes = bytes
	if err != nil {
		w.noteReadError(err)
		return true
	}
	w.readErrs = 0
	known := w.cpuKnown
	prev := w.prevCPU
	w.prevCPU, w.cpuKnown = cur, true
	if !known {
		// No earlier reading to compare with: the baseline. A success after
		// failed reads compares with the last good reading instead, so the
		// CPU used while reads failed counts toward a move.
		return true
	}
	if cur < prev {
		return true
	}
	delta := cur - prev
	if delta >= w.threshold {
		return true
	}
	if delta > w.maxDelta {
		w.maxDelta = delta
	}
	return outputMoved
}

func (w *watcher) noteReadError(err error) {
	w.readErrs++
	w.log(slog.LevelDebug, "stall: cannot read the task's CPU time", slog.Any("error", err), slog.Int("consecutive_errors", w.readErrs))
	if w.readErrs < errorsBeforeWarning || w.warned {
		return
	}
	w.warned = true
	w.log(slog.LevelWarn, "stall: cannot read the task's CPU time; no stall is detected until a read succeeds", slog.Any("error", err))
}

func (w *watcher) log(level slog.Level, msg string, extra ...slog.Attr) {
	attrs := make([]slog.Attr, 0, len(w.cfg.Attrs)+len(extra))
	attrs = append(attrs, w.cfg.Attrs...)
	attrs = append(attrs, extra...)
	w.cfg.Logger.LogAttrs(context.Background(), level, msg, attrs...)
}
