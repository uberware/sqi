// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// quarantine.go disables a worker that is newly excluded from its Nth distinct
// job within a window, so one bad machine stops failing the farm's work. The
// share of a farm's workers it may disable is capped: when more would be
// disabled than the cap allows, the failures are probably the jobs' or the
// farm's, so a farm failure alert is raised instead and an operator decides.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// maxQuarantineNames bounds the job and worker names a reason lists.
const maxQuarantineNames = 5

// farmAlertRefreshInterval is the least time between two writes of one
// farm's failure alert.
const farmAlertRefreshInterval = time.Minute

// onNewExclusion is called once for each job that newly excludes workerID,
// last being the failure report's message. When the worker is now excluded
// from QuarantineJobs distinct jobs within QuarantineWindow it is disabled, or,
// when that would take more of the workers that can run the job's farm's work
// than QuarantineMaxFraction allows, the farm's failure alert is raised
// instead. It runs after the exclusion's transaction committed and holds no
// job anchor, which the worker-then-farm locks of
// [store.WorkerStore.AutoDisableWorker] require.
func (s *Scheduler) onNewExclusion(ctx context.Context, job store.Job, workerID, last string) {
	if s.cfg.QuarantineJobs <= 0 {
		return
	}
	now := s.now().UTC()
	since := now.Add(-s.cfg.QuarantineWindow)
	counted, err := s.store.ListWorkerExclusionsSince(ctx, workerID, since)
	if err != nil {
		s.warnUnlessStopped(ctx, err, "scheduler: list worker exclusions failed", slog.String("worker_id", workerID))
		return
	}
	if len(counted) < s.cfg.QuarantineJobs {
		return
	}
	w, err := s.store.GetWorker(ctx, workerID)
	if err != nil || w.Disabled {
		s.warnUnlessStopped(ctx, err, "scheduler: read worker for quarantine failed", slog.String("worker_id", workerID))
		return
	}
	eligible, err := s.quarantineEligible(ctx, job, w)
	if err != nil {
		s.warnUnlessStopped(ctx, err, "scheduler: count workers for quarantine failed", slog.String("farm_id", job.FarmID))
		return
	}
	maxAuto := max(1, int(s.cfg.QuarantineMaxFraction*float64(eligible)))
	reason := AutoDisableReason(len(counted), s.cfg.QuarantineWindow)
	disabled, err := s.store.AutoDisableWorker(ctx, workerID, job.FarmID, reason, maxAuto, now)
	if err != nil {
		s.warnUnlessStopped(ctx, err, "scheduler: auto-disable worker failed", slog.String("worker_id", workerID))
		return
	}
	if disabled {
		s.announceAutoDisabled(ctx, job.FarmID, w, reason, counted, last)
		return
	}
	if cur, err := s.store.GetWorker(ctx, workerID); err != nil || cur.Disabled {
		return // disabled meanwhile, by an operator or another report
	}
	s.raiseFarmFailureAlert(ctx, job, w, maxAuto, now)
}

// announceAutoDisabled counts, under the farm whose cap it took, logs and
// fans out a worker's quarantine. w is the worker as read before it was
// disabled. The log line names up to five of the counted jobs and carries
// last, the failure that tipped it, which the stored reason leaves out.
func (s *Scheduler) announceAutoDisabled(ctx context.Context, farmID string, w store.Worker, reason string, counted []store.NamedExclusion, last string) {
	names := make([]string, 0, maxQuarantineNames)
	for _, x := range counted[:min(len(counted), maxQuarantineNames)] {
		names = append(names, x.JobName)
	}
	s.metrics.WorkersAutoDisabledTotal.WithLabelValues(farmID).Inc()
	s.logger.WarnContext(ctx, "scheduler: worker auto-disabled",
		slog.String("worker_id", w.ID), slog.String("farm_id", farmID), slog.String("reason", reason),
		slog.String("jobs", strings.Join(names, ", ")), slog.String("last", last))
	w.Disabled = true
	s.notifyWorkerStatus(w)
}

// raiseFarmFailureAlert records that job's farm has more workers meeting the
// quarantine threshold than the cap lets the scheduler disable, naming them.
// current is the worker whose trip raised it. A farm's alert is written at
// most once every farmAlertRefresh; a raise inside that is dropped, the alert
// it would have refreshed already being up.
func (s *Scheduler) raiseFarmFailureAlert(ctx context.Context, job store.Job, current store.Worker, maxAuto int, now time.Time) {
	farmID := job.FarmID
	if !s.claimAlertWrite(farmID, now) {
		return
	}
	since := now.Add(-s.cfg.QuarantineWindow)
	candidates, err := s.store.ListQuarantineCandidates(ctx, farmID, job.QueueID, since, s.cfg.QuarantineJobs)
	if err != nil {
		s.releaseAlertWrite(farmID)
		s.warnUnlessStopped(ctx, err, "scheduler: list quarantine candidates failed", slog.String("farm_id", farmID))
		return
	}
	names := make([]string, 0, len(candidates)+1)
	for _, w := range candidates {
		names = append(names, workerLabel(w))
	}
	if !current.InFarm(farmID) {
		names = append(names, workerLabel(current)) // counted in by quarantineEligible
	}
	slices.Sort(names)
	reason := fmt.Sprintf("farm-wide failures: %d workers would be disabled (cap %d): %s",
		len(names), maxAuto, strings.Join(names[:min(len(names), maxQuarantineNames)], ", "))
	if err := s.store.SetFarmFailureAlert(ctx, farmID, reason, now); err != nil {
		s.releaseAlertWrite(farmID)
		s.warnUnlessStopped(ctx, err, "scheduler: set farm failure alert failed", slog.String("farm_id", farmID))
		return
	}
	s.metrics.FarmFailureAlert.WithLabelValues(farmID).Set(1)
	s.logger.WarnContext(ctx, "scheduler: farm-wide failures, not disabling more workers",
		slog.String("farm_id", farmID), slog.String("reason", reason))
}

// claimAlertWrite reports whether farmID's failure alert may be written at
// now, and if so records now as its last write. A farm with no write recorded
// (its first raise, or one after the alert cleared) may always be written.
func (s *Scheduler) claimAlertWrite(farmID string, now time.Time) bool {
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	if last, ok := s.alertWritten[farmID]; ok && now.Sub(last) < s.farmAlertRefresh {
		return false
	}
	s.alertWritten[farmID] = now
	return true
}

// releaseAlertWrite forgets farmID's last alert write: one that failed, or an
// alert that cleared, so the next raise is written.
func (s *Scheduler) releaseAlertWrite(farmID string) {
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	delete(s.alertWritten, farmID)
}

// workerLabel is how a worker is named in a reason: its name, else its ID.
func workerLabel(w store.Worker) string {
	if w.Name != "" {
		return w.Name
	}
	return w.ID
}

// quarantineEligible counts the workers a farm-wide cap is a share of: the
// online workers that can run job's farm's work (its own and those with no
// farm) in the job's queue, enabled or disabled by quarantine, current among
// them. A quarantined worker stays in the count, so the cap does not shrink as
// it is used; only a worker an operator disabled is left out.
func (s *Scheduler) quarantineEligible(ctx context.Context, job store.Job, current store.Worker) (int, error) {
	n, err := s.store.CountQuarantineEligibleWorkers(ctx, job.FarmID, job.QueueID)
	if err != nil {
		return 0, err
	}
	if !current.InFarm(job.FarmID) {
		n++ // a worker of another farm that ran the job anyway
	}
	return n, nil
}

// AutoDisableReason is the reason stored with a worker quarantined after
// failing tasks of jobs distinct jobs within window. It names no job and
// carries no failure message: every caller who may read workers sees it,
// including one scoped to their own jobs. The jobs are listed, filtered to
// what the caller may read, as the worker's excluded jobs.
func AutoDisableReason(jobs int, window time.Duration) string {
	return fmt.Sprintf("failed tasks of %d jobs in %s", jobs, CompactDuration(window))
}

// CompactDuration formats d without the trailing zero units
// [time.Duration.String] keeps: 30m, 1h30m, 2h.
func CompactDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// sweepFarmFailureAlerts clears each farm's failure alert once no worker has
// tripped quarantine for a whole window (each trip refreshes the alert's
// time), and sets the alert gauge to match: 1 for an alert that stays, 0 for
// one that cleared. Run on every sweep tick, it also restores the gauge after
// a restart.
func (s *Scheduler) sweepFarmFailureAlerts(ctx context.Context) {
	farms, err := s.store.ListFarms(ctx)
	if err != nil {
		s.warnUnlessStopped(ctx, err, "scheduler: list farms for failure alerts failed")
		return
	}
	quietSince := s.now().UTC().Add(-s.cfg.QuarantineWindow)
	for _, f := range farms {
		if f.FailureAlertAt == nil || (s.cfg.FarmID != "" && f.ID != s.cfg.FarmID) {
			continue
		}
		if !f.FailureAlertAt.Before(quietSince) {
			// Raised inside the window: nothing to clear. A raise since
			// this read only moves the time later, so it is still inside.
			s.metrics.FarmFailureAlert.WithLabelValues(f.ID).Set(1)
			continue
		}
		cleared, err := s.store.ClearFarmFailureAlert(ctx, f.ID, quietSince)
		if err != nil {
			s.warnUnlessStopped(ctx, err, "scheduler: clear farm failure alert failed", slog.String("farm_id", f.ID))
			continue
		}
		if cleared {
			s.releaseAlertWrite(f.ID)
			s.metrics.FarmFailureAlert.WithLabelValues(f.ID).Set(0)
			s.logger.InfoContext(ctx, "scheduler: farm failure alert cleared", slog.String("farm_id", f.ID))
			continue
		}
		s.metrics.FarmFailureAlert.WithLabelValues(f.ID).Set(1)
	}
}
