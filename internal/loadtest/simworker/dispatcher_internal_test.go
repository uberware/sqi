// SPDX-License-Identifier: AGPL-3.0-or-later

package simworker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/logstreamer"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/status"
)

// countingConn counts every status report and log chunk it is handed, and
// keeps the status reports.
type countingConn struct {
	mu       sync.Mutex
	n        int
	statuses []protocol.TaskStatusMsg
}

func (c *countingConn) add() {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

// PublishAcked counts and keeps a status report and acknowledges it.
func (c *countingConn) PublishAcked(_ context.Context, _ string, data []byte, _ string) error {
	var m protocol.TaskStatusMsg
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	c.mu.Lock()
	c.n++
	c.statuses = append(c.statuses, m)
	c.mu.Unlock()
	return nil
}

// terminalStatuses returns the status reports kept that are not "running".
func (c *countingConn) terminalStatuses() []protocol.TaskStatusMsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []protocol.TaskStatusMsg
	for _, m := range c.statuses {
		if m.Status != "running" {
			out = append(out, m)
		}
	}
	return out
}

// logConn is the log publisher's view of a countingConn: it counts each
// chunk and acknowledges it at once.
type logConn struct{ *countingConn }

func (c logConn) Publish(string, []byte, string) (logstreamer.AckWait, error) {
	c.add()
	return func(context.Context) error { return nil }, nil
}

func (c *countingConn) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func newInternalDispatcher(plan TaskPlan) (*Dispatcher, *countingConn, *Ledger) {
	conn := &countingConn{}
	logger := slog.New(slog.DiscardHandler)
	l := NewLedger()
	d := NewDispatcher("w1",
		status.New(conn, status.Config{WorkerID: "w1"}, logger),
		logstreamer.New(logConn{conn}, "w1", logstreamer.DefaultConfig(), logger),
		BehaviorFunc(func(*protocol.AssignMsg, *rand.Rand) TaskPlan { return plan }),
		l, rand.New(rand.NewPCG(1, 2)))
	return d, conn, l
}

func TestDispatcher_ShutdownLeavesNoGoroutines(t *testing.T) {
	tests := []struct {
		name     string
		reason   endReason
		wantKind string
		publish  bool // whether ending publishes a status
	}{
		{"crash", endCrashed, KindCrashed, false},
		{"graceful shutdown", endShutdown, KindTerminal, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseline := runtime.NumGoroutine()
			// A hang with lines left keeps a timer and the log publisher's
			// per-attempt flush goroutine alive.
			d, conn, l := newInternalDispatcher(TaskPlan{Duration: 10 * time.Second, Outcome: OutcomeHang, LogLines: 1000, LineBytes: 10})
			const n = 20
			for i := range n {
				id := string(rune('a' + i))
				if err := d.Dispatch(context.Background(), &protocol.AssignMsg{TaskID: "t" + id, AttemptID: "a" + id, JobID: "j"}); err != nil {
					t.Fatalf("Dispatch: %v", err)
				}
			}
			deadline := time.Now().Add(5 * time.Second)
			for countKindIn(l, KindRunning) < n && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // let some lines out
			before := conn.count()

			d.shutdown(tt.reason)
			if !d.wait(t.Context()) {
				t.Fatal("wait returned before the task goroutines did")
			}
			if got := countKindIn(l, tt.wantKind); got != n {
				t.Errorf("%d %s events, want %d", got, tt.wantKind, n)
			}
			if len(d.ActiveAttemptIDs()) != 0 || d.ActiveTaskCount() != 0 {
				t.Errorf("held %v / active %d after shutdown, want none", d.ActiveAttemptIDs(), d.ActiveTaskCount())
			}
			// The crash publishes at most the lines its flush drained; the
			// shutdown adds one terminal status per task.
			if tt.publish && conn.count()-before < n {
				t.Errorf("shutdown published %d messages, want at least %d terminal statuses", conn.count()-before, n)
			}

			for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if g := runtime.NumGoroutine(); g > baseline {
				t.Errorf("%d goroutines after shutdown, baseline %d", g, baseline)
			}

			// A dispatch after shutdown is refused and recorded as abandoned.
			err := d.Dispatch(context.Background(), &protocol.AssignMsg{TaskID: "late", AttemptID: "late-a"})
			if !errors.Is(err, errClosed) {
				t.Errorf("Dispatch after shutdown = %v, want errClosed", err)
			}
			if countKindIn(l, KindCrashed) < 1 || len(d.ActiveAttemptIDs()) != 0 {
				t.Error("late dispatch was not recorded as crashed, or left an attempt held")
			}
		})
	}
}

// TestDispatcher_GracefulShutdownHandsBack pins that a task a graceful stop
// gave up on is reported as the real worker reports it: a "failed" flagged as
// a [protocol.MessageWorkerShutdown] hand-back, which the server reclaims for
// free. Sent as an ordinary failure, it would spend one of the task's attempts.
func TestDispatcher_GracefulShutdownHandsBack(t *testing.T) {
	d, conn, _ := newInternalDispatcher(TaskPlan{Duration: 10 * time.Second, Outcome: OutcomeHang})
	if err := d.Dispatch(context.Background(), &protocol.AssignMsg{TaskID: "t1", AttemptID: "a1", JobID: "j"}); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	d.shutdown(endShutdown)
	if !d.wait(t.Context()) {
		t.Fatal("wait returned before the task goroutine did")
	}

	terminal := conn.terminalStatuses()
	if len(terminal) != 1 {
		t.Fatalf("terminal reports = %+v, want one", terminal)
	}
	if m := terminal[0]; m.Status != "failed" || m.HandBack != protocol.MessageWorkerShutdown {
		t.Errorf("terminal = %s, hand-back %q; want a failed %q hand-back", m.Status, m.HandBack, protocol.MessageWorkerShutdown)
	}
}

func TestDispatcher_CancelBeatsAFinishingTask(t *testing.T) {
	d, _, _ := newInternalDispatcher(TaskPlan{})
	tk := &simTask{m: &protocol.AssignMsg{TaskID: "t1", AttemptID: "a1"}, stop: make(chan struct{})}
	d.active["a1"] = tk
	if got := d.settle(tk); got != endDone {
		t.Fatalf("settle = %v, want endDone", got)
	}
	if d.Cancel("t1", "") {
		t.Error("Cancel of a finishing task = true, want false")
	}
	tk2 := &simTask{m: &protocol.AssignMsg{TaskID: "t2", AttemptID: "a2"}, stop: make(chan struct{})}
	d.active["a2"] = tk2
	first, repeat := d.Cancel("t2", ""), d.Cancel("t2", "")
	if !first || !repeat {
		t.Error("Cancel, then a repeat Cancel, of a running task should both be true")
	}
	if got := d.settle(tk2); got != endCanceled {
		t.Errorf("settle after Cancel = %v, want endCanceled", got)
	}
}

// TestDispatcher_CancelNamingAnotherAttemptIsIgnored: a cancel naming an
// attempt other than the one the task runs (the server stopping a closed
// attempt of the same task) leaves the run going; naming the run's own
// attempt, even with no task (one the server's store has no record of),
// cancels it.
func TestDispatcher_CancelNamingAnotherAttemptIsIgnored(t *testing.T) {
	d, _, _ := newInternalDispatcher(TaskPlan{})
	tk := &simTask{m: &protocol.AssignMsg{TaskID: "t1", AttemptID: "a-new"}, stop: make(chan struct{})}
	d.active["a-new"] = tk
	if d.Cancel("t1", "a-old") || d.Cancel("", "a-old") {
		t.Fatal("Cancel naming another attempt = true, want false")
	}
	if !d.Cancel("", "a-new") {
		t.Fatal("Cancel naming the run's attempt and no task = false, want true")
	}
	if got := d.settle(tk); got != endCanceled {
		t.Errorf("settle after Cancel = %v, want endCanceled", got)
	}
}

// TestDispatcher_TwoAttemptsOfOneTask pins that a simulated worker re-leased
// a task while a stale attempt of it still runs keeps both: a cancel naming
// the stale attempt stops it alone, and the stale attempt's end leaves the
// newer one reachable.
func TestDispatcher_TwoAttemptsOfOneTask(t *testing.T) {
	d, _, l := newInternalDispatcher(TaskPlan{Duration: time.Minute, Outcome: OutcomeHang})
	for _, a := range []string{"a-old", "a-new"} {
		if err := d.Dispatch(context.Background(), &protocol.AssignMsg{TaskID: "t1", AttemptID: a, JobID: "j"}); err != nil {
			t.Fatalf("Dispatch %s: %v", a, err)
		}
	}
	t.Cleanup(func() {
		d.shutdown(endCrashed)
		d.wait(context.Background())
	})
	if got := d.ActiveTaskCount(); got != 2 {
		t.Fatalf("ActiveTaskCount = %d, want 2", got)
	}
	if got := d.ActiveTaskIDs(); !slices.Equal(got, []string{"t1"}) {
		t.Fatalf("ActiveTaskIDs = %v, want [t1]", got)
	}

	if !d.Cancel("t1", "a-old") {
		t.Fatal("Cancel naming the stale attempt = false, want it found")
	}
	deadline := time.Now().Add(5 * time.Second)
	for d.ActiveTaskCount() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := countKindIn(l, KindCanceled); got != 1 {
		t.Fatalf("canceled events = %d, want 1 (the stale attempt only)", got)
	}
	if got := d.ActiveTaskCount(); got != 1 {
		t.Fatalf("ActiveTaskCount after the stale attempt ended = %d, want 1", got)
	}
	if !d.Cancel("t1", "a-new") {
		t.Fatal("the newer attempt was lost with the stale one's end")
	}
}

func TestLinesDue(t *testing.T) {
	p := TaskPlan{Duration: time.Second, LogLines: 10}
	tests := []struct {
		name    string
		plan    TaskPlan
		elapsed time.Duration
		want    int
	}{
		{"start", p, 0, 0},
		{"half way", p, 500 * time.Millisecond, 5},
		{"end", p, time.Second, 10},
		{"past the end", p, 2 * time.Second, 10},
		{"no lines", TaskPlan{Duration: time.Second}, time.Second, 0},
		{"zero duration emits at once", TaskPlan{LogLines: 3}, 0, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := linesDue(tt.plan, tt.elapsed); got != tt.want {
				t.Errorf("linesDue = %d, want %d", got, tt.want)
			}
		})
	}
}

func countKindIn(l *Ledger, kind string) int {
	n := 0
	for _, e := range l.Events() {
		if e.Kind == kind {
			n++
		}
	}
	return n
}
