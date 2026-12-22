// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

const mib = int64(1) << 20

func recordPeak(t *testing.T, st store.Store, a store.TaskAttempt, peak int64) bool {
	t.Helper()
	recorded, err := st.RecordAttemptPeakMemory(t.Context(), a.ID, a.TaskID, peak)
	if err != nil {
		t.Fatalf("RecordAttemptPeakMemory(%s, %d): %v", a.ID, peak, err)
	}
	return recorded
}

func wantPeak(t *testing.T, what string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d MiB", what, fmtPeak(got), want/mib)
	}
}

func fmtPeak(p *int64) any {
	if p == nil {
		return "nil"
	}
	return *p / mib
}

func TestParity_RecordAttemptPeakMemory_RecordsAttemptAndJob(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning)
			if j := mustJob(t, st, g.Job.ID); j.PeakMemoryBytes != nil || j.PeakMemoryTaskID != "" {
				t.Fatalf("new job peak = (%v, %q), want none", fmtPeak(j.PeakMemoryBytes), j.PeakMemoryTaskID)
			}
			task := g.Tasks["a"][0]
			a := g.Attempts[task.ID]
			if mustAttempt(t, st, a.ID).PeakMemoryBytes != nil {
				t.Fatal("new attempt has a peak")
			}
			if !recordPeak(t, st, a, 300*mib) {
				t.Fatal("first report not recorded")
			}
			wantPeak(t, "attempt peak", mustAttempt(t, st, a.ID).PeakMemoryBytes, 300*mib)
			j := mustJob(t, st, g.Job.ID)
			p, peakTask := j.PeakMemoryBytes, j.PeakMemoryTaskID
			wantPeak(t, "job peak", p, 300*mib)
			if peakTask != task.ID {
				t.Errorf("job peak task = %q, want %q", peakTask, task.ID)
			}
		})
	}
}

func TestParity_RecordAttemptPeakMemory_RedeliveryKeepsFirst(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning)
			a := g.Attempts[g.Tasks["a"][0].ID]
			recordPeak(t, st, a, 300*mib)
			if recordPeak(t, st, a, 900*mib) {
				t.Error("a second report for the same attempt was recorded")
			}
			wantPeak(t, "attempt peak", mustAttempt(t, st, a.ID).PeakMemoryBytes, 300*mib)
			p := mustJob(t, st, g.Job.ID).PeakMemoryBytes
			wantPeak(t, "job peak", p, 300*mib)
		})
	}
}

func TestParity_RecordAttemptPeakMemory_JobKeepsHighestAndFirstOfTies(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning, store.TaskStatusRunning,
				store.TaskStatusRunning, store.TaskStatusRunning)
			tasks := g.Tasks["a"]
			steps := []struct {
				task     int
				peak     int64
				wantPeak int64
				wantTask int
			}{
				{0, 300 * mib, 300 * mib, 0},
				{1, 200 * mib, 300 * mib, 0}, // lower: job unchanged
				{2, 300 * mib, 300 * mib, 0}, // tie: the first stays
				{3, 301 * mib, 301 * mib, 3}, // higher: raised
			}
			for _, s := range steps {
				if !recordPeak(t, st, g.Attempts[tasks[s.task].ID], s.peak) {
					t.Fatalf("task %d: not recorded", s.task)
				}
				j := mustJob(t, st, g.Job.ID)
				p, peakTask := j.PeakMemoryBytes, j.PeakMemoryTaskID
				wantPeak(t, "job peak", p, s.wantPeak)
				if peakTask != tasks[s.wantTask].ID {
					t.Errorf("after task %d: job peak task = %q, want task %d", s.task, peakTask, s.wantTask)
				}
			}
		})
	}
}

func TestParity_RecordAttemptPeakMemory_ClosedAttemptStillRecords(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning)
			a := g.Attempts[g.Tasks["a"][0].ID]
			storetest.Complete(t, st, a, store.TaskStatusFailed)
			if !recordPeak(t, st, a, 512*mib) {
				t.Fatal("a closed attempt's peak was not recorded")
			}
			wantPeak(t, "attempt peak", mustAttempt(t, st, a.ID).PeakMemoryBytes, 512*mib)
			p := mustJob(t, st, g.Job.ID).PeakMemoryBytes
			wantPeak(t, "job peak", p, 512*mib)
		})
	}
}

func TestParity_RecordAttemptPeakMemory_UnknownTaskOrAttempt(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning, store.TaskStatusRunning)
			a := g.Attempts[g.Tasks["a"][0].ID]
			if _, err := st.RecordAttemptPeakMemory(ctx, a.ID, uuid.NewString(), mib); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("unknown task: err = %v, want ErrNotFound", err)
			}
			// An attempt that is not the named task's records nothing.
			other := g.Tasks["a"][1]
			if rec, err := st.RecordAttemptPeakMemory(ctx, a.ID, other.ID, mib); err != nil || rec {
				t.Errorf("another task's attempt = (%v, %v), want (false, nil)", rec, err)
			}
			if rec, err := st.RecordAttemptPeakMemory(ctx, uuid.NewString(), other.ID, mib); err != nil || rec {
				t.Errorf("unknown attempt = (%v, %v), want (false, nil)", rec, err)
			}
			if p := mustJob(t, st, g.Job.ID).PeakMemoryBytes; p != nil {
				t.Errorf("job peak = %v, want none", fmtPeak(p))
			}
		})
	}
}

func TestParity_RecordAttemptPeakMemory_NegativeIsAnError(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning)
			a := g.Attempts[g.Tasks["a"][0].ID]
			if _, err := st.RecordAttemptPeakMemory(t.Context(), a.ID, a.TaskID, -1); err == nil {
				t.Error("a negative peak was accepted")
			}
		})
	}
}

func TestParity_PeakMemoryReads(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			g := seedStepA(t, st, graphOpts{}, store.TaskStatusRunning, store.TaskStatusRunning)
			measured, unmeasured := g.Tasks["a"][0], g.Tasks["a"][1]
			recordPeak(t, st, g.Attempts[measured.ID], 64*mib)

			attempts, err := st.ListTaskAttempts(ctx, measured.ID)
			if err != nil || len(attempts) != 1 {
				t.Fatalf("ListTaskAttempts = (%d, %v), want 1", len(attempts), err)
			}
			wantPeak(t, "listed attempt peak", attempts[0].PeakMemoryBytes, 64*mib)
			latest, err := st.LatestTaskAttempt(ctx, measured.ID)
			if err != nil {
				t.Fatalf("LatestTaskAttempt: %v", err)
			}
			wantPeak(t, "latest attempt peak", latest.PeakMemoryBytes, 64*mib)

			// A task whose latest attempt has a peak but no progress snapshot is
			// still listed; one with neither is not.
			got, err := st.LatestAttemptProgress(ctx, []string{measured.ID, unmeasured.ID})
			if err != nil {
				t.Fatalf("LatestAttemptProgress: %v", err)
			}
			wantPeak(t, "task progress peak", got[measured.ID].PeakMemoryBytes, 64*mib)
			if p, ok := got[unmeasured.ID]; ok {
				t.Errorf("unmeasured task listed: %+v", p)
			}
		})
	}
}
