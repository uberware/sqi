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
// Both checks run in [Scheduler.leaseGatesPass], before the usage-pool and
// eligibility checks.

import (
	"context"
	"errors"
	"fmt"

	"github.com/uberware/sqi/internal/store"
)

// errPolicyBlocked is returned by the policy gate when a queue or farm
// concurrency limit prevents assignment. The task remains ready and is
// reconsidered on a later lease request.
var errPolicyBlocked = errors.New("assignment blocked by concurrency policy")

// policyGate checks per-queue and per-farm concurrency limits for the given
// job. It returns [errPolicyBlocked] if either limit is exceeded, or nil if
// the task is allowed to proceed to worker matching.
//
// queue is the job's queue; farm is the job's farm. The caller
// ([Scheduler.leaseGatesPass]) has already read both.
func policyGate(
	ctx context.Context,
	st store.Store,
	job store.Job,
	queue store.Queue,
	farm store.Farm,
) error {
	// ── 1. Per-queue limit ────────────────────────────────────────────────
	if active, full, err := queueLoad(ctx, st, job.QueueID, queue); err != nil {
		return err
	} else if full {
		return fmt.Errorf(
			"policy: queue %q at capacity (%d/%d active tasks): %w",
			queue.Name, active, queue.MaxConcurrentTasks, errPolicyBlocked,
		)
	}

	// ── 2. Per-farm limit ─────────────────────────────────────────────────
	if active, full, err := farmLoad(ctx, st, job.FarmID, farm); err != nil {
		return err
	} else if full {
		return fmt.Errorf(
			"policy: farm %q at capacity (%d/%d active tasks): %w",
			farm.Name, active, farm.MaxConcurrentTasks, errPolicyBlocked,
		)
	}

	return nil
}

// queueAtCapacity reports whether queue's concurrency limit is reached. A queue
// with no limit is never at capacity and no count is read.
func queueAtCapacity(ctx context.Context, st store.Store, queue store.Queue) (bool, error) {
	_, full, err := queueLoad(ctx, st, queue.ID, queue)
	return full, err
}

// farmAtCapacity reports whether farm's concurrency limit is reached. A farm
// with no limit is never at capacity and no count is read.
func farmAtCapacity(ctx context.Context, st store.Store, farm store.Farm) (bool, error) {
	_, full, err := farmLoad(ctx, st, farm.ID, farm)
	return full, err
}

// queueLoad returns the queue's active task count (0 when it has no limit and
// none was read) and whether that count has reached the limit.
func queueLoad(ctx context.Context, st store.Store, queueID string, queue store.Queue) (active int, full bool, err error) {
	if queue.MaxConcurrentTasks <= 0 {
		return 0, false, nil
	}
	active, err = st.CountActiveTasksInQueue(ctx, queueID)
	if err != nil {
		return 0, false, fmt.Errorf("policy: count active tasks in queue %q: %w", queueID, err)
	}
	return active, active >= queue.MaxConcurrentTasks, nil
}

// farmLoad is queueLoad for the farm.
func farmLoad(ctx context.Context, st store.Store, farmID string, farm store.Farm) (active int, full bool, err error) {
	if farm.MaxConcurrentTasks <= 0 {
		return 0, false, nil
	}
	active, err = st.CountActiveTasksInFarm(ctx, farmID)
	if err != nil {
		return 0, false, fmt.Errorf("policy: count active tasks in farm %q: %w", farmID, err)
	}
	return active, active >= farm.MaxConcurrentTasks, nil
}
