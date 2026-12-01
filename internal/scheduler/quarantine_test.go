// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for quarantine: a worker excluded from several distinct jobs within a
// window is disabled, up to a farm-wide cap, above which the farm's failure
// alert is raised instead.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
)

// addWorkers registers online workers named ids in farm f1.
func (f *exclusionFixture) addWorkers(t *testing.T, ids ...string) {
	t.Helper()
	now := time.Now().UTC()
	for _, id := range ids {
		if _, _, err := f.st.RegisterWorker(t.Context(), store.Worker{
			ID: id, FarmID: "f1", Hostname: "h-" + id, Status: store.WorkerStatusOnline,
			CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// failJob submits a job called name and has each of workers fail two of its
// tasks, which excludes each from it.
func (f *exclusionFixture) failJob(t *testing.T, name string, workers ...string) string {
	t.Helper()
	job, ids := f.submit(t, 2*len(workers), func(sub *store.JobSubmission) { sub.Job.Name = name })
	for i, w := range workers {
		f.fail(t, ids[2*i], w)
		f.fail(t, ids[2*i+1], w)
	}
	return job
}

func (f *exclusionFixture) worker(t *testing.T, id string) store.Worker {
	t.Helper()
	w, err := f.st.GetWorker(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (f *exclusionFixture) farm(t *testing.T) store.Farm {
	t.Helper()
	farm, err := f.st.GetFarm(t.Context(), "f1")
	if err != nil {
		t.Fatal(err)
	}
	return farm
}

func (f *exclusionFixture) alertGauge() float64 {
	return testutil.ToFloat64(f.s.metrics.FarmFailureAlert.WithLabelValues("f1"))
}

func TestQuarantine_ThreeJobsDisable(t *testing.T) {
	f := newExclusionFixture(t, nil)
	n := &workerRecordingNotifier{}
	f.s.notifier = n
	f.failJob(t, "alpha", "w1")
	f.failJob(t, "beta", "w1")
	if f.worker(t, "w1").Disabled {
		t.Fatal("w1 disabled after two jobs")
	}
	f.failJob(t, "gamma", "w1")

	w := f.worker(t, "w1")
	if !w.Disabled || !w.DisabledAuto || w.DisabledAt == nil {
		t.Fatalf("w1 = disabled %v auto %v at %v, want auto-disabled", w.Disabled, w.DisabledAuto, w.DisabledAt)
	}
	// The reason is shown to every caller who may read workers, so it names
	// no job and carries no failure message; the log line does.
	if got, want := w.DisabledReason, "failed tasks of 3 jobs in 30m"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	var line string
	for l := range strings.Lines(f.logs.String()) {
		if strings.Contains(l, "scheduler: worker auto-disabled") {
			line = l
		}
	}
	for _, name := range []string{"alpha", "beta", "gamma", "boom"} {
		if !strings.Contains(line, name) {
			t.Errorf("auto-disabled log line does not carry %q: %q", name, line)
		}
	}
	if f.worker(t, "w2").Disabled {
		t.Error("w2 was disabled")
	}
	if got := testutil.ToFloat64(f.s.metrics.WorkersAutoDisabledTotal.WithLabelValues("f1")); got != 1 {
		t.Errorf("workers_auto_disabled_total = %v, want 1", got)
	}
	if !strings.Contains(f.logs.String(), "scheduler: worker auto-disabled") {
		t.Error("no auto-disabled log line")
	}
	if len(n.workers) != 1 || n.workers[0].WorkerID != "w1" || n.workers[0].Status != "disabled" {
		t.Errorf("worker events = %+v, want one disabled event for w1", n.workers)
	}
}

func TestQuarantine_OneJobNever(t *testing.T) {
	f := newExclusionFixture(t, nil)
	_, ids := f.submit(t, 30, nil)
	for _, id := range ids {
		f.fail(t, id, "w1")
	}
	if f.worker(t, "w1").Disabled {
		t.Fatal("thirty failures of one job disabled the worker")
	}
}

func TestQuarantine_Window(t *testing.T) {
	f := newExclusionFixture(t, nil)
	now := time.Now().UTC()
	a, _ := f.submit(t, 1, nil)
	b, _ := f.submit(t, 1, nil)
	c, _ := f.submit(t, 1, nil)
	f.exclude(t, a, "w1", 10*time.Minute, now.Add(-40*time.Minute))
	f.exclude(t, b, "w1", 10*time.Minute, now.Add(-20*time.Minute))
	f.exclude(t, c, "w1", 10*time.Minute, now)
	f.s.onNewExclusion(t.Context(), mustJob(t, f.st, c), "w1", "boom")
	if f.worker(t, "w1").Disabled {
		t.Fatal("exclusions spread over 40 minutes disabled the worker")
	}
	// A third inside the window tips it.
	d, _ := f.submit(t, 1, nil)
	f.exclude(t, d, "w1", 10*time.Minute, now)
	f.s.onNewExclusion(t.Context(), mustJob(t, f.st, d), "w1", "boom")
	if !f.worker(t, "w1").Disabled {
		t.Fatal("three exclusions inside the window did not disable the worker")
	}
}

func TestQuarantine_Off(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.s.cfg.QuarantineJobs = 0
	for i := range 4 {
		f.failJob(t, fmt.Sprintf("j%d", i), "w1")
	}
	if f.worker(t, "w1").Disabled {
		t.Fatal("a worker was disabled with quarantine off")
	}
	if f.farm(t).FailureAlertReason != "" {
		t.Fatal("an alert was raised with quarantine off")
	}
}

func TestQuarantine_ThreeBrokenJobsCapAndAlert(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.addWorkers(t, "w3", "w4", "w5")
	all := []string{"w1", "w2", "w3", "w4", "w5"}
	for i := range 3 {
		f.failJob(t, fmt.Sprintf("broken-%d", i), all...)
	}
	var disabled int
	for _, id := range all {
		if f.worker(t, id).Disabled {
			disabled++
		}
	}
	if disabled != 1 {
		t.Fatalf("%d workers disabled, want exactly max(1, floor(0.2*5)) = 1", disabled)
	}
	if !f.worker(t, "w1").DisabledAuto {
		t.Error("w1, the first to trip, is not the auto-disabled one")
	}
	farm := f.farm(t)
	const want = "farm-wide failures: 4 workers would be disabled (cap 1): w2, w3, w4, w5"
	if farm.FailureAlertReason != want || farm.FailureAlertAt == nil {
		t.Fatalf("alert = %q at %v, want %q", farm.FailureAlertReason, farm.FailureAlertAt, want)
	}
	if got := f.alertGauge(); got != 1 {
		t.Errorf("farm_failure_alert = %v, want 1", got)
	}
	if !strings.Contains(f.logs.String(), "scheduler: farm-wide failures, not disabling more workers") {
		t.Error("no farm-wide failures log line")
	}
}

func TestQuarantine_ThreeWorkerFarmCapIsOne(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.addWorkers(t, "w3")
	for i := range 3 {
		f.failJob(t, fmt.Sprintf("j%d", i), "w1")
	}
	if !f.worker(t, "w1").Disabled {
		t.Fatal("the cap of a three-worker farm is 0: floor(0.2*3) was not raised to 1")
	}
	// The cap of one is spent: a second worker is not disabled.
	for i := range 3 {
		f.failJob(t, fmt.Sprintf("k%d", i), "w2")
	}
	if f.worker(t, "w2").Disabled {
		t.Fatal("a second worker was disabled past the cap")
	}
}

// TestQuarantine_CapDoesNotShrinkAsItIsUsed: in a farm of ten at 0.2 two
// workers may be disabled; the third to trip raises the alert. The quarantined
// workers stay in the count the cap is a share of.
func TestQuarantine_CapDoesNotShrinkAsItIsUsed(t *testing.T) {
	f := newExclusionFixture(t, nil)
	ids := []string{"w1", "w2", "w3", "w4", "w5", "w6", "w7", "w8", "w9", "w10"}
	f.addWorkers(t, ids[2:]...)
	for _, id := range ids[:3] {
		for i := range 3 {
			f.failJob(t, fmt.Sprintf("%s-j%d", id, i), id)
		}
	}
	for _, id := range ids[:2] {
		if !f.worker(t, id).DisabledAuto {
			t.Errorf("%s was not auto-disabled", id)
		}
	}
	if f.worker(t, "w3").Disabled {
		t.Error("the third worker was disabled past a cap of 2")
	}
	const want = "farm-wide failures: 1 workers would be disabled (cap 2): w3"
	if got := f.farm(t).FailureAlertReason; got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
}

func TestQuarantine_AlertClearsAfterAQuietWindow(t *testing.T) {
	f := newExclusionFixture(t, nil)
	raised := time.Now().UTC()
	if err := f.st.SetFarmFailureAlert(t.Context(), "f1", "farm-wide failures", raised); err != nil {
		t.Fatal(err)
	}
	f.s.metrics.FarmFailureAlert.WithLabelValues("f1").Set(0) // as after a restart

	f.s.now = func() time.Time { return raised.Add(29 * time.Minute) }
	f.s.sweepFarmFailureAlerts(t.Context())
	if f.farm(t).FailureAlertReason == "" {
		t.Fatal("alert cleared before a quiet window")
	}
	if got := f.alertGauge(); got != 1 {
		t.Errorf("gauge = %v, want 1 for an alert that stays", got)
	}

	f.s.now = func() time.Time { return raised.Add(31 * time.Minute) }
	f.s.sweepFarmFailureAlerts(t.Context())
	if farm := f.farm(t); farm.FailureAlertReason != "" || farm.FailureAlertAt != nil {
		t.Fatalf("alert after a quiet window = %q at %v", farm.FailureAlertReason, farm.FailureAlertAt)
	}
	if got := f.alertGauge(); got != 0 {
		t.Errorf("gauge = %v, want 0 after the clear", got)
	}
}

func TestQuarantine_ReclassifiedJobsNeverQuarantine(t *testing.T) {
	f := newExclusionFixture(t, nil)
	p := store.ExclusionPolicy{Limit: 2, Cooldown: 10 * time.Minute, MaxCooldown: 4 * time.Hour}
	now := time.Now().UTC()
	var last store.Job
	for i := range 3 {
		job, _ := f.submit(t, 1, nil)
		// Both workers reported worker faults on the job: the job is at
		// fault, so w1's exclusion from it does not count.
		for _, w := range []string{"w1", "w1", "w2"} {
			if _, err := f.st.RecordWorkerJobFailure(t.Context(), job, w, true, p, now); err != nil {
				t.Fatalf("job %d: %v", i, err)
			}
		}
		last = mustJob(t, f.st, job)
	}
	f.s.onNewExclusion(t.Context(), last, "w1", "boom")
	if f.worker(t, "w1").Disabled {
		t.Fatal("exclusions from jobs two workers faulted on quarantined the worker")
	}
}

// TestQuarantine_ReclassifiedFailureSkipsTheCheck: a failure charged to the job
// (reclassified) that would otherwise be the worker's third excluding job does
// not quarantine it; the same failure not reclassified does.
func TestQuarantine_ReclassifiedFailureSkipsTheCheck(t *testing.T) {
	for _, reclassified := range []bool{true, false} {
		t.Run(fmt.Sprintf("reclassified=%v", reclassified), func(t *testing.T) {
			f := newExclusionFixture(t, nil)
			f.failJob(t, "a", "w1")
			f.failJob(t, "b", "w1")
			job, ids := f.submit(t, 2, nil)
			_, j, policy, err := f.s.failurePolicy(t.Context(), ids[0])
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := f.s.countWorkerJobFailure(t.Context(), j, "w1", false, reclassified, policy, "boom"); err != nil {
					t.Fatal(err)
				}
			}
			if f.mustRow(t, job, "w1").ExcludedUntil == nil {
				t.Fatal("the job did not exclude w1")
			}
			if got := f.worker(t, "w1").Disabled; got == reclassified {
				t.Fatalf("w1 disabled = %v with reclassified = %v", got, reclassified)
			}
		})
	}
}

func TestCompactDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Minute:             "30m",
		time.Minute:                  "1m",
		90 * time.Minute:             "1h30m",
		90 * time.Second:             "1m30s",
		2 * time.Hour:                "2h",
		24 * time.Hour:               "24h",
		45 * time.Second:             "45s",
		time.Hour + 5*time.Second:    "1h0m5s",
		10*time.Minute + time.Second: "10m1s",
	} {
		if got := CompactDuration(d); got != want {
			t.Errorf("CompactDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

// The quarantine path's store reads, counted on the fixture's wrapper.

func (c *leaseCallCounter) ListWorkers(ctx context.Context, opts store.ListWorkersOptions) (store.Page[store.Worker], error) {
	c.count("ListWorkers")
	return c.Store.ListWorkers(ctx, opts)
}

func (c *leaseCallCounter) ListWorkerExclusionsSince(ctx context.Context, workerID string, since time.Time) ([]store.NamedExclusion, error) {
	c.count("ListWorkerExclusionsSince")
	return c.Store.ListWorkerExclusionsSince(ctx, workerID, since)
}

func (c *leaseCallCounter) SetFarmFailureAlert(ctx context.Context, farmID, reason string, now time.Time) error {
	c.count("SetFarmFailureAlert")
	return c.Store.SetFarmFailureAlert(ctx, farmID, reason, now)
}

func (c *leaseCallCounter) ListQuarantineCandidates(
	ctx context.Context, farmID, queueID string, since time.Time, minJobs int,
) ([]store.Worker, error) {
	c.count("ListQuarantineCandidates")
	return c.Store.ListQuarantineCandidates(ctx, farmID, queueID, since, minJobs)
}

// addUnaffiliated registers online workers named ids with no farm: they take
// any farm's work.
func (f *exclusionFixture) addUnaffiliated(t *testing.T, ids ...string) {
	t.Helper()
	now := time.Now().UTC()
	for _, id := range ids {
		if _, _, err := f.st.RegisterWorker(t.Context(), store.Worker{
			ID: id, Hostname: "h-" + id, Status: store.WorkerStatusOnline,
			CPUCount: 4, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// tripAll has each of workers fail three jobs of its own, in turn.
func (f *exclusionFixture) tripAll(t *testing.T, workers ...string) {
	t.Helper()
	for _, id := range workers {
		for i := range 3 {
			f.failJob(t, fmt.Sprintf("%s-j%d", id, i), id)
		}
	}
}

// TestQuarantine_UnaffiliatedWorkersShareTheCap: workers with no farm run the
// farm's jobs, so they are in the population the cap is a share of and their
// auto-disables hold its slots. Ten of them and the fixture's two make twelve,
// a cap of two at 0.2: of five that trip, two are disabled and three alert.
func TestQuarantine_UnaffiliatedWorkersShareTheCap(t *testing.T) {
	f := newExclusionFixture(t, nil)
	ids := make([]string, 10)
	for i := range ids {
		ids[i] = fmt.Sprintf("u%02d", i+1)
	}
	f.addUnaffiliated(t, ids...)
	f.tripAll(t, ids[:5]...)

	var disabled []string
	for _, id := range ids {
		if w := f.worker(t, id); w.Disabled {
			disabled = append(disabled, id)
		}
	}
	if want := []string{"u01", "u02"}; !slices.Equal(disabled, want) {
		t.Fatalf("disabled = %v, want %v: a cap of max(1, floor(0.2*12)) = 2", disabled, want)
	}
	const want = "farm-wide failures: 3 workers would be disabled (cap 2): u03, u04, u05"
	if got := f.farm(t).FailureAlertReason; got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
	if got := testutil.ToFloat64(f.s.metrics.WorkersAutoDisabledTotal.WithLabelValues("f1")); got != 2 {
		t.Errorf("workers_auto_disabled_total{farm_id=f1} = %v, want 2: labeled by the job's farm", got)
	}
	if got := f.alertGauge(); got != 1 {
		t.Errorf("farm_failure_alert = %v, want 1", got)
	}
	// The cap and the alert are counted, not listed worker by worker.
	calls := f.calls.snapshot()
	if calls["ListWorkers"] != 0 {
		t.Errorf("ListWorkers called %d times, want none", calls["ListWorkers"])
	}
	trips := 5 * 3 // one onNewExclusion per excluding job
	if calls["ListWorkerExclusionsSince"] > trips {
		t.Errorf("ListWorkerExclusionsSince called %d times, want at most one per new exclusion (%d)", calls["ListWorkerExclusionsSince"], trips)
	}
}

// TestQuarantine_AlertRefreshIsThrottled: the first raise is written at once;
// a refresh within a minute of the last is skipped, writing and reading
// nothing; one a minute later is written.
func TestQuarantine_AlertRefreshIsThrottled(t *testing.T) {
	f := newExclusionFixture(t, nil)
	f.s.farmAlertRefresh = time.Minute
	base := time.Now().UTC()
	var offset time.Duration
	f.s.now = func() time.Time { return base.Add(offset) }
	f.addWorkers(t, "w3", "w4")
	f.tripAll(t, "w1") // auto-disabled: the cap of a four-worker farm is 1
	f.tripAll(t, "w2") // raises the alert
	raised := f.farm(t)
	const first = "farm-wide failures: 1 workers would be disabled (cap 1): w2"
	if raised.FailureAlertReason != first || raised.FailureAlertAt == nil {
		t.Fatalf("alert = %q at %v, want %q", raised.FailureAlertReason, raised.FailureAlertAt, first)
	}
	before := f.calls.snapshot()

	offset = 59 * time.Second
	f.tripAll(t, "w3")
	after := f.calls.snapshot()
	for _, name := range []string{"SetFarmFailureAlert", "ListQuarantineCandidates"} {
		if after[name] != before[name] {
			t.Errorf("%s called %d times within the minute, want none", name, after[name]-before[name])
		}
	}
	if got := f.farm(t); got.FailureAlertReason != first || !got.FailureAlertAt.Equal(*raised.FailureAlertAt) {
		t.Errorf("alert = %q at %v, want it untouched", got.FailureAlertReason, got.FailureAlertAt)
	}

	offset = 61 * time.Second
	f.tripAll(t, "w4")
	const refreshed = "farm-wide failures: 3 workers would be disabled (cap 1): w2, w3, w4"
	got := f.farm(t)
	if got.FailureAlertReason != refreshed || got.FailureAlertAt == nil || !got.FailureAlertAt.Equal(base.Add(offset)) {
		t.Errorf("alert = %q at %v, want %q at %v", got.FailureAlertReason, got.FailureAlertAt, refreshed, base.Add(offset))
	}
}
