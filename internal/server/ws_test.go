// SPDX-License-Identifier: AGPL-3.0-or-later

package server

// Tests for the WebSocket-hub wiring: wsJobOwnerResolver itself, and
// newWSHub, the wrapper around ws.NewHub that (*Server).start calls. Nothing
// else in this package constructs the hub with a store-backed resolver, so
// these tests are what catch newWSHub dropping owner scoping.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/ws"
)

// TestWsJobOwnerResolver directly pins wsJobOwnerResolver's behavior: it
// resolves a known job's owner, and fails closed (returns "") when the job
// cannot be resolved.
func TestWsJobOwnerResolver(t *testing.T) {
	st := fake.New()
	seedTestJob(t, st, "job-1", "alice")

	resolve := wsJobOwnerResolver(st)

	got, err := resolve("job-1")
	if err != nil || got != "alice" {
		t.Errorf("resolve(job-1) = (%q, %v), want (%q, nil)", got, err, "alice")
	}
	// A missing job must fail closed AND report the error, so the hub knows
	// not to memoize the empty owner.
	got, err = resolve("does-not-exist")
	if got != "" {
		t.Errorf("resolve(does-not-exist) = %q, want %q (must fail closed)", got, "")
	}
	if err == nil {
		t.Error("resolve(does-not-exist) returned a nil error; an unresolvable job must not be cacheable")
	}
}

// TestNewWSHub_ScopedClientReceivesOwnJobEventsOnly exercises the actual
// wiring (*Server).start uses — newWSHub with auth enabled — end to end
// through the real Hub API rather than constructing a hub with a hand-rolled
// resolver. A scoped client must receive NotifyTask pushes for its own job
// (resolved via the real store, TaskEvent carries no Owner field so the
// resolver is the only source of truth) and must not receive pushes for
// another owner's job. If newWSHub silently dropped owner scoping, the owner
// cache could never resolve anything and this would fail on the first
// assertion. authEnabled=true here: this test is pinning the
// auth-enabled path specifically — see
// TestNewWSHub_AuthDisabled_ResolverNeverReadsStore for the auth-off path.
func TestNewWSHub_ScopedClientReceivesOwnJobEventsOnly(t *testing.T) {
	st := fake.New()
	seedTestJob(t, st, "job-alice", "alice")
	seedTestJob(t, st, "job-bob", "bob")

	hub := newWSHub(testLogger(), st, true, 0)

	ch := hub.Register("c1", ws.Scope{Owner: "alice"})
	if err := hub.Subscribe("c1", ws.SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	hub.NotifyTask(ws.TaskEvent{JobID: "job-alice", TaskID: "t1", Status: "running"})
	hub.NotifyTask(ws.TaskEvent{JobID: "job-bob", TaskID: "t2", Status: "running"})

	select {
	case env := <-ch:
		if env.Subject != ws.SubjectJobs {
			t.Fatalf("subject = %q, want %q", env.Subject, ws.SubjectJobs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scoped client did not receive NotifyTask push for its own job " +
			"— newWSHub's resolver wiring is broken")
	}

	// job-bob's push must never arrive: nothing else should be queued.
	select {
	case env := <-ch:
		t.Fatalf("scoped client unexpectedly received a second push (subject=%q) — cross-owner leak", env.Subject)
	case <-time.After(200 * time.Millisecond):
	}
}

// seedTestJob inserts a minimal job owned by owner.
func seedTestJob(t *testing.T, st store.Store, id, owner string) {
	t.Helper()
	storetest.Submit(t, st, store.JobSubmission{Job: store.Job{
		ID:     id,
		Name:   id,
		Owner:  owner,
		Status: store.JobStatusPending,
	}})
}

// countingStore wraps a store.Store and counts calls to GetJob, so tests can
// assert a code path performs zero store reads without depending on timing.
type countingStore struct {
	store.Store

	getJobCalls        atomic.Int64
	deleteExpiredCalls atomic.Int64
}

func (c *countingStore) GetJob(ctx context.Context, id string) (store.Job, error) {
	c.getJobCalls.Add(1)
	return c.Store.GetJob(ctx, id)
}

func (c *countingStore) DeleteExpiredSessions(ctx context.Context, now time.Time) (int, error) {
	c.deleteExpiredCalls.Add(1)
	return c.Store.DeleteExpiredSessions(ctx, now)
}

// TestNewWSHub_AuthDisabled_ResolverNeverReadsStore pins the auth-off path:
// newWSHub must wire no owner resolver, so ownerCache.get short-circuits
// before ever touching the store, no matter how many job/task events fire and
// even with zero registered clients.
func TestNewWSHub_AuthDisabled_ResolverNeverReadsStore(t *testing.T) {
	st := &countingStore{Store: fake.New()}
	seedTestJob(t, st, "job-1", "") // owner-less: the auth-off norm

	hub := newWSHub(testLogger(), st, false, 0)

	// Zero registered clients.
	for range 10 {
		hub.NotifyTask(ws.TaskEvent{JobID: "job-1", TaskID: "t1", Status: "running"})
		hub.NotifyJob(ws.JobEvent{JobID: "job-1", Status: "running"})
	}

	if got := st.getJobCalls.Load(); got != 0 {
		t.Fatalf("GetJob calls = %d, want 0 (auth disabled must wire a nil resolver, "+
			"no store reads)", got)
	}
}

// TestNewWSHub_AuthEnabled_OwnerlessJobResolvesOnce pins the auth-on
// counterpart. A job with no owner — every job submitted before auth was
// enabled — must not re-query the store on every task event. The resolver
// returns an error only for a failed lookup, so the owner cache can tell "no
// owner" from "lookup failed" and caches the empty owner after the first read.
func TestNewWSHub_AuthEnabled_OwnerlessJobResolvesOnce(t *testing.T) {
	st := &countingStore{Store: fake.New()}
	seedTestJob(t, st, "job-1", "") // owner-less: a pre-auth job

	hub := newWSHub(testLogger(), st, true, 0)

	for range 25 {
		hub.NotifyTask(ws.TaskEvent{JobID: "job-1", TaskID: "t1", Status: "running"})
	}

	if got := st.getJobCalls.Load(); got != 1 {
		t.Fatalf("GetJob calls = %d, want 1 (an owner-less job must be resolved "+
			"once and memoized, not re-read on every task event)", got)
	}
}

// TestNewWSHub_AuthEnabled_FailedLookupIsRateLimited is the other half of
// that trade-off. A failed lookup must not be memoized permanently (one
// transient error would hide the job forever), but it must not be retried on
// every event either: resolution runs synchronously on the dispatch
// goroutine, so a degraded store would otherwise cost one blocking call per
// task event. The cooldown bounds it to one attempt per job per window;
// recovery after the window is covered by the ws package's own tests, which
// can control the clock.
func TestNewWSHub_AuthEnabled_FailedLookupIsRateLimited(t *testing.T) {
	st := &countingStore{Store: fake.New()}
	// No job seeded, so every GetJob fails with ErrNotFound.

	hub := newWSHub(testLogger(), st, true, 0)

	for range 25 {
		hub.NotifyTask(ws.TaskEvent{JobID: "missing", TaskID: "t1", Status: "running"})
	}

	if got := st.getJobCalls.Load(); got != 1 {
		t.Fatalf("GetJob calls = %d, want 1 (a failing lookup must be suppressed "+
			"for the cooldown, not retried on every event)", got)
	}
}

// TestNewWSHub_AppliesMaxSubscriptions pins that newWSHub passes the
// subscription cap to the hub with auth on and off alike.
func TestNewWSHub_AppliesMaxSubscriptions(t *testing.T) {
	for _, authEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("auth=%v", authEnabled), func(t *testing.T) {
			hub := newWSHub(testLogger(), fake.New(), authEnabled, 1)
			hub.Register("c1", ws.Scope{All: true})
			if err := hub.Subscribe("c1", ws.SubjectJobs, 0); err != nil {
				t.Fatalf("first subject: %v", err)
			}
			if err := hub.Subscribe("c1", ws.SubjectWorkers, 0); !errors.Is(err, ws.ErrTooManySubscriptions) {
				t.Fatalf("second subject: err = %v, want ws.ErrTooManySubscriptions", err)
			}
		})
	}
}

// TestServer_BuildWSHub_CarriesTheConfiguredCap pins the hub both the start
// path and an HA promotion build: it gets the server's configured cap, so a
// leader change does not lift it.
func TestServer_BuildWSHub_CarriesTheConfiguredCap(t *testing.T) {
	s := &Server{cfg: Config{WSMaxSubscriptions: 1}, store: fake.New(), logger: testLogger()}
	hub := s.buildWSHub()
	hub.Register("c1", ws.Scope{All: true})
	if err := hub.Subscribe("c1", ws.SubjectJobs, 0); err != nil {
		t.Fatalf("first subject: %v", err)
	}
	if err := hub.Subscribe("c1", ws.SubjectWorkers, 0); !errors.Is(err, ws.ErrTooManySubscriptions) {
		t.Fatalf("second subject: err = %v, want ws.ErrTooManySubscriptions", err)
	}
}
