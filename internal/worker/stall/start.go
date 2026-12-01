// SPDX-License-Identifier: AGPL-3.0-or-later

package stall

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Start is [Watch] for a running process. It also ends the watch when exited
// closes, so a process that has exited is never reported stalled, and it
// returns stop, which ends the watch and waits for any read of cpu in progress.
// Once stop has returned the watch reads cpu no more, so the tree behind it may
// be released: reading a tree's CPU time and releasing it are not synchronized
// with each other on Windows. Call stop before releasing the tree.
//
// The channel is nil, and stop does nothing, when cfg.Timeout is zero or less.
func Start(
	ctx context.Context, cfg Config, cpu CPUSource, act *Activity, exited <-chan struct{},
) (stalled <-chan struct{}, stop func()) {
	if cfg.Timeout <= 0 {
		return nil, func() {}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-exited:
			cancel()
		case <-watchCtx.Done():
		}
	}()
	src := &guardedCPU{cpu: cpu}
	stalled = Watch(watchCtx, cfg, src, act)
	return stalled, func() {
		cancel()
		src.close()
	}
}

// errReleased is what a closed [guardedCPU] returns.
var errReleased = errors.New("stall: the process tree has been released")

// guardedCPU serializes reads of a [CPUSource] with its close: close returns
// once no read is in progress and every later read fails.
type guardedCPU struct {
	mu     sync.Mutex
	cpu    CPUSource
	closed bool
}

func (g *guardedCPU) CPUTime() (time.Duration, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return 0, errReleased
	}
	return g.cpu.CPUTime()
}

func (g *guardedCPU) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}
