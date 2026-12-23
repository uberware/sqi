// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

func TestReadyStepCursor_Compare(t *testing.T) {
	created := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	base := store.ReadyStepCursor{
		JobPriority: 50, JobCreatedAt: created, JobID: "job-b", StepOrder: 1, StepID: "step-b",
	}
	// Each case after the two equal ones ranks after base by one key, with every
	// key below it ranking before, so it fails if the keys are weighed out of
	// order.
	cases := []struct {
		name  string
		other store.ReadyStepCursor
		want  int // base compared with other
	}{
		{"equal", base, 0},
		{"equal instant in another zone", store.ReadyStepCursor{
			JobPriority: 50, JobCreatedAt: created.In(time.FixedZone("x", 3600)), JobID: "job-b", StepOrder: 1, StepID: "step-b",
		}, 0},
		{"lower priority is later", store.ReadyStepCursor{
			JobPriority: 49, JobCreatedAt: created.Add(-time.Hour), JobID: "job-a", StepOrder: 0, StepID: "step-a",
		}, -1},
		{"younger job is later", store.ReadyStepCursor{
			JobPriority: 50, JobCreatedAt: created.Add(time.Nanosecond), JobID: "job-a", StepOrder: 0, StepID: "step-a",
		}, -1},
		{"higher job ID is later", store.ReadyStepCursor{
			JobPriority: 50, JobCreatedAt: created, JobID: "job-c", StepOrder: 0, StepID: "step-a",
		}, -1},
		{"higher step order is later", store.ReadyStepCursor{
			JobPriority: 50, JobCreatedAt: created, JobID: "job-b", StepOrder: 2, StepID: "step-a",
		}, -1},
		{"higher step ID is later", store.ReadyStepCursor{
			JobPriority: 50, JobCreatedAt: created, JobID: "job-b", StepOrder: 1, StepID: "step-c",
		}, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := base.Compare(tc.other); got != tc.want {
				t.Errorf("base.Compare(other) = %d, want %d", got, tc.want)
			}
			if got := tc.other.Compare(base); got != -tc.want {
				t.Errorf("other.Compare(base) = %d, want %d", got, -tc.want)
			}
		})
	}
}
