// SPDX-License-Identifier: AGPL-3.0-or-later

package lease

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

type fakeTransport struct {
	mu       sync.Mutex
	replies  [][]byte
	calls    int
	requests [][]byte // the first maxRecordedRequests request bodies, in order
	// fixed, when set, is the reply once replies runs out; otherwise an empty
	// batch.
	fixed []byte
}

// maxRecordedRequests caps fakeTransport.requests: a loop against an
// always-empty fake re-requests without pause, so recording every body would
// grow without bound for as long as the loop runs.
const maxRecordedRequests = 8

func (f *fakeTransport) RequestLease(_ context.Context, _, _ string, data []byte, _ time.Duration) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.requests) < maxRecordedRequests {
		f.requests = append(f.requests, data)
	}
	if len(f.replies) == 0 {
		if f.fixed != nil {
			return f.fixed, nil
		}
		out, _ := json.Marshal(protocol.LeaseReply{}) //nolint:errcheck // simple struct, never fails
		return out, nil
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return r, nil
}

type recDispatcher struct {
	mu  sync.Mutex
	got []string
}

func (d *recDispatcher) Dispatch(_ context.Context, m *protocol.AssignMsg) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.got = append(d.got, m.TaskID)
	return nil
}

func TestLoop_DispatchesLeasedBatch(t *testing.T) {
	asn := protocol.AssignMsg{Version: protocol.ProtocolVersion, Type: protocol.TypeAssign, TaskID: "t1"}
	asnJSON, _ := json.Marshal(asn)                                                        //nolint:errcheck // simple struct, never fails
	batch, _ := json.Marshal(protocol.LeaseReply{Assignments: []json.RawMessage{asnJSON}}) //nolint:errcheck // simple struct, never fails

	tr := &fakeTransport{replies: [][]byte{batch}}
	d := &recDispatcher{}
	l := New(tr, d, Config{QueueIDs: []string{"q1"}, RequestTimeout: 50 * time.Millisecond}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	l.Run(ctx)

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.got) != 1 || d.got[0] != "t1" {
		t.Fatalf("dispatched = %v, want [t1]", d.got)
	}
}

func TestLease_RejectsAssignmentWithWrongProtocolVersion(t *testing.T) {
	msg := protocol.AssignMsg{
		Version: "999",
		Type:    protocol.TypeAssign,
		TaskID:  "t1",
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	_, err = decodeAssignment(raw)
	if err == nil {
		t.Fatal("a wrong-version assignment was accepted")
	}
	if !strings.Contains(err.Error(), "999") || !strings.Contains(err.Error(), protocol.ProtocolVersion) {
		t.Errorf("error %q names neither the received nor the expected version", err)
	}
}

func TestLease_AcceptsCurrentProtocolVersion(t *testing.T) {
	msg := protocol.AssignMsg{
		Version: protocol.ProtocolVersion,
		Type:    protocol.TypeAssign,
		TaskID:  "t1",
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if _, err := decodeAssignment(raw); err != nil {
		t.Fatalf("a current-version assignment was rejected: %v", err)
	}
}

// TestLoop_SkipsWrongVersionAssignmentButDispatchesRest pins the batch
// semantics: a wrong-version message is dropped, but sibling assignments in
// the same reply still dispatch. One server does not send a mixed-version
// batch; the per-assignment check is defense in depth.
func TestLoop_SkipsWrongVersionAssignmentButDispatchesRest(t *testing.T) {
	bad := protocol.AssignMsg{Version: "999", Type: protocol.TypeAssign, TaskID: "bad"}
	good := protocol.AssignMsg{Version: protocol.ProtocolVersion, Type: protocol.TypeAssign, TaskID: "good"}
	badJSON, _ := json.Marshal(bad)                                                                  //nolint:errcheck // simple struct, never fails
	goodJSON, _ := json.Marshal(good)                                                                //nolint:errcheck // simple struct, never fails
	batch, _ := json.Marshal(protocol.LeaseReply{Assignments: []json.RawMessage{badJSON, goodJSON}}) //nolint:errcheck // simple struct, never fails

	tr := &fakeTransport{replies: [][]byte{batch}}
	d := &recDispatcher{}
	l := New(tr, d, Config{QueueIDs: []string{"q1"}, RequestTimeout: 50 * time.Millisecond}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	l.Run(ctx)

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.got) != 1 || d.got[0] != "good" {
		t.Fatalf("dispatched = %v, want [good]", d.got)
	}
}

// TestLoop_RequestCarriesTheInstanceID pins that every lease request carries
// the process's instance ID from Config: the server holds work
// back from a process whose registration it has not applied yet, which it can
// only do if the request says which process is asking.
func TestLoop_RequestCarriesTheInstanceAndProtocolVersion(t *testing.T) {
	tr := &fakeTransport{}
	l := New(tr, &recDispatcher{}, Config{
		QueueIDs: []string{"q1"}, RequestTimeout: 50 * time.Millisecond,
		WorkerID: "w1", InstanceID: "inst-1",
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	l.Run(ctx)

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.requests) == 0 {
		t.Fatal("no lease request was sent")
	}
	for i, data := range tr.requests {
		var got protocol.LeaseRequest
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("request %d: unmarshal: %v", i, err)
		}
		if got.WorkerID != "w1" || got.InstanceID != "inst-1" || got.ProtocolVersion != protocol.ProtocolVersion {
			t.Fatalf("request %d = %s, want worker_id w1, instance_id inst-1 and protocol_version %s",
				i, data, protocol.ProtocolVersion)
		}
	}
}

// holdingDispatcher is a Dispatcher that also implements Hold, recording the
// order of both calls.
type holdingDispatcher struct {
	mu     sync.Mutex
	events []string
}

func (d *holdingDispatcher) Hold(attemptID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, "hold "+attemptID)
}

func (d *holdingDispatcher) Dispatch(_ context.Context, m *protocol.AssignMsg) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, "dispatch "+m.AttemptID)
	return nil
}

// TestLoop_HoldsTheWholeBatchBeforeDispatchingAny pins that every Hold
// precedes the first Dispatch: dispatch is sequential, so an attempt waiting
// behind another's session setup must already be reported as held.
func TestLoop_HoldsTheWholeBatchBeforeDispatchingAny(t *testing.T) {
	var raws []json.RawMessage
	for _, id := range []string{"a1", "a2"} {
		b, _ := json.Marshal(protocol.AssignMsg{Version: protocol.ProtocolVersion, Type: protocol.TypeAssign, TaskID: "t-" + id, AttemptID: id}) //nolint:errcheck // simple struct, never fails
		raws = append(raws, b)
	}
	batch, _ := json.Marshal(protocol.LeaseReply{Assignments: raws}) //nolint:errcheck // simple struct, never fails

	d := &holdingDispatcher{}
	l := New(&fakeTransport{replies: [][]byte{batch}}, d, Config{QueueIDs: []string{"q1"}, RequestTimeout: 50 * time.Millisecond}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	l.Run(ctx)

	d.mu.Lock()
	defer d.mu.Unlock()
	want := []string{"hold a1", "hold a2", "dispatch a1", "dispatch a2"}
	if !slices.Equal(d.events, want) {
		t.Fatalf("events = %v, want %v", d.events, want)
	}
}

// TestLoop_DoesNotHoldAMalformedAssignment pins that an assignment the loop
// rejects (here a wrong protocol version) is never held, so it cannot be
// reported as held forever.
func TestLoop_DoesNotHoldAMalformedAssignment(t *testing.T) {
	bad, _ := json.Marshal(protocol.AssignMsg{Version: "999", Type: protocol.TypeAssign, TaskID: "bad", AttemptID: "a-bad"})                       //nolint:errcheck // simple struct, never fails
	good, _ := json.Marshal(protocol.AssignMsg{Version: protocol.ProtocolVersion, Type: protocol.TypeAssign, TaskID: "good", AttemptID: "a-good"}) //nolint:errcheck // simple struct, never fails
	batch, _ := json.Marshal(protocol.LeaseReply{Assignments: []json.RawMessage{bad, good}})                                                       //nolint:errcheck // simple struct, never fails

	d := &holdingDispatcher{}
	l := New(&fakeTransport{replies: [][]byte{batch}}, d, Config{QueueIDs: []string{"q1"}, RequestTimeout: 50 * time.Millisecond}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	l.Run(ctx)

	d.mu.Lock()
	defer d.mu.Unlock()
	want := []string{"hold a-good", "dispatch a-good"}
	if !slices.Equal(d.events, want) {
		t.Fatalf("events = %v, want %v", d.events, want)
	}
}

// fakeGate is a lease gate whose verdict the test sets, counting how often the
// loop asks.
type fakeGate struct {
	mu     sync.Mutex
	reason string
	asked  int
}

func (g *fakeGate) Reason() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked++
	return g.reason
}

func (g *fakeGate) set(reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reason = reason
}

func (g *fakeGate) timesAsked() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.asked
}

func (f *fakeTransport) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestLoop_UnhealthyGateStopsRequests: while the gate reports a reason the
// loop sends no lease request on any queue, and once it reports none the loop
// requests again.
func TestLoop_UnhealthyGateStopsRequests(t *testing.T) {
	tr := &fakeTransport{}
	gate := &fakeGate{reason: "/mnt/projects: stat timed out after 5s"}
	l := New(tr, &recDispatcher{}, Config{QueueIDs: []string{"q1", "q2"}, RequestTimeout: 50 * time.Millisecond, Gate: gate}, nil)
	l.gateWait = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(5 * time.Second)
	for gate.timesAsked() < 10 {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not keep consulting the gate")
		}
		time.Sleep(time.Millisecond)
	}
	if n := tr.callCount(); n != 0 {
		t.Fatalf("lease requests while unhealthy = %d, want 0", n)
	}

	gate.set("")
	for tr.callCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not request again once the gate was healthy")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestLoop_UnhealthyGateWaitsBetweenChecks: an unhealthy loop does not spin;
// it waits gateWait between looks at the gate.
func TestLoop_UnhealthyGateWaitsBetweenChecks(t *testing.T) {
	gate := &fakeGate{reason: "down"}
	l := New(&fakeTransport{}, &recDispatcher{}, Config{QueueIDs: []string{"q1"}, Gate: gate}, nil)
	l.gateWait = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	l.Run(ctx)
	if n := gate.timesAsked(); n > 4 {
		t.Fatalf("gate consulted %d times in 120ms with a 50ms wait, want at most 4", n)
	}
}

// TestNew_GateWaitDefaultsToOneSecond pins the unhealthy loop's wait.
func TestNew_GateWaitDefaultsToOneSecond(t *testing.T) {
	if l := New(&fakeTransport{}, &recDispatcher{}, Config{}, nil); l.gateWait != time.Second {
		t.Fatalf("gateWait = %v, want 1s", l.gateWait)
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) count(substr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Count(s.b.String(), substr)
}

// TestLoop_GateLogsEachChangeOnce: a change of the gate's verdict is logged
// once, however many queues see it and however often they look.
func TestLoop_GateLogsEachChangeOnce(t *testing.T) {
	logs := &syncBuffer{}
	tr := &fakeTransport{}
	gate := &fakeGate{reason: "3 worker faults in a row"}
	l := New(tr, &recDispatcher{}, Config{QueueIDs: []string{"q1", "q2", "q3"}, Gate: gate},
		slog.New(slog.NewTextHandler(logs, nil)))
	l.gateWait = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(5 * time.Second)
	for gate.timesAsked() < 20 {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not keep consulting the gate")
		}
		time.Sleep(time.Millisecond)
	}
	if n := logs.count("not requesting work"); n != 1 {
		t.Fatalf("unhealthy logged %d times, want once", n)
	}
	if n := logs.count("3 worker faults in a row"); n != 1 {
		t.Errorf("reason logged %d times, want once", n)
	}
	gate.set("")
	for tr.callCount() < 3 {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not request again once the gate was healthy")
		}
		time.Sleep(time.Millisecond)
	}
	if n := logs.count("healthy again"); n != 1 {
		t.Fatalf("recovery logged %d times, want once", n)
	}
}
