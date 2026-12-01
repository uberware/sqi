// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func intPtr(n int) *int { return &n }

func TestResolveStallTimeout(t *testing.T) {
	const def = 15 * time.Minute
	cases := []struct {
		name  string
		queue *int
		farm  *int
		want  time.Duration
	}{
		{"all unset gives the default", nil, nil, def},
		{"farm overrides the default", nil, intPtr(600), 10 * time.Minute},
		{"queue zero turns it off over a farm value", intPtr(0), intPtr(600), 0},
		{"queue overrides a farm that turns it off", intPtr(120), intPtr(0), 2 * time.Minute},
		{"farm zero with an unset queue turns it off", nil, intPtr(0), 0},
		{"queue alone overrides the default", intPtr(90), nil, 90 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveStallTimeout(
				store.Queue{StallTimeoutSeconds: tc.queue},
				store.Farm{StallTimeoutSeconds: tc.farm},
				def,
			)
			if got != tc.want {
				t.Errorf("ResolveStallTimeout = %s, want %s", got, tc.want)
			}
		})
	}
}

const stallEnvTemplate = `{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "StallJob",
  "jobEnvironments": [
    {"name": "JobEnv", "script": {"actions": {
      "onEnter": {"command": "enter"}, "onExit": {"command": "exit"}}}}
  ],
  "steps": [
    {
      "name": "Render",
      "stepEnvironments": [
        {"name": "StepEnv", "script": {"actions": {
          "onEnter": {"command": "enter2"}, "onExit": {"command": "exit2"}}}}
      ],
      "script": {"actions": {"onRun": {"command": "render"}}}
    }
  ]
}`

func TestBuildAssignMsg_StallTimeoutOnEveryAction(t *testing.T) {
	cases := []struct {
		name         string
		stallTimeout time.Duration
		want         int
	}{
		{"fifteen minutes", 15 * time.Minute, 900},
		{"off", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			task, worker, job, step, queue := buildFixture(t, stallEnvTemplate, store.TemplateFormatJSON, "Render")

			msg, err := buildAssignMsg(t.Context(), task, worker, job, step, queue, tc.stallTimeout, newStorageLocations(st))
			if err != nil {
				t.Fatalf("buildAssignMsg: %v", err)
			}
			if msg.OnRun == nil || msg.OnRun.StallTimeoutSeconds != tc.want {
				t.Errorf("OnRun = %+v, want StallTimeoutSeconds %d", msg.OnRun, tc.want)
			}
			if len(msg.Environments) != 2 {
				t.Fatalf("environments = %d, want 2", len(msg.Environments))
			}
			for _, env := range msg.Environments {
				if env.OnEnter == nil || env.OnEnter.StallTimeoutSeconds != tc.want {
					t.Errorf("%s OnEnter = %+v, want StallTimeoutSeconds %d", env.Name, env.OnEnter, tc.want)
				}
				if env.OnExit == nil || env.OnExit.StallTimeoutSeconds != tc.want {
					t.Errorf("%s OnExit = %+v, want StallTimeoutSeconds %d", env.Name, env.OnExit, tc.want)
				}
			}
		})
	}
}

// TestLeaseWalk_ResolvesStallTimeout pins that a queue's override reaches the
// leased assignment, and that the walk reads the farm once however many rows
// and tasks it handles.
func TestLeaseWalk_ResolvesStallTimeout(t *testing.T) {
	inner := newCheckedFake(t)
	w := seedWalkFarm(t, inner, nil)
	q, err := inner.GetQueue(t.Context(), "q1")
	if err != nil {
		t.Fatal(err)
	}
	q.StallTimeoutSeconds = intPtr(120)
	if _, err := inner.UpdateQueue(t.Context(), q); err != nil {
		t.Fatalf("UpdateQueue: %v", err)
	}
	one := 1
	// Two jobs, so the walk drains two rows over the same farm.
	submitReadyWith(t, inner, "q1", []*int{&one, &one}, nil, nil)
	submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
	calls := newLeaseCallCounter(inner)
	s := newMetricsScheduler(calls, &recordBus{}, "f1")

	walk := runWalk(t, s, w)

	if len(walk.batch) != 3 {
		t.Fatalf("batch = %d assignments, want 3", len(walk.batch))
	}
	for _, payload := range walk.batch {
		var msg protocol.AssignMsg
		if err := json.Unmarshal(payload, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if msg.OnRun == nil || msg.OnRun.StallTimeoutSeconds != 120 {
			t.Errorf("OnRun = %+v, want StallTimeoutSeconds 120 from the queue", msg.OnRun)
		}
	}
	if got := calls.snapshot()["GetFarm"]; got != 1 {
		t.Errorf("GetFarm called %d times in one walk, want 1", got)
	}
}

// TestLeaseWalk_FarmStallTimeoutAndDefault pins the other two tiers: the farm's
// value when the queue has none, and the server default when neither has one.
func TestLeaseWalk_FarmStallTimeoutAndDefault(t *testing.T) {
	cases := []struct {
		name string
		farm *int
		want int
	}{
		{"server default", nil, 900},
		{"farm", intPtr(300), 300},
		{"farm turns it off", intPtr(0), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newCheckedFake(t)
			w := seedWalkFarm(t, st, nil)
			f, err := st.GetFarm(t.Context(), "f1")
			if err != nil {
				t.Fatal(err)
			}
			f.StallTimeoutSeconds = tc.farm
			if _, err := st.UpdateFarm(t.Context(), f); err != nil {
				t.Fatalf("UpdateFarm: %v", err)
			}
			one := 1
			submitReadyWith(t, st, "q1", []*int{&one}, nil, nil)
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.cfg.DefaultStallTimeout = 15 * time.Minute

			walk := runWalk(t, s, w)

			if len(walk.batch) != 1 {
				t.Fatalf("batch = %d, want 1", len(walk.batch))
			}
			var msg protocol.AssignMsg
			if err := json.Unmarshal(walk.batch[0], &msg); err != nil {
				t.Fatal(err)
			}
			if msg.OnRun == nil || msg.OnRun.StallTimeoutSeconds != tc.want {
				t.Errorf("OnRun = %+v, want StallTimeoutSeconds %d", msg.OnRun, tc.want)
			}
		})
	}
}

// TestHandleTaskFailed_CountsStall pins that a stalled failure is counted once,
// per queue, and that a redelivery of the same report is not counted again.
func TestHandleTaskFailed_CountsStall(t *testing.T) {
	h := newFailureHarness(t, RetryPolicy{MaxAttempts: 3, RetryDelay: 0})
	h.seedRunningTask("j1", "t1", "w1")
	counter := func() float64 {
		return testutil.ToFloat64(h.s.metrics.SchedulerTasksStalledTotal.WithLabelValues("queue-1"))
	}
	exit := 1
	msg := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, TaskID: "t1", AttemptID: h.current["t1"].ID,
		Status: "failed", ExitCode: &exit, Stalled: true, Message: "stalled", At: time.Now().UTC(),
	}
	process := func() {
		t.Helper()
		if err := h.s.processTaskStatus(t.Context(), h.current["t1"].WorkerID, msg, time.Now().UTC(), time.Now().UTC()); err != nil {
			t.Fatalf("processTaskStatus: %v", err)
		}
	}

	process()
	if got := counter(); got != 1 {
		t.Fatalf("after the first report: stalls = %v, want 1", got)
	}
	process()
	if got := counter(); got != 1 {
		t.Fatalf("after a redelivery: stalls = %v, want 1", got)
	}
}

func TestHandleTaskFailed_NonStallNotCounted(t *testing.T) {
	h := newFailureHarness(t, RetryPolicy{MaxAttempts: 3, RetryDelay: 0})
	h.seedRunningTask("j1", "t1", "w1")
	h.reportFailed("t1")
	if got := testutil.ToFloat64(h.s.metrics.SchedulerTasksStalledTotal.WithLabelValues("queue-1")); got != 0 {
		t.Errorf("stalls = %v after an ordinary failure, want 0", got)
	}
}
