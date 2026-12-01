// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

//nolint:modernize // ptr helper is more readable than *new(int) wrapper
func ptr(n int) *int { return &n }

func TestResolveRetryPolicy_Precedence(t *testing.T) {
	def := RetryPolicy{MaxAttempts: 3, RetryDelay: 30 * time.Second, FailureLimit: 0}
	tests := []struct {
		name             string
		job              store.Job
		queue            store.Queue
		farm             store.Farm
		wantMax, wantLim int
		wantDelay        time.Duration
	}{
		{"all inherit", store.Job{}, store.Queue{}, store.Farm{}, 3, 0, 30 * time.Second},
		//nolint:modernize // ptr is more readable than new()
		{"farm overrides", store.Job{}, store.Queue{}, store.Farm{MaxAttempts: ptr(5)}, 5, 0, 30 * time.Second},
		//nolint:modernize // ptr is more readable than new()
		{"queue beats farm", store.Job{}, store.Queue{MaxAttempts: ptr(4)}, store.Farm{MaxAttempts: ptr(5)}, 4, 0, 30 * time.Second},
		//nolint:modernize // ptr is more readable than new()
		{"job beats all", store.Job{MaxAttempts: ptr(2)}, store.Queue{MaxAttempts: ptr(4)}, store.Farm{MaxAttempts: ptr(5)}, 2, 0, 30 * time.Second},
		//nolint:modernize // ptr is more readable than new()
		{"delay + limit from job", store.Job{RetryDelaySeconds: ptr(10), FailureLimit: ptr(25)}, store.Queue{}, store.Farm{}, 3, 25, 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveRetryPolicy(tt.job, tt.queue, tt.farm, def)
			if got.MaxAttempts != tt.wantMax || got.FailureLimit != tt.wantLim || got.RetryDelay != tt.wantDelay {
				t.Fatalf("got %+v want max=%d lim=%d delay=%s", got, tt.wantMax, tt.wantLim, tt.wantDelay)
			}
		})
	}
}

func TestResolveRetryPolicy_WorkerFailure(t *testing.T) {
	def := RetryPolicy{MaxAttempts: 3, WorkerFailureLimit: 2, WorkerFailureCooldown: 10 * time.Minute, WorkerFailureMaxCooldown: 4 * time.Hour}
	tests := []struct {
		name      string
		job       store.Job
		queue     store.Queue
		farm      store.Farm
		wantLimit int
		wantCool  time.Duration
	}{
		{"default", store.Job{}, store.Queue{}, store.Farm{}, 2, 10 * time.Minute},
		{"farm", store.Job{}, store.Queue{}, store.Farm{WorkerFailureLimit: new(4), WorkerFailureCooldownSeconds: new(900)}, 4, 15 * time.Minute},
		{"queue beats farm", store.Job{}, store.Queue{WorkerFailureLimit: new(5), WorkerFailureCooldownSeconds: new(120)}, store.Farm{WorkerFailureLimit: new(4), WorkerFailureCooldownSeconds: new(900)}, 5, 2 * time.Minute},
		{"job beats queue", store.Job{WorkerFailureLimit: new(7), WorkerFailureCooldownSeconds: new(300)}, store.Queue{WorkerFailureLimit: new(5), WorkerFailureCooldownSeconds: new(120)}, store.Farm{}, 7, 5 * time.Minute},
		{"explicit zero on job beats farm", store.Job{WorkerFailureLimit: new(0)}, store.Queue{}, store.Farm{WorkerFailureLimit: new(2)}, 0, 10 * time.Minute},
		{"negative limit clamps to 0", store.Job{WorkerFailureLimit: new(-3)}, store.Queue{}, store.Farm{}, 0, 10 * time.Minute},
		{"cooldown clamps to 1m", store.Job{WorkerFailureCooldownSeconds: new(5)}, store.Queue{}, store.Farm{}, 2, time.Minute},
		{"cooldown above the maximum clamps to it", store.Job{WorkerFailureCooldownSeconds: new(86400)}, store.Queue{}, store.Farm{}, 2, 4 * time.Hour},
		{"farm cooldown above the maximum clamps to it", store.Job{}, store.Queue{}, store.Farm{WorkerFailureCooldownSeconds: new(43200)}, 2, 4 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveRetryPolicy(tt.job, tt.queue, tt.farm, def)
			if got.WorkerFailureLimit != tt.wantLimit || got.WorkerFailureCooldown != tt.wantCool {
				t.Fatalf("got limit=%d cooldown=%v, want %d %v", got.WorkerFailureLimit, got.WorkerFailureCooldown, tt.wantLimit, tt.wantCool)
			}
			if got.WorkerFailureMaxCooldown != def.WorkerFailureMaxCooldown {
				t.Fatalf("max cooldown = %v, want the default's %v", got.WorkerFailureMaxCooldown, def.WorkerFailureMaxCooldown)
			}
		})
	}
}

func TestRetryDefaults_CarriesWorkerFailure(t *testing.T) {
	s := &Scheduler{cfg: Config{DefaultWorkerFailureLimit: 3, DefaultWorkerFailureCooldown: 7 * time.Minute, WorkerFailureMaxCooldown: 2 * time.Hour}}
	got := s.RetryDefaults()
	if got.WorkerFailureLimit != 3 || got.WorkerFailureCooldown != 7*time.Minute || got.WorkerFailureMaxCooldown != 2*time.Hour {
		t.Fatalf("got %+v", got)
	}
}
