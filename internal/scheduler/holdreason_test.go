// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

const wholeMachineReason = "waiting for room on a worker: needs the whole machine"

func TestRoomReason(t *testing.T) {
	tests := []struct {
		name  string
		cores int
		req   *store.StepHostRequirements
		want  string
	}{
		{"nothing stated", 0, nil, wholeMachineReason},
		{"whole gigabytes", 8, needs(48*1024, 0), "waiting for room on a worker: needs 8 cores, 48 GB memory"},
		{"part of a gigabyte", 1, needs(1500, 2), "waiting for room on a worker: needs 1 core, 1500 MB memory, 2 GPUs"},
		{"no cores stated", 0, needs(0, 1), "waiting for room on a worker: needs the whole machine, 1 GPU"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, holdWait, nil)
			step := store.Step{ID: "s1", HostRequirements: tc.req}
			if got := f.s.roomReason(step, tc.cores); got != "" {
				t.Errorf("reason without a clock = %q, want none", got)
			}
			f.s.holds.passedOver(rowKey{stepID: "s1", cores: tc.cores}, f.s.now())
			if got := f.s.roomReason(step, tc.cores); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
			if got := f.s.roomReason(step, tc.cores+1); got != "" {
				t.Errorf("reason of the step's other row = %q, want none", got)
			}
		})
	}
}

// submitReadyNow submits a job of priority 50 with one task stating no cores and
// returns the task, with the clock set to when it became ready: the store stamps
// that with the real time, and the grace is counted from it.
func (f *holdFixture) submitReadyNow(t *testing.T, req *store.StepHostRequirements) string {
	t.Helper()
	id := f.submit(t, 50, req, 0)[0]
	f.offset.Store(int64(mustTask(t, f.st, id).UpdatedAt.Sub(holdT0)))
	return id
}

// wantReason runs the unschedulable sweep and checks the reason task id then
// shows and how many reasons have been written so far.
func (f *holdFixture) wantReason(t *testing.T, id, want string, writes int) {
	t.Helper()
	f.s.sweepUnschedulable(t.Context())
	if got := mustTask(t, f.st, id).UnschedulableReason; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
	if got := f.walked.snapshot()["SetTaskUnschedulableReason"]; got != writes {
		t.Errorf("reasons written = %d, want %d", got, writes)
	}
}

func TestSweepUnschedulable_RoomReason(t *testing.T) {
	const grace = 30 * time.Second

	t.Run("follows the clock, not the hold", func(t *testing.T) {
		f := newHoldFixture(t, holdWait, nil)
		f.s.cfg.UnschedulableGrace = grace
		f.busy(t, f.w.ID, 5)
		big := f.submitReadyNow(t, nil)
		f.lease(t, f.w)

		f.advance(grace - time.Second)
		f.wantReason(t, big, "", 0)
		f.advance(time.Second)
		f.wantReason(t, big, wholeMachineReason, 1)

		f.advance(holdWait)
		f.lease(t, f.w)
		f.wantHolds(t, f.w.ID, big)
		f.wantReason(t, big, wholeMachineReason, 1)
		f.s.endHold(t.Context(), f.w.ID, f.rowOf(t, big), holdExpired, false)
		f.wantReason(t, big, wholeMachineReason, 1)

		f.s.holds.drop(f.rowOf(t, big))
		f.wantReason(t, big, "", 2)
	})
	t.Run("not passed over", func(t *testing.T) {
		f := newHoldFixture(t, holdWait, nil)
		f.s.cfg.UnschedulableGrace = grace
		big := f.submitReadyNow(t, nil)
		f.advance(time.Hour)
		f.wantReason(t, big, "", 0)
	})
	t.Run("off", func(t *testing.T) {
		f := newHoldFixture(t, 0, nil)
		f.s.cfg.UnschedulableGrace = grace
		f.busy(t, f.w.ID, 5)
		big := f.submitReadyNow(t, nil)
		f.lease(t, f.w)
		f.advance(time.Hour)
		f.wantReason(t, big, "", 0)
	})
	t.Run("no worker can run it", func(t *testing.T) {
		f := newHoldFixture(t, holdWait, nil)
		f.s.cfg.UnschedulableGrace = grace
		big := f.submitReadyNow(t, houdiniStep().HostRequirements)
		f.s.holds.passedOver(f.rowOf(t, big), f.s.now())
		f.advance(grace)
		f.s.sweepUnschedulable(t.Context())
		if got := mustTask(t, f.st, big).UnschedulableReason; !strings.HasPrefix(got, "no eligible online worker: ") {
			t.Errorf("reason = %q, want the one for no eligible worker", got)
		}
	})
}
