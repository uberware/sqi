// SPDX-License-Identifier: AGPL-3.0-or-later

package stall

import (
	"context"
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

// TestStart_NoTimeoutNeverFires checks that a zero timeout starts nothing.
func TestStart_NoTimeoutNeverFires(t *testing.T) {
	stalled, stop := Start(context.Background(), Config{}, &countingCPU{}, &Activity{}, make(chan struct{}))
	defer stop()
	if stalled != nil {
		t.Fatal("a watch with no timeout returned a channel")
	}
}

// TestStart_StopEndsReads checks that once stop has returned the source is not
// read again, however many ticks follow, so the tree it reads can be released.
func TestStart_StopEndsReads(t *testing.T) {
	ticks := make(chan time.Time)
	exited := make(chan struct{})
	done := make(chan struct{})
	cpu := &countingCPU{}
	cfg := Config{Timeout: time.Hour, Interval: time.Second, Ticks: ticks, onExit: func() { close(done) }}
	_, stop := Start(context.Background(), cfg, cpu, &Activity{}, exited)

	ticks <- time.Now() // the baseline read
	ticks <- time.Now() // a second tick is taken only after the first was handled
	if cpu.count() == 0 {
		t.Fatal("the watch never read the source")
	}
	stop()
	before := cpu.count()
	select {
	case ticks <- time.Now(): // a tick that races the shutdown must not reach the source
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch goroutine did not end after stop")
	}
	<-done
	if got := cpu.count(); got != before {
		t.Errorf("reads after stop = %d, want %d", got, before)
	}
}

// TestStart_ProcessExitEndsTheWatch checks that the watch ends when the process
// exits, not only when stop is called.
func TestStart_ProcessExitEndsTheWatch(t *testing.T) {
	exited := make(chan struct{})
	done := make(chan struct{})
	cfg := Config{Timeout: time.Hour, Interval: time.Second, Ticks: make(chan time.Time), onExit: func() { close(done) }}
	_, stop := Start(context.Background(), cfg, &countingCPU{}, &Activity{}, exited)
	defer stop()

	close(exited)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch kept running after the process exited")
	}
}
