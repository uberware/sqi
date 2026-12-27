// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// capacity.go is the capacity sweep step. Once per heartbeat-sweep tick, and
// so on the leader only, it removes the ephemeral members of every group that
// vanished (see [Scheduler.removeVanishedEphemerals]) and expires the power
// transitions that overran their boot timeout (capacityact.go), then reads
// what internal/capacity's policy needs, evaluates every enabled capacity
// group, acts on the result for the groups whose provider acts (the actuator,
// capacityact.go), and publishes it as each group's status (read by the API)
// and as the sqi_capacity_* gauges (read by external autoscalers).
//
// With no group at all it reads the group list and nothing else: no member or
// demand query, no log line and no series, so a farm that has not set up
// capacity groups is unaffected. With only disabled groups it also
// reads their members, whose vanished ephemeral machines and overrun
// transitions still need settling, but evaluates and exports nothing. External
// groups are evaluated and exported, never acted on.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/uberware/sqi/internal/capacity"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
)

// capacityState is what the capacity sweep keeps between ticks. It lives in
// memory only: after a restart or failover the new leader starts it afresh,
// which is conservative, because idle times restart and so no member is
// retired sooner than its idle timeout.
type capacityState struct {
	// sweepMu serializes sweeps and guards every field up to mu.
	sweepMu sync.Mutex
	// idleSince is, per online member holding no task, the first tick it was
	// seen so. A member seen holding a task, or offline, has no entry.
	idleSince map[string]time.Time
	// lastStepUp and lastDesired are carried between evaluations for
	// [capacity.Snapshot], by group ID.
	lastStepUp  map[string]time.Time
	lastDesired map[string]int
	// warned is, per mismatched member, the reason last logged, so each
	// mismatch is logged once.
	warned map[string]string
	// act is the actuator's state; see capacityact.go. Its own mutex guards
	// what provider calls update from their goroutines.
	act actuatorState

	// mu guards statuses, which the API reads concurrently with the sweep
	// and which a provider call updates (each status's LastAction) from its
	// own goroutine, so every access takes it. The sweep replaces statuses
	// with sweepMu held.
	mu sync.Mutex
	// statuses are the last evaluation's, in group order. Their group names
	// are the ones the gauges hold series for.
	statuses []capacity.Status
	// waitable are the groups the last sweep found acting, in group order, for
	// the unschedulable sweep ([Scheduler.capacityWaitReason]).
	waitable []waitableGroup
}

// CapacityStatus returns the last evaluation of the enabled group groupID,
// and false when there is none: before the first sweep, or when the group is
// disabled, deleted or in another farm. Safe for concurrent use.
func (s *Scheduler) CapacityStatus(groupID string) (capacity.Status, bool) {
	cs := &s.capState
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for _, st := range cs.statuses {
		if st.GroupID == groupID {
			return st, true
		}
	}
	return capacity.Status{}, false
}

// capacityStatuses returns the last evaluation of every enabled group,
// priority descending then name, or nothing before the first sweep. Safe for
// concurrent use.
func (s *Scheduler) capacityStatuses() []capacity.Status {
	cs := &s.capState
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return slices.Clone(cs.statuses)
}

// sweepCapacity is the capacity step of a sweep tick.
func (s *Scheduler) sweepCapacity(ctx context.Context) {
	s.sweepCapacityAt(ctx, time.Now().UTC())
}

// sweepCapacityAt is [Scheduler.sweepCapacity] at now. Each phase is a method
// of its own, called with sweepMu held.
func (s *Scheduler) sweepCapacityAt(ctx context.Context, now time.Time) {
	cs := &s.capState
	cs.sweepMu.Lock()
	defer cs.sweepMu.Unlock()

	all, err := s.store.ListCapacityGroups(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "scheduler: capacity sweep: list capacity groups failed", slog.Any("error", err))
		}
		return
	}
	farmGroups := s.farmCapacityGroups(all)
	s.pruneCapacitySeries(farmGroups)
	if len(farmGroups) == 0 {
		s.clearCapacity()
		return
	}
	members, err := s.listCapacityMembers(ctx, farmGroups)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "scheduler: capacity sweep: read failed; keeping the last evaluation",
				slog.Any("error", err))
		}
		return
	}
	if s.removeVanishedEphemerals(ctx, now, farmGroups, members) {
		return // fenced
	}
	// Before the evaluation, so a member whose wake overran is no longer
	// counted as pending and another can be chosen on the same tick.
	if s.expireCapacityTransitions(ctx, now, farmGroups, members) {
		return // fenced
	}
	groups := enabledCapacityGroups(farmGroups)
	if len(groups) == 0 {
		s.clearCapacity()
		return
	}
	// Held to the end of the sweep, so a provider call's result cannot
	// rewrite a launch record between this read and the sweep's writes.
	records, release := s.readLaunchRecords(ctx, groups)
	defer release()
	statuses, ok := s.evaluateCapacity(ctx, now, groups, members, records)
	if !ok {
		return
	}
	if s.actuateCapacity(ctx, now, groups, members, statuses, records) {
		return // fenced
	}
	s.publishCapacity(groups, statuses)
	s.noteWaitable(now, groups, members, statuses)
}

// farmCapacityGroups keeps the groups of the scheduler's farm (of every farm
// when it manages all), enabled or not, in the store's order: priority
// descending, then name.
func (s *Scheduler) farmCapacityGroups(all []store.CapacityGroup) []store.CapacityGroup {
	var out []store.CapacityGroup
	for _, g := range all {
		if s.cfg.FarmID == "" || g.FarmID == s.cfg.FarmID {
			out = append(out, g)
		}
	}
	return out
}

// enabledCapacityGroups keeps the enabled groups of groups, in order.
func enabledCapacityGroups(groups []store.CapacityGroup) []store.CapacityGroup {
	var out []store.CapacityGroup
	for _, g := range groups {
		if g.Enabled {
			out = append(out, g)
		}
	}
	return out
}

// listCapacityMembers reads each group's members, online and offline, by
// group ID.
func (s *Scheduler) listCapacityMembers(ctx context.Context, groups []store.CapacityGroup) (map[string][]store.Worker, error) {
	out := make(map[string][]store.Worker, len(groups))
	for _, g := range groups {
		workers, err := s.store.ListCapacityGroupMembers(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list members of capacity group %s: %w", g.Name, err)
		}
		out[g.ID] = workers
	}
	return out, nil
}

// removeVanishedEphemerals deletes every ephemeral member of groups that has
// been offline for longer than its group's BootTimeout, judged by its last
// heartbeat, revokes its credential and drops it from members. That is a cloud
// machine that went away without deregistering (terminated, or preempted with
// no notice): the 24 h retention sweep would delete its row but revoke
// nothing. It returns true when a write was fenced, and the sweep stops.
//
// A member that came back is online and is kept, as is one the operator
// disabled (the disable flag is the maintenance hold, which the retention
// sweep honors too). The store re-checks all of that, and the heartbeat
// cutoff, in the delete itself. Nothing is removed while the liveness sweeps
// are deferred ([Scheduler.livenessDeferred]): during a broker outage no
// machine can come back, so its time offline proves nothing.
//
// Time offline is measured up to the time the worker consumer has applied
// SQI_WORKER to, as the heartbeat sweep measures it, not up to now: a
// heartbeat or registration still queued would show the member came back,
// and the delete cannot be undone. Nothing is removed before that consumer's
// first marker, and a member a message waiting to be applied again names is
// kept.
func (s *Scheduler) removeVanishedEphemerals(
	ctx context.Context, now time.Time, groups []store.CapacityGroup, members map[string][]store.Worker,
) bool {
	if deferred, _ := s.livenessDeferred(now); deferred {
		return false
	}
	effW := s.ingestWorker.effective(now)
	if effW.IsZero() {
		return false
	}
	pendingWorkers := s.ingestWorker.pending(now).workers
	removed := 0
	for _, g := range groups {
		kept := make([]store.Worker, 0, len(members[g.ID]))
		for _, w := range members[g.ID] {
			if !vanishedEphemeral(w, g, effW) || pendingWorkers[w.ID] {
				kept = append(kept, w)
				continue
			}
			gone, deleted, err := s.store.DeleteVanishedEphemeralWorker(ctx, w.ID, effW.Add(-g.BootTimeout), now)
			if s.stopIfFenced(ctx, err) {
				return true
			}
			if err != nil || !deleted {
				// A failed write is retried next tick; a refused one means the
				// member came back, heartbeated, was disabled or took work
				// since it was read.
				s.warnUnlessStopped(ctx, err, "scheduler: capacity sweep: remove vanished ephemeral worker failed",
					slog.String("group", g.Name), slog.String("worker_id", w.ID))
				kept = append(kept, w)
				continue
			}
			s.logger.InfoContext(ctx, "scheduler: capacity sweep removed an ephemeral worker that vanished, and revoked its credential",
				slog.String("group", g.Name), slog.String("worker_id", w.ID),
				slog.Time("last_heartbeat_at", *w.LastHeartbeatAt), slog.Duration("boot_timeout", g.BootTimeout))
			s.announceRemovedWorker(gone)
			s.revokeRemovedWorker(ctx, w.ID)
			removed++
		}
		members[g.ID] = kept
	}
	if removed > 0 {
		s.markWorkerGaugeStale()
	}
	return false
}

// vanishedEphemeral reports whether w, a member of g, is an ephemeral member
// offline for longer than g's BootTimeout at applied, the time the worker
// consumer has applied its stream to. A member with no recorded heartbeat is
// never judged vanished.
func vanishedEphemeral(w store.Worker, g store.CapacityGroup, applied time.Time) bool {
	return w.Ephemeral && !w.Disabled && w.Status == store.WorkerStatusOffline &&
		w.LastHeartbeatAt != nil && applied.Sub(*w.LastHeartbeatAt) > g.BootTimeout
}

// clearCapacity forgets every status, series and remembered time. It touches
// no metric unless an earlier sweep exported one.
func (s *Scheduler) clearCapacity() {
	cs := &s.capState
	for _, st := range s.capacityStatuses() {
		s.deleteCapacitySeries(st.GroupName)
	}
	cs.idleSince, cs.lastStepUp, cs.lastDesired, cs.warned = nil, nil, nil, nil
	cs.mu.Lock()
	cs.statuses, cs.waitable = nil, nil
	cs.mu.Unlock()
}

// evaluateCapacity evaluates groups, whose members workers holds by group ID,
// and returns one status per group, in order. The policy's pacing is first
// seeded from records ([Scheduler.seedPacing]). A failed read returns false,
// and the last evaluation stands.
func (s *Scheduler) evaluateCapacity(
	ctx context.Context, now time.Time, groups []store.CapacityGroup, workers map[string][]store.Worker,
	records launchRecords,
) ([]capacity.Status, bool) {
	in, err := s.capacityInputs(ctx, now, groups, workers)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "scheduler: capacity sweep: read failed; keeping the last evaluation",
				slog.Any("error", err))
		}
		return nil, false
	}
	cs := &s.capState
	cs.idleSince = in.idleSince
	cs.lastStepUp = keepGroups(cs.lastStepUp, groups)
	cs.lastDesired = keepGroups(cs.lastDesired, groups)
	s.seedPacing(now, groups, records)

	statuses := capacity.Evaluate(capacity.Snapshot{
		Now:     now,
		Groups:  groups,
		Members: in.members,
		Others:  in.others,
		Demand:  in.demand,
		CanRun: func(w store.Worker, item capacity.DemandItem) bool {
			return s.couldRun(w, item.Job, item.Demand.Step, item.Demand.RequiredCores, in.pools)
		},
		LastStepUp:  cs.lastStepUp,
		LastDesired: cs.lastDesired,
	})
	s.recordMismatches(ctx, groups, in.members, statuses)
	return statuses, true
}

// keepGroups returns m, made if nil, without the entries of groups not in
// groups.
func keepGroups[V any](m map[string]V, groups []store.CapacityGroup) map[string]V {
	if m == nil {
		return map[string]V{}
	}
	maps.DeleteFunc(m, func(id string, _ V) bool {
		return !slices.ContainsFunc(groups, func(g store.CapacityGroup) bool { return g.ID == id })
	})
	return m
}

// capacityInputs is what one evaluation reads from the store.
type capacityInputs struct {
	members map[string][]capacity.Member
	others  []capacity.Member
	demand  []capacity.DemandItem
	// pools are the usage pools by lowercased name, read only when a demand
	// step needs one.
	pools map[string]store.UsagePool
	// idleSince replaces capacityState.idleSince once the reads succeed.
	idleSince map[string]time.Time
}

// workerUse is what workers cannot give to other ready work, by worker ID.
type workerUse struct {
	commitments map[string]store.WorkerCommitment // what each worker's tasks hold
	held        map[string]store.Resources        // what the task each is held for needs
}

// of is how much of w is used. A held worker refuses other work the room its
// hold needs, so that counts as well as what its tasks hold.
func (u workerUse) of(w store.Worker) store.Resources {
	return u.commitments[w.ID].Held(w.CPUCount).Add(u.held[w.ID])
}

// capacityInputs reads the other online workers, what every worker holds and
// the ready work, and builds the members of groups from workers.
func (s *Scheduler) capacityInputs(
	ctx context.Context, now time.Time, groups []store.CapacityGroup, workers map[string][]store.Worker,
) (capacityInputs, error) {
	// The holds are read before the commitments, so a task leased to its held
	// worker in between is counted twice instead of missed.
	use := workerUse{held: map[string]store.Resources{}}
	for _, h := range s.holds.list() {
		use.held[h.workerID] = h.need
	}
	var err error
	// Every farm, as the lease path's GetWorkerCommitment sums a worker's tasks.
	if use.commitments, err = s.store.ListWorkerCommitments(ctx, ""); err != nil {
		return capacityInputs{}, fmt.Errorf("list worker commitments: %w", err)
	}
	in := capacityInputs{idleSince: map[string]time.Time{}}
	in.members = s.capacityMembers(now, groups, workers, use, in.idleSince)
	if in.others, err = s.capacityOthers(ctx, in.members, use); err != nil {
		return capacityInputs{}, err
	}
	if in.demand, in.pools, err = s.capacityDemand(ctx, now); err != nil {
		return capacityInputs{}, err
	}
	return in, nil
}

// capacityMembers builds each group's members, online and offline, from
// workers (by group ID), and records in idle when each online member holding
// nothing was first seen so. A member's power state changing restarts its idle
// time: one put back to awake by a refused or overrun retirement is not
// retired again before another idle timeout. A held member's idle time is
// recorded but not given to the policy: the room it is held for counts as used
// and absorbs no demand, so one holding no task could be retired before the task
// it waits for starts.
func (s *Scheduler) capacityMembers(
	now time.Time, groups []store.CapacityGroup, workers map[string][]store.Worker,
	use workerUse, idle map[string]time.Time,
) map[string][]capacity.Member {
	out := make(map[string][]capacity.Member, len(groups))
	for _, g := range groups {
		members := make([]capacity.Member, 0, len(workers[g.ID]))
		for _, w := range workers[g.ID] {
			m := capacity.Member{Worker: w, Committed: use.of(w)}
			if _, busy := use.commitments[w.ID]; !busy && w.Status == store.WorkerStatusOnline {
				since, seen := s.capState.idleSince[w.ID]
				if !seen {
					since = now
				}
				if at := w.PowerStateAt; at != nil && at.After(since) && !at.After(now) {
					since = *at
				}
				idle[w.ID] = since
				if _, held := use.held[w.ID]; !held {
					m.IdleSince = &since
				}
			}
			members = append(members, m)
		}
		out[g.ID] = members
	}
	return out
}

// capacityOthers reads the online, enabled workers of the scheduler's farm
// that are in no enabled group. A member of a disabled group is an ordinary
// worker here: its free cores absorb demand like any other's.
func (s *Scheduler) capacityOthers(
	ctx context.Context, members map[string][]capacity.Member, use workerUse,
) ([]capacity.Member, error) {
	workers, err := s.onlineWorkers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list online workers: %w", err)
	}
	var out []capacity.Member
	for _, w := range workers {
		if _, grouped := members[w.CapacityGroupID]; grouped {
			continue
		}
		out = append(out, capacity.Member{Worker: w, Committed: use.of(w)})
	}
	return out, nil
}

// capacityDemand reads the leasable ready work per step, each row carrying
// its step, with the job row of each and, when any step needs one, the usage
// pools. Each job is read once, so the reads scale with the jobs holding
// ready work, never with their tasks. Work whose job has gone since is
// dropped.
func (s *Scheduler) capacityDemand(ctx context.Context, now time.Time) ([]capacity.DemandItem, map[string]store.UsagePool, error) {
	rows, err := s.store.ListReadyStepDemand(ctx, s.cfg.FarmID, now)
	if err != nil {
		return nil, nil, fmt.Errorf("list ready step demand: %w", err)
	}
	jobs := map[string]*store.Job{}
	var items []capacity.DemandItem
	needPools := false
	for _, r := range rows {
		jobID := r.Step.JobID
		if err := readOnce(ctx, jobs, jobID, s.store.GetJob); err != nil {
			return nil, nil, fmt.Errorf("get job %s: %w", jobID, err)
		}
		job := jobs[jobID]
		if job == nil {
			continue
		}
		items = append(items, capacity.DemandItem{Demand: r, Job: *job})
		needPools = needPools || len(stepPools(r.Step)) > 0
	}
	if !needPools {
		return items, nil, nil
	}
	all, err := s.store.ListUsagePools(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list usage pools: %w", err)
	}
	return items, poolsByName(all), nil
}

// readOnce reads the row id into cache unless it is already there, storing
// nil for a row that does not exist.
func readOnce[T any](ctx context.Context, cache map[string]*T, id string, get func(context.Context, string) (T, error)) error {
	if _, seen := cache[id]; seen {
		return nil
	}
	v, err := get(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		cache[id] = nil
	case err != nil:
		return err
	default:
		cache[id] = &v
	}
	return nil
}

// recordMismatches fills each sized group's Status.Mismatches with its online
// members whose registration falls short of the profile, and logs each
// mismatch at Warn the first time it is seen. statuses are in groups order.
func (s *Scheduler) recordMismatches(
	ctx context.Context, groups []store.CapacityGroup, members map[string][]capacity.Member, statuses []capacity.Status,
) {
	cs := &s.capState
	warned := map[string]string{}
	for i, g := range groups {
		if g.Kind != store.CapacityGroupSized {
			continue
		}
		for _, m := range members[g.ID] {
			w := m.Worker
			if w.Status != store.WorkerStatusOnline {
				continue
			}
			reason := profileMismatch(g, w)
			if reason == "" {
				continue
			}
			statuses[i].Mismatches = append(statuses[i].Mismatches, capacity.Mismatch{WorkerID: w.ID, Reason: reason})
			if cs.warned[w.ID] != reason {
				s.logger.WarnContext(ctx, "scheduler: capacity group member does not match the group's machine profile",
					slog.String("group", g.Name), slog.String("worker_id", w.ID), slog.String("reason", reason))
			}
			warned[w.ID] = reason
		}
	}
	cs.warned = warned
}

// publishCapacity stores statuses, one per group of groups, for the API and
// sets the gauges, deleting the series of groups that are gone or renamed.
// The power-state and degraded gauges are set only for groups whose provider
// acts.
func (s *Scheduler) publishCapacity(groups []store.CapacityGroup, statuses []capacity.Status) {
	cs := &s.capState
	current := make(map[string]struct{}, len(statuses))
	for i, st := range statuses {
		s.metrics.CapacityDemandCores.WithLabelValues(st.GroupName).Set(float64(st.DemandCores))
		s.metrics.CapacityDesiredMachines.WithLabelValues(st.GroupName).Set(float64(st.DesiredMachines))
		s.metrics.CapacityMembers.WithLabelValues(st.GroupName, "online").Set(float64(st.OnlineMembers))
		s.metrics.CapacityMembers.WithLabelValues(st.GroupName, "offline").Set(float64(st.OfflineMembers))
		if groups[i].Provider == store.CapacityProviderExternal {
			// A group switched to external keeps no power series.
			s.deletePowerGauges(st.GroupName)
		} else {
			s.publishPowerGauges(st)
		}
		current[st.GroupName] = struct{}{}
	}
	for _, old := range s.capacityStatuses() {
		if _, ok := current[old.GroupName]; !ok {
			s.deleteCapacitySeries(old.GroupName)
		}
	}

	cs.mu.Lock()
	for i := range statuses {
		statuses[i].LastAction = cs.act.lastActionOf(statuses[i].GroupID)
	}
	cs.statuses = statuses
	cs.mu.Unlock()
}

// waitableGroup is an enabled group whose provider acts, as the last capacity
// sweep left it: what a task that no online worker can run may be waiting for.
type waitableGroup struct {
	name string
	// verb is what the group does to bring a machine: "wake" a member it
	// already has (a named group), or "launch" one from its profile (sized).
	verb string
	// machines are what it could bring: a named group's members asked to
	// start that have not registered and those the policy could pick to
	// wake, or one machine of a sized group's profile
	// (store.CapacityGroup.ProfileWorker).
	machines []store.Worker
}

// noteWaitable records, for [Scheduler.capacityWaitReason], the groups that
// will bring capacity: each whose provider acts, with the machines it is
// waking or could wake (named), or its profile (sized). A sized group that is
// degraded and backing off is left out, as is a named group with no member to
// wake. members is as the sweep read it, before it moved candidates to waking,
// so a machine woken this tick is among the wakeable ones. groups and statuses
// are in the same order.
func (s *Scheduler) noteWaitable(
	now time.Time, groups []store.CapacityGroup, members map[string][]store.Worker, statuses []capacity.Status,
) {
	var out []waitableGroup
	for i, g := range groups {
		if !s.providerActs(g) {
			continue
		}
		w := waitableGroup{name: g.Name, verb: "wake"}
		if g.Kind == store.CapacityGroupSized {
			if d := statuses[i].Degraded; d != nil && now.Before(d.BackoffUntil) {
				continue
			}
			w.verb, w.machines = "launch", []store.Worker{g.ProfileWorker()}
		} else {
			for _, m := range members[g.ID] {
				if capacity.Pending(m) || capacity.Wakeable(m, g.BootTimeout, now) {
					w.machines = append(w.machines, m)
				}
			}
			if len(w.machines) == 0 {
				continue
			}
		}
		out = append(out, w)
	}
	cs := &s.capState
	cs.mu.Lock()
	cs.waitable = out
	cs.mu.Unlock()
}

// providerActs reports whether g's provider acts: wake_on_lan, or a script
// this server configures. It has no side effect, unlike groupProvider.
func (s *Scheduler) providerActs(g store.CapacityGroup) bool {
	if g.Provider == store.CapacityProviderWakeOnLAN {
		return true
	}
	_, ok := s.configuredScript(g)
	return ok
}

// hasWaitable reports whether any group is waitable.
func (s *Scheduler) hasWaitable() bool {
	cs := &s.capState
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return len(cs.waitable) > 0
}

// capacityWaitReason returns the unschedulable reason for a task of step and
// job needing requiredCores: that it waits for the first waitable group, in
// the sweep's order (priority descending, then name), with a machine that
// could run it ([Scheduler.couldRun], with pools), or "" when none has. It
// reads memory only, and holds the capacity state's lock only to take the
// groups: a sweep replaces that slice whole and never changes it.
func (s *Scheduler) capacityWaitReason(job store.Job, step store.Step, requiredCores int, pools map[string]store.UsagePool) string {
	cs := &s.capState
	cs.mu.Lock()
	waitable := cs.waitable
	cs.mu.Unlock()
	for _, g := range waitable {
		if slices.ContainsFunc(g.machines, func(w store.Worker) bool { return s.couldRun(w, job, step, requiredCores, pools) }) {
			return fmt.Sprintf("waiting for capacity group %s to %s a machine", g.name, g.verb)
		}
	}
	return ""
}

// publishPowerGauges sets an acting group's members by power state and its
// degraded flag.
func (s *Scheduler) publishPowerGauges(st capacity.Status) {
	all := st.OnlineMembers + st.OfflineMembers
	awake := max(all-st.Waking-st.Retiring-st.Asleep-st.WakeFailed, 0)
	for state, n := range map[store.PowerState]int{
		store.PowerAwake: awake, store.PowerWaking: st.Waking, store.PowerRetiring: st.Retiring,
		store.PowerAsleep: st.Asleep, store.PowerWakeFailed: st.WakeFailed,
	} {
		s.metrics.CapacityMachines.WithLabelValues(st.GroupName, string(state)).Set(float64(n))
	}
	degraded := 0.0
	if st.Degraded != nil {
		degraded = 1
	}
	s.metrics.CapacityGroupDegraded.WithLabelValues(st.GroupName).Set(degraded)
}

// deletePowerGauges removes the group name's power-state and degraded series.
func (s *Scheduler) deletePowerGauges(name string) {
	byGroup := prometheus.Labels{"group": name}
	s.metrics.CapacityMachines.DeletePartialMatch(byGroup)
	s.metrics.CapacityGroupDegraded.DeletePartialMatch(byGroup)
}

// deleteCapacitySeries removes every sqi_capacity_* series of the group name,
// its action counters included.
func (s *Scheduler) deleteCapacitySeries(name string) {
	s.metrics.CapacityDemandCores.DeleteLabelValues(name)
	s.metrics.CapacityDesiredMachines.DeleteLabelValues(name)
	s.metrics.CapacityMembers.DeleteLabelValues(name, "online")
	s.metrics.CapacityMembers.DeleteLabelValues(name, "offline")
	s.deletePowerGauges(name)
	byGroup := prometheus.Labels{"group": name}
	s.metrics.CapacityActionsTotal.DeletePartialMatch(byGroup)
	s.metrics.CapacityBootTimeoutsTotal.DeletePartialMatch(byGroup)
}

// profileMismatch returns every way w's registration falls short of the sized
// group g's declared profile, joined by "; ", or "" when it matches. Only what
// the profile declares is compared; a member offering more is not a mismatch.
func profileMismatch(g store.CapacityGroup, w store.Worker) string {
	p := g.Profile
	var reasons []string
	reasons = append(reasons, hardwareShortfalls(p, w)...)
	reasons = append(reasons, platformMismatches(p, w)...)
	reasons = append(reasons, tagMismatches(p.Tags, w.Tags)...)
	for _, ext := range p.Extensions {
		if !slices.Contains(w.Extensions, ext) {
			reasons = append(reasons, fmt.Sprintf("extension %s is not advertised", ext))
		}
	}
	reasons = append(reasons, exprShortfalls(p.ExprLimits, w.ExprLimits)...)
	if r := queueMismatch(g.QueueIDs, w); r != "" {
		reasons = append(reasons, r)
	}
	return strings.Join(reasons, "; ")
}

// hardwareShortfalls compares the declared amounts.
func hardwareShortfalls(p store.MachineProfile, w store.Worker) []string {
	var out []string
	below := func(name string, got, want int) {
		if want > 0 && got < want {
			out = append(out, fmt.Sprintf("%s %d is below the profile's %d", name, got, want))
		}
	}
	below("cpu_count", w.CPUCount, p.CPUCount)
	below("ram_mb", w.RAMMb, p.RAMMb)
	below("gpu_count", w.GPUInfo.Count, p.GPUCount)
	below("gpu_memory_mb", w.GPUInfo.VRAMMb, p.GPUMemoryMb)
	below("scratch_gb", w.ScratchGB, p.ScratchGB)
	return out
}

// platformMismatches compares OS family and architecture as the matcher
// spells them, and compute location exactly, as the matcher compares it.
func platformMismatches(p store.MachineProfile, w store.Worker) []string {
	var out []string
	differs := func(name, got, want string, norm func(string) string) {
		if want != "" && norm(got) != norm(want) {
			out = append(out, fmt.Sprintf("%s %q differs from the profile's %q", name, got, want))
		}
	}
	differs("os", w.OS, p.OS, osFamily)
	differs("arch", w.Arch, p.Arch, cpuArch)
	differs("compute_location", w.ComputeLocation, p.ComputeLocation, func(v string) string { return v })
	return out
}

// tagMismatches reports each declared tag the worker lacks or carries with
// another value, keys and values compared as the matcher compares them.
func tagMismatches(want, have map[string]string) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(want)) {
		got, ok := tagValueFold(have, key)
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("tag %s is missing (the profile declares %q)", key, want[key]))
		case !strings.EqualFold(got, want[key]):
			out = append(out, fmt.Sprintf("tag %s is %q, the profile declares %q", key, got, want[key]))
		}
	}
	return out
}

// exprShortfalls compares each EXPR cap the profile declares with the one the
// worker enforces, an unadvertised cap read as the scheduler reads it
// elsewhere.
func exprShortfalls(want, have store.WorkerExprLimits) []string {
	h := openjd.WorkerExprCapsOrDefaults(have)
	var out []string
	for _, c := range []struct {
		key       string
		got, want int64
	}{
		{"expr.operation_limit", h.OperationLimit, want.OperationLimit},
		{"expr.memory_limit", h.MemoryLimit, want.MemoryLimit},
		{"expr.assignment_positions", h.AssignmentPositions, want.AssignmentPositions},
		{"expr.assignment_retained_bytes", h.AssignmentRetainedBytes, want.AssignmentRetainedBytes},
		{"expr.let_retained_bytes", h.LetRetainedBytes, want.LetRetainedBytes},
	} {
		if c.want > 0 && c.got < c.want {
			out = append(out, fmt.Sprintf("%s %d is below the profile's %d", c.key, c.got, c.want))
		}
	}
	return out
}

// queueMismatch reports a worker queue affinity that does not cover the
// group's queues: the member must be able to take every queue whose work
// drives the group. A worker with no list takes work from every queue, as the
// lease path reads it, and covers any group. A group with no list serves
// every queue, which only such a worker covers.
func queueMismatch(groupQueues []string, w store.Worker) string {
	if len(w.QueueIDs) == 0 {
		return ""
	}
	if len(groupQueues) == 0 {
		return fmt.Sprintf("queue affinity %s does not cover the group's queues (every queue in the farm)",
			strings.Join(w.QueueIDs, ", "))
	}
	for _, q := range groupQueues {
		if !w.ServesQueue(q) {
			return fmt.Sprintf("queue affinity %s does not cover the group's queues %s",
				strings.Join(w.QueueIDs, ", "), strings.Join(groupQueues, ", "))
		}
	}
	return ""
}
