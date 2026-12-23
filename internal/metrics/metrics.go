// SPDX-License-Identifier: AGPL-3.0-or-later

// Package metrics defines and registers all Prometheus metrics for sqi-server.
//
// Callers obtain a [*Metrics] via [New] and pass it to the components that
// record observations. Using a private [prometheus.Registry] rather than the
// global default registry prevents cross-contamination between test instances
// and avoids collision with Go runtime metrics.
//
// [Metrics.SchedulerTasksTotal], [Metrics.SchedulerAssignmentDuration],
// [Metrics.NATSPublishedTotal], [Metrics.NATSConsumedTotal] and
// [Metrics.DBQueryDuration] are registered, but no server code records into
// them, so they serve no samples. The other families are written by the
// scheduler and the other components named on their fields.
package metrics

import (
	"net/http"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds every Prometheus metric family for sqi-server and the isolated
// registry they are registered against. Obtain one with [New].
type Metrics struct {
	reg *prometheus.Registry

	haOnce sync.Once // registers the HA families once

	storePoolsOnce       sync.Once // registers the store pool families once
	storeCheckpointsOnce sync.Once // registers the store checkpoint families once

	// ── HTTP ──────────────────────────────────────────────────────────────────

	// HTTPRequestsTotal counts completed HTTP requests, labeled by HTTP
	// method, request path, and response status code.
	//
	// The "path" label is the chi route pattern, such as /api/v1/jobs/{id};
	// see middleware.RequestMetrics for the values it takes when no route
	// matched. The "method" label is OTHER for a non-standard method.
	HTTPRequestsTotal *prometheus.CounterVec

	// HTTPRequestDuration records request latency in seconds, labeled by HTTP
	// method and request path.
	HTTPRequestDuration *prometheus.HistogramVec

	// ── Scheduler ─────────────────────────────────────────────────────────────

	// SchedulerQueueDepth is the current number of ready tasks waiting for
	// assignment in each named queue. Set by the scheduler.
	SchedulerQueueDepth *prometheus.GaugeVec

	// SchedulerTasksTotal counts task completions, labeled by queue name and
	// terminal status (succeeded, failed, canceled). Nothing records it.
	SchedulerTasksTotal *prometheus.CounterVec

	// SchedulerTasksReconciled counts attempts reclaimed because their worker
	// stopped reporting them (scheduler.reconcile_grace).
	SchedulerTasksReconciled prometheus.Counter

	// SchedulerTasksStalledTotal counts the attempts a worker killed because
	// the task used under 1% of a core and wrote no output for its stall timeout,
	// partitioned by the job's queue ID. Counted once per attempt, when the
	// stalled failure first closes it.
	SchedulerTasksStalledTotal *prometheus.CounterVec

	// SchedulerCancelsResent counts the cancels the heartbeat sweep sends to a
	// worker whose heartbeat still lists an attempt the store has closed
	// (cause "closed") or has no record of (cause "unknown").
	SchedulerCancelsResent *prometheus.CounterVec

	// SchedulerAssignmentDuration records the wall-clock time spent in a
	// single call to tryAssign, labeled by result:
	//   - "assigned"  — a worker was found and the task was dispatched.
	//   - "deferred"  — no eligible worker or policy blocked; task stays ready.
	//   - "error"     — an unexpected error aborted the attempt.
	//
	// Nothing records it.
	SchedulerAssignmentDuration *prometheus.HistogramVec

	// SchedulerIdleWorkers is the current count of online workers that have no
	// task in 'assigned' or 'running' state, partitioned by farm ID.
	// Updated by the scheduler after each worker-registry or sweep event.
	SchedulerIdleWorkers *prometheus.GaugeVec

	// SchedulerIngestLagSeconds is how far the newest ingest marker each
	// scheduler consumer has processed trails now, by consumer (worker,
	// task); before the first marker, the time since the scheduler started.
	SchedulerIngestLagSeconds *prometheus.GaugeVec

	// SchedulerIngestPending is the number of messages each scheduler
	// consumer failed to apply and will receive again, by consumer (worker,
	// task).
	SchedulerIngestPending *prometheus.GaugeVec

	// SchedulerWorkerReregisterRequests counts the requests the scheduler
	// sends a worker it holds offline whose heartbeats still arrive, asking it
	// to register again, by outcome: accepted, refused, or error (no reply,
	// or one that would not decode).
	SchedulerWorkerReregisterRequests *prometheus.CounterVec

	// SchedulerLeaseWalks counts lease walks (the scheduler's reads of the
	// ready work for one lease request), by trigger (fresh, broadcast,
	// handoff, sweep, new_work) and outcome (leased, blocked,
	// worker_specific, busy, error).
	SchedulerLeaseWalks *prometheus.CounterVec

	// SchedulerLeaseHandoffs counts hand-off wakes of parked lease requests,
	// by event: started, passed, stopped, exhausted, pending_recorded,
	// pending_consumed, pending_dropped.
	SchedulerLeaseHandoffs *prometheus.CounterVec

	// SchedulerLeaseOutcomes counts the scheduler's lease transactions (one
	// per task a lease walk tries to lease), by outcome: leased, lost,
	// queue_full, farm_full, pool_full, error.
	SchedulerLeaseOutcomes *prometheus.CounterVec

	// SchedulerLeaseMarks counts what lease walks did with tasks other walks
	// had marked, by event: deferred (set aside because another walk was
	// leasing it), passed_over (another walk had leased it), waited (set aside
	// and still in flight when revisited, so the walk waited for it) and
	// budget_spent (leased while the other walk's lease was still in flight,
	// the walk's wait budget spent).
	SchedulerLeaseMarks *prometheus.CounterVec

	// SchedulerLeaseMarkWait is the time, in seconds, lease walks spent
	// waiting for other walks' leases of tasks they set aside.
	SchedulerLeaseMarkWait prometheus.Counter

	// SchedulerWorkerHolds is the number of workers held now for a task that
	// lease walks kept passing over for lack of room
	// (scheduler.hold_worker_after).
	SchedulerWorkerHolds prometheus.Gauge

	// SchedulerWorkerHoldsEnded counts the holds that ended, by outcome:
	// leased, blocked, unbuildable, gone, taken_over, worker or expired.
	SchedulerWorkerHoldsEnded *prometheus.CounterVec

	// ── Workers ───────────────────────────────────────────────────────────────

	// WorkersTotal is the current number of registered workers, partitioned by
	// status: online, offline, or disabled. Set by the scheduler.
	WorkersTotal *prometheus.GaugeVec

	// ── NATS JetStream ────────────────────────────────────────────────────────

	// NATSPublishedTotal counts messages published to the NATS broker,
	// labeled by subject. Nothing records it.
	NATSPublishedTotal *prometheus.CounterVec

	// NATSConsumedTotal counts messages consumed from the NATS broker,
	// labeled by subject. Nothing records it.
	NATSConsumedTotal *prometheus.CounterVec

	// ── SQLite store ──────────────────────────────────────────────────────────

	// DBQueryDuration records SQLite query execution time in seconds, labeled
	// by operation name (e.g. "job.insert", "task.list"). Nothing records it.
	DBQueryDuration *prometheus.HistogramVec

	// ── Usage pools ───────────────────────────────────────────────────────────

	// UsageActiveClaims is the current number of active (unreleased)
	// usage-pool claims for each named pool. Updated by the scheduler on every
	// dispatch tick.
	UsageActiveClaims *prometheus.GaugeVec

	// ── Auto-retry ────────────────────────────────────────────────────────────

	// TaskRetriesTotal counts tasks re-queued by automatic retry, partitioned
	// by queue name. Incremented by the scheduler's failure fork.
	TaskRetriesTotal *prometheus.CounterVec

	// JobsAutoParkedTotal counts jobs auto-parked at their failure limit,
	// partitioned by queue name. Incremented by the scheduler's failure fork.
	JobsAutoParkedTotal *prometheus.CounterVec

	// WorkerExclusionsTotal counts the times a job excluded a worker after
	// repeated failures, partitioned by the job's queue. A failed probe that
	// excludes the worker again is not counted.
	WorkerExclusionsTotal *prometheus.CounterVec

	// WorkersAutoDisabledTotal counts workers the scheduler disabled for
	// failing tasks of several jobs, partitioned by farm.
	WorkersAutoDisabledTotal *prometheus.CounterVec

	// FarmFailureAlert is 1 while a farm has a failure alert raised, 0 once
	// it clears, partitioned by farm. A farm that never alerted has no series.
	FarmFailureAlert *prometheus.GaugeVec

	// ── Capacity groups ───────────────────────────────────────────────────────
	// Set by the scheduler's capacity sweep, one series per enabled group,
	// labeled by group name. With no enabled group none of them has a series.

	// CapacityDemandCores is the cores of ready work assigned to each group:
	// work one of its machines could run that no idle worker and no
	// higher-priority group took.
	CapacityDemandCores *prometheus.GaugeVec

	// CapacityDesiredMachines is the total number of machines each group
	// should have, counting the machines it already has.
	CapacityDesiredMachines *prometheus.GaugeVec

	// CapacityMembers counts each group's members by liveness (state online
	// or offline).
	CapacityMembers *prometheus.GaugeVec

	// The capacity families below are set only for groups whose provider
	// acts (not external), and counted as actions happen. A group's series
	// are deleted together, by its name, with DeletePartialMatch.

	// CapacityMachines counts each acting group's members by power state
	// (awake, waking, retiring, asleep, wake_failed).
	CapacityMachines *prometheus.GaugeVec

	// CapacityActionsTotal counts provider actions by group, action (wake,
	// grow, retire, list) and result (ok, failed, refused, unsupported,
	// timeout, expired).
	CapacityActionsTotal *prometheus.CounterVec

	// CapacityBootTimeoutsTotal counts woken machines that did not register
	// within their group's boot timeout.
	CapacityBootTimeoutsTotal *prometheus.CounterVec

	// CapacityGroupDegraded is 1 while an acting group is degraded and 0
	// otherwise.
	CapacityGroupDegraded *prometheus.GaugeVec

	// ── High availability ─────────────────────────────────────────────────────
	// Created by New but exposed only once [Metrics.RegisterHA] is called, so a
	// server outside a group serves no sqi_server_ha_* series.

	// HALeader is 1 while this server leads its high-availability group and 0
	// otherwise, including on a server outside a group. Every server of a
	// group is scraped; the leader is the one reporting 1.
	HALeader prometheus.Gauge

	// HAEpoch is the leadership epoch: the one this server leads at, or on a
	// standby the one it last saw the leader hold.
	HAEpoch prometheus.Gauge

	// HAPromotions counts this process's promotions to leader: at most one,
	// since a demoted leader exits.
	HAPromotions prometheus.Counter

	// HADemotions counts losses of leadership, partitioned by reason
	// (renew_refused, deadline, fenced, guard_lost, broker_lost,
	// promotion_failed). The process exits after one, so the series is
	// mostly read from its last scrape and the exit code.
	HADemotions *prometheus.CounterVec
}

// New creates a [*Metrics] and registers all metric families — plus the
// standard Go runtime and process collectors — against a fresh
// [prometheus.Registry].
func New() *Metrics {
	reg := prometheus.NewRegistry()

	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		reg: reg,

		HTTPRequestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "http",
				Name:      "requests_total",
				Help:      "Total HTTP requests completed, partitioned by method, path, and status code.",
			},
			[]string{"method", "path", "status_code"},
		),

		HTTPRequestDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "sqi",
				Subsystem: "http",
				Name:      "request_duration_seconds",
				Help:      "HTTP request latency in seconds, partitioned by method and path.",
				Buckets:   prometheus.DefBuckets,
			},
			[]string{"method", "path"},
		),

		SchedulerQueueDepth: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "queue_depth",
				Help:      "Current number of ready tasks waiting for assignment, partitioned by queue ID. Excludes tasks in retry backoff, tasks on a paused queue, and tasks under a paused, parked or terminal job.",
			},
			[]string{"queue"},
		),

		SchedulerTasksTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "tasks_total",
				Help:      "Cumulative task completions, partitioned by queue name and terminal status.",
			},
			[]string{"queue", "status"},
		),

		SchedulerTasksReconciled: prometheus.NewCounter(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "tasks_reconciled_total",
				Help:      "Attempts reclaimed because their live worker no longer reported them.",
			},
		),

		SchedulerTasksStalledTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "task_stalls_total",
				Help:      "Task attempts killed by a worker for using under 1% of a core and writing no output for the stall timeout, partitioned by queue ID.",
			},
			[]string{"queue"},
		),

		SchedulerCancelsResent: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "cancels_resent_total",
				Help:      "Cancels sent to a live worker still reporting an attempt the store has closed or has no record of, by cause (closed, unknown).",
			},
			[]string{"cause"},
		),

		SchedulerWorkerReregisterRequests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "worker_reregister_requests_total",
				Help:      "Requests asking a worker held offline whose heartbeats still arrive to register again, by outcome (accepted, refused, error).",
			},
			[]string{"outcome"},
		),

		SchedulerLeaseWalks: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "lease_walks_total",
				Help:      "Lease walks over the ready work, partitioned by trigger (fresh, broadcast, handoff, sweep, new_work) and outcome (leased, blocked, worker_specific, busy, error).",
			},
			[]string{"trigger", "outcome"},
		),

		SchedulerLeaseHandoffs: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "lease_handoffs_total",
				Help:      "Hand-off wakes of parked lease requests, partitioned by event (started, passed, stopped, exhausted, pending_recorded, pending_consumed, pending_dropped).",
			},
			[]string{"event"},
		),

		SchedulerLeaseOutcomes: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "lease_outcomes_total",
				Help:      "Lease transactions (one per task a lease walk tried to lease), partitioned by outcome (leased, lost, queue_full, farm_full, pool_full, error).",
			},
			[]string{"outcome"},
		),

		SchedulerLeaseMarks: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "lease_marks_total",
				Help:      "Tasks lease walks met marked by other walks, partitioned by event (deferred, passed_over, waited, budget_spent).",
			},
			[]string{"event"},
		),

		SchedulerLeaseMarkWait: prometheus.NewCounter(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "lease_mark_wait_seconds_total",
				Help:      "Seconds lease walks spent waiting for other walks' leases of tasks they set aside.",
			},
		),

		SchedulerWorkerHolds: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "worker_holds",
				Help:      "Workers held now for a task passed over for lack of room.",
			},
		),

		SchedulerWorkerHoldsEnded: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "worker_holds_ended_total",
				Help:      "Worker holds that ended, partitioned by outcome (leased, blocked, unbuildable, gone, taken_over, worker, expired).",
			},
			[]string{"outcome"},
		),

		SchedulerAssignmentDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "assignment_duration_seconds",
				Help:      "Wall-clock time for a single task-assignment attempt, partitioned by result (assigned, deferred, error).",
				Buckets:   prometheus.DefBuckets,
			},
			[]string{"result"},
		),

		SchedulerIdleWorkers: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "idle_workers",
				Help:      "Current number of online workers with no active (assigned or running) task, partitioned by farm ID.",
			},
			[]string{"farm"},
		),

		SchedulerIngestLagSeconds: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "ingest_lag_seconds",
				Help:      "How far the newest ingest marker each scheduler consumer has processed trails now, partitioned by consumer (worker, task).",
			},
			[]string{"consumer"},
		),

		SchedulerIngestPending: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "ingest_pending",
				Help:      "Messages each scheduler consumer failed to apply and will receive again, partitioned by consumer (worker, task).",
			},
			[]string{"consumer"},
		),

		WorkersTotal: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "workers",
				Name:      "total",
				Help:      "Current number of registered workers, partitioned by status (online, offline, disabled).",
			},
			[]string{"status"},
		),

		NATSPublishedTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "nats",
				Name:      "published_total",
				Help:      "Total messages published to the NATS broker, partitioned by subject.",
			},
			[]string{"subject"},
		),

		NATSConsumedTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "nats",
				Name:      "consumed_total",
				Help:      "Total messages consumed from the NATS broker, partitioned by subject.",
			},
			[]string{"subject"},
		),

		DBQueryDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "sqi",
				Subsystem: "db",
				Name:      "query_duration_seconds",
				Help:      "SQLite query execution time in seconds, partitioned by operation name.",
				Buckets:   prometheus.DefBuckets,
			},
			[]string{"operation"},
		),

		UsageActiveClaims: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "usage",
				Name:      "active_claims",
				Help:      "Current number of active (unreleased) usage-pool claims per pool name.",
			},
			[]string{"pool"},
		),

		TaskRetriesTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "task_retries_total",
				Help:      "Total tasks re-queued by automatic retry, partitioned by queue name.",
			},
			[]string{"queue"},
		),

		JobsAutoParkedTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "jobs_autoparked_total",
				Help:      "Total jobs auto-parked at their failure limit, partitioned by queue name.",
			},
			[]string{"queue"},
		),

		WorkerExclusionsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "worker_exclusions_total",
				Help:      "Total times a job excluded a worker after repeated failures, partitioned by queue name.",
			},
			[]string{"queue"},
		),

		WorkersAutoDisabledTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "workers_auto_disabled_total",
				Help:      "Total workers disabled for failing tasks of several jobs, partitioned by farm.",
			},
			[]string{"farm"},
		),

		FarmFailureAlert: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "scheduler",
				Name:      "farm_failure_alert",
				Help:      "1 while a farm's workers are failing across the board and no more are disabled, partitioned by farm.",
			},
			[]string{"farm"},
		),

		CapacityDemandCores: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "demand_cores",
				Help:      "Cores of ready work assigned to the capacity group: work one of its machines could run that no idle worker and no higher-priority group took.",
			},
			[]string{"group"},
		),

		CapacityDesiredMachines: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "desired_machines",
				Help:      "Total machines the capacity group should have, counting the machines it already has (not the number to add).",
			},
			[]string{"group"},
		),

		CapacityMembers: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "members",
				Help:      "Members of the capacity group, partitioned by state (online, offline).",
			},
			[]string{"group", "state"},
		),

		CapacityMachines: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "machines",
				Help:      "Members of a capacity group whose provider acts, partitioned by power state (awake, waking, retiring, asleep, wake_failed).",
			},
			[]string{"group", "power_state"},
		),

		CapacityActionsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "actions_total",
				Help:      "Capacity provider actions, partitioned by group, action (wake, grow, retire, list) and result (ok, failed, refused, unsupported, timeout, expired).",
			},
			[]string{"group", "action", "result"},
		),

		CapacityBootTimeoutsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "boot_timeouts_total",
				Help:      "Machines woken for a capacity group that did not register within its boot timeout.",
			},
			[]string{"group"},
		),

		CapacityGroupDegraded: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "capacity",
				Name:      "group_degraded",
				Help:      "1 while a capacity group whose provider acts is degraded, 0 otherwise.",
			},
			[]string{"group"},
		),

		HALeader: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "server_ha",
				Name:      "leader",
				Help:      "1 while this server leads its high-availability group, 0 otherwise.",
			},
		),

		HAEpoch: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "sqi",
				Subsystem: "server_ha",
				Name:      "epoch",
				Help:      "The leadership epoch this server leads at, or last saw the leader hold.",
			},
		),

		HAPromotions: prometheus.NewCounter(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "server_ha",
				Name:      "promotions_total",
				Help:      "Promotions of this server to leader of its high-availability group.",
			},
		),

		HADemotions: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "sqi",
				Subsystem: "server_ha",
				Name:      "demotions_total",
				Help:      "Losses of leadership by this server, partitioned by reason.",
			},
			[]string{"reason"},
		),
	}

	reg.MustRegister(
		m.HTTPRequestsTotal,
		m.HTTPRequestDuration,
		m.SchedulerQueueDepth,
		m.SchedulerTasksTotal,
		m.SchedulerTasksReconciled,
		m.SchedulerTasksStalledTotal,
		m.SchedulerCancelsResent,
		m.SchedulerAssignmentDuration,
		m.SchedulerIdleWorkers,
		m.SchedulerIngestLagSeconds,
		m.SchedulerIngestPending,
		m.SchedulerWorkerReregisterRequests,
		m.SchedulerLeaseWalks,
		m.SchedulerLeaseHandoffs,
		m.SchedulerLeaseOutcomes,
		m.SchedulerLeaseMarks,
		m.SchedulerLeaseMarkWait,
		m.SchedulerWorkerHolds,
		m.SchedulerWorkerHoldsEnded,
		m.WorkersTotal,
		m.NATSPublishedTotal,
		m.NATSConsumedTotal,
		m.DBQueryDuration,
		m.UsageActiveClaims,
		m.TaskRetriesTotal,
		m.JobsAutoParkedTotal,
		m.WorkerExclusionsTotal,
		m.WorkersAutoDisabledTotal,
		m.FarmFailureAlert,
		m.CapacityDemandCores,
		m.CapacityDesiredMachines,
		m.CapacityMembers,
		m.CapacityMachines,
		m.CapacityActionsTotal,
		m.CapacityBootTimeoutsTotal,
		m.CapacityGroupDegraded,
	)

	// Both causes are exported from the start, at 0, so a rate over them is
	// defined before the first resend.
	for _, cause := range []string{"closed", "unknown"} {
		m.SchedulerCancelsResent.WithLabelValues(cause)
	}
	// Likewise both consumers, so each series exists before the first sweep.
	for _, consumer := range []string{"worker", "task"} {
		m.SchedulerIngestLagSeconds.WithLabelValues(consumer)
		m.SchedulerIngestPending.WithLabelValues(consumer)
	}
	// And each reregister outcome.
	for _, outcome := range []string{"accepted", "refused", "error"} {
		m.SchedulerWorkerReregisterRequests.WithLabelValues(outcome)
	}
	// And each lease walk trigger and outcome, each hand-off event, each
	// lease outcome, each lease-mark event and each way a worker hold ends.
	for _, trigger := range []string{"fresh", "broadcast", "handoff", "sweep", "new_work"} {
		for _, outcome := range []string{"leased", "blocked", "worker_specific", "busy", "error"} {
			m.SchedulerLeaseWalks.WithLabelValues(trigger, outcome)
		}
	}
	for _, event := range []string{"started", "passed", "stopped", "exhausted", "pending_recorded", "pending_consumed", "pending_dropped"} {
		m.SchedulerLeaseHandoffs.WithLabelValues(event)
	}
	for _, outcome := range []string{"leased", "lost", "queue_full", "farm_full", "pool_full", "error"} {
		m.SchedulerLeaseOutcomes.WithLabelValues(outcome)
	}
	for _, event := range []string{"deferred", "passed_over", "waited", "budget_spent"} {
		m.SchedulerLeaseMarks.WithLabelValues(event)
	}
	for _, outcome := range []string{"leased", "blocked", "unbuildable", "gone", "taken_over", "worker", "expired"} {
		m.SchedulerWorkerHoldsEnded.WithLabelValues(outcome)
	}

	return m
}

// RegisterHA exposes the sqi_server_ha_* families. A server in a
// high-availability group calls it once at start; further calls do nothing.
// Without it the families can be written to but are not served, so a server
// outside a group serves no sqi_server_ha_* series and a
// sqi_server_ha_leader == 1 selector never matches it.
func (m *Metrics) RegisterHA() {
	m.haOnce.Do(func() {
		m.reg.MustRegister(m.HALeader, m.HAEpoch, m.HAPromotions, m.HADemotions)
	})
}

// Handler returns an [http.Handler] that serves the Prometheus text exposition
// format (and OpenMetrics when the client requests it) for all metrics
// registered in this [*Metrics]' private registry.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
	})
}
