// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/store"
)

// errLeaseStore fails every LeaseTask call.
type errLeaseStore struct {
	store.Store
}

func (errLeaseStore) LeaseTask(context.Context, store.LeaseRequest) (store.LeaseResult, error) {
	return store.LeaseResult{}, errors.New("boom")
}

// leaseOutcomeLabels are the outcome label values of
// sqi_scheduler_lease_outcomes_total.
var leaseOutcomeLabels = []string{"leased", "lost", "queue_full", "farm_full", "pool_full", "error"}

// TestLeaseWalk_CountsLeaseOutcomes pins that every LeaseTask call the walk
// makes is counted once, by its outcome, a store error included.
func TestLeaseWalk_CountsLeaseOutcomes(t *testing.T) {
	one := 1
	cases := []struct {
		name    string
		setup   func(t *testing.T, inner store.Store) store.Store
		wantErr bool
		want    map[string]float64
	}{
		{
			name: "lost then leased",
			setup: func(t *testing.T, inner store.Store) store.Store {
				t.Helper()
				submitReadyWith(t, inner, "q1", []*int{&one, &one}, nil, nil)
				return &lostLeaseStore{Store: inner, lose: func(n int) bool { return n == 1 }}
			},
			want: map[string]float64{"lost": 1, "leased": 1},
		},
		{
			name: "pool full then leased",
			setup: func(t *testing.T, inner store.Store) store.Store {
				t.Helper()
				createPool(t, inner, "license", 1)
				submitReadyWith(t, inner, "q1", []*int{&one}, &store.StepHostRequirements{UsagePools: []string{"license"}}, atPriority(100, nil))
				submitReadyWith(t, inner, "q1", []*int{&one}, nil, atPriority(0, nil))
				return &poolFullAtLeaseStore{Store: inner, pool: "license"}
			},
			want: map[string]float64{"pool_full": 1, "leased": 1},
		},
		{
			name: "store error",
			setup: func(t *testing.T, inner store.Store) store.Store {
				t.Helper()
				submitReadyWith(t, inner, "q1", []*int{&one}, nil, nil)
				return errLeaseStore{Store: inner}
			},
			wantErr: true,
			want:    map[string]float64{"error": 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := newCheckedFake(t)
			w := seedWalkFarm(t, inner, nil)
			s := newMetricsScheduler(tc.setup(t, inner), &recordBus{}, "f1")

			err := s.newLeaseWalk(w, w.Resources()).walk(t.Context(), "f1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("walk error = %v, want error %v", err, tc.wantErr)
			}
			assertLeaseOutcomes(t, s, tc.want)
		})
	}
}

// TestCountLeaseOutcome_UnknownOutcome pins that an outcome the scheduler
// does not know is counted under its own value, not dropped or folded into
// another, and that a store error is counted as error whatever outcome came
// with it.
func TestCountLeaseOutcome_UnknownOutcome(t *testing.T) {
	s := newMetricsScheduler(newCheckedFake(t), &recordBus{}, "f1")
	s.countLeaseOutcome(store.LeaseOutcome("future"), nil)
	s.countLeaseOutcome(store.LeaseOutcome("future"), errors.New("boom"))

	if got := testutil.ToFloat64(s.metrics.SchedulerLeaseOutcomes.WithLabelValues("future")); got != 1 {
		t.Errorf("sqi_scheduler_lease_outcomes_total{outcome=\"future\"} = %v, want 1", got)
	}
	assertLeaseOutcomes(t, s, map[string]float64{"error": 1})
}
