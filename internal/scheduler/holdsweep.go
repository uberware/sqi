// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// holdsweep.go is the heartbeat sweep's part in worker holds (workerholds.go),
// and how a hold ends, whoever ends it. The sweep sets each farm's cap, ends
// the holds no walk of their worker will, and drops the clocks of rows with
// nothing left to lease.

import (
	"context"
	"log/slog"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const (
	// holdUnmetLimit is how long a held worker may go without its walk meeting
	// the row before the hold ends.
	holdUnmetLimit = 5 * time.Minute

	// holdLookups is how many rows' clocks one sweep looks up at most.
	holdLookups = 100

	// workersPerHold is how many workers a farm has for each one that may be
	// held at once. Any farm may have one held ([holdCaps]).
	workersPerHold = 10
)

// How a hold ends, the outcome label of
// [metrics.Metrics.SchedulerWorkerHoldsEnded].
const (
	holdLeased      = "leased"      // a task of the row was leased to the worker
	holdBlocked     = "blocked"     // something other than room stops the row
	holdUnbuildable = "unbuildable" // the row fits, but the worker has no storage root for its tasks
	holdGone        = "gone"        // the walk passed the row's place without meeting it
	holdTakenOver   = "taken_over"  // another worker, or another row, took its place
	holdWorker      = "worker"      // the worker is offline, may not take new work, or has too little in total
	holdExpired     = "expired"     // the worker's walk has not met the row for holdUnmetLimit
)

// sweepWorkerHolds sets the farms' caps from the workers online, ends the holds
// of workers that are offline, may not take new work or have not met their row
// for [holdUnmetLimit], waking a parked lease request for each, and looks up the
// rows no walk has passed over for a while. It reads nothing when holds are off.
func (s *Scheduler) sweepWorkerHolds(ctx context.Context) {
	if !s.holds.on() {
		return
	}
	// Listed before the workers are read, so a worker that comes online after
	// the read and is held at once is not taken for one that is gone.
	held := s.holds.list()
	workers, err := s.onlineWorkers(ctx)
	if err != nil {
		s.warnUnlessStopped(ctx, err, "scheduler: worker hold sweep: list workers failed")
		return
	}
	able := make(map[string]bool, len(workers))
	perFarm := map[string]int{}
	for _, w := range workers {
		if w.MayTakeNewWork() {
			able[w.ID] = true
			perFarm[w.FarmID]++
		}
	}
	s.holds.setCaps(holdCaps(perFarm))

	now := s.now()
	for _, h := range held {
		if !able[h.workerID] {
			s.endHold(ctx, h.workerID, h.row, holdWorker, true)
			continue
		}
		// Read again: a walk may have met the row since the holds were listed.
		if x, ok := s.holds.held(h.workerID); ok && now.Sub(x.met) >= holdUnmetLimit {
			s.endHold(ctx, x.workerID, x.row, holdExpired, true)
		}
	}
	s.dropIdleHoldClocks(ctx, now)
}

// holdCaps is the most holds each farm may have ([workerHolds.setCaps]), given
// how many workers that may take new work are in each farm, and in none (""). A
// worker in no farm takes any farm's work, so it counts for each.
func holdCaps(perFarm map[string]int) map[string]int {
	unaffiliated := perFarm[""]
	caps := map[string]int{"": max(1, unaffiliated/workersPerHold)}
	for farmID, n := range perFarm {
		if farmID != "" {
			caps[farmID] = max(1, (n+unaffiliated)/workersPerHold)
		}
	}
	return caps
}

// dropIdleHoldClocks looks up rows no walk has passed over for a while and drops
// the clock of each with no leasable ready task. Full workers walk nothing, so
// time alone does not show that a row stopped waiting. A failed read ends the
// look-ups, and the rows left keep their clocks until they are looked up again.
func (s *Scheduler) dropIdleHoldClocks(ctx context.Context, now time.Time) {
	for _, k := range s.holds.unseen(now, holdLookups) {
		if s.deposed() {
			return
		}
		// No worker is named, so a task avoiding one still counts: another
		// worker may lease it.
		tasks, err := s.store.ListReadyTasksInStep(ctx, k.stepID, k.cores, "", now.UTC(), store.TaskCursor{}, 1)
		if err != nil {
			s.warnUnlessStopped(ctx, err, "scheduler: worker hold sweep: list ready tasks failed",
				slog.String("step_id", k.stepID))
			return
		}
		if len(tasks) == 0 {
			s.holds.drop(k)
		}
	}
}

// endHold ends workerID's hold for k with outcome, and does nothing when the
// worker is not held for k, so a hold two callers end counts once. With wake, a
// lease request parked on the hold's queue walks again at once, the worker's own
// first ([Scheduler.handOffQueue]); a lease walk that ends its own worker's hold
// carries on instead.
func (s *Scheduler) endHold(ctx context.Context, workerID string, k rowKey, outcome string, wake bool) {
	if h, ok := s.holds.end(workerID, k); ok {
		s.holdEnded(ctx, h, outcome, wake)
	}
}

// holdEnded logs and counts h, a hold already out of the state, as ended with
// outcome. wake is as for [Scheduler.endHold].
func (s *Scheduler) holdEnded(ctx context.Context, h workerHold, outcome string, wake bool) {
	s.logger.InfoContext(ctx, "scheduler: hold ended",
		slog.String("worker_id", h.workerID), slog.String("job_id", h.jobID), slog.String("step_id", h.row.stepID),
		slog.Any("need", h.need), slog.Duration("held_for", s.now().Sub(h.since)), slog.String("outcome", outcome))
	s.metrics.SchedulerWorkerHoldsEnded.WithLabelValues(outcome).Inc()
	if wake {
		s.handOffQueue(h.queueID, h.farmID, h.workerID, handoffSweep)
	}
}
