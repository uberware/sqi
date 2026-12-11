// SPDX-License-Identifier: AGPL-3.0-or-later

package chaos

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/uberware/sqi/internal/loadtest/marker"
	"github.com/uberware/sqi/internal/loadtest/report"
	"github.com/uberware/sqi/internal/loadtest/scenario"
	"github.com/uberware/sqi/internal/loadtest/simworker"
	"github.com/uberware/sqi/internal/loadtest/verify"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/backend"
	"github.com/uberware/sqi/internal/store/sqlite"
)

// StoreInput is what the store checks read and compare.
type StoreInput struct {
	// Options open the stopped server's store. StoreChecks never migrates it
	// and never takes the single-server lock, whatever they say.
	Options backend.Options
	// FarmID is the run's farm; the status checks read only its jobs.
	FarmID string
	// Ledger is what the simulated workers did. Nil is an empty ledger.
	Ledger *simworker.Ledger
	// Markers are the real tasks' executions; only the main ones count. Nil
	// when the run had no real task.
	Markers []marker.Exec
	// SkippedMarkers is how many exec files the markers' read could not parse,
	// so a real task's execution count may be low. It is a note on
	// executions-recorded, never a failure.
	SkippedMarkers int
	// Faults are the faults the run fired, to which the rework is attributed.
	Faults []report.FaultRecord
	// MaxReclaims, when set, adds the reclaims check: the server took back no
	// more than this many attempts.
	MaxReclaims *int
	// MaxFailedAttempts, when set, adds the failed-attempts check: no more
	// than this many attempts ended failed for a reason other than a reclaim.
	MaxFailedAttempts *int
	// MaxAutoDisabled, when set, adds the auto-disabled check: no more than
	// this many workers that can run the farm's work (its own and those of no
	// farm) are disabled by the server.
	MaxAutoDisabled *int
	// FailureAlert adds the failure-alert check: the farm's failure alert is
	// raised.
	FailureAlert bool
	// Revoked are the real workers whose credentials a revoke fault removed;
	// when set, the revoked check runs.
	Revoked []RevokedWorker
	// SkewedGroups maps each worker group with a clock skew to the IDs of its
	// simulated workers; when set, the skew-warning check reads ServerLog.
	SkewedGroups map[string][]string
	// ServerLog is the path of the server's log.
	ServerLog string
	// RealIDs are the real workers' IDs, for disk-full.
	RealIDs []string
	// DiskFaults are the workers-volume disk_full faults that fired; when set,
	// the disk-full check runs. DiskErr is why RealIDs or a window could not be
	// built, which leaves the check unmeasured.
	DiskFaults []DiskWindow
	DiskErr    error
}

// StoreReport is what StoreChecks found.
type StoreReport struct {
	// Results are [store-integrity, executions-recorded, attempt-order], then
	// revoked, skew-warning and disk-full when StoreInput asks for them, then
	// reclaims, failed-attempts, auto-disabled and failure-alert when their
	// StoreInput fields are set, as CheckNames lists them.
	Results []verify.Result
	// Rework is what the faults cost; nil when it could not be measured, and
	// ReworkErr then says why.
	Rework    *report.Rework
	ReworkErr error
	// Reclaims are the attempts the server took back; nil when they could not
	// be counted.
	Reclaims *report.Reclaims
}

// StoreChecks opens the stopped server's store, runs store-integrity,
// executions-recorded and attempt-order (and revoked, skew-warning, disk-full,
// reclaims, failed-attempts, auto-disabled and failure-alert when StoreInput
// asks for them), and measures the rework and the reclaims.
//
// store-integrity: on SQLite, PRAGMA integrity_check is "ok" and PRAGMA
// foreign_key_check finds nothing; on both backends, no active usage claim
// breaks invariant I3, and over the farm's jobs a terminal step holds only
// terminal tasks, a terminal task has no running attempt, a completed job has
// only completed steps, and a failed or canceled job no step still open.
//
// executions-recorded: every attempt a simulated worker leased is in the
// store, closed, and not succeeded when the worker reported it failed (one
// the worker reported succeeded may have been reclaimed, so it may be failed
// or canceled); and no real task ran more times than the store has attempts
// for it.
//
// attempt-order: every attempt's created_at, started_at and ended_at are in
// that order, within a second.
//
// revoked: no revoked worker's last heartbeat, and no attempt given to it, is
// more than five seconds after its credential was revoked. The worker's row
// may stay online meanwhile; only the timestamps are judged.
//
// skew-warning: the server's log warns about at least one worker of every
// group whose clock was skewed.
//
// auto-disabled: no more than the bound of the workers that can run the
// farm's work (its own and those of no farm) are disabled by the server.
//
// failure-alert: the farm's failure alert is raised.
//
// disk-full: for each workers-volume disk_full fault, the attempts that failed
// on real workers between the fault's start and ten seconds after the disk was
// freed match the fault's reason and number no more than its bound, and every
// real worker has a succeeded attempt that started after the disk was freed.
//
// A store the checks cannot open, or whose farm's jobs they cannot list,
// fails every check as unmeasured, with the error as evidence, and leaves the
// rework and the reclaims unmeasured.
//
// The rework (see [farmView.rework]) is measured from the same store, farm
// and attempt reads.
func StoreChecks(ctx context.Context, in StoreInput) StoreReport {
	opts := in.Options
	opts.AutoMigrate, opts.ServerLock = false, false
	var integrity, executions verify.Evidence
	fail := func(s string) StoreReport {
		integrity.AddUnmeasured(s)
		results := append([]verify.Result{integrity.Result(verify.NameStoreIntegrity)}, verify.Unmeasured(s, CheckNames(in)[1:]...)...)
		return StoreReport{Results: results, ReworkErr: errors.New(s)}
	}
	if sqliteDriver(opts.Driver) {
		if _, err := os.Stat(opts.SQLitePath); err != nil {
			// sqlite.Open would create a database where there is none.
			return fail(fmt.Sprintf("no SQLite database at %s: %v", opts.SQLitePath, err))
		}
		integrity.AddAll(sqliteIntegrity(ctx, opts.SQLitePath))
	}
	st, err := backend.Open(ctx, opts)
	if err != nil {
		return fail("open the store: " + err.Error())
	}
	defer st.Close()
	integrity.AddAll(claimViolations(ctx, st))
	farm, err := readFarm(ctx, st, in.FarmID)
	if err != nil {
		return fail(err.Error())
	}
	integrity.AddAll(farm.statusViolations(ctx))
	leased := readLeased(ctx, st, in.Ledger)
	executions.AddAll(leasedViolations(leased))
	executions.AddAll(farm.realExecutions(ctx, in.Markers))
	if in.SkippedMarkers > 0 {
		executions.Note(fmt.Sprintf("%d marker files unreadable, so a real task's execution count may be low", in.SkippedMarkers))
	}
	out := StoreReport{Results: []verify.Result{integrity.Result(verify.NameStoreIntegrity), executions.Result(verify.NameExecutionsRecorded)}}
	out.Results = append(out.Results, farm.attemptChecks(ctx, in)...)
	if rw, err := farm.rework(ctx, leased, in.Markers, in.Faults); err != nil {
		out.ReworkErr = err
	} else {
		out.Rework = &rw
	}
	failed, failedErr := farm.failedAttempts(ctx)
	if failedErr == nil {
		out.Reclaims = &failed.reclaims
	}
	if in.MaxReclaims != nil { // as CheckNames lists reclaims
		out.Results = append(out.Results, reclaimsResult(out.Reclaims, failedErr, *in.MaxReclaims))
	}
	if in.MaxFailedAttempts != nil { // as CheckNames lists failed-attempts
		out.Results = append(out.Results, failedAttemptsResult(failed, failedErr, *in.MaxFailedAttempts))
	}
	if in.MaxAutoDisabled != nil { // as CheckNames lists auto-disabled
		out.Results = append(out.Results, autoDisabledResult(ctx, st, in.FarmID, *in.MaxAutoDisabled))
	}
	if in.FailureAlert { // as CheckNames lists failure-alert
		out.Results = append(out.Results, failureAlertResult(ctx, st, in.FarmID))
	}
	return out
}

// CheckNames lists the checks StoreChecks runs on in, in order.
func CheckNames(in StoreInput) []string {
	names := []string{verify.NameStoreIntegrity, verify.NameExecutionsRecorded, verify.NameAttemptOrder}
	if len(in.Revoked) > 0 {
		names = append(names, verify.NameRevoked)
	}
	if len(in.SkewedGroups) > 0 {
		names = append(names, verify.NameSkewWarning)
	}
	if len(in.DiskFaults) > 0 || in.DiskErr != nil {
		names = append(names, verify.NameDiskFull)
	}
	if in.MaxReclaims != nil {
		names = append(names, verify.NameReclaims)
	}
	if in.MaxFailedAttempts != nil {
		names = append(names, verify.NameFailedAttempts)
	}
	if in.MaxAutoDisabled != nil {
		names = append(names, verify.NameAutoDisabled)
	}
	if in.FailureAlert {
		names = append(names, verify.NameFailureAlert)
	}
	return names
}

func sqliteDriver(driver string) bool { return driver == "" || driver == backend.DriverSQLite }

// sqliteIntegrity runs SQLite's own checks on the database at path, opened
// read-only, through the "sqlite" driver package sqlite registers. It opens
// the read-only URI sqlite.FileURI builds, which escapes a path the driver
// would misread; sqlite.DSN has no read-only form.
func sqliteIntegrity(ctx context.Context, path string) []string {
	dsn, err := sqlite.FileURI(path, true)
	if err != nil {
		return []string{fmt.Sprintf("integrity_check: open %s: %v", path, err)}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return []string{fmt.Sprintf("integrity_check: open %s: %v", path, err)}
	}
	defer db.Close()
	var out []string
	rows, err := pragmaRows(ctx, db, "PRAGMA integrity_check")
	switch {
	case err != nil:
		out = append(out, "integrity_check: "+err.Error())
	case !slices.Equal(rows, []string{"ok"}):
		for _, r := range rows {
			out = append(out, "integrity_check: "+r)
		}
	}
	rows, err = pragmaRows(ctx, db, "PRAGMA foreign_key_check")
	if err != nil {
		return append(out, "foreign_key_check: "+err.Error())
	}
	for _, r := range rows {
		out = append(out, "foreign_key_check: "+r)
	}
	return out
}

// pragmaRows runs a pragma and returns each row's columns joined with " ".
func pragmaRows(ctx context.Context, db *sql.DB, pragma string) ([]string, error) {
	rows, err := db.QueryContext(ctx, pragma)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return out, err
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = v.String
		}
		out = append(out, strings.Join(parts, " "))
	}
	return out, rows.Err()
}

// claimChecker is the I3 diagnostic both concrete stores carry beside
// store.Store.
type claimChecker interface {
	ClaimInvariantViolations(ctx context.Context) ([]string, error)
}

func claimViolations(ctx context.Context, st store.Store) []string {
	c, ok := st.(claimChecker)
	if !ok {
		return []string{fmt.Sprintf("store %T has no usage-claim invariant check", st)}
	}
	ids, err := c.ClaimInvariantViolations(ctx)
	if err != nil {
		return []string{"usage-claim invariant check: " + err.Error()}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, fmt.Sprintf("usage claim %s is active, but its attempt is not running or its task is terminal", id))
	}
	return out
}

// farmView is every job of the farm with its steps and tasks.
type farmView struct {
	st    store.Store
	jobs  []store.Job
	steps map[string][]store.Step // by job ID
	tasks map[string][]store.Task // by job ID
	// attempts caches ListTaskAttempts by task ID.
	attempts map[string][]store.TaskAttempt
}

func readFarm(ctx context.Context, st store.Store, farmID string) (*farmView, error) {
	f := &farmView{st: st, steps: map[string][]store.Step{}, tasks: map[string][]store.Task{}, attempts: map[string][]store.TaskAttempt{}}
	jobs, err := allPages(func(p store.Pagination) (store.Page[store.Job], error) {
		return st.ListJobs(ctx, store.ListJobsOptions{FarmID: farmID, Pagination: p})
	})
	if err != nil {
		return nil, fmt.Errorf("list the jobs of farm %s: %w", farmID, err)
	}
	f.jobs = jobs
	for _, j := range jobs {
		if f.steps[j.ID], err = st.ListSteps(ctx, j.ID); err != nil {
			return nil, fmt.Errorf("list the steps of job %s: %w", j.ID, err)
		}
		f.tasks[j.ID], err = allPages(func(p store.Pagination) (store.Page[store.Task], error) {
			return st.ListTasks(ctx, store.ListTasksOptions{JobID: j.ID, Pagination: p})
		})
		if err != nil {
			return nil, fmt.Errorf("list the tasks of job %s: %w", j.ID, err)
		}
	}
	return f, nil
}

// allPages reads every page of a list.
func allPages[T any](list func(store.Pagination) (store.Page[T], error)) ([]T, error) {
	var out []T
	for {
		page, err := list(store.Pagination{Limit: store.MaxLimit, Offset: len(out)})
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if len(page.Items) == 0 || len(out) >= page.Total {
			return out, nil
		}
	}
}

// taskAttempts returns the task's attempts, read once.
func (f *farmView) taskAttempts(ctx context.Context, taskID string) ([]store.TaskAttempt, error) {
	if a, ok := f.attempts[taskID]; ok {
		return a, nil
	}
	a, err := f.st.ListTaskAttempts(ctx, taskID)
	if err != nil {
		return nil, err
	}
	f.attempts[taskID] = a
	return a, nil
}

// statusViolations checks that each job's, step's, task's and attempt's
// statuses agree.
func (f *farmView) statusViolations(ctx context.Context) []string {
	var out []string
	for _, j := range f.jobs {
		out = append(out, jobStepViolations(j, f.steps[j.ID])...)
		terminalSteps := map[string]store.StepStatus{}
		for _, s := range f.steps[j.ID] {
			if s.Status.IsTerminal() {
				terminalSteps[s.ID] = s.Status
			}
		}
		for _, t := range f.tasks[j.ID] {
			if ss, ok := terminalSteps[t.StepID]; ok && !t.Status.IsTerminal() {
				out = append(out, fmt.Sprintf("job %s step %s is %s but its task %s is %s", j.ID, t.StepID, ss, t.ID, t.Status))
			}
			if t.Status.IsTerminal() {
				out = append(out, f.openAttempts(ctx, j.ID, t)...)
			}
		}
	}
	return out
}

// jobStepViolations checks a terminal job's steps.
func jobStepViolations(j store.Job, steps []store.Step) []string {
	var out []string
	for _, s := range steps {
		switch j.Status {
		case store.JobStatusCompleted:
			if s.Status != store.StepStatusCompleted {
				out = append(out, fmt.Sprintf("job %s is completed but its step %s is %s", j.ID, s.ID, s.Status))
			}
		case store.JobStatusFailed, store.JobStatusCanceled:
			if !s.Status.IsTerminal() {
				out = append(out, fmt.Sprintf("job %s is %s but its step %s is %s", j.ID, j.Status, s.ID, s.Status))
			}
		}
	}
	return out
}

// openAttempts names each running attempt of terminal task t.
func (f *farmView) openAttempts(ctx context.Context, jobID string, t store.Task) []string {
	attempts, err := f.taskAttempts(ctx, t.ID)
	if err != nil {
		return []string{fmt.Sprintf("list the attempts of task %s: %v", t.ID, err)}
	}
	var out []string
	for _, a := range attempts {
		if a.Status == store.AttemptStatusRunning {
			out = append(out, fmt.Sprintf("task %s of job %s is %s but its attempt %s (worker %s) is still running",
				t.ID, jobID, t.Status, a.ID, a.WorkerID))
		}
	}
	return out
}

// leasedAttempt is one attempt a simulated worker leased, with the store's
// read of it.
type leasedAttempt struct {
	verify.LeasedAttempt

	// status is the store's; err is the read's error, store.ErrNotFound when
	// the store has no such attempt.
	status store.AttemptStatus
	err    error
}

// readLeased reads every attempt the ledger has a leased event for from the
// store, once, for executions-recorded and the rework both.
func readLeased(ctx context.Context, st store.Store, l *simworker.Ledger) []leasedAttempt {
	if l == nil {
		return nil
	}
	las := verify.LeasedAttempts(l)
	out := make([]leasedAttempt, len(las))
	for i, la := range las {
		out[i].LeasedAttempt = la
		a, err := st.GetTaskAttempt(ctx, la.ID)
		out[i].err = err
		if err == nil {
			out[i].status = a.Status
		}
	}
	return out
}

// leasedViolations checks every attempt the simulated workers leased against
// the store.
func leasedViolations(leased []leasedAttempt) []string {
	var out []string
	for _, la := range leased {
		switch {
		case errors.Is(la.err, store.ErrNotFound):
			out = append(out, fmt.Sprintf("attempt %s of task %s, leased by worker %s, is not in the store", la.ID, la.TaskID, la.WorkerID))
		case la.err != nil:
			out = append(out, fmt.Sprintf("read attempt %s of task %s: %v", la.ID, la.TaskID, la.err))
		default:
			out = append(out, attemptViolation(la.LeasedAttempt, la.status))
		}
	}
	return out
}

// attemptViolation compares the store's status of an attempt with the
// worker's outcome.
func attemptViolation(la verify.LeasedAttempt, status store.AttemptStatus) string {
	switch {
	case status == store.AttemptStatusRunning:
		return fmt.Sprintf("attempt %s of task %s is still running in the stopped server's store", la.ID, la.TaskID)
	case la.Outcome() == simworker.OutcomeSucceeded && !status.IsTerminal():
		return fmt.Sprintf("attempt %s of task %s: the worker reported succeeded, the store holds %q", la.ID, la.TaskID, status)
	case la.Outcome() == simworker.OutcomeFailed && status == store.AttemptStatusSucceeded:
		return fmt.Sprintf("attempt %s of task %s: the worker reported failed, the store recorded succeeded", la.ID, la.TaskID)
	}
	return ""
}

// realExecutions checks that no real task ran more times than the store has
// attempts for it. A task's key is its job's name, its step's name and its
// Frame (and Block) parameters, as the driver builds it.
func (f *farmView) realExecutions(ctx context.Context, markers []marker.Exec) []string {
	runs := map[string]int{}
	for _, e := range markers {
		if e.Role == marker.RoleMain {
			runs[e.Key]++
		}
	}
	if len(runs) == 0 {
		return nil
	}
	byKey := f.tasksByKey()
	var out []string
	for _, key := range slices.Sorted(maps.Keys(runs)) {
		tasks, ok := byKey[key]
		if !ok {
			out = append(out, fmt.Sprintf("real task key %q ran %d times but names no task of the farm", key, runs[key]))
			continue
		}
		n := 0
		for _, id := range tasks {
			attempts, err := f.taskAttempts(ctx, id)
			if err != nil {
				out = append(out, fmt.Sprintf("list the attempts of task %s: %v", id, err))
			}
			n += len(attempts)
		}
		if runs[key] > n {
			out = append(out, fmt.Sprintf("real task key %q (task %v) ran %d times, but the store has %d attempts for it",
				key, tasks, runs[key], n))
		}
	}
	return out
}

// tasksByKey maps each task key to its tasks: one, unless two jobs share a
// name.
func (f *farmView) tasksByKey() map[string][]string {
	out := map[string][]string{}
	for _, j := range f.jobs {
		names := map[string]string{}
		for _, s := range f.steps[j.ID] {
			names[s.ID] = s.Name
		}
		for _, t := range f.tasks[j.ID] {
			key := scenario.TaskKey(j.Name, names[t.StepID], t.Parameters["Frame"], t.Parameters["Block"])
			out[key] = append(out[key], t.ID)
		}
	}
	return out
}

// reclaimReasons are the messages the server records on an attempt it closes
// to take its task back from a worker.
var reclaimReasons = []string{
	store.FailureReasonWorkerOffline, store.FailureReasonWorkerShutdown,
	store.FailureReasonWorkerUnhealthy, store.FailureReasonWorkerRestarted,
}

// failedAttemptSplit is the farm's attempts that ended failed, split into the
// server's reclaims and the rest: the attempts that failed on a worker.
type failedAttemptSplit struct {
	reclaims      report.Reclaims
	others        int
	otherExamples []string
}

// failedAttempts reads the farm's attempts that ended failed in one pass,
// split into the server's reclaims and the rest.
func (f *farmView) failedAttempts(ctx context.Context) (failedAttemptSplit, error) {
	var out failedAttemptSplit
	for _, j := range f.jobs {
		for _, t := range f.tasks[j.ID] {
			attempts, err := f.taskAttempts(ctx, t.ID)
			if err != nil {
				return failedAttemptSplit{}, fmt.Errorf("list the attempts of task %s: %w", t.ID, err)
			}
			for _, a := range attempts {
				if a.Status != store.AttemptStatusFailed {
					continue
				}
				example := fmt.Sprintf("attempt %s of task %s (job %s) on worker %s: %s", a.ID, t.ID, j.ID, a.WorkerID, a.Message)
				if !slices.Contains(reclaimReasons, a.Message) {
					out.others++
					if len(out.otherExamples) < maxReworkExamples {
						out.otherExamples = append(out.otherExamples, example)
					}
					continue
				}
				rc := &out.reclaims
				rc.Attempts++
				if rc.ByReason == nil {
					rc.ByReason = map[string]int{}
				}
				rc.ByReason[a.Message]++
				if len(rc.Examples) < maxReworkExamples {
					rc.Examples = append(rc.Examples, example)
				}
			}
		}
	}
	return out, nil
}

// reclaimsResult judges the reclaims against the scenario's bound.
func reclaimsResult(rc *report.Reclaims, err error, bound int) verify.Result {
	var ev verify.Evidence
	switch {
	case rc == nil:
		ev.AddUnmeasured("reclaims could not be counted: " + err.Error())
	case rc.Attempts > bound:
		ev.Add(fmt.Sprintf("the server took back %d attempts from their workers, over the bound of %d", rc.Attempts, bound))
		ev.AddAll(rc.Examples)
	}
	return ev.Result(verify.NameReclaims)
}

// failedAttemptsResult judges the farm's attempts that ended failed, the
// server's reclaims aside, against the scenario's bound. err is the error
// reading them, if any.
func failedAttemptsResult(failed failedAttemptSplit, err error, bound int) verify.Result {
	var ev verify.Evidence
	switch {
	case err != nil:
		ev.AddUnmeasured(err.Error())
	case failed.others > bound:
		ev.Add(fmt.Sprintf("%d failed attempts, over the bound of %d", failed.others, bound))
		ev.AddAll(failed.otherExamples)
	}
	return ev.Result(verify.NameFailedAttempts)
}

// autoDisabledResult judges the workers the server disabled with the disable
// charged to farmID's quarantine cap against the scenario's bound, noting how
// many it found. A worker of any farm, or of none, disabled through another
// farm's job is charged to that farm and not counted.
func autoDisabledResult(ctx context.Context, st store.Store, farmID string, bound int) verify.Result {
	var ev verify.Evidence
	workers, err := allPages(func(p store.Pagination) (store.Page[store.Worker], error) {
		return st.ListWorkers(ctx, store.ListWorkersOptions{Status: store.WorkerStatusDisabled, Pagination: p})
	})
	if err != nil {
		ev.AddUnmeasured("list the disabled workers: " + err.Error())
		return ev.Result(verify.NameAutoDisabled)
	}
	var auto []string
	for _, w := range workers {
		if w.DisabledAuto && w.DisabledFarmID == farmID {
			auto = append(auto, fmt.Sprintf("worker %s: %s", w.ID, w.DisabledReason))
		}
	}
	if len(auto) > bound {
		ev.Add(fmt.Sprintf("the server disabled %d workers charged to farm %s's cap, over the bound of %d", len(auto), farmID, bound))
		ev.AddAll(auto)
		return ev.Result(verify.NameAutoDisabled)
	}
	ev.Note(fmt.Sprintf("the server disabled %d workers charged to farm %s's cap, within the bound of %d", len(auto), farmID, bound))
	for _, a := range auto {
		ev.Note(a)
	}
	return ev.Result(verify.NameAutoDisabled)
}

// failureAlertResult checks that farmID's failure alert is raised, noting its
// reason when it is.
func failureAlertResult(ctx context.Context, st store.Store, farmID string) verify.Result {
	var ev verify.Evidence
	farm, err := st.GetFarm(ctx, farmID)
	switch {
	case err != nil:
		ev.AddUnmeasured(fmt.Sprintf("read farm %s: %v", farmID, err))
	case farm.FailureAlertReason == "":
		ev.Add(fmt.Sprintf("farm %s: the failure alert is not raised", farmID))
	default:
		ev.Note(fmt.Sprintf("farm %s: failure alert raised: %s", farmID, farm.FailureAlertReason))
	}
	return ev.Result(verify.NameFailureAlert)
}
