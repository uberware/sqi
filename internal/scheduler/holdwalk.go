// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// holdwalk.go is the lease walk's use of worker holds (workerholds.go). A row
// passed over only for lack of room starts a clock, and once overdue may have the
// walk's worker held for it. From then on that worker's walks subtract what the
// row's task needs from what is free where they meet the row, so work ahead of
// it still leases and work behind it gets only what the task does not need.
//
// A walk reads the store for holds only to check one overdue row, and the row
// its worker is held for. Passing over any other row costs no store read.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// holdTaskCheck is how many of a row's ready tasks are tried, before the worker
// is held for the row, to find one the worker has every storage root for.
const holdTaskCheck = 16

// holdState is a lease walk's view of worker holds.
type holdState struct {
	// now is when the walk began, the time of everything it records about holds.
	now time.Time
	// current is the hold the worker is under, nil for none. Another walk or
	// the sweep can end it meanwhile ([leaseWalk.stillHeld]).
	current *workerHold
	// past is set once the held task's need has been subtracted from what is
	// free. Later rows may be short only because of it, so they start no clock
	// and take no hold.
	past bool
	// idle is set once the walk has reached the held row and found none of its
	// tasks left to lease. The hold stays for the next walk to judge, with
	// nothing subtracted, so later rows start clocks but take no hold.
	idle bool
	// checked is set once the walk has read the store to check a row for a
	// new hold, which it does for one row at most.
	checked bool
}

// newHoldState starts a walk's view of the holds for workerID.
func (s *Scheduler) newHoldState(workerID string) holdState {
	var st holdState
	if s.holds.on() {
		st.now = s.now()
		if h, ok := s.holds.held(workerID); ok {
			st.current = &h
		}
	}
	return st
}

// rowKeyOf is row's key in the hold state.
func rowKeyOf(row store.ReadyStep) rowKey {
	return rowKey{stepID: row.Step.ID, cores: row.RequiredCores}
}

// holdsFor reports whether the walk takes its worker to be held for row.
func (w *leaseWalk) holdsFor(row store.ReadyStep) bool {
	return w.hold.current != nil && w.hold.current.row == rowKeyOf(row)
}

// stillHeld reports whether the worker is still under the walk's current hold,
// dropping it from the walk's view when it is not.
func (w *leaseWalk) stillHeld() bool {
	h, ok := w.s.holds.held(w.worker.ID)
	if !ok || h.row != w.hold.current.row {
		w.hold.current = nil
		return false
	}
	return true
}

// endCurrentHold ends the worker's hold with outcome. The walk goes on, with
// nothing subtracted for the row, so it wakes no one.
func (w *leaseWalk) endCurrentHold(ctx context.Context, outcome string) {
	w.s.endHold(ctx, w.worker.ID, w.hold.current.row, outcome, false)
	w.hold.current = nil
}

// endBlockedHold ends the worker's hold for row because something other than room
// stops the row, and remembers that as a failed check: on every worker, unless
// the reason is specific to this one. If it were not remembered, a limit that
// keeps opening and filling up would have a worker held for the row again each
// time it opens.
func (w *leaseWalk) endBlockedHold(ctx context.Context, row store.ReadyStep) {
	w.endCurrentHold(ctx, holdBlocked)
	failedOn := w.worker.ID
	if key, ok := w.refusalOf(row); ok && !w.refusedHere[key] {
		failedOn = ""
	}
	w.s.holds.checkFailed(rowKeyOf(row), failedOn, w.hold.now)
}

// reachRow ends the worker's hold when row shows it cannot go on: the walk has
// passed the held row's place without meeting it, or row is the held row and its
// job is probing the worker, which then takes one task of it at most. The walk
// has a current hold.
func (w *leaseWalk) reachRow(ctx context.Context, row store.ReadyStep) {
	if w.hold.past || w.hold.idle {
		return
	}
	switch {
	case w.holdsFor(row):
		if w.stillHeld() && w.probing[row.Step.JobID] {
			w.endBlockedHold(ctx, row)
		}
	case pastPlace(row, *w.hold.current):
		w.endCurrentHold(ctx, holdGone)
	}
}

// pastPlace reports whether row comes after the place h's row was last met. A
// step's rows are listed by ascending cores.
func pastPlace(row store.ReadyStep, h workerHold) bool {
	c := row.Cursor().Compare(h.place)
	return c > 0 || c == 0 && row.RequiredCores > h.row.cores
}

// passedAllRows ends the worker's hold when the walk ran out of rows without
// meeting the held one.
func (w *leaseWalk) passedAllRows(ctx context.Context) {
	if w.hold.current != nil && !w.hold.past && !w.hold.idle {
		w.endCurrentHold(ctx, holdGone)
	}
}

// heldRowRefused ends the worker's hold when row is the held row and something
// other than room stops it. For a held row that is only short of room,
// [leaseWalk.passOver] has already set past or dropped the hold.
func (w *leaseWalk) heldRowRefused(ctx context.Context, row store.ReadyStep) {
	if w.holdsFor(row) && !w.hold.past {
		w.endBlockedHold(ctx, row)
	}
}

// leasedFrom ends the worker's hold when row, a task of which was just leased
// to it, is the held row.
func (w *leaseWalk) leasedFrom(ctx context.Context, row store.ReadyStep) {
	if w.holdsFor(row) {
		w.endCurrentHold(ctx, holdLeased)
	}
}

// heldRowDrained settles the worker's hold when row is the held row and was
// drained without leasing any of its tasks. The hold ends when the worker has no
// storage root for them or a refusal covers the row. When assignments were built
// but every lease was lost, it keeps the room for the next walk. When there was
// no task to build, as when other walks had leased them all, nothing waits for
// the room, so later rows may use it and the row does not count as met.
func (w *leaseWalk) heldRowDrained(ctx context.Context, row store.ReadyStep) {
	if !w.holdsFor(row) {
		return
	}
	switch {
	case w.drain.anyNoRoot && !w.drain.anyBuilt:
		w.endCurrentHold(ctx, holdUnbuildable)
	case w.covered(row):
		w.endBlockedHold(ctx, row)
	case !w.drain.anyBuilt:
		w.hold.idle = true
	default:
		w.keepHold(row)
	}
}

// keepHold notes that the worker's walk met the held row, and subtracts what its
// task needs from what is free, unless the hold has ended meanwhile.
func (w *leaseWalk) keepHold(row store.ReadyStep) {
	need := row.TaskCost(w.worker.CPUCount)
	if !w.s.holds.meet(w.worker.ID, rowKeyOf(row), row.Cursor(), need, w.hold.now) {
		w.hold.current = nil
		return
	}
	w.setAside(need)
}

// setAside subtracts need, what the held task takes, from what is free. A part
// the task is short of goes below zero, and later rows needing none of it still
// lease. What the walk skips because of it may still be another worker's
// ([leaseWalk.skipFor]).
func (w *leaseWalk) setAside(need store.Resources) {
	w.free = w.free.Sub(need)
	w.hold.past = true
	w.skipFor()
}

// passOver handles a row that does not fit what is free: it keeps or ends the
// worker's hold for the row, or starts the row's clock and, once overdue, may
// have the worker held for it. A row the worker could not run even with nothing
// else running starts no clock, and a hold for it ends. gates is
// [leaseWalk.judgeRow]'s.
func (w *leaseWalk) passOver(ctx context.Context, row store.ReadyStep, gates compatGates) error {
	if !w.s.holds.on() || w.hold.past {
		return nil
	}
	need := row.TaskCost(w.worker.CPUCount)
	if w.worker.Resources().Fits(need) == 0 {
		if w.holdsFor(row) {
			w.endCurrentHold(ctx, holdWorker)
		}
		return nil
	}
	if !w.onlyRoomMissing(row, gates) {
		return nil // heldRowRefused ends a hold for it, as when a check below fails
	}
	if !w.holdsFor(row) {
		return w.tryHold(ctx, row, need, gates)
	}
	if ok, err := w.compatible(ctx, row, gates); err != nil || !ok {
		return err
	}
	if _, ok, err := w.rowOpen(ctx, row); err != nil || !ok {
		return err
	}
	w.keepHold(row)
	return nil
}

// onlyRoomMissing reports whether the worker matches row in every way that can
// be told without a store read. The cross-binary gates are among them only when
// the row records its job's extensions.
func (w *leaseWalk) onlyRoomMissing(row store.ReadyStep, gates compatGates) bool {
	if _, ok := stepMatchesWorker(w.worker, row.FarmID, row.QueueID, row.Step); !ok {
		return false
	}
	return !row.ExtensionsRecorded || gates(recordedJob(row))
}

// tryHold starts row's clock and, when the row is overdue, has the worker held
// for it if nothing but room keeps it waiting. A failed check is remembered, so
// the next walks go on to the overdue rows behind it. A worker that is offline,
// which the lease path still serves, or that may not take new work is not held:
// the sweep would end the hold.
func (w *leaseWalk) tryHold(ctx context.Context, row store.ReadyStep, need store.Resources, gates compatGates) error {
	holds, now, k := w.s.holds, w.hold.now, rowKeyOf(row)
	if !holds.passedOver(k, now) || w.hold.current != nil || w.hold.checked || w.probing[row.Step.JobID] {
		return nil
	}
	if w.worker.Status != store.WorkerStatusOnline || !w.worker.MayTakeNewWork() {
		return nil
	}
	c := workerHold{
		row: k, workerID: w.worker.ID, jobID: row.Step.JobID, queueID: row.QueueID, farmID: row.FarmID,
		place: row.Cursor(), need: need,
	}
	if !holds.mayTake(c, now) {
		return nil
	}
	w.hold.checked = true
	ok, failedOn, err := w.checkHold(ctx, row, gates)
	if err != nil {
		return err
	}
	if !ok {
		holds.checkFailed(k, failedOn, now)
		return nil
	}
	displaced, ok := holds.take(c, now)
	if !ok {
		return nil // another walk took the row or the farm's last place meanwhile
	}
	w.s.holdTaken(ctx, c)
	if displaced != nil {
		w.s.holdEnded(ctx, *displaced, holdTakenOver, true)
	}
	taken := c // a copy, so that only a row that is taken allocates one
	w.hold.current = &taken
	w.setAside(need)
	return nil
}

// checkHold reads the store to tell whether the worker should be held for row:
// one of its tasks would start there given room, and the worker runs none of
// them. When it should not, failedOn is the worker's ID, or "" when the reason
// applies to every worker.
func (w *leaseWalk) checkHold(
	ctx context.Context, row store.ReadyStep, gates compatGates,
) (ok bool, failedOn string, err error) {
	if ok, err := w.compatible(ctx, row, gates); err != nil || !ok {
		return false, w.worker.ID, err
	}
	rec, ok, err := w.rowOpen(ctx, row)
	if err != nil || !ok {
		return false, "", err
	}
	if ok, err := w.anyTaskHasRoots(ctx, row, rec.job); err != nil || !ok {
		return false, w.worker.ID, err
	}
	running, err := w.runsTaskOf(ctx, row)
	return err == nil && !running, w.worker.ID, err
}

// rowOpen reports whether row's job and queue are leasable and its queue, farm
// and usage pools have room, recording the refusal of one that stops it.
func (w *leaseWalk) rowOpen(ctx context.Context, row store.ReadyStep) (rowRecords, bool, error) {
	rec, ok, err := w.drainRecords(ctx, row)
	if err != nil || !ok {
		return rec, false, err
	}
	ok, err = w.limitsAllow(ctx, row)
	return rec, ok, err
}

// anyTaskHasRoots reports whether one of row's first ready tasks has a root on
// the worker for every storage location it names.
func (w *leaseWalk) anyTaskHasRoots(ctx context.Context, row store.ReadyStep, job store.Job) (bool, error) {
	tasks, err := w.s.store.ListReadyTasksInStep(
		ctx, row.Step.ID, row.RequiredCores, w.worker.ID, w.now, store.TaskCursor{}, holdTaskCheck,
	)
	if err != nil {
		return false, fmt.Errorf("lease: list ready tasks of step %s: %w", row.Step.ID, err)
	}
	for _, task := range tasks {
		roots := newRootChecker(task, job, row.Step, w.locs, w.s.cfg.ExprLimits)
		if roots.check {
			// The checker reports only a missing root, so a failed read is
			// caught here. The locations are read once per walk.
			if _, err := w.locs.get(ctx); err != nil {
				return false, fmt.Errorf("lease: list storage locations: %w", err)
			}
		}
		if roots.block(ctx, w.worker) == "" {
			return true, nil
		}
	}
	return false, nil
}

// runsTaskOf reports whether the worker is assigned or running a task of row. Such
// a worker needs no hold: when that task ends, it frees the room the row's next
// one needs.
func (w *leaseWalk) runsTaskOf(ctx context.Context, row store.ReadyStep) (bool, error) {
	page, err := w.s.store.ListTasks(ctx, store.ListTasksOptions{
		WorkerID:   w.worker.ID,
		Statuses:   []store.TaskStatus{store.TaskStatusAssigned, store.TaskStatusRunning},
		SortBy:     store.TaskSortByCreatedAt,
		SortDir:    store.SortAsc,
		Pagination: store.Pagination{Limit: store.MaxLimit},
	})
	if err != nil {
		return false, fmt.Errorf("lease: list tasks of worker %s: %w", w.worker.ID, err)
	}
	for _, task := range page.Items {
		if (rowKey{stepID: task.StepID, cores: requiredCores(task)}) == rowKeyOf(row) {
			return true, nil
		}
	}
	return false, nil
}

// holdTaken logs h, a hold just taken.
func (s *Scheduler) holdTaken(ctx context.Context, h workerHold) {
	s.logger.InfoContext(ctx, "scheduler: worker held for a task waiting for room",
		slog.String("worker_id", h.workerID), slog.String("job_id", h.jobID), slog.String("step_id", h.row.stepID),
		slog.Any("need", h.need))
}
