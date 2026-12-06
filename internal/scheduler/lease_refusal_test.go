// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// newRefusalScheduler is a scheduler whose refusals answer after 50ms and
// whose parks would take 30s, so a test can tell the two apart.
func newRefusalScheduler(t *testing.T, st store.Store) *Scheduler {
	t.Helper()
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseHoldTimeout = 30 * time.Second
	s.leaseRefusalDelay = 50 * time.Millisecond
	return s
}

// assertRefusal fails unless rep leased nothing, carries the refusal want (nil
// for none), and was answered after the refusal delay but without parking.
func assertRefusal(t *testing.T, s *Scheduler, rep protocol.LeaseReply, took time.Duration, want *protocol.LeaseRefusal) {
	t.Helper()
	if len(rep.Assignments) != 0 {
		t.Fatalf("reply has %d assignments, want none", len(rep.Assignments))
	}
	switch {
	case want == nil && rep.Refusal != nil:
		t.Fatalf("refusal = %+v, want none", *rep.Refusal)
	case want != nil && rep.Refusal == nil:
		t.Fatalf("refusal = none, want %+v", *want)
	case want != nil && *rep.Refusal != *want:
		t.Fatalf("refusal = %+v, want %+v", *rep.Refusal, *want)
	}
	if took < s.leaseRefusalDelay {
		t.Fatalf("answered in %v, want at least the refusal delay %v", took, s.leaseRefusalDelay)
	}
	if took > 5*time.Second {
		t.Fatalf("answered in %v: the refusal parked instead of answering after the delay", took)
	}
}

// TestLeaseRefusal_ProtocolMismatch pins that a request carrying another
// protocol version is told so, with the server's version, and leased nothing
// even with ready work waiting.
func TestLeaseRefusal_ProtocolMismatch(t *testing.T) {
	st := newCheckedFake(t)
	s := newRefusalScheduler(t, st)
	one := 1
	w, _ := seedLeaseFixture(t, st, []*int{&one})

	rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{WorkerID: w.ID, ProtocolVersion: "0"})
	assertRefusal(t, s, rep, took, &protocol.LeaseRefusal{
		Code: protocol.LeaseRefusalProtocolMismatch, ServerProtocolVersion: protocol.ProtocolVersion,
	})
}

// TestLeaseRefusal_NotRegistered pins that a worker the store does not hold
// is told it is not registered, so it registers again.
func TestLeaseRefusal_NotRegistered(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newRefusalScheduler(t, st)
			rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{
				WorkerID: "never-registered", ProtocolVersion: protocol.ProtocolVersion,
			})
			assertRefusal(t, s, rep, took, &protocol.LeaseRefusal{
				Code: protocol.LeaseRefusalNotRegistered, ServerProtocolVersion: protocol.ProtocolVersion,
			})
		})
	}
}

// TestLeaseRefusal_NoneForAnotherInstance pins that a process whose
// registration the store has not applied (another instance's row is stored)
// is given no reason. The server cannot tell a dead earlier process from a
// second live one sharing the worker ID, and telling that second process to
// register again would have the two take the ID from each other every few
// seconds, each registration handing the other's running tasks back to ready.
func TestLeaseRefusal_NoneForAnotherInstance(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newRefusalScheduler(t, st)
			one := 1
			w, _ := seedLeaseFixture(t, st, []*int{&one})
			mustRegisterInstance(t, st, w, "inst-a")

			rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{
				WorkerID: w.ID, InstanceID: "inst-b", ProtocolVersion: protocol.ProtocolVersion,
			})
			assertRefusal(t, s, rep, took, nil)
		})
	}
}

// TestLeaseRefusal_NoneWhenUnreadable pins that a store read error carries no
// reason: the worker may well be registered, and re-registering would only
// add load to a store that is already failing.
func TestLeaseRefusal_NoneWhenUnreadable(t *testing.T) {
	s := newRefusalScheduler(t, unreadableWorkerStore{Store: newCheckedFake(t)})
	rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{WorkerID: "w-1", ProtocolVersion: protocol.ProtocolVersion})
	assertRefusal(t, s, rep, took, nil)
}

// TestLeaseRefusal_NoneWhenFenced pins that a deposed server gives no reason:
// another server may hold the worker, so the worker must not re-register
// because of one that no longer serves it.
func TestLeaseRefusal_NoneWhenFenced(t *testing.T) {
	st := newCheckedFake(t)
	one := 1
	w, _ := seedLeaseFixture(t, st, []*int{&one})
	ctx, depose := leaderCtx(t, st)
	s, rec := newFenceScheduler(t, st, "f1")
	s.ctx = ctx
	s.leaseHoldTimeout = 30 * time.Second
	s.leaseRefusalDelay = 50 * time.Millisecond

	depose()
	s.fenced(ctx, fmt.Errorf("elsewhere: %w", store.ErrFenced))
	rec.assertFencedOnce(t)

	rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{WorkerID: w.ID, ProtocolVersion: protocol.ProtocolVersion})
	assertRefusal(t, s, rep, took, nil)
}

// TestLeaseRefusal_NoneWhenServed pins that a request with the server's
// protocol version, or none (a worker that predates the field), is served as
// before: with nothing to lease it parks for the hold and replies with no
// refusal.
func TestLeaseRefusal_NoneWhenServed(t *testing.T) {
	for _, version := range []string{"", protocol.ProtocolVersion} {
		t.Run("version="+version, func(t *testing.T) {
			st := newCheckedFake(t)
			s := newRefusalScheduler(t, st)
			s.leaseHoldTimeout = 50 * time.Millisecond
			s.leaseRefusalDelay = 10 * time.Second // a refusal would show as a slow answer
			w, _ := seedLeaseFixture(t, st, nil)

			rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{WorkerID: w.ID, ProtocolVersion: version})
			if rep.Refusal != nil {
				t.Fatalf("refusal = %+v, want none", *rep.Refusal)
			}
			if took >= s.leaseRefusalDelay {
				t.Fatalf("answered in %v: refused rather than served", took)
			}
		})
	}
}
