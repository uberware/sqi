// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestProbeTimes(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return now.Add(d) }
	type step struct {
		op    string // set, lower, forget, reset, check
		d     time.Duration
		since string // set: "before" a stale generation read before the other steps, else ""
		skip  bool   // check: whether a lease at now+d skips the query
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"unknown queries", []step{{op: "check", skip: false}}},
		{"set skips until then", []step{
			{op: "set", d: 5 * time.Minute},
			{op: "check", skip: true},
			{op: "check", d: 5*time.Minute - time.Nanosecond, skip: true},
			{op: "check", d: 5 * time.Minute, skip: false},
		}},
		{"set to now queries", []step{{op: "set"}, {op: "check", skip: false}}},
		{"set to never skips", []step{{op: "set", d: -1}, {op: "check", d: 1000 * time.Hour, skip: true}}},
		{"lower lowers", []step{
			{op: "set", d: 10 * time.Minute},
			{op: "lower", d: 3 * time.Minute},
			{op: "check", d: 2 * time.Minute, skip: true},
			{op: "check", d: 3 * time.Minute, skip: false},
		}},
		{"lower never raises", []step{
			{op: "set", d: 3 * time.Minute},
			{op: "lower", d: 10 * time.Minute},
			{op: "check", d: 3 * time.Minute, skip: false},
		}},
		{"lower leaves an unknown worker unknown", []step{
			{op: "lower", d: 10 * time.Minute},
			{op: "check", skip: false},
		}},
		{"reset forgets", []step{
			{op: "set", d: -1},
			{op: "reset"},
			{op: "check", skip: false},
		}},
		// A query that began before a lower must not raise what the lower
		// wrote.
		{"a stale set keeps a later lower", []step{
			{op: "set", d: 10 * time.Minute},
			{op: "lower", d: 3 * time.Minute},
			{op: "set", d: -1, since: "before"},
			{op: "check", d: 2 * time.Minute, skip: true},
			{op: "check", d: 3 * time.Minute, skip: false},
		}},
		{"a stale set lowers too", []step{
			{op: "set", d: 10 * time.Minute},
			{op: "lower", d: 8 * time.Minute},
			{op: "set", d: 3 * time.Minute, since: "before"},
			{op: "check", d: 3 * time.Minute, skip: false},
		}},
		{"a stale set after a lower of an unknown worker leaves it unknown", []step{
			{op: "lower", d: 3 * time.Minute},
			{op: "set", d: -1, since: "before"},
			{op: "check", skip: false},
		}},
		{"a stale set is dropped after a reset", []step{
			{op: "reset"},
			{op: "set", d: -1, since: "before"},
			{op: "check", skip: false},
		}},
		{"forget makes a known worker unknown", []step{
			{op: "set", d: -1},
			{op: "forget"},
			{op: "check", skip: false},
		}},
		{"a stale set after a forget leaves it unknown", []step{
			{op: "set", d: -1},
			{op: "forget"},
			{op: "set", d: -1, since: "before"},
			{op: "check", skip: false},
		}},
		{"a set after the lower is read takes its value", []step{
			{op: "lower", d: 3 * time.Minute},
			{op: "set", d: 10 * time.Minute},
			{op: "check", d: 5 * time.Minute, skip: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p probeTimes
			before := p.generation()
			for i, s := range tc.steps {
				v := at(s.d)
				if s.d < 0 {
					v = farFuture
				}
				switch s.op {
				case "set":
					since := p.generation()
					if s.since == "before" {
						since = before
					}
					p.set("w1", v, since)
				case "lower":
					p.lower("w1", v)
				case "forget":
					p.forget("w1")
				case "reset":
					p.reset()
				case "check":
					if got := p.skip("w1", v); got != s.skip {
						t.Fatalf("step %d: skip at %v = %v, want %v", i, s.d, got, s.skip)
					}
				}
			}
			if p.skip("w2", now) {
				t.Error("another worker skips; want it unknown")
			}
		})
	}
}

// probeCounter counts ListProbingJobs calls on top of leaseCallCounter.
type probeCounter struct{ *leaseCallCounter }

func (c probeCounter) ListProbingJobs(ctx context.Context, workerID string, now time.Time) ([]store.ProbingJob, *time.Time, error) {
	c.count("ListProbingJobs")
	return c.Store.ListProbingJobs(ctx, workerID, now)
}

// newProbeCountFixture is newExclusionFixture with w1 at 10 cores and
// ListProbingJobs counted.
func newProbeCountFixture(t *testing.T) *exclusionFixture {
	t.Helper()
	f := newExclusionFixture(t, func(w *store.Worker) { w.CPUCount = 10 })
	f.s.store = probeCounter{f.calls}
	return f
}

// probeQueries is the number of ListProbingJobs calls so far.
func (f *exclusionFixture) probeQueries() int {
	return f.calls.snapshot()["ListProbingJobs"]
}

// assertProbeQueries fails unless running lease makes want ListProbingJobs
// calls, and returns what it leased.
func assertProbeQueries(t *testing.T, f *exclusionFixture, want int, what string, lease func() []string) []string {
	t.Helper()
	before := f.probeQueries()
	got := lease()
	if n := f.probeQueries() - before; n != want {
		t.Fatalf("%s: %d probe queries, want %d", what, n, want)
	}
	return got
}

func TestLeaseWalk_SkipsProbeQueryUntilExclusionEnds(t *testing.T) {
	f := newProbeCountFixture(t)
	assertProbeQueries(t, f, 1, "first lease", func() []string { return f.lease(t, f.w1) })
	assertProbeQueries(t, f, 0, "lease with no exclusion", func() []string { return f.lease(t, f.w1) })

	// The scheduler's own exclusion write lowers the cached time.
	job, ids := f.submit(t, 5, nil)
	f.fail(t, ids[0], "w1")
	f.fail(t, ids[1], "w1")
	until := f.mustRow(t, job, "w1").ExcludedUntil
	if until == nil {
		t.Fatal("w1 not excluded after two failures")
	}
	start := until.Add(-10 * time.Minute)
	for _, d := range []time.Duration{time.Minute, 5 * time.Minute} {
		got := assertProbeQueries(t, f, 0, "lease while excluded", func() []string { return f.leaseAt(t, f.w1, start.Add(d)) })
		if len(got) != 0 {
			t.Fatalf("w1 excluded leased %v, want nothing", got)
		}
	}
	got := assertProbeQueries(t, f, 1, "lease after the exclusion ended", func() []string {
		return f.leaseAt(t, f.w1, until.Add(time.Second))
	})
	if len(got) != 1 || !slices.Contains(ids, got[0]) {
		t.Fatalf("probing w1 leased %v, want exactly one task of the job", got)
	}
	// The probe is in flight: the query found it, so the time stays "now" and
	// the next lease queries again, which refuses the job.
	got = assertProbeQueries(t, f, 1, "lease with the probe in flight", func() []string {
		return f.leaseAt(t, f.w1, until.Add(2*time.Second))
	})
	if len(got) != 0 {
		t.Fatalf("w1 with its probe in flight leased %v, want nothing", got)
	}
}

func TestLeaseWalk_ProbeAfterRetryReopensJob(t *testing.T) {
	f := newProbeCountFixture(t)
	job, ids := f.submit(t, 5, nil)
	f.exclude(t, job, "w1", 10*time.Minute, time.Now().UTC().Add(-11*time.Minute))
	if err := f.s.CancelJob(t.Context(), job); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	assertProbeQueries(t, f, 1, "first lease", func() []string { return f.lease(t, f.w1) })
	assertProbeQueries(t, f, 0, "lease with only a finished job's exclusion", func() []string { return f.lease(t, f.w1) })

	if n, err := f.s.RetryJob(t.Context(), job); err != nil || n != len(ids) {
		t.Fatalf("RetryJob = (%d, %v), want %d revived", n, err, len(ids))
	}
	got := assertProbeQueries(t, f, 1, "lease after the retry", func() []string { return f.lease(t, f.w1) })
	if len(got) != 1 || !slices.Contains(ids, got[0]) {
		t.Fatalf("w1 leased %v after the retry, want one probe task of the job", got)
	}
}

// racingProbeStore runs after once, the first time a probe query has read the
// store and before its answer reaches the lease walk.
type racingProbeStore struct {
	probeCounter

	after func()
}

func (r *racingProbeStore) ListProbingJobs(ctx context.Context, workerID string, now time.Time) ([]store.ProbingJob, *time.Time, error) {
	probes, next, err := r.probeCounter.ListProbingJobs(ctx, workerID, now)
	if r.after != nil {
		after := r.after
		r.after = nil
		after()
	}
	return probes, next, err
}

// TestLeaseWalk_ProbeQueryRacingAnExclusion: an exclusion written after a
// probe query read the store, but before the query's answer was recorded, is
// not lost: the answer (no exclusion, so never) cannot raise the time the
// exclusion lowered, and the lease after the exclusion ends queries.
func TestLeaseWalk_ProbeQueryRacingAnExclusion(t *testing.T) {
	f := newProbeCountFixture(t)
	job, ids := f.submit(t, 5, nil)
	racing := &racingProbeStore{probeCounter: probeCounter{f.calls}}
	racing.after = func() {
		f.fail(t, ids[0], "w1")
		f.fail(t, ids[1], "w1")
	}
	f.s.store = racing
	start := time.Now().UTC()
	// Known and due, as after a lease that found a probe: the racing lease
	// queries, and only the race can leave the time due again.
	f.s.probeTimes.set("w1", start, f.s.probeTimes.generation())
	if got := assertProbeQueries(t, f, 1, "racing lease", func() []string { return f.leaseAt(t, f.w1, start) }); len(got) != 0 {
		t.Fatalf("w1 leased %v while being excluded, want nothing", got)
	}
	until := f.mustRow(t, job, "w1").ExcludedUntil
	if until == nil {
		t.Fatal("w1 not excluded after two failures")
	}
	got := assertProbeQueries(t, f, 1, "lease after the exclusion ended", func() []string {
		return f.leaseAt(t, f.w1, until.Add(time.Second))
	})
	if len(got) != 1 || !slices.Contains(ids, got[0]) {
		t.Fatalf("probing w1 leased %v, want exactly one task of the job", got)
	}
}

// errAfterCommit is what ambiguousStore returns after a write that committed.
var errAfterCommit = errors.New("connection lost during COMMIT")

// ambiguousStore commits RecordTaskFailure and RecordWorkerFault for real and
// then, while failing is set, returns errAfterCommit: a commit whose outcome
// the caller cannot know.
type ambiguousStore struct {
	probeCounter

	failing bool
}

func (a *ambiguousStore) RecordTaskFailure(
	ctx context.Context, attemptID, taskID string, exitCode *int, sessionID, message string,
	workerFault bool, p store.ExclusionPolicy, now time.Time,
) (store.TaskFailureResult, error) {
	res, err := a.Store.RecordTaskFailure(ctx, attemptID, taskID, exitCode, sessionID, message, workerFault, p, now)
	if err == nil && a.failing {
		return store.TaskFailureResult{}, errAfterCommit
	}
	return res, err
}

func (a *ambiguousStore) RecordWorkerFault(
	ctx context.Context, attemptID, taskID string, exitCode *int, sessionID, message string,
	p store.ExclusionPolicy, avoidUntil, now time.Time,
) (requeued, firstClose bool, ex store.ExclusionUpdate, err error) {
	requeued, firstClose, ex, err = a.Store.RecordWorkerFault(ctx, attemptID, taskID, exitCode, sessionID, message, p, avoidUntil, now)
	if err == nil && a.failing {
		return false, false, store.ExclusionUpdate{}, errAfterCommit
	}
	return requeued, firstClose, ex, err
}

// TestLeaseWalk_FailureWriteErrorForgetsWorker: a failure write that commits
// an exclusion but returns an error leaves the scheduler unable to tell, and
// a redelivery is no longer the first close, so nothing would lower the
// worker's time. The error makes the worker unknown instead: after the
// exclusion ends, its next lease queries and takes only the probe.
func TestLeaseWalk_FailureWriteErrorForgetsWorker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault string
	}{
		{"RecordTaskFailure", ""},
		{"RecordWorkerFault", protocol.FaultWorker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProbeCountFixture(t)
			amb := &ambiguousStore{probeCounter: probeCounter{f.calls}}
			f.s.store = amb
			assertProbeQueries(t, f, 1, "first lease", func() []string { return f.lease(t, f.w1) })
			assertProbeQueries(t, f, 0, "lease with no exclusion", func() []string { return f.lease(t, f.w1) })

			job, ids := f.submit(t, 5, nil)
			report := func(a store.TaskAttempt) error {
				exit := 1
				now := time.Now().UTC()
				return f.s.handleTaskFailed(t.Context(), a, protocol.TaskStatusMsg{
					Version: protocol.ProtocolVersion, TaskID: a.TaskID, AttemptID: a.ID,
					Status: "failed", ExitCode: &exit, Message: "boom", Fault: tc.fault, At: now,
				}, now)
			}
			running := func(taskID string) store.TaskAttempt {
				return storetest.Running(t, f.st, store.LeaseRequest{TaskID: taskID, WorkerID: "w1"})
			}
			if err := report(running(ids[0])); err != nil {
				t.Fatalf("first failure: %v", err)
			}
			second := running(ids[1])
			amb.failing = true
			if err := report(second); !errors.Is(err, errAfterCommit) {
				t.Fatalf("second failure = %v, want %v", err, errAfterCommit)
			}
			// The redelivery finishes the report, but is not the first close,
			// so it reports no exclusion.
			amb.failing = false
			if err := report(second); err != nil {
				t.Fatalf("redelivered second failure: %v", err)
			}
			until := f.mustRow(t, job, "w1").ExcludedUntil
			if until == nil {
				t.Fatal("the committed write did not exclude w1")
			}
			got := assertProbeQueries(t, f, 1, "lease after the exclusion ended", func() []string {
				return f.leaseAt(t, f.w1, until.Add(time.Second))
			})
			if len(got) != 1 || !slices.Contains(ids, got[0]) {
				t.Fatalf("probing w1 leased %v, want exactly one task of the job", got)
			}
		})
	}
}
