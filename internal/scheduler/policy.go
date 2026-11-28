// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// policy.go implements queue- and farm-level concurrency policy evaluation.
//
// Before a task is assigned to a worker the scheduler evaluates two policy
// gates in order:
//
//  1. Queue policy: the target job's queue may define a MaxConcurrentTasks
//     limit. If the number of tasks already in 'assigned' or 'running' state
//     for that queue has reached the limit, the task is deferred.
//
//  2. Farm policy: the farm itself may define a MaxConcurrentTasks limit that
//     caps total active tasks across all queues. If the farm-wide active count
//     has reached the limit, the task is deferred.
//
// A limit of 0 means unlimited for both queue and farm.
//
// The lease walk ([leaseWalk.judgeRow]) runs both checks, once per queue and
// per farm in a walk, before the usage-pool checks. They are early filters:
// [store.TaskStore.LeaseTask] re-checks both caps when it leases.

import (
	"context"
	"fmt"

	"github.com/uberware/sqi/internal/store"
)

// queueAtCapacity reports whether queue's concurrency limit is reached. A queue
// with no limit is never at capacity and no count is read.
func queueAtCapacity(ctx context.Context, st store.Store, queue store.Queue) (bool, error) {
	if queue.MaxConcurrentTasks <= 0 {
		return false, nil
	}
	active, err := st.CountActiveTasksInQueue(ctx, queue.ID)
	if err != nil {
		return false, fmt.Errorf("policy: count active tasks in queue %q: %w", queue.ID, err)
	}
	return active >= queue.MaxConcurrentTasks, nil
}

// farmAtCapacity reports whether farm's concurrency limit is reached. A farm
// with no limit is never at capacity and no count is read.
func farmAtCapacity(ctx context.Context, st store.Store, farm store.Farm) (bool, error) {
	if farm.MaxConcurrentTasks <= 0 {
		return false, nil
	}
	active, err := st.CountActiveTasksInFarm(ctx, farm.ID)
	if err != nil {
		return false, fmt.Errorf("policy: count active tasks in farm %q: %w", farm.ID, err)
	}
	return active >= farm.MaxConcurrentTasks, nil
}
