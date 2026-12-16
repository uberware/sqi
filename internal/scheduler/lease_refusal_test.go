// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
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

// anotherInstanceFixture seeds a worker registered as instance "inst-a" and
// returns it with the scheduler's clock, which starts after the registration
// heartbeat.
func anotherInstanceFixture(t *testing.T, s *Scheduler, st store.Store) (store.Worker, *fakeClock) {
	t.Helper()
	one := 1
	w, _ := seedLeaseFixture(t, st, []*int{&one})
	mustRegisterInstance(t, st, w, "inst-a")
	s.cfg.WorkerTimeout = 30 * time.Second
	clk := &fakeClock{t: time.Now().UTC().Add(time.Second)}
	s.now = clk.now
	return w, clk
}

// leaseAsInstanceB is a lease request from "inst-b", a process whose
// registration the store has not applied.
func leaseAsInstanceB(t *testing.T, s *Scheduler, w store.Worker) (protocol.LeaseReply, time.Duration) {
	t.Helper()
	return leaseReplyAs(t, s, protocol.LeaseRequest{
		WorkerID: w.ID, InstanceID: "inst-b", ProtocolVersion: protocol.ProtocolVersion,
	})
}

// TestLeaseRefusal_NoneWhileRegisteredInstanceMayBeLanding pins that a process
// refused because another instance's registration is stored is given no
// reason while that row is online and nothing shows the other process alive:
// a restarted worker whose registration is still on its way looks exactly
// like this, and its next request is served once the registration lands.
func TestLeaseRefusal_NoneWhileRegisteredInstanceMayBeLanding(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newRefusalScheduler(t, st)
			w, _ := anotherInstanceFixture(t, s, st)
			rep, took := leaseAsInstanceB(t, s, w)
			assertRefusal(t, s, rep, took, nil)
		})
	}
}

// TestLeaseRefusal_NotRegisteredWhenRegisteredInstanceOffline pins that once
// the heartbeat sweep has taken the stored instance's row offline, a process
// refused for it is told to register again. Heartbeats from other instances
// do not refresh the row, so offline means the registered process stopped
// heartbeating: a restart whose own registration was lost recovers. That
// holds when the registered process died reporting a health reason too: the
// reason is the dead process's, and only a registration (or that process's
// own heartbeat) clears it, so it must not hold the successor forever. The
// same goes for a capacity sleep, which a registration wakes.
func TestLeaseRefusal_NotRegisteredWhenRegisteredInstanceOffline(t *testing.T) {
	for _, tc := range []struct {
		name, healthReason string
		asleep             bool
	}{
		{"healthy", "", false},
		{"unhealthy", "required path /mnt/x is missing", false},
		{"asleep", "", true},
	} {
		for name, st := range raceBackends(t) {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				s := newRefusalScheduler(t, st)
				w, _ := anotherInstanceFixture(t, s, st)
				now := time.Now().UTC()
				if _, err := st.UpdateWorkerHeartbeat(t.Context(), w.ID, "inst-a", now, &now, nil, tc.healthReason); err != nil {
					t.Fatalf("UpdateWorkerHeartbeat: %v", err)
				}
				if tc.asleep {
					storetest.InjectWorkerPower(t, st, w.ID, store.PowerAsleep, "")
				}
				if _, _, err := st.OfflineWorker(t.Context(), w.ID, "inst-a", now); err != nil {
					t.Fatalf("OfflineWorker: %v", err)
				}
				rep, took := leaseAsInstanceB(t, s, w)
				assertRefusal(t, s, rep, took, &protocol.LeaseRefusal{
					Code: protocol.LeaseRefusalNotRegistered, ServerProtocolVersion: protocol.ProtocolVersion,
				})
			})
		}
	}
}

// TestLeaseRefusal_OfflineRowARegistrationCannotLiftStaysHeld pins the other
// side: an offline row an operator disabled, a capacity group is retiring, or
// whose credential was revoked is held with no reason whichever process asks,
// as before. A registration would lift none of them, so registering again
// would change nothing.
func TestLeaseRefusal_OfflineRowARegistrationCannotLiftStaysHeld(t *testing.T) {
	for name, hold := range map[string]func(t *testing.T, s *Scheduler, st store.Store, w store.Worker){
		"disabled": func(t *testing.T, _ *Scheduler, st store.Store, w store.Worker) {
			t.Helper()
			if _, err := st.SetWorkerDisabled(t.Context(), w.ID, true, ""); err != nil {
				t.Fatalf("SetWorkerDisabled: %v", err)
			}
		},
		"retiring": func(t *testing.T, _ *Scheduler, st store.Store, w store.Worker) {
			t.Helper()
			storetest.InjectWorkerPower(t, st, w.ID, store.PowerRetiring, "")
		},
		"revoked": func(t *testing.T, s *Scheduler, _ store.Store, w store.Worker) {
			t.Helper()
			s.cfg.NATSAuthEnabled = true // a revoke records nothing without broker authentication
			s.NoteWorkerRevoked(w.ID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			st := newCheckedFake(t)
			s := newRefusalScheduler(t, st)
			s.leaseHoldTimeout = 100 * time.Millisecond
			w, _ := anotherInstanceFixture(t, s, st)
			hold(t, s, st, w)
			if _, _, err := st.OfflineWorker(t.Context(), w.ID, "inst-a", time.Now().UTC()); err != nil {
				t.Fatalf("OfflineWorker: %v", err)
			}
			rep, _ := leaseAsInstanceB(t, s, w)
			if len(rep.Assignments) != 0 || rep.Refusal != nil {
				t.Fatalf("reply = %d assignments, refusal %+v; want none of either", len(rep.Assignments), rep.Refusal)
			}
		})
	}
}

// TestLeaseRefusal_WorkerIDInUse pins that a process refused for at least
// heartbeat_timeout, while the registered instance heartbeated after its
// first refusal, is told another live process holds the worker ID. Short of
// the timeout it is told nothing.
func TestLeaseRefusal_WorkerIDInUse(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newRefusalScheduler(t, st)
			w, clk := anotherInstanceFixture(t, s, st)

			rep, took := leaseAsInstanceB(t, s, w)
			assertRefusal(t, s, rep, took, nil)
			beat := clk.now().Add(time.Second)
			if _, err := st.UpdateWorkerHeartbeat(t.Context(), w.ID, "inst-a", beat, &beat, nil, ""); err != nil {
				t.Fatalf("UpdateWorkerHeartbeat: %v", err)
			}

			clk.advance(29 * time.Second)
			rep, took = leaseAsInstanceB(t, s, w)
			assertRefusal(t, s, rep, took, nil)

			clk.advance(time.Second)
			rep, took = leaseAsInstanceB(t, s, w)
			assertRefusal(t, s, rep, took, &protocol.LeaseRefusal{
				Code: protocol.LeaseRefusalWorkerIDInUse, ServerProtocolVersion: protocol.ProtocolVersion,
			})
		})
	}
}

// TestLeaseRefusal_NoneWhileDeadRowStillOnline pins that a registered process
// that has not heartbeated since the first refusal is never reported as in
// use, however long the run lasts: it is most likely dead with the sweep yet
// to take its row offline, and the requester a restart of it. Telling an
// operator two machines share the ID would be wrong.
func TestLeaseRefusal_NoneWhileDeadRowStillOnline(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newRefusalScheduler(t, st)
			w, clk := anotherInstanceFixture(t, s, st)

			rep, took := leaseAsInstanceB(t, s, w)
			assertRefusal(t, s, rep, took, nil)
			clk.advance(5 * time.Minute)
			rep, took = leaseAsInstanceB(t, s, w)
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
// protocol version, or none (a worker that predates the field), is served:
// with nothing to lease it parks for the hold and replies with no refusal.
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
