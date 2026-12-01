// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/uberware/sqi/internal/scheduler"
)

// Bounds of worker_failure_cooldown_seconds: the scheduler's.
const (
	minWorkerFailureCooldownSeconds = int(scheduler.MinWorkerFailureCooldown / time.Second)
	maxWorkerFailureCooldownSeconds = int(scheduler.MaxWorkerFailureCooldown / time.Second)
)

// validateRetryOverrides checks the optional retry-policy and worker-failure
// override fields shared by farm/queue/job/product writes and job submission.
// Bounds mirror the server-level config validation (internal/config):
// max_attempts >= 1, retry_delay_seconds >= 0, failure_limit >= 0 (an
// explicit 0 disables an inherited limit), worker_failure_limit >= 0 (0 turns
// exclusion off) and worker_failure_cooldown_seconds within the scheduler's
// cooldown bounds. Nil means "inherit" and is always valid. Returns "" when
// valid, else the problem detail for a 400 response.
func validateRetryOverrides(maxAttempts, retryDelaySeconds, failureLimit, workerFailureLimit, workerFailureCooldownSeconds *int) string {
	switch {
	case maxAttempts != nil && *maxAttempts < 1:
		return "max_attempts must be >= 1"
	case retryDelaySeconds != nil && *retryDelaySeconds < 0:
		return "retry_delay_seconds must be >= 0"
	case failureLimit != nil && *failureLimit < 0:
		return "failure_limit must be >= 0 (0 disables an inherited limit)"
	case workerFailureLimit != nil && *workerFailureLimit < 0:
		return "worker_failure_limit must be >= 0 (0 turns exclusion off)"
	case workerFailureCooldownSeconds != nil &&
		(*workerFailureCooldownSeconds < minWorkerFailureCooldownSeconds || *workerFailureCooldownSeconds > maxWorkerFailureCooldownSeconds):
		return fmt.Sprintf("worker_failure_cooldown_seconds must be between %d and %d",
			minWorkerFailureCooldownSeconds, maxWorkerFailureCooldownSeconds)
	}
	return ""
}

// Bounds of stall_timeout_seconds on a farm or queue: 0 turns stall detection
// off, otherwise the value must lie within these.
const (
	minStallTimeoutSeconds = 60
	maxStallTimeoutSeconds = 86400
)

// validateStallTimeout checks the optional stall_timeout_seconds field of a
// farm or queue write. Nil means "inherit" and is valid, 0 means off, and
// anything else must be within [minStallTimeoutSeconds, maxStallTimeoutSeconds].
// Returns "" when valid, else the problem detail for a 400 response.
func validateStallTimeout(v *int) string {
	if v == nil || *v == 0 {
		return ""
	}
	if *v < minStallTimeoutSeconds || *v > maxStallTimeoutSeconds {
		return fmt.Sprintf("stall_timeout_seconds must be 0 (off) or between %d and %d",
			minStallTimeoutSeconds, maxStallTimeoutSeconds)
	}
	return ""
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
