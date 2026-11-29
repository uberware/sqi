// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "time"

// PoolStats is a snapshot of one database connection pool.
type PoolStats struct {
	// Pool names the pool: "write", "read" or "lease".
	Pool string
	// MaxOpen is the pool's size limit.
	MaxOpen int
	// Open counts the connections now open, in use or idle.
	Open int
	// InUse counts the connections now checked out.
	InUse int
	// WaitCount is the number of times a caller waited for a connection since
	// the store opened, and WaitDuration the total time spent waiting.
	WaitCount    int64
	WaitDuration time.Duration
}

// PoolStatsProvider is implemented by a store that can report the state of
// its connection pools.
type PoolStatsProvider interface {
	PoolStats() []PoolStats
}
