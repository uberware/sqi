// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"time"

	"github.com/uberware/sqi/internal/store"
)

// The bounds of a stall timeout, a server default or an override, other than 0,
// which turns stall detection off.
const (
	MinStallTimeout = time.Minute
	MaxStallTimeout = 24 * time.Hour
)

// ResolveStallTimeout is how long a task may run using under 1% of a core and
// writing no output before its worker kills and fails it, for a task of a job
// in queue and farm: the queue's value, else the farm's, else def (the server default).
// A nil value inherits and 0 turns stall detection off, so a queue's 0 turns it
// off under a farm that sets one, and a queue's value turns it on under a farm
// that has turned it off. There is no job or step level.
func ResolveStallTimeout(queue store.Queue, farm store.Farm, def time.Duration) time.Duration {
	timeout := def
	switch {
	case queue.StallTimeoutSeconds != nil:
		timeout = time.Duration(*queue.StallTimeoutSeconds) * time.Second
	case farm.StallTimeoutSeconds != nil:
		timeout = time.Duration(*farm.StallTimeoutSeconds) * time.Second
	}
	return max(timeout, 0)
}
