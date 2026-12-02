// SPDX-License-Identifier: AGPL-3.0-or-later

package stall

import (
	"context"
	"log/slog"
	"runtime"
	"sync"

	"github.com/uberware/sqi/internal/worker/proctree"
)

// Start watches a running process's tree for a stall: it samples the tree's CPU
// time and act's output on every tick and returns a channel that delivers one
// [Stall] and closes, when the tree has been quiet for cfg.Timeout. The caller
// that stops the task for it logs [LogStopped]. The watch ends when ctx
// ends, when exited closes (so a process that has exited is never reported
// stalled), when the channel closes, or when stop is called.
//
// The channel is nil, which never fires, and stop does nothing, when
// cfg.Timeout is zero or less, or when this platform cannot read a tree's CPU
// time ([proctree.CPUTimeSupported]); the second is logged once per process at
// INFO.
func Start(
	ctx context.Context, cfg Config, cpu CPUSource, act *Activity, exited <-chan struct{},
) (stalled <-chan Stall, stop func()) {
	if cfg.Timeout <= 0 {
		return nil, func() {}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if !cpuTimeSupported {
		logUnsupported(cfg.Logger)
		return nil, func() {}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	return watch(watchCtx, cfg, cpu, act, exited), cancel
}

// cpuTimeSupported is [proctree.CPUTimeSupported]; tests override it.
var cpuTimeSupported = proctree.CPUTimeSupported

// unsupportedOnce makes the line saying the platform cannot read CPU time
// appear once per worker process, not once per action.
var unsupportedOnce = new(sync.Once)

func logUnsupported(logger *slog.Logger) {
	unsupportedOnce.Do(func() {
		logger.LogAttrs(context.Background(), slog.LevelInfo,
			"stall detection unavailable on this platform", slog.String("os", runtime.GOOS))
	})
}
