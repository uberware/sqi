// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"testing"
	"time"
)

// TestRemainingTimeout: the process gets what is left of the onRun timeout
// once its expressions are resolved, never a fresh one, and a timeout that
// has already passed still stops it.
func TestRemainingTimeout(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name    string
		secs    int
		start   time.Time
		atLeast time.Duration
		atMost  time.Duration
	}{
		{"no timeout", 0, now.Add(-time.Hour), 0, 0},
		{"not started", 10, time.Time{}, 10 * time.Second, 10 * time.Second},
		{"started now", 10, now, 9 * time.Second, 10 * time.Second},
		{"resolution took 4s", 10, now.Add(-4 * time.Second), 5 * time.Second, 6 * time.Second},
		{"already passed", 10, now.Add(-time.Minute), time.Nanosecond, time.Nanosecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := remainingTimeout(tt.secs, tt.start)
			if got < tt.atLeast || got > tt.atMost {
				t.Errorf("remainingTimeout(%d, start) = %s, want between %s and %s", tt.secs, got, tt.atLeast, tt.atMost)
			}
		})
	}
}
