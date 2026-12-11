// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import "sync"

// healthCache holds, per worker, the health reason the store holds for it as
// far as this scheduler knows, so a heartbeat can tell whether the reason it
// reports changes the stored one without reading the worker back. The zero
// value is empty and ready to use.
//
// Only the worker consumer writes a worker's health reason (a heartbeat
// stores the reason it reports, a registration clears it), and it handles one
// message at a time, so the cache follows the store as long as every one of
// those writes updates it: [Scheduler.handleWorkerHeartbeat] and
// [Scheduler.handleWorkerRegister]. A worker the scheduler deletes is
// dropped. One deleted elsewhere (the REST API) keeps its entry until it
// registers again, which sets it; [probeTimes] keeps such a worker's entry
// the same way.
type healthCache struct {
	mu sync.Mutex
	m  map[string]string
}

// swap records reason as workerID's reason and returns the one it replaced;
// known is false when the cache held none.
func (c *healthCache) swap(workerID, reason string) (prev string, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, known = c.m[workerID]
	if c.m == nil {
		c.m = make(map[string]string)
	}
	c.m[workerID] = reason
	return prev, known
}

// set records reason as workerID's reason.
func (c *healthCache) set(workerID, reason string) {
	c.swap(workerID, reason)
}

// drop forgets workerID, so its next heartbeat reads the stored reason.
func (c *healthCache) drop(workerID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, workerID)
}
