// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/uberware/sqi/internal/metrics"
)

func TestNew_ServesRecordedMetric(t *testing.T) {
	m := metrics.New()
	if m == nil {
		t.Fatal("New returned nil")
	}
	// HTTPRequestsTotal is labeled (method, path, status_code) per metrics.go.
	m.HTTPRequestsTotal.WithLabelValues("GET", "/api/v1/jobs", "200").Inc()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "sqi_http_requests_total") {
		t.Errorf("exposition missing sqi_http_requests_total:\n%s", rec.Body.String())
	}
}

func TestNew_TwiceDoesNotPanic(_ *testing.T) {
	_ = metrics.New()
	_ = metrics.New()
}

// TestNew_ServesHAMetrics pins the HA metric names the operations docs tell
// operators to alert on and to select the leader with.
func TestNew_ServesHAMetrics(t *testing.T) {
	m := metrics.New()
	m.RegisterHA()
	m.RegisterHA() // a second call is harmless
	m.HALeader.Set(1)
	m.HAEpoch.Set(42)
	m.HAPromotions.Inc()
	m.HADemotions.WithLabelValues("fenced").Inc()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"sqi_server_ha_leader 1",
		"sqi_server_ha_epoch 42",
		"sqi_server_ha_promotions_total 1",
		`sqi_server_ha_demotions_total{reason="fenced"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}
}

// The capacity families serve nothing until a group's series is set, so a
// farm with no capacity group exposes no sqi_capacity_* lines at all, and
// their names are pinned once set.
func TestNew_CapacityMetrics(t *testing.T) {
	m := metrics.New()
	serve := func() string {
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
	if body := serve(); strings.Contains(body, "sqi_capacity_") {
		t.Errorf("exposition carries capacity series before any is set:\n%s", body)
	}

	m.CapacityDemandCores.WithLabelValues("burst").Set(8)
	m.CapacityDesiredMachines.WithLabelValues("burst").Set(2)
	m.CapacityMembers.WithLabelValues("burst", "online").Set(1)
	m.CapacityMachines.WithLabelValues("lan", "asleep").Set(3)
	m.CapacityActionsTotal.WithLabelValues("lan", "wake", "ok").Inc()
	m.CapacityBootTimeoutsTotal.WithLabelValues("lan").Inc()
	m.CapacityGroupDegraded.WithLabelValues("lan").Set(1)
	body := serve()
	for _, want := range []string{
		`sqi_capacity_demand_cores{group="burst"} 8`,
		`sqi_capacity_desired_machines{group="burst"} 2`,
		`sqi_capacity_members{group="burst",state="online"} 1`,
		`sqi_capacity_machines{group="lan",power_state="asleep"} 3`,
		`sqi_capacity_actions_total{action="wake",group="lan",result="ok"} 1`,
		`sqi_capacity_boot_timeouts_total{group="lan"} 1`,
		`sqi_capacity_group_degraded{group="lan"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}

	// A group's series go together, by its name alone.
	for _, v := range []interface{ DeletePartialMatch(prometheus.Labels) int }{
		m.CapacityMachines, m.CapacityActionsTotal, m.CapacityBootTimeoutsTotal, m.CapacityGroupDegraded,
	} {
		v.DeletePartialMatch(prometheus.Labels{"group": "lan"})
	}
	if body := serve(); strings.Contains(body, `group="lan"`) {
		t.Errorf("series of a deleted group remain:\n%s", body)
	}
}

// TestNew_NoHAMetricsWithoutRegisterHA: a server outside an HA group exposes
// no sqi_server_ha_* series, so a sqi_server_ha_leader == 1 selector never
// matches a single server.
func TestNew_NoHAMetricsWithoutRegisterHA(t *testing.T) {
	m := metrics.New()
	m.HALeader.Set(1) // set but unregistered: not exposed
	m.HADemotions.WithLabelValues("fenced").Inc()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if strings.Contains(rec.Body.String(), "sqi_server_ha_") {
		t.Errorf("exposition carries HA series without RegisterHA:\n%s", rec.Body.String())
	}
}

// TestNew_ServesIngestMetrics pins the ingest metric names, and that both
// consumers' series are served from the start.
func TestNew_ServesIngestMetrics(t *testing.T) {
	m := metrics.New()
	serve := func() string {
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
	body := serve()
	for _, want := range []string{
		`sqi_scheduler_ingest_lag_seconds{consumer="worker"} 0`,
		`sqi_scheduler_ingest_lag_seconds{consumer="task"} 0`,
		`sqi_scheduler_ingest_pending{consumer="worker"} 0`,
		`sqi_scheduler_ingest_pending{consumer="task"} 0`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}

	m.SchedulerIngestLagSeconds.WithLabelValues("task").Set(1.5)
	m.SchedulerIngestPending.WithLabelValues("worker").Set(3)
	body = serve()
	for _, want := range []string{
		`sqi_scheduler_ingest_lag_seconds{consumer="task"} 1.5`,
		`sqi_scheduler_ingest_pending{consumer="worker"} 3`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}
}

// TestNew_ServesReregisterRequests pins the reregister-request counter's name,
// and that each outcome's series is served from the start.
func TestNew_ServesReregisterRequests(t *testing.T) {
	m := metrics.New()
	m.SchedulerWorkerReregisterRequests.WithLabelValues("accepted").Inc()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`sqi_scheduler_worker_reregister_requests_total{outcome="accepted"} 1`,
		`sqi_scheduler_worker_reregister_requests_total{outcome="refused"} 0`,
		`sqi_scheduler_worker_reregister_requests_total{outcome="error"} 0`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}
}

// TestNew_ServesTaskStalls pins the stall counter's name and its queue label.
func TestNew_ServesTaskStalls(t *testing.T) {
	m := metrics.New()
	m.SchedulerTasksStalledTotal.WithLabelValues("q1").Inc()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if want := `sqi_scheduler_task_stalls_total{queue="q1"} 1`; !strings.Contains(rec.Body.String(), want+"\n") {
		t.Errorf("exposition missing %q", want)
	}
}

// TestNew_ServesLeaseWakeMetrics pins the lease walk and hand-off counters'
// names, the lease-outcome and lease-mark counters', and that their series are
// served from the start.
func TestNew_ServesLeaseWakeMetrics(t *testing.T) {
	m := metrics.New()
	m.SchedulerLeaseWalks.WithLabelValues("handoff", "leased").Inc()
	m.SchedulerLeaseHandoffs.WithLabelValues("passed").Add(2)
	m.SchedulerLeaseOutcomes.WithLabelValues("lost").Add(3)
	m.SchedulerLeaseMarks.WithLabelValues("deferred").Add(4)
	m.SchedulerLeaseMarkWait.Add(0.5)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`sqi_scheduler_lease_walks_total{outcome="leased",trigger="handoff"} 1`,
		`sqi_scheduler_lease_walks_total{outcome="blocked",trigger="fresh"} 0`,
		`sqi_scheduler_lease_walks_total{outcome="worker_specific",trigger="sweep"} 0`,
		`sqi_scheduler_lease_walks_total{outcome="busy",trigger="broadcast"} 0`,
		`sqi_scheduler_lease_walks_total{outcome="leased",trigger="new_work"} 0`,
		`sqi_scheduler_lease_walks_total{outcome="error",trigger="fresh"} 0`,
		`sqi_scheduler_lease_handoffs_total{event="passed"} 2`,
		`sqi_scheduler_lease_handoffs_total{event="started"} 0`,
		`sqi_scheduler_lease_handoffs_total{event="stopped"} 0`,
		`sqi_scheduler_lease_handoffs_total{event="exhausted"} 0`,
		`sqi_scheduler_lease_handoffs_total{event="pending_recorded"} 0`,
		`sqi_scheduler_lease_handoffs_total{event="pending_consumed"} 0`,
		`sqi_scheduler_lease_handoffs_total{event="pending_dropped"} 0`,
		`sqi_scheduler_lease_outcomes_total{outcome="lost"} 3`,
		`sqi_scheduler_lease_outcomes_total{outcome="leased"} 0`,
		`sqi_scheduler_lease_outcomes_total{outcome="queue_full"} 0`,
		`sqi_scheduler_lease_outcomes_total{outcome="farm_full"} 0`,
		`sqi_scheduler_lease_outcomes_total{outcome="pool_full"} 0`,
		`sqi_scheduler_lease_outcomes_total{outcome="error"} 0`,
		`sqi_scheduler_lease_marks_total{event="deferred"} 4`,
		`sqi_scheduler_lease_marks_total{event="passed_over"} 0`,
		`sqi_scheduler_lease_marks_total{event="waited"} 0`,
		`sqi_scheduler_lease_marks_total{event="budget_spent"} 0`,
		`sqi_scheduler_lease_mark_wait_seconds_total 0.5`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}
}

// TestNew_ServesWorkerHoldMetrics pins the worker-hold metrics' names, and that
// each outcome's series is served from the start.
func TestNew_ServesWorkerHoldMetrics(t *testing.T) {
	m := metrics.New()
	m.SchedulerWorkerHolds.Set(2)
	m.SchedulerWorkerHoldsEnded.WithLabelValues("leased").Add(3)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`sqi_scheduler_worker_holds 2`,
		`sqi_scheduler_worker_holds_ended_total{outcome="leased"} 3`,
		`sqi_scheduler_worker_holds_ended_total{outcome="blocked"} 0`,
		`sqi_scheduler_worker_holds_ended_total{outcome="unbuildable"} 0`,
		`sqi_scheduler_worker_holds_ended_total{outcome="gone"} 0`,
		`sqi_scheduler_worker_holds_ended_total{outcome="taken_over"} 0`,
		`sqi_scheduler_worker_holds_ended_total{outcome="worker"} 0`,
		`sqi_scheduler_worker_holds_ended_total{outcome="expired"} 0`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition missing %q", want)
		}
	}
}
