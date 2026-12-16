// SPDX-License-Identifier: AGPL-3.0-or-later

// Package lease implements the worker side of the work-lease protocol: it keeps
// one outstanding lease request per queue and dispatches each assignment the
// server returns. The server gates capacity, so the worker runs what it is
// given.
package lease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// Config tunes the lease loop.
type Config struct {
	QueueIDs       []string      // queues this worker serves (at least one)
	RequestTimeout time.Duration // long-poll request timeout; default 35s
	WorkerID       string        // included in each request
	// InstanceID is this worker process's instance ID (the one its
	// registration carries), included in each request so the server can hold
	// work back from a restarted process until its registration has landed.
	// Empty sends none.
	InstanceID string
	// Gate, when non-nil, holds the loop back: while its Reason is not empty
	// no queue requests work (the worker's health monitor).
	Gate Gate
	// Registration, when non-nil, is the worker's registrar: the loop
	// registers again through it when the server says it does not hold this
	// worker's registration ([protocol.LeaseRefusalNotRegistered]). Nil never
	// registers.
	Registration Registration
}

// Registration is the worker's registrar, as the lease loop uses it.
type Registration interface {
	// Register publishes the worker's registration.
	Register(ctx context.Context) error
	// LastRegisteredAt is when Register last succeeded, zero if never.
	LastRegisteredAt() time.Time
	// SetYielding makes Register publish nothing while yield is true: another
	// live process holds this worker ID ([protocol.LeaseRefusalWorkerIDInUse]).
	SetYielding(yield bool)
}

// Gate reports why the worker should take no work, "" when it may.
type Gate interface {
	Reason() string
	// Changed returns a channel closed at the gate's next change of verdict.
	// A caller takes it before reading Reason, so a change in between is not
	// missed. A gate that never changes may return nil.
	Changed() <-chan struct{}
}

// Transport sends a lease request and returns the server's reply bytes.
// workerID identifies the requesting worker; it is a token of the subject the
// request travels on, which is how the server attributes the request.
type Transport interface {
	RequestLease(ctx context.Context, workerID, queueID string, data []byte, timeout time.Duration) ([]byte, error)
}

// Dispatcher executes one assignment. An error wrapping [ErrHandedBack] means
// the dispatcher handed the assignment back to the server unstarted and has
// already logged why; the loop does not log it again.
type Dispatcher interface {
	Dispatch(ctx context.Context, m *protocol.AssignMsg) error
}

// ErrHandedBack is wrapped by a [Dispatcher]'s error for an assignment it
// handed back unstarted (the worker is stopping or unhealthy).
var ErrHandedBack = errors.New("assignment handed back")

// holder is implemented by a Dispatcher that tracks the attempts it holds (the
// executor). The loop calls Hold for every attempt in a decoded batch before it
// dispatches any of them.
type holder interface {
	Hold(attemptID string)
}

// Loop runs one lease goroutine per queue.
type Loop struct {
	transport Transport
	dispatch  Dispatcher
	cfg       Config
	logger    *slog.Logger
	// gateMu protects gateReason, the gate verdict last logged, and is held
	// while the gate is read, so a change is logged once however many queues
	// see it.
	gateMu     sync.Mutex
	gateReason string

	// reregisterEvery is the least time between two registrations the loop
	// starts, counted from the later of the last successful one and the last
	// attempt. mismatchLogEvery is the least time between two protocol
	// mismatch errors, and between two worker-ID-in-use errors.
	reregisterEvery  time.Duration
	mismatchLogEvery time.Duration

	// refusalMu protects the refusal state below, shared by every queue so a
	// worker on several queues acts on a refusal once.
	refusalMu sync.Mutex
	// registering is true while a queue's Register call runs.
	registering bool
	// lastReregister is when the loop last started a registration.
	lastReregister time.Time
	// lastMismatchLog is when the loop last logged a protocol mismatch.
	lastMismatchLog time.Time
	// lastIDInUseLog is when the loop last logged that another process holds
	// this worker ID.
	lastIDInUseLog time.Time
	// unknownCodes holds the refusal codes already logged as unknown.
	unknownCodes map[string]bool
}

// New builds a Loop. A nil logger is replaced with a discard logger.
func New(t Transport, d Dispatcher, cfg Config, logger *slog.Logger) *Loop {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 35 * time.Second
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Loop{
		transport: t, dispatch: d, cfg: cfg, logger: logger,
		reregisterEvery: defaultReregisterEvery, mismatchLogEvery: defaultMismatchLogEvery,
	}
}

// Run blocks until ctx is canceled, running one request loop per queue.
func (l *Loop) Run(ctx context.Context) {
	queues := l.cfg.QueueIDs
	if len(queues) == 0 {
		queues = []string{""} // empty = server-side wildcard / default queue
	}
	done := make(chan struct{}, len(queues))
	for _, q := range queues {
		go func(queueID string) {
			defer func() { done <- struct{}{} }()
			l.runQueue(ctx, queueID)
		}(q)
	}
	for range queues {
		<-done
	}
}

// runQueue keeps one outstanding request for queueID, dispatching each batch.
func (l *Loop) runQueue(ctx context.Context, queueID string) {
	reqBytes := l.requestBody()
	for {
		if ctx.Err() != nil {
			return
		}
		if l.waitWhileGated(ctx) {
			continue // the loop's top returns if ctx ended
		}
		data, err := l.transport.RequestLease(ctx, l.cfg.WorkerID, queueID, reqBytes, l.cfg.RequestTimeout)
		if err != nil {
			// No server / timeout / transient: brief backoff, then re-request.
			if !pause(ctx, time.Second) {
				return
			}
			continue
		}
		var rep protocol.LeaseReply
		if err := json.Unmarshal(data, &rep); err != nil {
			l.logger.WarnContext(ctx, "lease: malformed reply", slog.Any("error", err))
			continue
		}
		if len(rep.Assignments) == 0 && rep.Refusal != nil {
			l.onRefusal(ctx, rep.Refusal)
			continue
		}
		l.dispatchBatch(ctx, rep.Assignments)
	}
}

// dispatchBatch decodes and dispatches one reply's assignments.
func (l *Loop) dispatchBatch(ctx context.Context, raws []json.RawMessage) {
	if len(raws) > 0 {
		// Only the registered process is leased work.
		l.setYielding(false)
	}
	batch := l.decodeBatch(ctx, raws)
	// Hold the whole batch first: dispatch is sequential, and an attempt
	// waiting behind another's session setup must already be reported.
	if h, ok := l.dispatch.(holder); ok {
		for _, m := range batch {
			h.Hold(m.AttemptID)
		}
	}
	for _, m := range batch {
		// A hand-back was logged by the dispatcher already.
		if err := l.dispatch.Dispatch(ctx, m); err != nil && !errors.Is(err, ErrHandedBack) {
			l.logger.WarnContext(ctx, "lease: dispatch failed", slog.String("task_id", m.TaskID), slog.Any("error", err))
		}
	}
}

// requestBody is the lease request this worker sends on every queue.
func (l *Loop) requestBody() []byte {
	req := protocol.LeaseRequest{
		WorkerID: l.cfg.WorkerID, InstanceID: l.cfg.InstanceID, ProtocolVersion: protocol.ProtocolVersion,
	}
	b, _ := json.Marshal(req) //nolint:errcheck // simple struct, never fails
	return b
}

// decodeBatch decodes a reply's assignments, logging and skipping any that
// are malformed or of another protocol version.
func (l *Loop) decodeBatch(ctx context.Context, raws []json.RawMessage) []*protocol.AssignMsg {
	batch := make([]*protocol.AssignMsg, 0, len(raws))
	for _, raw := range raws {
		m, err := decodeAssignment(raw)
		if err != nil {
			l.logger.WarnContext(ctx, "lease: malformed assignment", slog.Any("error", err))
			continue
		}
		batch = append(batch, m)
	}
	return batch
}

// waitWhileGated waits, when the gate holds the loop back, until its verdict
// changes or ctx ends, and reports whether it waited. The change channel is
// taken before the verdict is read, so a change between the two wakes the
// wait.
func (l *Loop) waitWhileGated(ctx context.Context) bool {
	var changed <-chan struct{}
	if l.cfg.Gate != nil {
		changed = l.cfg.Gate.Changed()
	}
	if !l.gateClosed(ctx) {
		return false
	}
	select {
	case <-ctx.Done():
	case <-changed:
	}
	return true
}

// pause waits d, returning false early when ctx is done.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// gateClosed reports whether the gate holds the loop back, logging each
// change of its verdict once.
func (l *Loop) gateClosed(ctx context.Context) bool {
	if l.cfg.Gate == nil {
		return false
	}
	// The read, the comparison and the log happen under one hold of gateMu.
	// Otherwise a queue holding an older verdict could record it after a newer
	// one and log the change twice, or a queue could act on a new verdict
	// before the queue that saw it first has logged it.
	l.gateMu.Lock()
	defer l.gateMu.Unlock()
	reason := l.cfg.Gate.Reason()
	changed := reason != l.gateReason
	l.gateReason = reason
	if changed {
		if reason != "" {
			l.logger.DebugContext(ctx, "lease: worker is unhealthy, not requesting work", slog.String("reason", reason))
		} else {
			l.logger.DebugContext(ctx, "lease: worker is healthy again, requesting work")
		}
	}
	return reason != ""
}

// decodeAssignment unmarshals one assignment from a lease reply and verifies
// its protocol version matches this worker's. encoding/json ignores fields it
// does not recognize, so a newer server's fields would decode cleanly into an
// older worker's protocol.AssignMsg and be dropped, running the task as if
// they were absent. The version check turns that into an error.
//
// A version mismatch means a partially upgraded farm (this worker's build is
// out of step with the server that leased it work), so the error names both
// the version the message carried and the version this worker expects.
func decodeAssignment(raw json.RawMessage) (*protocol.AssignMsg, error) {
	var m protocol.AssignMsg
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("lease: malformed assignment: %w", err)
	}
	if m.Version != protocol.ProtocolVersion {
		return nil, fmt.Errorf("lease: assignment %s has protocol version %q, this worker expects %q (server and worker are out of sync — upgrade one to match)",
			m.TaskID, m.Version, protocol.ProtocolVersion)
	}
	return &m, nil
}
