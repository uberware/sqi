// SPDX-License-Identifier: AGPL-3.0-or-later

package logstreamer_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/uberware/sqi/internal/worker/logstreamer"
)

// TestHandleLineAfterFlush pins that a line handed over after an attempt's
// FlushLogs is dropped: it would otherwise start the attempt's sequence again
// at 1, reusing the SeqNums of chunks already sent, and be discarded as a
// duplicate by the stream and the server. That holds whether or not the
// attempt had any output before its flush.
func TestHandleLineAfterFlush(t *testing.T) {
	tests := []struct {
		name   string
		before []string
	}{
		{name: "after output", before: []string{"before"}},
		{name: "no output before the flush"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nc := &mockNATS{}
			p := logstreamer.New(nc, testWorkerID, slowFlushCfg(100, 1<<20), discard())
			ctx := context.Background()

			for _, line := range tt.before {
				p.HandleLine(ctx, "task-late", "attempt-late", "sess", "stdout", line)
			}
			if err := p.FlushLogs(ctx, "task-late", "attempt-late"); err != nil {
				t.Fatalf("FlushLogs: %v", err)
			}
			p.HandleLine(ctx, "task-late", "attempt-late", "sess", "stdout", "after")
			if err := p.FlushLogs(ctx, "task-late", "attempt-late"); err != nil {
				t.Fatalf("second FlushLogs: %v", err)
			}

			chunks := decodeAll(t, nc.snapshot())
			if len(chunks) != len(tt.before) {
				t.Fatalf("published %d chunks, want %d: %+v", len(chunks), len(tt.before), chunks)
			}
			for _, c := range chunks {
				if strings.Contains(c.Data, "after") {
					t.Errorf("chunk seq %d carries a line handed over after the flush: %q", c.SeqNum, c.Data)
				}
			}
		})
	}
}

// TestClosedAttemptsBounded pins that the publisher remembers at most
// ClosedAttemptsCap flushed attempts, forgetting the oldest first, and keeps
// refusing late lines for the ones it still remembers.
func TestClosedAttemptsBounded(t *testing.T) {
	nc := &mockNATS{}
	p := logstreamer.New(nc, testWorkerID, slowFlushCfg(100, 1<<20), discard())
	ctx := context.Background()

	total := logstreamer.ClosedAttemptsCap + 10
	for i := range total {
		if err := p.FlushLogs(ctx, "task", fmt.Sprintf("attempt-%d", i)); err != nil {
			t.Fatalf("FlushLogs: %v", err)
		}
	}
	if got := p.ClosedAttempts(); got != logstreamer.ClosedAttemptsCap {
		t.Fatalf("remembers %d closed attempts, want %d", got, logstreamer.ClosedAttemptsCap)
	}

	// The newest is still refused; the oldest has been forgotten, so a line
	// for it starts a buffer again.
	newest, oldest := fmt.Sprintf("attempt-%d", total-1), "attempt-0"
	p.HandleLine(ctx, "task", newest, "sess", "stdout", "late-newest")
	p.HandleLine(ctx, "task", oldest, "sess", "stdout", "late-oldest")
	for _, id := range []string{newest, oldest} {
		if err := p.FlushLogs(ctx, "task", id); err != nil {
			t.Fatalf("FlushLogs: %v", err)
		}
	}
	var data []string
	for _, c := range decodeAll(t, nc.snapshot()) {
		data = append(data, c.Data)
	}
	if len(data) != 1 || data[0] != "late-oldest" {
		t.Errorf("published %q, want only the forgotten attempt's line", data)
	}
}

// lockedBuffer is a bytes.Buffer safe for a logger and a test to share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestHandleLineDuringFlush pins that a line handed over while its attempt is
// being flushed, as an onExit still running after the executor stopped
// waiting for it can, is either published or dropped and debug-logged, never
// lost unlogged.
func TestHandleLineDuringFlush(t *testing.T) {
	const rounds, perRound = 200, 50
	logs := &lockedBuffer{}
	nc := &mockNATS{}
	p := logstreamer.New(nc, testWorkerID, slowFlushCfg(1000, 1<<20),
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	ctx := context.Background()

	for r := range rounds {
		attempt := fmt.Sprintf("attempt-%d", r)
		p.HandleLine(ctx, "task", attempt, "sess", "stdout", "first")
		var wg sync.WaitGroup
		wg.Add(perRound)
		for i := range perRound {
			go func() {
				defer wg.Done()
				p.HandleLine(ctx, "task", attempt, "sess", "stdout", fmt.Sprintf("line-%d", i))
			}()
		}
		if err := p.FlushLogs(ctx, "task", attempt); err != nil {
			t.Fatalf("FlushLogs: %v", err)
		}
		wg.Wait()
	}

	published := 0
	for _, c := range decodeAll(t, nc.snapshot()) {
		published += strings.Count(c.Data, "\n") + 1
	}
	dropped := strings.Count(logs.String(), "line after the attempt's flush dropped")
	if want := rounds * (perRound + 1); published+dropped != want {
		t.Errorf("published %d lines and dropped %d; want %d between them, none lost", published, dropped, want)
	}
}
