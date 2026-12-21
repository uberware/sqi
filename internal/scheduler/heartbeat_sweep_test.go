// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// Tests for the heartbeat-timeout sweep in scheduler.go: sweepStaleWorkers.
// White-box tests in package scheduler driven by a fake store. The sweep
// writes to a real metrics registry.

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/ws"
)

// jobRecordingNotifier captures NotifyJob events; other Notify* methods are
// inherited as no-ops from ws.NoopNotifier.
type jobRecordingNotifier struct {
	ws.NoopNotifier

	jobs   []ws.JobEvent
	missed []string
}

func (n *jobRecordingNotifier) NotifyJob(e ws.JobEvent) { n.jobs = append(n.jobs, e) }

func (n *jobRecordingNotifier) NotifyJobMissed(jobID string) { n.missed = append(n.missed, jobID) }

// hasJobStatus reports whether the notifier recorded a JobEvent for jobID with
// the given status — mirrors the status-check pattern used by workerRecordingNotifier.
func (n *jobRecordingNotifier) hasJobStatus(jobID, status string) bool {
	for _, e := range n.jobs {
		if e.JobID == jobID && e.Status == status {
			return true
		}
	}
	return false
}

// seedStaleWorkerWithTask registers an online worker whose last heartbeat is
// older than the given age (an age of 0 is a heartbeat that just arrived), plus
// a running task and a running attempt on that worker, in farm-1 and queue-1.
// It works on any backend, so it creates the farm and queue rows a real SQLite
// store's foreign keys need. Returns the worker, task and attempt IDs.
//
// The task is leased to the worker and started through production writes (see
// [seedStatusJob]), so the attempt is the one that lease opened.
func seedStaleWorkerWithTask(t *testing.T, st store.Store, age time.Duration) (workerID, taskID, attemptID string) {
	t.Helper()
	return seedStaleWorker(t, st, age, nil)
}

// seedStaleWorker builds seedStaleWorkerWithTask's world, and
// [seedStaleWorkerWithClaim]'s: pool, when non-nil, is a usage pool the lease
// claims one slot of, as a lease of a step that requires the pool writes it.
func seedStaleWorker(t *testing.T, st store.Store, age time.Duration, pool *store.UsagePool) (workerID, taskID, attemptID string) {
	t.Helper()
	workerID = "w-stale"
	g := seedStatusJob(t, st, statusJob{worker: workerID, pool: pool, steps: []statusStep{
		{name: "s", status: store.StepStatusRunning, tasks: []store.TaskStatus{store.TaskStatusRunning}},
	}})
	stale := time.Now().UTC().Add(-age)
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: workerID, FarmID: "farm-1", Hostname: "node-stale",
		Status: store.WorkerStatusOnline, LastHeartbeatAt: &stale,
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	task := g.tasks[0][0]
	return workerID, task.ID, g.attempts[task.ID].ID
}

func TestSweepStaleWorkers_ReclaimsAndTerminates(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	// WorkerTimeout default is 30s; age the heartbeat well beyond it.
	workerID, taskID, attemptID := seedStaleWorkerWithTask(t, st, time.Hour)

	s.sweepStaleWorkers(t.Context())

	// Worker marked offline.
	w, err := st.GetWorker(t.Context(), workerID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if w.Status != store.WorkerStatusOffline {
		t.Errorf("worker status = %q, want offline", w.Status)
	}

	// Running attempt closed as failed with an end time.
	att, err := st.GetTaskAttempt(t.Context(), attemptID)
	if err != nil {
		t.Fatalf("GetTaskAttempt: %v", err)
	}
	if att.Status != store.AttemptStatusFailed {
		t.Errorf("attempt status = %q, want failed", att.Status)
	}
	if att.EndedAt == nil {
		t.Error("expected attempt EndedAt set")
	}
	if att.Message != "worker went offline" {
		t.Errorf("attempt message = %q, want %q", att.Message, "worker went offline")
	}

	// Task reclaimed back to ready, worker reference cleared.
	tk, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if tk.Status != store.TaskStatusReady {
		t.Errorf("task status = %q, want ready (reclaimed)", tk.Status)
	}
	if tk.AssignedWorkerID != "" {
		t.Errorf("task still assigned to %q, want cleared", tk.AssignedWorkerID)
	}
	// Reclaim is not a task failure — no durable failure_reason on the task.
	if tk.FailureReason != "" {
		t.Errorf("task failure_reason = %q, want empty (reclaim only annotates the attempt)", tk.FailureReason)
	}
}

// seedAssignedTask seeds a job/step/task in 'assigned' on a (live) worker with
// the given assigned_at age, plus its open running attempt: the stale
// assignment a real lease leaves when the worker never reports the task
// running. Returns task/attempt IDs.
func seedAssignedTask(t *testing.T, st *fake.Store, age time.Duration) (taskID, attemptID string) {
	t.Helper()
	g := seedStatusJob(t, st, statusJob{worker: "w-live", leasedAt: time.Now().UTC().Add(-age), steps: []statusStep{
		{name: "s", status: store.StepStatusRunning, tasks: []store.TaskStatus{store.TaskStatusAssigned}},
	}})
	taskID = g.tasks[0][0].ID
	return taskID, g.attempts[taskID].ID
}

// TestReapStaleAssignedTasks_ReclaimsStuckTask verifies that a task stranded in
// 'assigned' longer than AssignedTaskTimeout is returned to the ready queue and
// its provisional attempt is closed — independent of any worker's liveness.
func TestReapStaleAssignedTasks_ReclaimsStuckTask(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	// AssignedTaskTimeout default is 10m; age the assignment well beyond it.
	taskID, attemptID := seedAssignedTask(t, st, time.Hour)

	s.reapStaleAssignedTasks(t.Context())

	tk, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if tk.Status != store.TaskStatusReady {
		t.Errorf("task status = %q, want ready (reaped)", tk.Status)
	}
	if tk.AssignedWorkerID != "" {
		t.Errorf("task still assigned to %q, want cleared", tk.AssignedWorkerID)
	}
	att, err := st.GetTaskAttempt(t.Context(), attemptID)
	if err != nil {
		t.Fatalf("GetTaskAttempt: %v", err)
	}
	if att.Status != store.AttemptStatusFailed {
		t.Errorf("attempt status = %q, want failed", att.Status)
	}
	if att.EndedAt == nil {
		t.Error("expected reaped attempt EndedAt set")
	}
}

// TestReapStaleAssignedTasks_NotifiesReclaimedTask pins what the reaper
// reports when the store does the cleanup: one ready TaskEvent per task the
// store says it reclaimed, and nothing for a task it left alone.
func TestReapStaleAssignedTasks_NotifiesReclaimedTask(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	notifier := &recordingNotifier{}
	s.notifier = notifier
	staleID, _ := seedAssignedTask(t, st, time.Hour)
	seedAssignedTask(t, st, 5*time.Second) // fresh: the reaper must leave it alone

	s.reapStaleAssignedTasks(t.Context())

	if len(notifier.tasks) != 1 {
		t.Fatalf("task events = %+v, want exactly one (the reaped task)", notifier.tasks)
	}
	if e := notifier.tasks[0]; e.TaskID != staleID || e.Status != string(store.TaskStatusReady) {
		t.Errorf("task event = %+v, want task %s ready", e, staleID)
	}
}

// partialReapSt fails ReclaimStaleAssignedTasks part-way: it reports the tasks
// it had already reclaimed, with an error, as the store does when a later
// batch's transaction fails.
type partialReapSt struct {
	store.Store

	reclaimed []store.Task
}

func (s *partialReapSt) ReclaimStaleAssignedTasks(context.Context, time.Time, map[string]bool) ([]store.Task, error) {
	return s.reclaimed, errors.New("store unavailable")
}

// TestReapStaleAssignedTasks_AnnouncesTasksReclaimedBeforeAnError: a reap that
// fails after committing some batches must still announce those tasks; they
// are ready now and no later reap lists them again.
func TestReapStaleAssignedTasks_AnnouncesTasksReclaimedBeforeAnError(t *testing.T) {
	st := &partialReapSt{Store: newCheckedFake(t), reclaimed: []store.Task{
		{ID: "t1", JobID: "j1", Status: store.TaskStatusReady},
		{ID: "t2", JobID: "j1", Status: store.TaskStatusReady},
	}}
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	notifier := &recordingNotifier{}
	s.notifier = notifier

	s.reapStaleAssignedTasks(t.Context())

	var got []string
	for _, e := range notifier.tasks {
		if e.Status != string(store.TaskStatusReady) {
			t.Errorf("event for %s has status %q, want ready", e.TaskID, e.Status)
		}
		got = append(got, e.TaskID)
	}
	if !slices.Equal(got, []string{"t1", "t2"}) {
		t.Fatalf("announced tasks = %v, want [t1 t2]", got)
	}
}

// TestReapStaleAssignedTasks_LeavesFreshAssignment verifies that a recently
// assigned task (within AssignedTaskTimeout) is not disturbed by the reaper.
func TestReapStaleAssignedTasks_LeavesFreshAssignment(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	taskID, _ := seedAssignedTask(t, st, 5*time.Second)

	s.reapStaleAssignedTasks(t.Context())

	tk, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if tk.Status != store.TaskStatusAssigned {
		t.Errorf("task status = %q, want assigned (still within timeout)", tk.Status)
	}
}

func TestSweepStaleWorkers_NoStaleWorkers_NoOp(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")

	// Fresh worker: heartbeat now, well within the timeout window.
	now := time.Now().UTC()
	if _, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: "w-fresh", FarmID: "farm-1", Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}

	s.sweepStaleWorkers(t.Context())

	w, err := st.GetWorker(t.Context(), "w-fresh")
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if w.Status != store.WorkerStatusOnline {
		t.Errorf("fresh worker status = %q, want online (not swept)", w.Status)
	}
}

// listStaleErrSt makes ListStaleWorkers fail to exercise the early-return path.
type listStaleErrSt struct {
	store.Store
}

func (*listStaleErrSt) ListStaleWorkers(_ context.Context, _ time.Time) ([]store.Worker, error) {
	return nil, context.DeadlineExceeded
}

// workerRecordingNotifier captures NotifyWorker events.
type workerRecordingNotifier struct {
	ws.NoopNotifier

	workers []ws.WorkerEvent
}

func (n *workerRecordingNotifier) NotifyWorker(e ws.WorkerEvent) {
	n.workers = append(n.workers, e)
}

// seedWorkerWithHeartbeat registers a worker with the given effective status
// and a last heartbeat aged by age (0 = never). A disabled status seeds a
// disabled worker that has gone offline: the one retention must still keep.
func seedWorkerWithHeartbeat(t *testing.T, st *fake.Store, id string, status store.WorkerStatus, age time.Duration) {
	t.Helper()
	liveness := status
	if status == store.WorkerStatusDisabled {
		liveness = store.WorkerStatusOffline
	}
	w := store.Worker{ID: id, FarmID: "farm-1", Hostname: id, Status: liveness}
	if age > 0 {
		at := time.Now().UTC().Add(-age)
		w.LastHeartbeatAt = &at
	}
	if _, _, err := st.RegisterWorker(t.Context(), w); err != nil {
		t.Fatalf("RegisterWorker(%q): %v", id, err)
	}
	if status == store.WorkerStatusDisabled {
		if _, err := st.SetWorkerDisabled(t.Context(), id, true, ""); err != nil {
			t.Fatalf("SetWorkerDisabled(%q): %v", id, err)
		}
	}
}

// newRetentionScheduler builds a Scheduler with the given offline-worker
// retention, a worker-recording notifier and its ingest trackers caught up.
func newRetentionScheduler(st store.Store, retention time.Duration, n ws.Notifier) *Scheduler {
	cfg := DefaultConfig()
	cfg.FarmID = "farm-1"
	cfg.OfflineWorkerRetention = retention
	s := New(cfg, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), n, nil)
	s.ctx = context.Background()
	ingestCaughtUp(s)
	return s
}

// TestSweepRetiredWorkers_RemovesStaleOffline verifies the retention sweep
// hard-deletes offline workers older than the retention window, leaves recent
// offline and stale disabled workers alone, and emits a "removed" WS event.
func TestSweepRetiredWorkers_RemovesStaleOffline(t *testing.T) {
	st := newCheckedFake(t)
	rec := &workerRecordingNotifier{}
	s := newRetentionScheduler(st, time.Hour, rec)

	seedWorkerWithHeartbeat(t, st, "w-old", store.WorkerStatusOffline, 2*time.Hour)       // removed
	seedWorkerWithHeartbeat(t, st, "w-recent", store.WorkerStatusOffline, time.Minute)    // kept
	seedWorkerWithHeartbeat(t, st, "w-disabled", store.WorkerStatusDisabled, 2*time.Hour) // kept

	s.sweepRetiredWorkers(t.Context())

	if _, err := st.GetWorker(t.Context(), "w-old"); err == nil {
		t.Error("w-old should have been removed")
	}
	for _, id := range []string{"w-recent", "w-disabled"} {
		if _, err := st.GetWorker(t.Context(), id); err != nil {
			t.Errorf("worker %s should survive: %v", id, err)
		}
	}
	if len(rec.workers) != 1 || rec.workers[0].WorkerID != "w-old" ||
		rec.workers[0].Status != ws.WorkerStatusRemoved {
		t.Errorf("notify events = %+v, want one removed event for w-old", rec.workers)
	}
}

// TestSweepRetiredWorkers_DisabledByZeroRetention verifies a non-positive
// retention disables the sweep entirely.
func TestSweepRetiredWorkers_DisabledByZeroRetention(t *testing.T) {
	st := newCheckedFake(t)
	rec := &workerRecordingNotifier{}
	s := newRetentionScheduler(st, 0, rec)

	seedWorkerWithHeartbeat(t, st, "w-old", store.WorkerStatusOffline, 720*time.Hour)

	s.sweepRetiredWorkers(t.Context())

	if _, err := st.GetWorker(t.Context(), "w-old"); err != nil {
		t.Errorf("w-old should survive when retention is disabled: %v", err)
	}
	if len(rec.workers) != 0 {
		t.Errorf("no events expected when retention disabled, got %+v", rec.workers)
	}
}

// newJobRetentionScheduler builds a Scheduler with the given job-retention
// config and a job-recording notifier, mirroring newRetentionScheduler.
func newJobRetentionScheduler(st store.Store, retention time.Duration, includeFailed bool, n ws.Notifier) *Scheduler {
	cfg := DefaultConfig()
	cfg.FarmID = "farm-1"
	cfg.JobRetention = retention
	cfg.JobRetentionIncludeFailed = includeFailed
	s := New(cfg, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), n, nil)
	s.ctx = context.Background()
	return s
}

// TestScheduler_SweepRetiredJobs verifies that a terminal job older than
// JobRetention is hard-deleted and a "removed" WS event is emitted.
func TestScheduler_SweepRetiredJobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st := newCheckedFake(t)
	old := time.Now().UTC().Add(-48 * time.Hour)
	c := old
	storetest.Submit(t, st, store.JobSubmission{Job: store.Job{
		ID: "old-completed", Status: store.JobStatusCompleted, CompletedAt: &c,
		TemplateFormat: store.TemplateFormatJSON,
	}})

	rec := &jobRecordingNotifier{}
	s := newJobRetentionScheduler(st, 24*time.Hour, false, rec)

	s.sweepRetiredJobs(ctx)

	if _, err := st.GetJob(ctx, "old-completed"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("job not deleted: %v", err)
	}
	if !rec.hasJobStatus("old-completed", ws.JobStatusRemoved) {
		t.Fatalf("expected JobRemoved WS event for old-completed")
	}
}

// TestScheduler_SweepRetiredJobs_DisabledWhenZero verifies that a non-positive
// JobRetention disables the sweep entirely — the job survives and no WS event
// is emitted.
func TestScheduler_SweepRetiredJobs_DisabledWhenZero(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st := newCheckedFake(t)
	old := time.Now().UTC().Add(-720 * time.Hour)
	c := old
	storetest.Submit(t, st, store.JobSubmission{Job: store.Job{
		ID: "old-completed", Status: store.JobStatusCompleted, CompletedAt: &c,
		TemplateFormat: store.TemplateFormatJSON,
	}})

	rec := &jobRecordingNotifier{}
	s := newJobRetentionScheduler(st, 0, false, rec)

	s.sweepRetiredJobs(ctx)

	if _, err := st.GetJob(ctx, "old-completed"); err != nil {
		t.Errorf("old-completed should survive when retention is disabled: %v", err)
	}
	if len(rec.jobs) != 0 {
		t.Errorf("no events expected when retention disabled, got %+v", rec.jobs)
	}
}

// TestDefaultConfig_AssignedTaskTimeoutTightened verifies that AssignedTaskTimeout
// is <= 60 s, since "assigned" is a brief leased->running window.
func TestDefaultConfig_AssignedTaskTimeoutTightened(t *testing.T) {
	if got := DefaultConfig().AssignedTaskTimeout; got > 60*time.Second {
		t.Errorf("AssignedTaskTimeout = %v, want <= 60s", got)
	}
}

// TestDefaultConfig_RetryDefaults verifies the server-level retry-policy
// backstop (Server -> Farm -> Queue -> Job layering) defaults to 3 attempts,
// a 30s retry delay, and no job-level failure limit.
func TestDefaultConfig_RetryDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.DefaultMaxAttempts != 3 {
		t.Errorf("DefaultMaxAttempts = %d, want 3", cfg.DefaultMaxAttempts)
	}
	if cfg.RetryDelay != 30*time.Second {
		t.Errorf("RetryDelay = %v, want 30s", cfg.RetryDelay)
	}
	if cfg.DefaultFailureLimit != 0 {
		t.Errorf("DefaultFailureLimit = %d, want 0", cfg.DefaultFailureLimit)
	}
}

// TestNew_RetryDefaults_ZeroValueCoercedUp verifies New normalizes a
// zero-value Config's retry knobs: DefaultMaxAttempts <= 0 is coerced up to
// the DefaultConfig value (0 attempts is meaningless), while RetryDelay and
// DefaultFailureLimit are left at 0 since 0 is a legitimate setting for both
// ("immediate" retry and "off", respectively — mirrors UnschedulableGrace).
func TestNew_RetryDefaults_ZeroValueCoercedUp(t *testing.T) {
	st := newCheckedFake(t)
	s := New(Config{}, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), nil, nil)

	if s.cfg.DefaultMaxAttempts != DefaultConfig().DefaultMaxAttempts {
		t.Errorf("DefaultMaxAttempts = %d, want coerced default %d", s.cfg.DefaultMaxAttempts, DefaultConfig().DefaultMaxAttempts)
	}
	if s.cfg.RetryDelay != 0 {
		t.Errorf("RetryDelay = %v, want 0 (not coerced — immediate is legitimate)", s.cfg.RetryDelay)
	}
	if s.cfg.DefaultFailureLimit != 0 {
		t.Errorf("DefaultFailureLimit = %d, want 0 (not coerced)", s.cfg.DefaultFailureLimit)
	}
}

// TestNew_RetryDefaults_NegativeRetryDelayCoercedUp verifies a negative
// RetryDelay (which should never reach New in practice — config validation
// rejects it — but New must not misbehave defensively) is coerced to the
// default rather than left negative.
func TestNew_RetryDefaults_NegativeRetryDelayCoercedUp(t *testing.T) {
	st := newCheckedFake(t)
	cfg := Config{DefaultMaxAttempts: 7, RetryDelay: -time.Second, DefaultFailureLimit: 5}
	s := New(cfg, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), nil, nil)

	if s.cfg.DefaultMaxAttempts != 7 {
		t.Errorf("DefaultMaxAttempts = %d, want unchanged 7", s.cfg.DefaultMaxAttempts)
	}
	if s.cfg.RetryDelay != DefaultConfig().RetryDelay {
		t.Errorf("RetryDelay = %v, want coerced default %v", s.cfg.RetryDelay, DefaultConfig().RetryDelay)
	}
	if s.cfg.DefaultFailureLimit != 5 {
		t.Errorf("DefaultFailureLimit = %d, want unchanged 5", s.cfg.DefaultFailureLimit)
	}
}

func TestSweepStaleWorkers_ListError_ReturnsQuietly(t *testing.T) {
	st := &listStaleErrSt{Store: newCheckedFake(t)}
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")

	// Should not panic and should simply return on the store error.
	s.sweepStaleWorkers(t.Context())
}

// TestSweepThenDemote_StalledJobReturnsToPending: a worker dies while running a job's only in-flight task, the sweep returns the
// task to ready, and, with no worker left to pick it up, the job must not stay
// marked 'running'. The heartbeat-sweep tick runs sweep then demote, so the job
// is reconciled back to 'pending' and a JobEvent is emitted.
func TestSweepThenDemote_StalledJobReturnsToPending(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	notifier := &jobRecordingNotifier{}
	s.notifier = notifier

	_, taskID, _ := seedStaleWorkerWithTask(t, st, time.Hour)
	tk, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	jobID := tk.JobID

	// Heartbeat-sweep tick body.
	s.sweepStaleWorkers(t.Context())
	s.reapStaleAssignedTasks(t.Context())
	s.demoteStalledJobs(t.Context())

	// Task was reclaimed to ready by the sweep …
	tk, err = st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if tk.Status != store.TaskStatusReady {
		t.Fatalf("task status = %q, want ready", tk.Status)
	}

	// … and the now-idle job was demoted from running back to pending.
	job, err := st.GetJob(t.Context(), jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != store.JobStatusPending {
		t.Errorf("job status = %q, want pending (no in-flight tasks)", job.Status)
	}

	// A JobEvent must have been fanned out so the UI reflects the change.
	var found bool
	for _, e := range notifier.jobs {
		if e.JobID == jobID && e.Status == string(store.JobStatusPending) {
			found = true
		}
	}
	if !found {
		t.Errorf("no pending JobEvent emitted for %q; events = %+v", jobID, notifier.jobs)
	}
}

// partialDemoteSt fails DemoteStalledJobs part-way: it reports the jobs it had
// already demoted, with an error, as the store does when a later job's
// transaction fails.
type partialDemoteSt struct {
	store.Store
}

func (s *partialDemoteSt) DemoteStalledJobs(ctx context.Context, now time.Time) ([]string, error) {
	demoted, err := s.Store.DemoteStalledJobs(ctx, now)
	if err != nil {
		return nil, err
	}
	return demoted, errors.New("store unavailable")
}

// TestDemoteStalledJobs_AnnouncesJobsDemotedBeforeAnError: a sweep that fails
// after committing some demotions must still tell the UI about those jobs;
// they are pending now and no later sweep lists them again.
func TestDemoteStalledJobs_AnnouncesJobsDemotedBeforeAnError(t *testing.T) {
	base := newCheckedFake(t)
	j1, _, _ := seedCancelJob(t, base, cancelTask{status: store.TaskStatusReady})
	st := &partialDemoteSt{Store: base}
	s := newMetricsScheduler(st, &recordBus{}, "farm-1")
	notifier := &jobRecordingNotifier{}
	s.notifier = notifier

	s.demoteStalledJobs(t.Context())

	var got []string
	for _, e := range notifier.jobs {
		if e.Status != string(store.JobStatusPending) {
			t.Errorf("event for %s has status %q, want pending", e.JobID, e.Status)
		}
		got = append(got, e.JobID)
	}
	want := []string{j1.ID}
	if !slices.Equal(got, want) {
		t.Fatalf("announced jobs = %v, want %v", got, want)
	}
}

// offlineErrSt makes OfflineStaleWorker fail for one worker, to exercise the
// sweep's per-worker error path.
type offlineErrSt struct {
	store.Store

	failFor string
}

func (s *offlineErrSt) OfflineStaleWorker(ctx context.Context, id string, cutoff, now time.Time) ([]store.Task, bool, error) {
	if id == s.failFor {
		return nil, false, errors.New("store unavailable")
	}
	return s.Store.OfflineStaleWorker(ctx, id, cutoff, now)
}

// TestSweepStaleWorkers_AnnouncesOnlyWorkersTakenOffline pins what the sweep
// reports. A worker the store took offline is announced with its identity; a
// worker whose offline transition failed is left online, not announced, and does
// not stop the sweep from handling the next one.
func TestSweepStaleWorkers_AnnouncesOnlyWorkersTakenOffline(t *testing.T) {
	st := newCheckedFake(t)
	rec := &workerRecordingNotifier{}
	s := newRetentionScheduler(&offlineErrSt{Store: st, failFor: "w-broken"}, time.Hour, rec)

	seedWorkerWithHeartbeat(t, st, "w-broken", store.WorkerStatusOnline, time.Hour)
	seedWorkerWithHeartbeat(t, st, "w-dead", store.WorkerStatusOnline, time.Hour)

	s.sweepStaleWorkers(t.Context())

	for id, want := range map[string]store.WorkerStatus{"w-broken": store.WorkerStatusOnline, "w-dead": store.WorkerStatusOffline} {
		w, err := st.GetWorker(t.Context(), id)
		if err != nil {
			t.Fatalf("GetWorker %s: %v", id, err)
		}
		if w.Status != want {
			t.Errorf("worker %s = %q, want %q", id, w.Status, want)
		}
	}
	if len(rec.workers) != 1 {
		t.Fatalf("worker events = %+v, want exactly one, for the worker taken offline", rec.workers)
	}
	if e := rec.workers[0]; e.WorkerID != "w-dead" || e.Hostname != "w-dead" || e.FarmID != "farm-1" || e.Status != string(store.WorkerStatusOffline) {
		t.Errorf("worker event = %+v, want an offline event for w-dead carrying its hostname and farm", e)
	}
}

// TestSweepStaleWorkers_ReclaimsTheTaskOfASilentOfflineWorker pins the sweep
// for a worker the store holds offline that was leased a task, reported it
// running and went silent: the task is reclaimed, its attempt closed as
// failed, and the worker, which was already offline, is not announced again.
func TestSweepStaleWorkers_ReclaimsTheTaskOfASilentOfflineWorker(t *testing.T) {
	st := newCheckedFake(t)
	rec := &workerRecordingNotifier{}
	s := newRetentionScheduler(st, 0, rec)
	g := seedStatusJob(t, st, statusJob{worker: "w-off", leasedAt: time.Now().UTC().Add(-time.Hour), steps: []statusStep{
		{name: "s", status: store.StepStatusRunning, tasks: []store.TaskStatus{store.TaskStatusRunning}},
	}})
	seedWorkerWithHeartbeat(t, st, "w-off", store.WorkerStatusOffline, time.Hour)
	task := g.tasks[0][0]

	s.sweepStaleWorkers(t.Context())

	if tk := mustTask(t, st, task.ID); tk.Status != store.TaskStatusReady || tk.AssignedWorkerID != "" {
		t.Errorf("task = %q on %q, want ready and unassigned", tk.Status, tk.AssignedWorkerID)
	}
	att, err := st.GetTaskAttempt(t.Context(), g.attempts[task.ID].ID)
	if err != nil {
		t.Fatalf("GetTaskAttempt: %v", err)
	}
	if att.Status != store.AttemptStatusFailed || att.Message != store.FailureReasonWorkerOffline {
		t.Errorf("attempt = %q (%q), want failed with the worker-offline message", att.Status, att.Message)
	}
	if w, err := st.GetWorker(t.Context(), "w-off"); err != nil || w.Status != store.WorkerStatusOffline {
		t.Errorf("worker = (%+v, %v), want offline", w, err)
	}
	if len(rec.workers) != 0 {
		t.Errorf("worker events = %+v, want none: the worker was already offline", rec.workers)
	}
}

// TestSweepStaleWorkers_KeepsATaskJustLeasedToAnOfflineWorker pins that the
// lease counts as evidence of life: an offline worker with an old heartbeat
// that was leased a task within the heartbeat timeout keeps it.
func TestSweepStaleWorkers_KeepsATaskJustLeasedToAnOfflineWorker(t *testing.T) {
	st := newCheckedFake(t)
	s := newRetentionScheduler(st, 0, &workerRecordingNotifier{})
	g := seedStatusJob(t, st, statusJob{worker: "w-off", steps: []statusStep{
		{name: "s", status: store.StepStatusRunning, tasks: []store.TaskStatus{store.TaskStatusRunning}},
	}})
	seedWorkerWithHeartbeat(t, st, "w-off", store.WorkerStatusOffline, time.Hour)
	task := g.tasks[0][0]

	s.sweepStaleWorkers(t.Context())

	if tk := mustTask(t, st, task.ID); tk.Status != store.TaskStatusRunning || tk.AssignedWorkerID != "w-off" {
		t.Errorf("task = %q on %q, want still running on w-off", tk.Status, tk.AssignedWorkerID)
	}
}

func TestNew_WorkerFailureDefaults(t *testing.T) {
	d := DefaultConfig()
	if d.DefaultWorkerFailureLimit != 2 || d.DefaultWorkerFailureCooldown != 10*time.Minute ||
		d.WorkerFailureMaxCooldown != 4*time.Hour || d.QuarantineJobs != 3 ||
		d.QuarantineWindow != 30*time.Minute || d.QuarantineMaxFraction != 0.2 {
		t.Fatalf("DefaultConfig = %+v", d)
	}
	st := newCheckedFake(t)
	s := New(Config{DefaultWorkerFailureLimit: -1}, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), nil, nil)
	if s.cfg.DefaultWorkerFailureLimit != 2 {
		t.Errorf("negative limit not coerced: %d", s.cfg.DefaultWorkerFailureLimit)
	}
	if s.cfg.DefaultWorkerFailureCooldown != 10*time.Minute || s.cfg.WorkerFailureMaxCooldown != 4*time.Hour {
		t.Errorf("cooldowns not coerced: %v %v", s.cfg.DefaultWorkerFailureCooldown, s.cfg.WorkerFailureMaxCooldown)
	}
	if s.cfg.QuarantineWindow != 30*time.Minute || s.cfg.QuarantineMaxFraction != 0.2 || s.cfg.QuarantineJobs != 0 {
		t.Errorf("quarantine not normalised: %+v", s.cfg)
	}
	s = New(Config{DefaultWorkerFailureLimit: 0, QuarantineJobs: 5}, st, &recordBus{}, metrics.New(), slog.New(slog.DiscardHandler), nil, nil)
	if s.cfg.DefaultWorkerFailureLimit != 0 || s.cfg.QuarantineJobs != 5 {
		t.Errorf("zero limit (off) must be kept: %+v", s.cfg)
	}
}
