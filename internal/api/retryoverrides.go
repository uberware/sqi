// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
)

// Bounds of worker_failure_cooldown_seconds and of a non-zero
// stall_timeout_seconds: the scheduler's.
const (
	minWorkerFailureCooldownSeconds = int(scheduler.MinWorkerFailureCooldown / time.Second)
	maxWorkerFailureCooldownSeconds = int(scheduler.MaxWorkerFailureCooldown / time.Second)
	minStallTimeoutSeconds          = int(scheduler.MinStallTimeout / time.Second)
	maxStallTimeoutSeconds          = int(scheduler.MaxStallTimeout / time.Second)
)

// validateRetryOverrides checks the optional retry-policy, worker-failure and
// stall-timeout override fields shared by farm/queue/job/product writes and
// job submission. Bounds mirror the server-level config validation
// (internal/config): max_attempts >= 1, retry_delay_seconds >= 0,
// failure_limit >= 0 (an explicit 0 disables an inherited limit),
// worker_failure_limit >= 0 (0 turns exclusion off),
// worker_failure_cooldown_seconds within the scheduler's cooldown bounds, and
// stall_timeout_seconds 0 (off) or within the scheduler's stall-timeout
// bounds. Only a farm or queue has a stall timeout; the other callers pass nil.
// Nil means "inherit" and is always valid. Returns "" when valid, else the
// problem detail for a 400 response.
func validateRetryOverrides(maxAttempts, retryDelaySeconds, failureLimit, workerFailureLimit, workerFailureCooldownSeconds, stallTimeoutSeconds *int) string {
	switch {
	case maxAttempts != nil && *maxAttempts < 1:
		return "max_attempts must be >= 1"
	case retryDelaySeconds != nil && *retryDelaySeconds < 0:
		return "retry_delay_seconds must be >= 0"
	case failureLimit != nil && *failureLimit < 0:
		return "failure_limit must be >= 0 (0 disables an inherited limit)"
	case workerFailureLimit != nil && *workerFailureLimit < 0:
		return "worker_failure_limit must be >= 0 (0 turns exclusion off)"
	case outOfRange(workerFailureCooldownSeconds, minWorkerFailureCooldownSeconds, maxWorkerFailureCooldownSeconds):
		return fmt.Sprintf("worker_failure_cooldown_seconds must be between %d and %d",
			minWorkerFailureCooldownSeconds, maxWorkerFailureCooldownSeconds)
	case outOfRange(stallTimeoutSeconds, minStallTimeoutSeconds, maxStallTimeoutSeconds) && *stallTimeoutSeconds != 0:
		return fmt.Sprintf("stall_timeout_seconds must be 0 (off) or between %d and %d",
			minStallTimeoutSeconds, maxStallTimeoutSeconds)
	}
	return ""
}

// outOfRange reports whether v is set and outside [lo, hi].
func outOfRange(v *int, lo, hi int) bool {
	return v != nil && (*v < lo || *v > hi)
}

// intQueryParam names an optional integer query parameter and where
// [parseOptionalIntsQuery] stores it.
type intQueryParam struct {
	name string
	dst  **int
}

// parseOptionalIntsQuery reads each optional integer query parameter into its
// destination. An absent parameter leaves it nil ("inherit"); a present but
// non-integer one is a client error, so a typo cannot submit a job with
// different behavior than the caller intended.
// Returns the problem detail for a 400 response, or "" when valid.
func parseOptionalIntsQuery(q url.Values, params ...intQueryParam) string {
	for _, p := range params {
		raw := q.Get(p.name)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil {
			return p.name + " must be an integer"
		}
		*p.dst = &n
	}
	return ""
}

// retryOverridesJSON is the five optional retry-policy and worker-failure
// overrides a farm, queue or job carries. It is embedded, so the keys stay
// flat in every request and response. Nil means inherit.
type retryOverridesJSON struct {
	MaxAttempts                  *int `json:"max_attempts,omitempty"`
	RetryDelaySeconds            *int `json:"retry_delay_seconds,omitempty"`
	FailureLimit                 *int `json:"failure_limit,omitempty"`
	WorkerFailureLimit           *int `json:"worker_failure_limit,omitempty"`
	WorkerFailureCooldownSeconds *int `json:"worker_failure_cooldown_seconds,omitempty"`
}

// validate checks the overrides with validateRetryOverrides; stallTimeoutSeconds
// is nil where the caller has no stall field.
func (o retryOverridesJSON) validate(stallTimeoutSeconds *int) string {
	return validateRetryOverrides(o.MaxAttempts, o.RetryDelaySeconds, o.FailureLimit,
		o.WorkerFailureLimit, o.WorkerFailureCooldownSeconds, stallTimeoutSeconds)
}

// applyFarm and applyQueue copy the overrides onto a row being written.
func (o retryOverridesJSON) applyFarm(f *store.Farm) {
	f.MaxAttempts, f.RetryDelaySeconds, f.FailureLimit = o.MaxAttempts, o.RetryDelaySeconds, o.FailureLimit
	f.WorkerFailureLimit, f.WorkerFailureCooldownSeconds = o.WorkerFailureLimit, o.WorkerFailureCooldownSeconds
}

func (o retryOverridesJSON) applyQueue(q *store.Queue) {
	q.MaxAttempts, q.RetryDelaySeconds, q.FailureLimit = o.MaxAttempts, o.RetryDelaySeconds, o.FailureLimit
	q.WorkerFailureLimit, q.WorkerFailureCooldownSeconds = o.WorkerFailureLimit, o.WorkerFailureCooldownSeconds
}
