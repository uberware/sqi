// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for attemptreconcile.go: the in-memory reconciler that remembers which
// attempts each live worker reports, and the heartbeat-sweep hook that reclaims
// an open attempt its worker has stopped reporting.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/ws"
)

// caughtUp is a task-consumer position far enough ahead of every fixture time
// that it never holds a reclaim back.
var caughtUp = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// TestReconcilerDue_WaitsForTaskConsumer pins that an omitted attempt is
// reclaimed only once the task-status consumer has handled everything its
// worker published before the omitting heartbeat.
func TestReconcilerDue_WaitsForTaskConsumer(t *testing.T) {
	const grace, skew = 2 * time.Minute, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	stamp := t0.Add(150 * time.Second)
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0}}
	cases := []struct {
		name          string
		taskEffective time.Time
		want          bool
	}{
		{"consumer behind the heartbeat: kept", t0.Add(100 * time.Second), false},
		{"consumer at the heartbeat: reclaimed", stamp, true},
		{"consumer has seen no marker: kept", time.Time{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReconciler(grace, skew)
			r.record("w1", stamp, stamp, stamp, nil)
			got := r.due(open, stamp, tc.taskEffective, nil)
			if (len(got) == 1) != tc.want {
				t.Fatalf("due = %v, want reclaim=%v", got, tc.want)
			}
		})
	}
}

// TestReconcilerDue_SkipsPendingAttempt pins that an attempt with a task-status
// message still unapplied is not reclaimed, even with the consumer caught up.
func TestReconcilerDue_SkipsPendingAttempt(t *testing.T) {
	const grace, skew = 2 * time.Minute, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	stamp := t0.Add(150 * time.Second)
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0}}
	r := newReconciler(grace, skew)
	r.record("w1", stamp, stamp, stamp, nil)

	pending := map[string]bool{"a1": true}
	if got := r.due(open, stamp, stamp, pending); len(got) != 0 {
		t.Fatalf("due = %v, want none while a1 has a pending status message", got)
	}
	if got := r.due(open, stamp, stamp, nil); len(got) != 1 {
		t.Fatalf("due = %v, want a1 reclaimed once nothing is pending", got)
	}
}

// latestReport returns the latest report r keeps for workerID.
func latestReport(r *reconciler, workerID string) (workerReport, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	reps := r.reports[workerID]
	if len(reps) == 0 {
		return workerReport{}, false
	}
	return reps[len(reps)-1], true
}

// recordEverySecond records one report a second from w1, from the first time
// to the second, each omitting every attempt and with its send, receipt and
// broker stamp all at the same instant.
func recordEverySecond(r *reconciler, from, to time.Time) {
	for at := from; !at.After(to); at = at.Add(time.Second) {
		r.record("w1", at, at, at, nil)
	}
}

// TestReconcilerDue_DecidesOnTheNewestAppliedReport pins that due decides on
// the newest report the task-status consumer has applied, not only the
// latest: a worker heartbeating faster than the markers always has a report
// newer than the newest applied marker, and judging only that one would hold
// the reclaim back for as long as that lasts.
func TestReconcilerDue_DecidesOnTheNewestAppliedReport(t *testing.T) {
	const grace, skew = 40 * time.Second, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	now := t0.Add(45 * time.Second)
	// Restored: the attempt was opened long ago and never reported since.
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0.Add(-time.Hour)}}
	cases := []struct {
		name          string
		taskEffective time.Time
		want          bool
	}{
		{"markers trail the latest heartbeat by 1.5 s: reclaimed", now.Add(-1500 * time.Millisecond), true},
		{"markers trail it by 3.5 s: reclaimed", now.Add(-3500 * time.Millisecond), true},
		{"task consumer behind every kept report: kept", t0.Add(-time.Second), false},
		{"task consumer has seen no marker: kept", time.Time{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReconciler(grace, skew)
			recordEverySecond(r, t0, now)
			if got := r.due(open, now, tc.taskEffective, nil); (len(got) == 1) != tc.want {
				t.Fatalf("due = %v, want reclaim=%v", got, tc.want)
			}
		})
	}
}

// TestReconcilerDue_LatestReportHoldingTheAttemptKeepsIt pins that an attempt
// the latest report lists is never reclaimed, even when an older report the
// task-status consumer has applied omits it.
func TestReconcilerDue_LatestReportHoldingTheAttemptKeepsIt(t *testing.T) {
	const grace, skew = 40 * time.Second, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	now := t0.Add(45 * time.Second)
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0.Add(-time.Hour)}}
	r := newReconciler(grace, skew)
	recordEverySecond(r, t0, now.Add(-time.Second))
	r.record("w1", now, now, now, []string{"a1"})
	if got := r.due(open, now, now.Add(-1500*time.Millisecond), nil); len(got) != 0 {
		t.Fatalf("due = %v, want a1 kept: the latest report holds it", got)
	}
}

// TestReconcilerDue_LaterSightingKeepsTheAttempt pins that a report naming the
// attempt after the deciding one keeps it until it has gone unreported for
// grace since then, though the deciding report omits it.
func TestReconcilerDue_LaterSightingKeepsTheAttempt(t *testing.T) {
	const grace, skew = 40 * time.Second, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	now := t0.Add(45 * time.Second)
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0.Add(-time.Hour)}}
	r := newReconciler(grace, skew)
	recordEverySecond(r, t0, t0.Add(20*time.Second))
	seen := t0.Add(21 * time.Second)
	r.record("w1", seen, seen, seen, []string{"a1"})
	recordEverySecond(r, t0.Add(22*time.Second), now)
	if got := r.due(open, now, t0.Add(30*time.Second), nil); len(got) != 0 {
		t.Fatalf("due = %v, want a1 kept: it was reported %v before the deciding report", got, t0.Add(30*time.Second).Sub(seen))
	}
}

// TestReconciler_KeepsOnlyRecentReports pins the bound on what is kept per
// worker: at most maxKeptReports reports, none but the latest older than
// grace.
func TestReconciler_KeepsOnlyRecentReports(t *testing.T) {
	const grace, skew = 40 * time.Second, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)

	r := newReconciler(grace, skew)
	recordEverySecond(r, t0, t0.Add(10*time.Minute))
	if got := len(r.reports["w1"]); got > maxKeptReports {
		t.Errorf("kept %d reports, want at most %d", got, maxKeptReports)
	}

	r = newReconciler(grace, skew)
	for i := range 5 {
		at := t0.Add(time.Duration(i) * 15 * time.Second)
		r.record("w1", at, at, at, nil)
	}
	latest := t0.Add(60 * time.Second)
	for _, rep := range r.reports["w1"] {
		if latest.Sub(rep.receivedAt) >= grace {
			t.Errorf("kept a report received %v before the latest, want none %v or older", latest.Sub(rep.receivedAt), grace)
		}
	}
}

func TestReconciler_Due(t *testing.T) {
	const grace, skew = 2 * time.Minute, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	att := func(created time.Time) store.OpenAttempt {
		return store.OpenAttempt{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: created}
	}
	type report struct {
		at       time.Time // both the worker's At and the receive time, unless skewed
		workerAt time.Time // zero: same as at
		ids      []string
	}
	cases := []struct {
		name    string
		reports []report
		open    store.OpenAttempt
		now     time.Time
		want    bool
	}{
		{
			"reported → kept",
			[]report{{at: t0.Add(3 * time.Minute), ids: []string{"a1"}}},
			att(t0), t0.Add(3 * time.Minute), false,
		},
		{
			"missing for less than grace → kept",
			[]report{{at: t0.Add(1 * time.Minute), ids: []string{"a1"}}, {at: t0.Add(2 * time.Minute)}},
			att(t0), t0.Add(2 * time.Minute), false,
		},
		{
			"missing for grace → reclaimed",
			[]report{{at: t0.Add(1 * time.Minute), ids: []string{"a1"}}, {at: t0.Add(3*time.Minute + time.Second)}},
			att(t0), t0.Add(3*time.Minute + time.Second), true,
		},
		{
			"never reported, created grace ago → reclaimed",
			[]report{{at: t0.Add(2*time.Minute + time.Second)}},
			att(t0), t0.Add(2*time.Minute + time.Second), true,
		},
		{
			"latest report stale → kept (worker may be gone; the offline sweep owns it)",
			[]report{{at: t0.Add(3 * time.Minute)}},
			att(t0), t0.Add(3*time.Minute + skew + time.Second), false,
		},
		{"no report from this worker → kept", nil, att(t0), t0.Add(10 * time.Minute), false},
		{
			"skewed report is ignored",
			[]report{{at: t0.Add(3 * time.Minute), workerAt: t0.Add(3*time.Minute - skew - time.Second)}},
			att(t0), t0.Add(3 * time.Minute), false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReconciler(grace, skew)
			for _, rp := range tc.reports {
				wa := rp.workerAt
				if wa.IsZero() {
					wa = rp.at
				}
				r.record("w1", wa, rp.at, time.Time{}, rp.ids)
			}
			got := r.due([]store.OpenAttempt{tc.open}, tc.now, caughtUp, nil)
			if (len(got) == 1) != tc.want {
				t.Fatalf("due = %v, want reclaim=%v", got, tc.want)
			}
		})
	}
}

// TestReconciler_LateOlderReportCannotReplaceANewerOne pins that a heartbeat
// delivered after a newer one (a redelivery, or one held up in transit) does
// not replace it. With grace equal to the skew bound and a worker clock running
// ahead, the older report would otherwise pass the skew check, omit an attempt
// the newer one named, and be stamped late enough to reclaim it.
func TestReconciler_LateOlderReportCannotReplaceANewerOne(t *testing.T) {
	const grace, skew, ahead = 30 * time.Second, 30 * time.Second, 20 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	r := newReconciler(grace, skew)
	newer := t0.Add(3 * time.Minute)
	r.record("w1", newer.Add(ahead), newer, time.Time{}, []string{"a1"})
	late := newer.Add(35 * time.Second)
	r.record("w1", newer.Add(ahead-10*time.Second), late, time.Time{}, nil) // sent before a1 was leased
	open := store.OpenAttempt{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: newer.Add(-time.Second)}
	if got := r.due([]store.OpenAttempt{open}, late, caughtUp, nil); len(got) != 0 {
		t.Fatalf("due = %v; the older report replaced the newer one that holds a1", got)
	}
}

// TestReconciler_RecordWarnsOncePerSkewedEpisode pins that a delayed or
// skewed heartbeat warns once per episode: the first out-of-window report
// warns, later ones in the same episode do not, and an in-window report ends
// the episode so the next out-of-window one warns again (a single delayed
// heartbeat must not use up the worker's only warning).
func TestReconciler_RecordWarnsOncePerSkewedEpisode(t *testing.T) {
	r := newReconciler(2*time.Minute, 30*time.Second)
	now := time.Now().UTC()
	if !r.record("w1", now.Add(-time.Hour), now, time.Time{}, nil) {
		t.Fatal("first skewed report should ask the caller to warn")
	}
	if r.record("w1", now.Add(-time.Hour), now.Add(time.Second), time.Time{}, nil) {
		t.Fatal("a second skewed report from the same worker should not warn again")
	}
	if _, ok := r.reports["w1"]; ok {
		t.Fatal("a skewed report must not be recorded")
	}
	in := now.Add(2 * time.Second)
	if r.record("w1", in, in, time.Time{}, nil) {
		t.Fatal("an in-window report must not warn")
	}
	if !r.record("w1", now.Add(-time.Hour), now.Add(3*time.Second), time.Time{}, nil) {
		t.Fatal("a skewed report after an in-window one starts a new episode and should warn again")
	}
	if !r.record("w2", now.Add(-time.Hour), now, time.Time{}, nil) {
		t.Fatal("another worker's first skewed report should warn")
	}
}

// TestNew_RaisesReconcileGraceToWorkerTimeout pins that New keeps the
// reconciler's grace at least WorkerTimeout (its skew bound) for a caller that
// builds Config directly, and leaves 0 (disabled) alone.
func TestNew_RaisesReconcileGraceToWorkerTimeout(t *testing.T) {
	cases := []struct {
		name          string
		grace, worker time.Duration
		want          time.Duration
	}{
		{"below WorkerTimeout is raised", time.Minute, 5 * time.Minute, 5 * time.Minute},
		{"equal is kept", 5 * time.Minute, 5 * time.Minute, 5 * time.Minute},
		{"above is kept", 10 * time.Minute, 5 * time.Minute, 10 * time.Minute},
		{"zero stays disabled", 0, 5 * time.Minute, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{ReconcileGrace: tc.grace, WorkerTimeout: tc.worker}, newCheckedFake(t), &recordBus{},
				metrics.New(), slog.New(slog.DiscardHandler), ws.NoopNotifier{}, nil)
			if s.cfg.ReconcileGrace != tc.want {
				t.Fatalf("cfg.ReconcileGrace = %s, want %s", s.cfg.ReconcileGrace, tc.want)
			}
			if tc.want == 0 {
				if s.reconciler != nil {
					t.Fatal("ReconcileGrace 0 must leave reconciliation disabled")
				}
				return
			}
			if s.reconciler == nil || s.reconciler.grace != tc.want || s.reconciler.skew != tc.worker {
				t.Fatalf("reconciler = %+v, want grace %s skew %s", s.reconciler, tc.want, tc.worker)
			}
		})
	}
}

// ── scheduler-level ──────────────────────────────────────────────────────────

// reconcileWorker is the worker every scheduler-level test here leases to.
const reconcileWorker = "w1"

// seedReconcileAttempt seeds farm f1, queue q1, an online worker w1 and job j1
// whose one task t1 is running on w1, leased and started through production
// writes, and returns the store and that task's open attempt.
func seedReconcileAttempt(t *testing.T) (*fake.Store, store.TaskAttempt) {
	t.Helper()
	st := newCheckedFake(t)
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "f1", Name: "f1"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: "f1", Name: "q1"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	now := time.Now().UTC()
	if _, _, err := st.RegisterWorker(ctx, store.Worker{
		ID: reconcileWorker, FarmID: "f1", Hostname: reconcileWorker,
		Status: store.WorkerStatusOnline, CPUCount: 4, LastHeartbeatAt: &now,
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	_, attempts := storetest.NewJob("j1", "f1", "q1").
		Step("s1", store.StepStatusReady).
		Task("t1", "s1", store.TaskStatusRunning).
		SubmitLeasing(t, st, reconcileWorker)
	return st, attempts["t1"]
}

// armReconciler sets s up to reconcile with a one-minute grace, started an
// hour before the attempt was created, so the startup hold is long over.
func armReconciler(s *Scheduler, created time.Time) {
	s.cfg.ReconcileGrace = time.Minute
	s.reconciler = newReconciler(time.Minute, 30*time.Second)
	s.startedAt = created.Add(-time.Hour)
}

// reconciledTotal scrapes s's metrics endpoint and returns the value of
// sqi_scheduler_tasks_reconciled_total, so the test pins the exported name too.
func reconciledTotal(t *testing.T, s *Scheduler) float64 {
	t.Helper()
	return scrapedValue(t, s, "sqi_scheduler_tasks_reconciled_total")
}

// cancelsResent scrapes the value of sqi_scheduler_cancels_resent_total for
// cause.
func cancelsResent(t *testing.T, s *Scheduler, cause string) float64 {
	t.Helper()
	return scrapedValue(t, s, `sqi_scheduler_cancels_resent_total{cause="`+cause+`"}`)
}

// scrapedValue scrapes s's metrics endpoint and returns the value of series,
// a metric name with its label set as the exposition writes it.
func scrapedValue(t *testing.T, s *Scheduler, series string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	s.metrics.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for line := range strings.Lines(body) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), series+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return f
		}
	}
	t.Fatalf("exposition has no %s:\n%s", series, body)
	return 0
}

// heartbeatMsg builds w1's heartbeat as a JetStream message.
func heartbeatMsg(t *testing.T, hb protocol.HeartbeatMsg) *fakeJSMsg {
	t.Helper()
	hb.Version, hb.WorkerID = protocol.ProtocolVersion, reconcileWorker
	return &fakeJSMsg{subject: bus.WorkerHeartbeatSubject(reconcileWorker), data: workerMsgJSON(t, hb)}
}

// TestHandleWorkerHeartbeat_RecordsReportedAttempts pins that the heartbeat
// handler records a report keyed on AttemptsReported, not on the attempt list:
// a report naming attempts is recorded, a worker that predates the field
// (AttemptsReported false) leaves the last report as it was, and a report of
// no attempts at all replaces it with an empty set, which is how the
// reconciler learns that a worker no longer holds an attempt.
func TestHandleWorkerHeartbeat_RecordsReportedAttempts(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	now := time.Now().UTC()
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: reconcileWorker, FarmID: "f1", Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	if s.reconciler == nil {
		t.Fatal("the default config should enable reconciliation")
	}
	held := func() (map[string]struct{}, bool) {
		rep, ok := latestReport(s.reconciler, reconcileWorker)
		return rep.attempts, ok
	}

	msg := heartbeatMsg(t, protocol.HeartbeatMsg{
		At: time.Now().UTC(), AttemptsReported: true, ActiveAttemptIDs: []string{"a1"},
	})
	s.handleWorkerMessage(msg)
	if !msg.acked {
		t.Fatal("heartbeat should be acked")
	}
	attempts, ok := held()
	if _, has := attempts["a1"]; !ok || !has {
		t.Fatalf("report = %v (recorded %v), want it to hold a1", attempts, ok)
	}

	s.handleWorkerMessage(heartbeatMsg(t, protocol.HeartbeatMsg{At: time.Now().UTC()}))
	if attempts, _ := held(); len(attempts) != 1 {
		t.Fatalf("a heartbeat without attempts_reported changed the report to %v", attempts)
	}

	s.handleWorkerMessage(heartbeatMsg(t, protocol.HeartbeatMsg{At: time.Now().UTC(), AttemptsReported: true}))
	if attempts, ok := held(); !ok || len(attempts) != 0 {
		t.Fatalf("report = %v (recorded %v), want an empty set: the worker holds nothing", attempts, ok)
	}
}

// TestHeartbeatFromAnotherInstance_LeavesRowAndReconcilerAlone pins that a
// heartbeat from a process whose registration is not the stored one is acked
// and changes neither the row nor the reconciler's reclaim. Recording it would keep a dead process's row alive
// forever, so the sweep would never take it offline; its health reason would
// overwrite the live process's; and its attempt list, empty because it is
// leased nothing, would have the reconciler hand the live process's running
// tasks back to ready. TestHeartbeatFromRegisteredInstance_IsRecorded is the
// positive control.
func TestHeartbeatFromAnotherInstance_LeavesRowAndReconcilerAlone(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	before := time.Now().UTC().Add(-time.Minute)
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: reconcileWorker, FarmID: "f1", Status: store.WorkerStatusOnline, LastHeartbeatAt: &before, InstanceID: "a",
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}

	msg := heartbeatMsg(t, protocol.HeartbeatMsg{
		InstanceID: "b", At: time.Now().UTC(), AttemptsReported: true, Unhealthy: "disk full",
	})
	s.handleWorkerMessage(msg)
	if !msg.acked || msg.nacked {
		t.Fatalf("heartbeat acked=%v nacked=%v, want acked: redelivery cannot change it", msg.acked, msg.nacked)
	}
	got, err := st.GetWorker(t.Context(), reconcileWorker)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if !got.LastHeartbeatAt.Equal(before) || got.HealthReason != "" {
		t.Fatalf("row after another instance's heartbeat: last heartbeat %v, health %q; want %v, \"\"",
			got.LastHeartbeatAt, got.HealthReason, before)
	}
	if rep, ok := latestReport(s.reconciler, reconcileWorker); ok {
		t.Fatalf("reconciler recorded %v from another instance's heartbeat, want no report", rep.attempts)
	}
}

// TestHeartbeatFromAnotherInstance_ClosedAttemptsItHoldsAreCanceled pins that
// a process whose registration is not the stored one still has the attempts
// it reports, once closed, canceled by the sweep. Two processes sharing a
// worker ID can trade the registration on a reconnect, and the winner's
// registration hands the loser's running tasks back: the loser's runs must be
// stopped, or they render on while the tasks run again elsewhere. Its list
// never feeds the reclaim, which would take the registered process's tasks.
func TestHeartbeatFromAnotherInstance_ClosedAttemptsItHoldsAreCanceled(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	b := &stubBus{}
	s := newMetricsScheduler(st, b, "f1")
	armReconciler(s, attempt.CreatedAt)
	now := time.Now().UTC()
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: reconcileWorker, FarmID: "f1", Hostname: reconcileWorker,
		Status: store.WorkerStatusOnline, CPUCount: 4, LastHeartbeatAt: &now, InstanceID: "a",
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	// Closed a second before the heartbeat below is received: a report
	// received no later than the close says nothing of the run since.
	closedAt := now.Add(-time.Second)
	if ok, err := st.ReclaimTaskAttempt(t.Context(), attempt.ID, attempt.TaskID, store.FailureReasonWorkerRestarted, closedAt); err != nil || !ok {
		t.Fatalf("ReclaimTaskAttempt = %v, %v", ok, err)
	}
	b.cancels, b.cancelTo = nil, nil

	msg := heartbeatMsg(t, protocol.HeartbeatMsg{
		InstanceID: "b", At: time.Now().UTC(), AttemptsReported: true, ActiveAttemptIDs: []string{attempt.ID},
	})
	s.handleWorkerMessage(msg)
	s.reconcileAttempts(t.Context(), time.Now().UTC())

	if len(b.cancels) != 1 || b.cancels[0].AttemptID != attempt.ID || b.cancelTo[0] != reconcileWorker {
		t.Fatalf("cancels = %+v to %v, want one naming attempt %s to %s", b.cancels, b.cancelTo, attempt.ID, reconcileWorker)
	}
	if rep, ok := latestReport(s.reconciler, reconcileWorker); ok {
		t.Fatalf("reconciler recorded %v as the registered process's report, want none", rep.attempts)
	}
}

// TestHeartbeatFromRegisteredInstance_IsRecorded is the positive control for
// TestHeartbeatFromAnotherInstance_LeavesRowAndReconcilerAlone: the same
// heartbeat from the registered instance is recorded everywhere.
func TestHeartbeatFromRegisteredInstance_IsRecorded(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	before := time.Now().UTC().Add(-time.Minute)
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: reconcileWorker, FarmID: "f1", Status: store.WorkerStatusOnline, LastHeartbeatAt: &before, InstanceID: "a",
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}

	msg := heartbeatMsg(t, protocol.HeartbeatMsg{
		InstanceID: "a", At: time.Now().UTC(), AttemptsReported: true, Unhealthy: "disk full",
	})
	s.handleWorkerMessage(msg)
	if !msg.acked {
		t.Fatal("heartbeat should be acked")
	}
	got, err := st.GetWorker(t.Context(), reconcileWorker)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if !got.LastHeartbeatAt.After(before) || got.HealthReason != "disk full" {
		t.Fatalf("row after the registered instance's heartbeat: last heartbeat %v, health %q; want later than %v, %q",
			got.LastHeartbeatAt, got.HealthReason, before, "disk full")
	}
	if _, ok := latestReport(s.reconciler, reconcileWorker); !ok {
		t.Fatal("reconciler recorded no report from the registered instance's heartbeat")
	}
}

// TestHandleWorkerHeartbeat_IgnoresAnOversizedAttemptList pins that a heartbeat
// listing more attempts than a worker can hold is ignored whole: the worker's
// previous report stands (and goes stale) rather than being replaced by the
// oversized list or a truncated one, so the sweep makes no per-attempt store
// reads for it and reclaims nothing it may still hold.
func TestHandleWorkerHeartbeat_IgnoresAnOversizedAttemptList(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "")
	now := time.Now().UTC()
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: reconcileWorker, FarmID: "f1", Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	s.handleWorkerMessage(heartbeatMsg(t, protocol.HeartbeatMsg{
		At: time.Now().UTC(), AttemptsReported: true, ActiveAttemptIDs: []string{"a1"},
	}))

	ids := make([]string, maxReportedAttempts+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("bogus-%d", i)
	}
	msg := heartbeatMsg(t, protocol.HeartbeatMsg{At: time.Now().UTC(), AttemptsReported: true, ActiveAttemptIDs: ids})
	s.handleWorkerMessage(msg)
	if !msg.acked {
		t.Fatal("an oversized heartbeat should still be acked: it is a liveness ping")
	}
	rep, _ := latestReport(s.reconciler, reconcileWorker)
	if _, has := rep.attempts["a1"]; !has || len(rep.attempts) != 1 {
		t.Fatalf("report holds %d attempts, want the previous report (a1) to stand", len(rep.attempts))
	}

	ids = ids[:maxReportedAttempts]
	s.handleWorkerMessage(heartbeatMsg(t, protocol.HeartbeatMsg{At: time.Now().UTC(), AttemptsReported: true, ActiveAttemptIDs: ids}))
	if rep, _ := latestReport(s.reconciler, reconcileWorker); len(rep.attempts) != maxReportedAttempts {
		t.Fatalf("a list at the limit recorded %d attempts, want %d", len(rep.attempts), maxReportedAttempts)
	}
}

func TestReconcileAttempts_ReclaimsAnUnreportedAttempt(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	created := attempt.CreatedAt
	armReconciler(s, created)
	s.attemptCache.put(attempt.ID, attempt.WorkerID, attempt.TaskID)

	at := created.Add(2 * time.Minute)
	s.reconciler.record(reconcileWorker, at, at, time.Time{}, nil)
	s.reconcileAttempts(t.Context(), at)

	task := mustTaskOf(t, st, "t1")
	if task.Status != store.TaskStatusReady || task.FailedAttempts != 0 {
		t.Fatalf("task = %s with failed_attempts %d, want ready with 0", task.Status, task.FailedAttempts)
	}
	if got := reconciledTotal(t, s); got != 1 {
		t.Fatalf("sqi_scheduler_tasks_reconciled_total = %v, want 1", got)
	}
	if _, ok := s.attemptCache.get(attempt.ID); ok {
		t.Fatal("the reclaimed attempt is still in the attempt-owner cache")
	}
}

func TestReconcileAttempts_HoldsDuringStartup(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	created := attempt.CreatedAt
	armReconciler(s, created)
	at := created.Add(2 * time.Minute)
	s.startedAt = at.Add(-time.Second) // started less than grace ago

	s.reconciler.record(reconcileWorker, at, at, time.Time{}, nil)
	s.reconcileAttempts(t.Context(), at)

	if got := mustTaskOf(t, st, "t1").Status; got != store.TaskStatusRunning {
		t.Fatalf("task = %s, want running: nothing is reclaimed during the first grace", got)
	}
	if got := reconciledTotal(t, s); got != 0 {
		t.Fatalf("sqi_scheduler_tasks_reconciled_total = %v, want 0", got)
	}
}

// TestReconcileAttempts_LateTerminalReportIsDiscarded pins that when the
// reconciler reclaims an attempt whose terminal report was only delayed (the
// status consumer more than grace behind), the late report names a closed
// attempt and is discarded, so the task runs again rather than recording a
// result twice or reviving the old attempt.
func TestReconcileAttempts_LateTerminalReportIsDiscarded(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	created := attempt.CreatedAt
	armReconciler(s, created)
	at := created.Add(2 * time.Minute)
	s.reconciler.record(reconcileWorker, at, at, time.Time{}, nil)
	s.reconcileAttempts(t.Context(), at)
	if got := mustTaskOf(t, st, "t1").Status; got != store.TaskStatusReady {
		t.Fatalf("fixture: task = %s, want ready after the reclaim", got)
	}

	zero := 0
	msg := &fakeJSMsg{
		subject: bus.TaskStatusSubject(reconcileWorker, "j1"),
		data: taskStatusMsgJSON(t, protocol.TaskStatusMsg{
			Version: protocol.ProtocolVersion, Type: protocol.TypeTaskStatus,
			TaskID: "t1", AttemptID: attempt.ID, JobID: "j1", WorkerID: reconcileWorker,
			Status: "succeeded", ExitCode: &zero, At: at.Add(time.Second),
		}),
	}
	s.handleTaskStatusMessage(msg)

	if !msg.acked || msg.nacked {
		t.Fatalf("late report must be acked (acked=%v nacked=%v)", msg.acked, msg.nacked)
	}
	task := mustTaskOf(t, st, "t1")
	if task.Status != store.TaskStatusReady || task.FailedAttempts != 0 {
		t.Fatalf("task = %s with failed_attempts %d, want ready with 0: the late report was stale", task.Status, task.FailedAttempts)
	}
	if a := mustAttemptOf(t, st, attempt.ID); a.Status != store.AttemptStatusFailed {
		t.Fatalf("reclaimed attempt = %s, want it to stay closed as failed", a.Status)
	}
}

func TestReconcileAttempts_DisabledAtZero(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	cfg := DefaultConfig()
	cfg.FarmID = "f1"
	cfg.ReconcileGrace = 0
	s := New(cfg, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), ws.NoopNotifier{}, nil)
	s.ctx = context.Background()
	if s.reconciler != nil {
		t.Fatal("ReconcileGrace 0 must disable reconciliation (no reconciler)")
	}
	if s.cfg.ReconcileGrace != 0 {
		t.Fatalf("New normalised ReconcileGrace 0 to %s; 0 means disabled", s.cfg.ReconcileGrace)
	}
	s.startedAt = attempt.CreatedAt.Add(-time.Hour)

	// A heartbeat reporting nothing is not recorded anywhere, and the sweep
	// hook does nothing.
	s.handleWorkerMessage(heartbeatMsg(t, protocol.HeartbeatMsg{At: time.Now().UTC(), AttemptsReported: true}))
	s.reconcileAttempts(t.Context(), attempt.CreatedAt.Add(10*time.Minute))

	if got := mustTaskOf(t, st, "t1").Status; got != store.TaskStatusRunning {
		t.Fatalf("task = %s, want running: reconciliation is disabled", got)
	}
	if got := reconciledTotal(t, s); got != 0 {
		t.Fatalf("sqi_scheduler_tasks_reconciled_total = %v, want 0", got)
	}
	open, err := st.ListOpenAttempts(t.Context())
	if err != nil {
		t.Fatalf("ListOpenAttempts: %v", err)
	}
	if !slices.ContainsFunc(open, func(a store.OpenAttempt) bool { return a.AttemptID == attempt.ID }) {
		t.Fatalf("open attempts = %v, want %s still open", open, attempt.ID)
	}
}

// TestReconciler_DueBoundaries pins the two inequalities due decides on: an
// attempt unreported for exactly grace is reclaimed and one nanosecond less is
// kept, and a report exactly skew old still counts as fresh while one a
// nanosecond older does not.
func TestReconciler_DueBoundaries(t *testing.T) {
	const grace, skew = 2 * time.Minute, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0}}
	cases := []struct {
		name     string
		reportAt time.Time // a report from w1 omitting a1, received (and sent) then
		now      time.Time
		want     bool
	}{
		{"unreported for exactly grace → reclaimed", t0.Add(grace), t0.Add(grace), true},
		{"a nanosecond short of grace → kept", t0.Add(grace - time.Nanosecond), t0.Add(grace - time.Nanosecond), false},
		{"report exactly skew old → still fresh", t0.Add(grace), t0.Add(grace + skew), true},
		{"report a nanosecond past skew → stale, kept", t0.Add(grace), t0.Add(grace + skew + time.Nanosecond), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReconciler(grace, skew)
			r.record("w1", tc.reportAt, tc.reportAt, time.Time{}, nil)
			if got := r.due(open, tc.now, caughtUp, nil); (len(got) == 1) != tc.want {
				t.Fatalf("due = %v, want reclaim=%v", got, tc.want)
			}
		})
	}
}

// TestReconciler_PrunesOldStateWithoutChangingADecision pins that due forgets
// reports and sightings older than 2×grace, keeps newer ones, and that the
// forgetting cannot flip a decision: an attempt last seen more than 2×grace
// ago is due whether its sighting is kept or replaced by its creation time.
func TestReconciler_PrunesOldStateWithoutChangingADecision(t *testing.T) {
	const grace, skew = time.Minute, 30 * time.Second
	t0 := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	r := newReconciler(grace, skew)
	r.record("gone", t0, t0, time.Time{}, []string{"old"})                                          // will be 2×grace+1s old
	r.record("w1", t0, t0, time.Time{}, []string{"a1"})                                             // a1's last sighting, likewise
	r.record("w2", t0.Add(31*time.Second), t0.Add(31*time.Second), time.Time{}, []string{"recent"}) // 90s old: past grace, inside 2×grace

	now := t0.Add(2*grace + time.Second)
	r.record("w1", now, now, time.Time{}, nil) // w1 fresh, no longer naming a1
	open := []store.OpenAttempt{{AttemptID: "a1", TaskID: "t1", WorkerID: "w1", CreatedAt: t0.Add(-time.Hour)}}
	if got := r.due(open, now, caughtUp, nil); len(got) != 1 {
		t.Fatalf("first due = %v, want a1 reclaimed", got)
	}
	if _, ok := r.reports["gone"]; ok {
		t.Error("a report older than 2×grace was kept")
	}
	if _, ok := r.lastSeen["old"]; ok {
		t.Error("a sighting older than 2×grace was kept")
	}
	if _, ok := r.lastSeen["a1"]; ok {
		t.Error("a1's sighting, older than 2×grace, was kept")
	}
	if _, ok := r.reports["w2"]; !ok {
		t.Error("a report inside 2×grace was pruned")
	}
	if _, ok := r.lastSeen["recent"]; !ok {
		t.Error("a sighting inside 2×grace was pruned")
	}
	if got := r.due(open, now, caughtUp, nil); len(got) != 1 {
		t.Fatalf("due after pruning = %v, want a1 still reclaimed: pruning must not change a decision", got)
	}
}

// TestReclaimUnreportedAttempt_LostRace pins the path where the attempt closes
// between the sweep listing it and the reclaim (its terminal report landed
// first): nothing is reclaimed or counted, the task keeps its result, and the
// attempt still leaves the attempt-owner cache, since it is closed either way.
func TestReclaimUnreportedAttempt_LostRace(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	armReconciler(s, attempt.CreatedAt)

	zero := 0
	done := &fakeJSMsg{
		subject: bus.TaskStatusSubject(reconcileWorker, "j1"),
		data: taskStatusMsgJSON(t, protocol.TaskStatusMsg{
			Version: protocol.ProtocolVersion, Type: protocol.TypeTaskStatus,
			TaskID: "t1", AttemptID: attempt.ID, JobID: "j1", WorkerID: reconcileWorker,
			Status: "succeeded", ExitCode: &zero, At: time.Now().UTC(),
		}),
	}
	s.handleTaskStatusMessage(done)
	if !done.acked {
		t.Fatal("fixture: the terminal report was not acked")
	}
	s.attemptCache.put(attempt.ID, attempt.WorkerID, attempt.TaskID)

	s.reclaimUnreportedAttempt(t.Context(), store.OpenAttempt{
		AttemptID: attempt.ID, TaskID: "t1", WorkerID: reconcileWorker, CreatedAt: attempt.CreatedAt,
	}, time.Now().UTC())

	if got := mustTaskOf(t, st, "t1").Status; got != store.TaskStatusSucceeded {
		t.Fatalf("task = %s, want succeeded: the reclaim lost the race and must change nothing", got)
	}
	if a := mustAttemptOf(t, st, attempt.ID); a.Status != store.AttemptStatusSucceeded {
		t.Fatalf("attempt = %s, want succeeded", a.Status)
	}
	if got := reconciledTotal(t, s); got != 0 {
		t.Fatalf("sqi_scheduler_tasks_reconciled_total = %v, want 0", got)
	}
	if _, ok := s.attemptCache.get(attempt.ID); ok {
		t.Fatal("the closed attempt is still in the attempt-owner cache")
	}
}

// TestSweepOnce_DemotesAJobAReconcileReclaimLeftIdle pins the sweep order: the
// reconciler runs before the stalled-job demotion, so a job whose only
// in-flight task it reclaims is back to pending on the same tick, not left
// "running" with nothing running until the next one.
func TestSweepOnce_DemotesAJobAReconcileReclaimLeftIdle(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	// The job goes running as in production, on its first running task.
	s.maybePromoteJobRunning(t.Context(), "j1")
	if job, err := st.GetJob(t.Context(), "j1"); err != nil || job.Status != store.JobStatusRunning {
		t.Fatalf("fixture: job = %s, %v; want running", job.Status, err)
	}
	// A grace short enough that the attempt, created just now, is past it on
	// sweepOnce's own clock; startedAt long ago so the startup hold is over.
	const grace = time.Millisecond
	s.cfg.ReconcileGrace = grace
	s.reconciler = newReconciler(grace, 30*time.Second)
	s.startedAt = attempt.CreatedAt.Add(-time.Hour)
	time.Sleep(5 * grace)
	now := time.Now().UTC()
	s.reconciler.record(reconcileWorker, now, now, time.Time{}, nil)

	s.sweepOnce(t.Context())

	if got := mustTaskOf(t, st, "t1").Status; got != store.TaskStatusReady {
		t.Fatalf("task = %s, want ready (reclaimed)", got)
	}
	job, err := st.GetJob(t.Context(), "j1")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != store.JobStatusPending {
		t.Fatalf("job = %s after one sweep, want pending: the demotion must see the reclaim", job.Status)
	}
}

// TestSweepOnce_ReconcilesByTheTaskTracker pins that the sweep's
// reconciliation reads the scheduler's own clock and its task-status tracker:
// an omitted attempt is kept while that tracker lags the report that omitted
// it, or while a status naming the attempt waits to be applied again, and is
// reclaimed once the tracker has caught up.
func TestSweepOnce_ReconcilesByTheTaskTracker(t *testing.T) {
	tests := []struct {
		name string
		// task is how far before the report the task tracker has applied
		// its stream to.
		task      time.Duration
		pending   bool
		reclaimed bool
	}{
		{name: "task consumer lags", task: 10 * time.Second},
		{name: "status pending", pending: true},
		{name: "caught up", reclaimed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, attempt := seedReconcileAttempt(t)
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			noIngestMarker(s)
			s.ctx = t.Context()
			s.cfg.ReconcileGrace = time.Minute
			s.reconciler = newReconciler(time.Minute, 30*time.Second)
			// Started just now on the wall clock, so only the scheduler's
			// own clock, two hours on, is past the startup hold.
			s.startedAt = time.Now().UTC()
			now := s.startedAt.Add(2 * time.Hour)
			s.now = (&testClock{t: now}).now

			// The worker's report omits the attempt; its heartbeat is stamped
			// by the broker at now.
			s.reconciler.record(reconcileWorker, now, now, now, nil)
			// The worker consumer has applied its stream only to the worker's
			// seeded heartbeat, so the heartbeat sweep leaves the worker alone
			// and the reconciler decides.
			s.ingestWorker.marker(s.startedAt)
			s.ingestTask.marker(now.Add(-tc.task))
			if tc.pending {
				s.ingestTask.nak(4, now.Add(-time.Second), 1, ingestRef{attempt: attempt.ID})
			}

			s.sweepOnce(t.Context())

			want := store.TaskStatusRunning
			if tc.reclaimed {
				want = store.TaskStatusReady
			}
			if got := mustTaskOf(t, st, "t1").Status; got != want {
				t.Fatalf("task = %s, want %s", got, want)
			}
		})
	}
}

// TestSweepOnce_ReconcilesWhenEveryHeartbeatIsNewerThanTheMarker pins that a
// worker heartbeating every second, faster than the 2 s markers, is
// reconciled on the first sweep after the grace: its latest heartbeat is
// always newer than the newest marker the task consumer has applied, but the
// one before it is not.
func TestSweepOnce_ReconcilesWhenEveryHeartbeatIsNewerThanTheMarker(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	noIngestMarker(s)
	s.ctx = t.Context()
	s.cfg.ReconcileGrace = time.Minute
	s.reconciler = newReconciler(time.Minute, 30*time.Second)
	s.startedAt = time.Now().UTC()
	now := s.startedAt.Add(2 * time.Hour)
	s.now = (&testClock{t: now}).now

	for at := now.Add(-9800 * time.Millisecond); !at.After(now.Add(-200 * time.Millisecond)); at = at.Add(time.Second) {
		s.reconciler.record(reconcileWorker, at, at, at, nil)
	}
	s.ingestWorker.marker(s.startedAt)
	s.ingestTask.marker(now.Add(-time.Second))

	s.sweepOnce(t.Context())

	if got := mustTaskOf(t, st, attempt.TaskID).Status; got != store.TaskStatusReady {
		t.Fatalf("task = %s, want ready: the heartbeat before the latest is covered by the marker", got)
	}
}

// markerDuringList is a store whose ListStaleWorkers runs onList first, so a
// test can change the trackers after a sweep tick has started and before
// attempt reconciliation runs.
type markerDuringList struct {
	store.Store

	onList func()
}

func (m *markerDuringList) ListStaleWorkers(ctx context.Context, before time.Time) ([]store.Worker, error) {
	m.onList()
	return m.Store.ListStaleWorkers(ctx, before)
}

// TestSweepOnce_ReconcileReadsTheTrackerWhenItRuns pins that attempt
// reconciliation reads the task tracker when it runs, not when the tick
// starts: a marker the task consumer processes while the earlier checks run
// counts. The sweep and marker tickers are phase-locked (15 s against 2 s), so
// every other tick starts as a marker is published, and a reading taken at the
// start of the tick would miss it on each of those ticks.
func TestSweepOnce_ReconcileReadsTheTrackerWhenItRuns(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	spy := &markerDuringList{Store: st}
	s := newMetricsScheduler(spy, &recordBus{}, "f1")
	noIngestMarker(s)
	s.ctx = t.Context()
	s.cfg.ReconcileGrace = time.Minute
	s.reconciler = newReconciler(time.Minute, 30*time.Second)
	s.startedAt = time.Now().UTC()
	now := s.startedAt.Add(2 * time.Hour)
	s.now = (&testClock{t: now}).now

	// The report omitting the attempt was stamped a second before now, after
	// the newest marker the task consumer had processed when the tick started.
	s.reconciler.record(reconcileWorker, now, now, now.Add(-time.Second), nil)
	s.ingestWorker.marker(s.startedAt)
	s.ingestTask.marker(now.Add(-2 * time.Second))
	spy.onList = func() { s.ingestTask.marker(now) }

	s.sweepOnce(t.Context())

	if got := mustTaskOf(t, st, attempt.TaskID).Status; got != store.TaskStatusReady {
		t.Fatalf("task = %s, want ready: the marker processed during the tick covers the report", got)
	}
}

// TestReconcileAttempts_CancelsAReportedClosedAttempt pins that a sweep sends
// a cancel naming an attempt the store has closed while its worker's fresh
// heartbeat still reports holding it (a ghost run that missed the first
// cancel and the resend on its "running" report), on every sweep while the
// worker reports it. That holds whichever write closed it: a cancel, or a
// reclaim such as the restore fence.
func TestReconcileAttempts_CancelsAReportedClosedAttempt(t *testing.T) {
	closers := map[string]func(t *testing.T, s *Scheduler, a store.TaskAttempt){
		"canceled": func(t *testing.T, s *Scheduler, _ store.TaskAttempt) {
			t.Helper()
			if err := s.CancelTask(t.Context(), "t1"); err != nil {
				t.Fatalf("CancelTask: %v", err)
			}
		},
		"reclaimed": func(t *testing.T, s *Scheduler, a store.TaskAttempt) {
			t.Helper()
			if ok, err := s.store.ReclaimTaskAttempt(t.Context(), a.ID, a.TaskID, store.FailureReasonWorkerShutdown, time.Now().UTC()); err != nil || !ok {
				t.Fatalf("ReclaimTaskAttempt = %v, %v", ok, err)
			}
		},
	}
	for name, closeAttempt := range closers {
		t.Run(name, func(t *testing.T) {
			st, attempt := seedReconcileAttempt(t)
			b := &stubBus{}
			s := newMetricsScheduler(st, b, "f1")
			armReconciler(s, attempt.CreatedAt)
			closeAttempt(t, s, attempt)
			b.cancels, b.cancelTo = nil, nil

			for sweep := 1; sweep <= 2; sweep++ {
				at := attempt.CreatedAt.Add(time.Duration(sweep) * time.Minute)
				s.reconciler.record(reconcileWorker, at, at, time.Time{}, []string{attempt.ID})
				s.reconcileAttempts(t.Context(), at)
				if len(b.cancels) != sweep {
					t.Fatalf("after sweep %d: cancels = %+v, want %d", sweep, b.cancels, sweep)
				}
				if got, to := b.cancels[sweep-1], b.cancelTo[sweep-1]; got.TaskID != "t1" || got.AttemptID != attempt.ID || got.JobID != "j1" || to != reconcileWorker {
					t.Fatalf("cancel = %+v to %s, want task t1 attempt %s job j1 to %s", got, to, attempt.ID, reconcileWorker)
				}
			}
			if closed, unknown := cancelsResent(t, s, "closed"), cancelsResent(t, s, "unknown"); closed != 2 || unknown != 0 {
				t.Fatalf("cancels_resent_total closed = %v, unknown = %v; want 2 and 0", closed, unknown)
			}
		})
	}
}

// TestReconcileAttempts_CancelsOnlyReportedClosedAttempts pins what the sweep
// leaves alone: an attempt still open, a report too old to be fresh, a
// report received before the store closed the attempt (the last heartbeat of a
// run that finished normally), and any report during the startup hold.
func TestReconcileAttempts_CancelsOnlyReportedClosedAttempts(t *testing.T) {
	tests := []struct {
		name        string
		close       bool
		report      func(a store.TaskAttempt) []string
		age         time.Duration // how long before the sweep the report arrived
		beforeClose bool          // the report arrived before the close, and the sweep within skew of it
		startup     bool
	}{
		{name: "open attempt", report: func(a store.TaskAttempt) []string { return []string{a.ID} }},
		{name: "stale report", close: true, report: func(a store.TaskAttempt) []string { return []string{a.ID} }, age: time.Minute},
		{name: "report before the close", close: true, report: func(a store.TaskAttempt) []string { return []string{a.ID} }, beforeClose: true},
		{name: "startup hold", close: true, report: func(a store.TaskAttempt) []string { return []string{a.ID} }, startup: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, attempt := seedReconcileAttempt(t)
			b := &stubBus{}
			s := newMetricsScheduler(st, b, "f1")
			armReconciler(s, attempt.CreatedAt)
			if tt.close {
				if err := s.CancelTask(t.Context(), "t1"); err != nil {
					t.Fatalf("CancelTask: %v", err)
				}
			}
			b.cancels = nil
			at := attempt.CreatedAt.Add(2 * time.Minute)
			reportAt := at.Add(-tt.age)
			if tt.beforeClose {
				reportAt = attempt.CreatedAt.Add(-time.Second)
				at = reportAt.Add(10 * time.Second)
			}
			if tt.startup {
				s.startedAt = at.Add(-time.Second)
			}
			s.reconciler.record(reconcileWorker, reportAt, reportAt, time.Time{}, tt.report(attempt))
			s.reconcileAttempts(t.Context(), at)
			if len(b.cancels) != 0 {
				t.Fatalf("cancels = %+v, want none", b.cancels)
			}
			if closed, unknown := cancelsResent(t, s, "closed"), cancelsResent(t, s, "unknown"); closed != 0 || unknown != 0 {
				t.Fatalf("cancels_resent_total closed = %v, unknown = %v; want both 0", closed, unknown)
			}
		})
	}
}

// TestReconcileAttempts_CancelsAReportedUnknownAttempt pins that an attempt a
// worker's fresh heartbeat reports and the store has no record of (a database
// restored from before its lease, or a job deleted while it ran) is sent a
// cancel naming the attempt alone, with no task to name, on every sweep while
// it is reported.
func TestReconcileAttempts_CancelsAReportedUnknownAttempt(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	b := &stubBus{}
	s := newMetricsScheduler(st, b, "f1")
	armReconciler(s, attempt.CreatedAt)

	for sweep := 1; sweep <= 2; sweep++ {
		at := attempt.CreatedAt.Add(time.Duration(sweep) * time.Minute)
		s.reconciler.record(reconcileWorker, at, at, time.Time{}, []string{attempt.ID, "attempt-the-store-never-saw"})
		s.reconcileAttempts(t.Context(), at)
		if len(b.cancels) != sweep {
			t.Fatalf("after sweep %d: cancels = %+v, want %d", sweep, b.cancels, sweep)
		}
		got, to := b.cancels[sweep-1], b.cancelTo[sweep-1]
		if got.AttemptID != "attempt-the-store-never-saw" || got.TaskID != "" || to != reconcileWorker {
			t.Fatalf("cancel = %+v to %s, want attempt attempt-the-store-never-saw and no task, to %s", got, to, reconcileWorker)
		}
	}
	if closed, unknown := cancelsResent(t, s, "closed"), cancelsResent(t, s, "unknown"); closed != 0 || unknown != 2 {
		t.Fatalf("cancels_resent_total closed = %v, unknown = %v; want 0 and 2", closed, unknown)
	}
}

// leaseDuringList is a store whose ListOpenAttempts, once it has read, leases
// a new task to the reconcile worker and records a heartbeat naming that
// attempt: the lease and heartbeat a sweep can race.
type leaseDuringList struct {
	store.Store

	t     *testing.T
	s     *Scheduler
	at    time.Time
	fresh string // the attempt leased during the list
}

func (l *leaseDuringList) ListOpenAttempts(ctx context.Context) ([]store.OpenAttempt, error) {
	open, err := l.Store.ListOpenAttempts(ctx)
	if l.fresh == "" {
		_, attempts := storetest.NewJob("j2", "f1", "q1").
			Step("s2", store.StepStatusReady).
			Task("t2", "s2", store.TaskStatusRunning).
			SubmitLeasing(l.t, l.Store, reconcileWorker)
		l.fresh = attempts["t2"].ID
		l.s.reconciler.record(reconcileWorker, l.at, l.at, time.Time{}, []string{l.fresh})
	}
	return open, err
}

// TestReconcileAttempts_NeverCancelsAnAttemptLeasedDuringTheSweep pins the
// order the sweep reads in: the reports it acts on are taken before it lists
// the open attempts, so an attempt leased after the list and reported before
// the sweep finishes is not mistaken for a closed one.
func TestReconcileAttempts_NeverCancelsAnAttemptLeasedDuringTheSweep(t *testing.T) {
	st, attempt := seedReconcileAttempt(t)
	b := &stubBus{}
	s := newMetricsScheduler(st, b, "f1")
	armReconciler(s, attempt.CreatedAt)
	at := attempt.CreatedAt.Add(2 * time.Minute)
	l := &leaseDuringList{Store: st, t: t, s: s, at: at}
	s.store = l

	s.reconciler.record(reconcileWorker, at, at, time.Time{}, []string{attempt.ID})
	s.reconcileAttempts(t.Context(), at)

	if l.fresh == "" {
		t.Fatal("fixture: the sweep never listed open attempts")
	}
	if len(b.cancels) != 0 {
		t.Fatalf("cancels = %+v, want none: attempt %s was leased during the sweep", b.cancels, l.fresh)
	}
}
