// SPDX-License-Identifier: AGPL-3.0-or-later

package lease

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// fakeRegistration is a Registration that counts Register calls. Register
// returns err, and first waits for block to close when block is set.
type fakeRegistration struct {
	mu    sync.Mutex
	calls int
	last  time.Time
	err   error
	block chan struct{}
	// yielding is the last value SetYielding set; yieldingAtRegister is its
	// value when Register was last called.
	yielding, yieldingAtRegister bool
}

func (r *fakeRegistration) SetYielding(yield bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.yielding = yield
}

func (r *fakeRegistration) isYielding() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.yielding
}

func (r *fakeRegistration) Register(context.Context) error {
	r.mu.Lock()
	r.calls++
	r.yieldingAtRegister = r.yielding
	block := r.block
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	return r.err
}

func (r *fakeRegistration) LastRegisteredAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func (r *fakeRegistration) registerCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// refusalReply is an empty lease reply carrying a refusal with code from a
// server speaking serverVersion.
func refusalReply(t *testing.T, code, serverVersion string) []byte {
	t.Helper()
	b, err := json.Marshal(protocol.LeaseReply{
		Assignments: []json.RawMessage{},
		Refusal:     &protocol.LeaseRefusal{Code: code, ServerProtocolVersion: serverVersion},
	})
	if err != nil {
		t.Fatalf("marshal reply: %v", err)
	}
	return b
}

// startLoop runs l until the returned stop is called; stop waits for Run to
// return.
func startLoop(l *Loop) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// waitForCalls waits until tr has answered at least n requests.
func waitForCalls(t *testing.T, tr *fakeTransport, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for tr.callCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the loop sent %d requests, want at least %d", tr.callCount(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// newRefusalLoop builds a loop over queues whose every reply is fixed, with
// reg as its registration and logs captured in the returned buffer.
func newRefusalLoop(fixed []byte, reg Registration, queues ...string) (*Loop, *fakeTransport, *syncBuffer) {
	logs := &syncBuffer{}
	tr := &fakeTransport{fixed: fixed}
	l := New(tr, &recDispatcher{}, Config{QueueIDs: queues, WorkerID: "w1", Registration: reg},
		slog.New(slog.NewTextHandler(logs, nil)))
	return l, tr, logs
}

// TestLoop_NotRegisteredReregistersOnce pins that "not registered" makes the
// worker register again, once for all its queues, however many refusals
// arrive within the interval.
func TestLoop_NotRegisteredReregistersOnce(t *testing.T) {
	reg := &fakeRegistration{}
	l, tr, logs := newRefusalLoop(refusalReply(t, protocol.LeaseRefusalNotRegistered, protocol.ProtocolVersion),
		reg, "q1", "q2", "q3")
	l.reregisterEvery = time.Hour
	stop := startLoop(l)
	waitForCalls(t, tr, 50)
	stop()

	if n := reg.registerCalls(); n != 1 {
		t.Fatalf("Register called %d times, want 1", n)
	}
	if n := logs.count("registering again"); n != 1 {
		t.Fatalf("re-register logged %d times, want 1", n)
	}
}

// TestLoop_NotRegisteredWaitsForRecentRegistration pins that a worker whose
// registration is recent does not register again: it may still be on its way
// to the server, and another one would only add to the backlog it waits in.
func TestLoop_NotRegisteredWaitsForRecentRegistration(t *testing.T) {
	reg := &fakeRegistration{last: time.Now()}
	l, tr, _ := newRefusalLoop(refusalReply(t, protocol.LeaseRefusalNotRegistered, protocol.ProtocolVersion), reg, "q1")
	l.reregisterEvery = time.Hour
	stop := startLoop(l)
	waitForCalls(t, tr, 50)
	stop()

	if n := reg.registerCalls(); n != 0 {
		t.Fatalf("Register called %d times, want 0", n)
	}
}

// TestLoop_FailedRegisterRetriedOnlyAfterInterval pins that a failed
// registration is retried once per interval, not on every refusal.
func TestLoop_FailedRegisterRetriedOnlyAfterInterval(t *testing.T) {
	reg := &fakeRegistration{err: errors.New("stream unavailable")}
	l, tr, _ := newRefusalLoop(refusalReply(t, protocol.LeaseRefusalNotRegistered, protocol.ProtocolVersion),
		reg, "q1", "q2")
	l.reregisterEvery = 50 * time.Millisecond
	stop := startLoop(l)
	time.Sleep(300 * time.Millisecond)
	stop()

	n := reg.registerCalls()
	if n < 2 || n > 8 {
		t.Fatalf("Register called %d times in 300ms at a 50ms interval, want 2..8", n)
	}
	if requests := tr.callCount(); requests < 10*n {
		t.Fatalf("only %d requests for %d registrations: the loop did not keep asking", requests, n)
	}
}

// TestLoop_ProtocolMismatchLogsErrorRateLimited pins that a protocol mismatch
// is logged as an Error naming both versions, once per interval for the
// whole worker, and never makes the worker register.
func TestLoop_ProtocolMismatchLogsErrorRateLimited(t *testing.T) {
	reply := refusalReply(t, protocol.LeaseRefusalProtocolMismatch, "99")

	t.Run("once within the interval", func(t *testing.T) {
		reg := &fakeRegistration{}
		l, tr, logs := newRefusalLoop(reply, reg, "q1", "q2")
		l.mismatchLogEvery = time.Hour
		stop := startLoop(l)
		waitForCalls(t, tr, 50)
		stop()

		if n := logs.count("level=ERROR"); n != 1 {
			t.Fatalf("logged %d errors, want 1:\n%s", n, logs.b.String())
		}
		if logs.count("server_protocol_version=99") != 1 ||
			logs.count("worker_protocol_version="+protocol.ProtocolVersion) != 1 {
			t.Fatalf("the error does not name both versions:\n%s", logs.b.String())
		}
		if n := reg.registerCalls(); n != 0 {
			t.Fatalf("Register called %d times, want 0", n)
		}
		// Either side may be the older one, so the remedy must not assume the
		// worker is.
		if logs.count("upgrade the worker") != 0 || logs.count("same sqi version") != 1 {
			t.Fatalf("the error's remedy assumes which side is older:\n%s", logs.b.String())
		}
	})

	t.Run("again after the interval", func(t *testing.T) {
		l, _, logs := newRefusalLoop(reply, &fakeRegistration{}, "q1")
		l.mismatchLogEvery = 20 * time.Millisecond
		stop := startLoop(l)
		time.Sleep(200 * time.Millisecond)
		stop()

		if n := logs.count("level=ERROR"); n < 2 {
			t.Fatalf("logged %d errors over 200ms at a 20ms interval, want more than one", n)
		}
	})
}

// TestLoop_WorkerIDInUseLogsErrorRateLimited pins that "worker ID in use" is
// logged as an Error naming the worker and the remedy, at most once per
// interval, without registering again (that would take the ID from the live
// process holding it), and on a timer of its own: a protocol mismatch in the
// same interval is still logged.
func TestLoop_WorkerIDInUseLogsErrorRateLimited(t *testing.T) {
	reply := refusalReply(t, protocol.LeaseRefusalWorkerIDInUse, protocol.ProtocolVersion)

	t.Run("once within the interval", func(t *testing.T) {
		reg := &fakeRegistration{}
		l, tr, logs := newRefusalLoop(reply, reg, "q1", "q2")
		l.mismatchLogEvery = time.Hour
		stop := startLoop(l)
		waitForCalls(t, tr, 50)
		stop()

		if n := logs.count("level=ERROR"); n != 1 {
			t.Fatalf("logged %d errors, want 1:\n%s", n, logs.b.String())
		}
		if logs.count("another worker process is registered with this worker ID") != 1 ||
			logs.count("worker_id=w1") != 1 || logs.count("worker.data_dir") != 1 {
			t.Fatalf("the error does not name the worker and the remedy:\n%s", logs.b.String())
		}
		if n := reg.registerCalls(); n != 0 {
			t.Fatalf("Register called %d times, want 0", n)
		}
	})

	t.Run("again after the interval", func(t *testing.T) {
		l, _, logs := newRefusalLoop(reply, &fakeRegistration{}, "q1")
		l.mismatchLogEvery = 20 * time.Millisecond
		stop := startLoop(l)
		time.Sleep(200 * time.Millisecond)
		stop()

		if n := logs.count("level=ERROR"); n < 2 {
			t.Fatalf("logged %d errors over 200ms at a 20ms interval, want more than one", n)
		}
	})

	t.Run("independent of a protocol mismatch", func(t *testing.T) {
		l, _, logs := newRefusalLoop(nil, &fakeRegistration{}, "q1")
		l.mismatchLogEvery = time.Hour
		inUse := &protocol.LeaseRefusal{Code: protocol.LeaseRefusalWorkerIDInUse}
		l.onRefusal(t.Context(), inUse)
		l.onRefusal(t.Context(), &protocol.LeaseRefusal{Code: protocol.LeaseRefusalProtocolMismatch, ServerProtocolVersion: "99"})
		l.onRefusal(t.Context(), inUse)

		if n := logs.count("level=ERROR"); n != 2 {
			t.Fatalf("logged %d errors, want 2 (one of each):\n%s", n, logs.b.String())
		}
	})
}

// TestLoop_UnknownRefusalCodeLoggedOnce pins that a code this worker does not
// know (from a newer server) is logged once and otherwise ignored.
func TestLoop_UnknownRefusalCodeLoggedOnce(t *testing.T) {
	reg := &fakeRegistration{}
	l, tr, logs := newRefusalLoop(refusalReply(t, "future_reason", "99"), reg, "q1", "q2")
	stop := startLoop(l)
	waitForCalls(t, tr, 50)
	stop()

	if n := logs.count("future_reason"); n != 1 {
		t.Fatalf("unknown code logged %d times, want 1", n)
	}
	if n := reg.registerCalls(); n != 0 {
		t.Fatalf("Register called %d times, want 0", n)
	}
}

// TestLoop_ReplyWithoutRefusalChangesNothing pins that a server that sends no
// refusal (one that predates it) causes no registration and logs no
// warning or error.
func TestLoop_ReplyWithoutRefusalChangesNothing(t *testing.T) {
	reg := &fakeRegistration{}
	l, tr, logs := newRefusalLoop([]byte(`{"assignments":[]}`), reg, "q1", "q2")
	stop := startLoop(l)
	waitForCalls(t, tr, 50)
	stop()

	if n := reg.registerCalls(); n != 0 {
		t.Fatalf("Register called %d times, want 0", n)
	}
	if logs.count("level=WARN")+logs.count("level=ERROR") != 0 {
		t.Fatalf("logged warnings or errors:\n%s", logs.b.String())
	}
}

// TestLoop_RefusalWithAssignmentsIsIgnored pins that a reply carrying work is
// dispatched whatever else it says: a refusal accompanies only an empty
// batch, so one beside assignments is a server's mistake.
func TestLoop_RefusalWithAssignmentsIsIgnored(t *testing.T) {
	asn, _ := json.Marshal(protocol.AssignMsg{Version: protocol.ProtocolVersion, Type: protocol.TypeAssign, TaskID: "t1"}) //nolint:errcheck // simple struct, never fails
	reply, _ := json.Marshal(protocol.LeaseReply{                                                                          //nolint:errcheck // simple struct, never fails
		Assignments: []json.RawMessage{asn},
		Refusal:     &protocol.LeaseRefusal{Code: protocol.LeaseRefusalNotRegistered, ServerProtocolVersion: protocol.ProtocolVersion},
	})
	reg := &fakeRegistration{}
	tr := &fakeTransport{replies: [][]byte{reply}}
	d := &recDispatcher{}
	l := New(tr, d, Config{QueueIDs: []string{"q1"}, Registration: reg}, nil)
	stop := startLoop(l)
	waitForCalls(t, tr, 5)
	stop()

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.got) != 1 || d.got[0] != "t1" {
		t.Fatalf("dispatched = %v, want [t1]", d.got)
	}
	if n := reg.registerCalls(); n != 0 {
		t.Fatalf("Register called %d times, want 0", n)
	}
}

// TestLoop_BlockedRegisterDoesNotStallOtherQueues pins that a registration
// that blocks (the stream is missing, so it retries for its whole budget)
// holds only the queue that started it, and no second one starts meanwhile.
func TestLoop_BlockedRegisterDoesNotStallOtherQueues(t *testing.T) {
	reg := &fakeRegistration{block: make(chan struct{})}
	l, tr, _ := newRefusalLoop(refusalReply(t, protocol.LeaseRefusalNotRegistered, protocol.ProtocolVersion),
		reg, "q1", "q2")
	l.reregisterEvery = time.Millisecond
	stop := startLoop(l)
	defer stop()
	defer close(reg.block)

	deadline := time.Now().Add(5 * time.Second)
	for reg.registerCalls() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Register was never called")
		}
		time.Sleep(time.Millisecond)
	}
	before := tr.callCount()
	waitForCalls(t, tr, before+20)
	if n := reg.registerCalls(); n != 1 {
		t.Fatalf("Register called %d times while the first blocked, want 1", n)
	}
}

// TestLoop_NilRegistrationIgnoresNotRegistered pins that a loop with no
// registration wired keeps asking and does not fail.
func TestLoop_NilRegistrationIgnoresNotRegistered(t *testing.T) {
	l, tr, _ := newRefusalLoop(refusalReply(t, protocol.LeaseRefusalNotRegistered, protocol.ProtocolVersion), nil, "q1")
	stop := startLoop(l)
	waitForCalls(t, tr, 20)
	stop()
}

// TestLoop_WorkerIDInUseYieldsTheRegistration pins that a worker told another
// live process holds its worker ID stops registering (so a reconnect does not
// take the ID back), and that "not registered" ends the yield before it
// registers again.
func TestLoop_WorkerIDInUseYieldsTheRegistration(t *testing.T) {
	reg := &fakeRegistration{}
	l, tr, _ := newRefusalLoop(refusalReply(t, protocol.LeaseRefusalWorkerIDInUse, protocol.ProtocolVersion), reg, "q1")
	stop := startLoop(l)
	waitForCalls(t, tr, 3)
	stop()
	if !reg.isYielding() {
		t.Fatal("the registration is not yielding after worker_id_in_use")
	}

	l, tr, _ = newRefusalLoop(refusalReply(t, protocol.LeaseRefusalNotRegistered, protocol.ProtocolVersion), reg, "q1")
	l.reregisterEvery = time.Hour
	stop = startLoop(l)
	waitForCalls(t, tr, 3)
	stop()
	if reg.isYielding() {
		t.Fatal("the registration still yields after not_registered")
	}
	if reg.registerCalls() != 1 || reg.yieldingAtRegister {
		t.Fatalf("Register called %d times, yielding %v at the call; want once, not yielding",
			reg.registerCalls(), reg.yieldingAtRegister)
	}
}

// TestLoop_LeasedWorkEndsTheYield pins that a worker leased work stops
// yielding: the server serves only the registered process.
func TestLoop_LeasedWorkEndsTheYield(t *testing.T) {
	reg := &fakeRegistration{yielding: true}
	b, err := json.Marshal(protocol.LeaseReply{Assignments: []json.RawMessage{json.RawMessage(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	l, tr, _ := newRefusalLoop(b, reg, "q1")
	stop := startLoop(l)
	waitForCalls(t, tr, 3)
	stop()
	if reg.isYielding() {
		t.Fatal("the registration still yields after the worker was leased work")
	}
}
