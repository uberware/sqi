// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

func TestLeaseVerdict_Handoffs(t *testing.T) {
	cases := []struct {
		name     string
		v        leaseVerdict
		handoffs int
		outcome  string
	}{
		{"leased and full", leaseVerdict{leased: 2, full: true}, 2, "leased"},
		{"leased after a worker-specific skip", leaseVerdict{leased: 1, specific: true}, 1, "leased"},
		{"leased and out of steps", leaseVerdict{leased: 1}, 0, "leased"},
		{"worker-specific skip only", leaseVerdict{specific: true}, 1, "worker_specific"},
		{"blocked for everyone", leaseVerdict{}, 0, "blocked"},
		{"busy", leaseVerdict{busy: true}, 1, "busy"},
		{"failed", leaseVerdict{failed: true}, 1, "error"},
		{"failed after leasing to full", leaseVerdict{failed: true, leased: 3, full: true}, 1, "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.v.handoffs(); got != tc.handoffs {
				t.Errorf("%+v.handoffs() = %d, want %d", tc.v, got, tc.handoffs)
			}
			if got := tc.v.outcome(); got != tc.outcome {
				t.Errorf("%+v.outcome() = %q, want %q", tc.v, got, tc.outcome)
			}
		})
	}
}

// failingReadySteps fails every ListReadySteps call.
type failingReadySteps struct {
	store.Store
}

var errReadyStepsDown = errors.New("ready steps unavailable")

func (failingReadySteps) ListReadySteps(
	context.Context, string, []string, string, time.Time, store.ReadyStepCursor, int,
) ([]store.ReadyStep, error) {
	return nil, errReadyStepsDown
}

// onLinuxOnly is a step host requirement a worker that is not linux misses.
var onLinuxOnly = &store.StepHostRequirements{Attributes: []store.StepAttributeRequirement{
	{Name: "attr.worker.os.family", AnyOf: []string{"linux"}},
}}

// excludeW1 is [excludeWorker] of w1.
func excludeW1(t *testing.T, st store.Store, jobID string, cooldown time.Duration, at time.Time) {
	t.Helper()
	excludeWorker(t, st, jobID, "w1", cooldown, at)
}

// excludeWorker records two failures of jobID on workerID, both at the time
// at, under a two-failure policy with cooldown, so the job excludes the worker
// until at + cooldown. st must be a concrete store, not a wrapper.
func excludeWorker(t *testing.T, st store.Store, jobID, workerID string, cooldown time.Duration, at time.Time) {
	t.Helper()
	p := store.ExclusionPolicy{Limit: 2, Cooldown: cooldown, MaxCooldown: 4 * time.Hour}
	for range p.Limit {
		storetest.InjectWorkerJobFailure(t, st, jobID, workerID, false, p, at)
	}
}

// jobOf returns the ID of taskID's job.
func jobOf(t *testing.T, st store.Store, taskID string) string {
	t.Helper()
	task, err := st.GetTask(t.Context(), taskID)
	if err != nil {
		t.Fatalf("GetTask %s: %v", taskID, err)
	}
	return task.JobID
}

func TestSelectLeaseBatchVerdict(t *testing.T) {
	one, three, eight := 1, 3, 8
	cases := []struct {
		name      string
		worker    func(*store.Worker)
		scheduler func(*Scheduler)
		wrap      func(store.Store) store.Store // nil for the store itself
		// setup seeds the work, after w1 (4 cores, linux, farm f1) registers.
		setup func(t *testing.T, st store.Store)
		// want is the verdict a walk that steers a hand-off chain acts on
		// ([Scheduler.chainVerdict]); wantFresh, when set, is the verdict the
		// walk itself returns, which differs only where an exclusion is read.
		want      leaseVerdict
		wantFresh *leaseVerdict
		wantErr   bool
	}{
		{
			name: "pool full",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				fillPool(t, st, "license")
				submitReadyIn(t, st, "q1", []*int{&one}, &store.StepHostRequirements{UsagePools: []string{"license"}})
			},
			want: leaseVerdict{},
		},
		{
			name: "queue at its cap",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				q, err := st.GetQueue(t.Context(), "q1")
				if err != nil {
					t.Fatalf("GetQueue: %v", err)
				}
				q.MaxConcurrentTasks = 1
				if _, err := st.UpdateQueue(t.Context(), q); err != nil {
					t.Fatalf("UpdateQueue: %v", err)
				}
				holdOne(t, st, "q1", nil, store.LeaseRequest{WorkerID: "w-other"}, true)
				submitReadyIn(t, st, "q1", []*int{&one}, nil)
			},
			want: leaseVerdict{},
		},
		{
			name:   "os mismatch",
			worker: func(w *store.Worker) { w.OS = "windows" },
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				submitReadyIn(t, st, "q1", []*int{&one}, onLinuxOnly)
			},
			want: leaseVerdict{specific: true},
		},
		{
			name: "task needs more cores than free",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				submitReadyIn(t, st, "q1", []*int{&eight}, nil)
			},
			want: leaseVerdict{specific: true},
		},
		{
			name:      "EXPR caps shortfall",
			worker:    func(w *store.Worker) { w.ExprLimits = tightExprCaps },
			scheduler: withRaisedExprLimits,
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				submitReadyWith(t, st, "q1", []*int{&one}, nil, func(sub *store.JobSubmission) {
					sub.Job.RawTemplate = exprTemplateJSON
					sub.Job.DeclaredExtensions, sub.Job.ExtensionsRecorded = []string{openjd.ExtensionEXPR}, true
				})
			},
			want: leaseVerdict{specific: true},
		},
		{
			name:      "reply full",
			scheduler: func(s *Scheduler) { s.cfg.AssignBatchSize = 2 },
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				submitReadyIn(t, st, "q1", []*int{&one, &one}, nil)
			},
			want: leaseVerdict{leased: 2, full: true},
		},
		{
			name:   "leased, then an os mismatch behind it",
			worker: func(w *store.Worker) { w.OS = "windows" },
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				// One 1-core task on 4 cores leaves three free, so the walk
				// reaches the step behind it instead of ending full.
				submitReadyWith(t, st, "q1", []*int{&one}, nil, atPriority(100, nil))
				submitReadyWith(t, st, "q1", []*int{&one}, onLinuxOnly, atPriority(0, nil))
			},
			want: leaseVerdict{leased: 1, specific: true},
		},
		{
			name: "leased, then the step's next task does not fit",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				submitReadyIn(t, st, "q1", []*int{&three, &three}, nil)
			},
			want: leaseVerdict{leased: 1, specific: true},
		},
		{
			name: "leased the step's only task, cores left over",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				// One 3-core task on 4 cores empties the step and leaves one
				// core: the walk ran out of steps, with nothing left to misfit.
				submitReadyIn(t, st, "q1", []*int{&three}, nil)
			},
			want: leaseVerdict{leased: 1},
		},
		{
			name:   "all cores committed",
			worker: func(w *store.Worker) { w.CPUCount = 1 },
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				holdOne(t, st, "q1", nil, store.LeaseRequest{WorkerID: "w1"}, false)
				submitReadyIn(t, st, "q1", []*int{&one}, nil)
			},
			want: leaseVerdict{busy: true},
		},
		{
			name: "excluded from the only job",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				ids := submitReadyIn(t, st, "q1", []*int{&one}, nil)
				excludeW1(t, st, jobOf(t, st, ids[0]), 10*time.Minute, time.Now().UTC())
			},
			want:      leaseVerdict{specific: true},
			wantFresh: &leaseVerdict{},
		},
		{
			name: "leased, then out of steps while excluded from another job",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				ids := submitReadyIn(t, st, "q1", []*int{&one}, nil)
				excludeW1(t, st, jobOf(t, st, ids[0]), 10*time.Minute, time.Now().UTC())
				submitReadyIn(t, st, "q1", []*int{&one}, nil)
			},
			want:      leaseVerdict{leased: 1, specific: true},
			wantFresh: &leaseVerdict{leased: 1},
		},
		{
			name: "exclusion ended, probe in flight",
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				ids := submitReadyIn(t, st, "q1", []*int{&one, &one}, nil)
				excludeW1(t, st, jobOf(t, st, ids[0]), 10*time.Minute, time.Now().UTC().Add(-11*time.Minute))
				storetest.Lease(t, st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w1"})
			},
			want: leaseVerdict{specific: true},
		},
		{
			name: "ready steps read fails",
			wrap: func(st store.Store) store.Store { return failingReadySteps{st} },
			setup: func(t *testing.T, st store.Store) {
				t.Helper()
				submitReadyIn(t, st, "q1", []*int{&one}, nil)
			},
			want:    leaseVerdict{failed: true},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, st := range raceBackends(t) {
				t.Run(name, func(t *testing.T) {
					walked := st
					if tc.wrap != nil {
						walked = tc.wrap(st)
					}
					s := newMetricsScheduler(walked, &recordBus{}, "f1")
					if tc.scheduler != nil {
						tc.scheduler(s)
					}
					w := seedWalkFarm(t, st, tc.worker)
					tc.setup(t, st)

					batch, fresh, err := s.selectLeaseBatchVerdict(t.Context(), w)
					if (err != nil) != tc.wantErr {
						t.Fatalf("selectLeaseBatchVerdict err = %v, want error %v", err, tc.wantErr)
					}
					wantFresh := tc.want
					if tc.wantFresh != nil {
						wantFresh = *tc.wantFresh
					}
					if fresh != wantFresh {
						t.Errorf("walk verdict = %+v, want %+v", fresh, wantFresh)
					}
					if got := s.chainVerdict(t.Context(), w, fresh); got != tc.want {
						t.Errorf("chain verdict = %+v, want %+v", got, tc.want)
					}
					if fresh.leased != len(batch) {
						t.Errorf("verdict leased %d, batch holds %d", fresh.leased, len(batch))
					}
				})
			}
		})
	}
}
