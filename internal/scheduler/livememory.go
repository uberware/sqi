// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"maps"
	"sync"
	"time"
)

// liveMemory holds the memory each worker's last heartbeat reported for its
// running tasks. It lives only in this process: after a restart or a failover
// it is empty until the workers' next heartbeats.
type liveMemory struct {
	mu      sync.Mutex
	workers map[string]memoryReport
	pruned  time.Time // time of the report that last dropped old entries
}

// liveMemoryKept is how old a worker's last report may be before it is dropped,
// so that entries of workers that are gone do not accumulate.
const liveMemoryKept = time.Hour

type memoryReport struct {
	tasks map[string]int64
	at    time.Time
}

// record replaces workerID's figures with tasks, sent at at. A report older
// than the one held is ignored, as is one longer than any worker can hold,
// leaving the last to go stale.
func (m *liveMemory) record(workerID string, tasks map[string]int64, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(tasks) > maxReportedAttempts || at.Before(m.workers[workerID].at) {
		return
	}
	if m.workers == nil {
		m.workers = map[string]memoryReport{}
	}
	m.workers[workerID] = memoryReport{tasks: tasks, at: at}
	if at.Sub(m.pruned) > liveMemoryKept {
		m.pruned = at
		maps.DeleteFunc(m.workers, func(_ string, r memoryReport) bool { return at.Sub(r.at) > liveMemoryKept })
	}
}

// get returns the figure for taskID on workerID, if its report is no older
// than maxAge at now.
func (m *liveMemory) get(workerID, taskID string, now time.Time, maxAge time.Duration) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.workers[workerID]
	n, ok := r.tasks[taskID]
	if !ok || n < 0 || now.Sub(r.at) > maxAge {
		return 0, false
	}
	return n, true
}

// TaskMemory returns the memory, in bytes, that workerID's last heartbeat
// reported for taskID. ok is false when it reported none, or the heartbeat is
// older than the heartbeat timeout.
func (s *Scheduler) TaskMemory(workerID, taskID string) (bytes int64, ok bool) {
	return s.memory.get(workerID, taskID, time.Now(), s.cfg.WorkerTimeout)
}
