// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"time"

	"github.com/uberware/sqi/internal/store"
)

// RetryPolicy is the resolved, effective retry configuration for a task.
type RetryPolicy struct {
	MaxAttempts  int           // total genuine tries before terminal-fail (>= 1)
	RetryDelay   time.Duration // backoff before re-queue (>= 0)
	FailureLimit int           // job-level ceiling; 0 = off

	WorkerFailureLimit    int           // failures by one worker before it is excluded from the job; 0 = off
	WorkerFailureCooldown time.Duration // how long an excluded worker stays excluded (>= 1m, <= WorkerFailureMaxCooldown)

	// WorkerFailureMaxCooldown caps the cooldown, both the first exclusion's
	// and as failed probes double it; 0 = no cap. It is the server's, carried
	// from the defaults: no job, queue or farm overrides it.
	WorkerFailureMaxCooldown time.Duration
}

// The bounds of a worker-failure cooldown, a server default or an override:
// MinWorkerFailureCooldown is also the shortest a resolved policy carries.
const (
	MinWorkerFailureCooldown = time.Minute
	MaxWorkerFailureCooldown = 24 * time.Hour
)

// normalizeWorkerFailure coerces the worker-failure fields of cfg: a limit of
// 0 and a quarantine count of 0 mean off and are kept, everything else out of
// range falls back to [DefaultConfig].
func normalizeWorkerFailure(cfg *Config) {
	d := DefaultConfig()
	if cfg.DefaultWorkerFailureLimit < 0 {
		cfg.DefaultWorkerFailureLimit = d.DefaultWorkerFailureLimit
	}
	if cfg.DefaultWorkerFailureCooldown < MinWorkerFailureCooldown {
		cfg.DefaultWorkerFailureCooldown = d.DefaultWorkerFailureCooldown
	}
	if cfg.WorkerFailureMaxCooldown < cfg.DefaultWorkerFailureCooldown {
		cfg.WorkerFailureMaxCooldown = max(d.WorkerFailureMaxCooldown, cfg.DefaultWorkerFailureCooldown)
	}
	if cfg.QuarantineJobs < 0 {
		cfg.QuarantineJobs = d.QuarantineJobs
	}
	if cfg.QuarantineWindow <= 0 {
		cfg.QuarantineWindow = d.QuarantineWindow
	}
	if cfg.QuarantineMaxFraction <= 0 || cfg.QuarantineMaxFraction > 1 {
		cfg.QuarantineMaxFraction = d.QuarantineMaxFraction
	}
}

// coalesceInt returns the first non-nil pointer's value, else def.
func coalesceInt(def int, vals ...*int) int {
	for _, v := range vals {
		if v != nil {
			return *v
		}
	}
	return def
}

// ResolveRetryPolicy computes the effective policy as the first non-nil of
// Job -> Queue -> Farm for each knob, falling back to the server default def.
// Out-of-range values are clamped to sane bounds as a last-line defense (the
// API layer rejects them at write time). Exported so the REST layer can
// report the resolved policy (effective_retry) a job runs under.
//
// It reads only the job's five retry overrides. The exclusion release pass
// resolves jobs read by [store.ExclusionStore.ListJobsWithExclusions], which
// fills only those (see [store.ExcludingJob]): a new job input read here must
// be added to that query and to the fake.
func ResolveRetryPolicy(job store.Job, queue store.Queue, farm store.Farm, def RetryPolicy) RetryPolicy {
	//nolint:gocritic,predeclared // max is a meaningful local variable name here
	max := coalesceInt(def.MaxAttempts, job.MaxAttempts, queue.MaxAttempts, farm.MaxAttempts)
	if max < 1 {
		max = 1
	}
	delaySec := coalesceInt(int(def.RetryDelay.Seconds()), job.RetryDelaySeconds, queue.RetryDelaySeconds, farm.RetryDelaySeconds)
	if delaySec < 0 {
		delaySec = 0
	}
	limit := coalesceInt(def.FailureLimit, job.FailureLimit, queue.FailureLimit, farm.FailureLimit)
	if limit < 0 {
		limit = 0
	}
	workerLimit := coalesceInt(def.WorkerFailureLimit, job.WorkerFailureLimit, queue.WorkerFailureLimit, farm.WorkerFailureLimit)
	if workerLimit < 0 {
		workerLimit = 0
	}
	cooldown := time.Duration(coalesceInt(int(def.WorkerFailureCooldown.Seconds()),
		job.WorkerFailureCooldownSeconds, queue.WorkerFailureCooldownSeconds, farm.WorkerFailureCooldownSeconds)) * time.Second
	if cooldown < MinWorkerFailureCooldown {
		cooldown = MinWorkerFailureCooldown
	}
	// An override above the server's maximum neither excludes for longer than
	// it nor makes a failed probe, whose doubling the maximum caps, shorten
	// the exclusion.
	if def.WorkerFailureMaxCooldown > 0 && cooldown > def.WorkerFailureMaxCooldown {
		cooldown = def.WorkerFailureMaxCooldown
	}
	return RetryPolicy{
		MaxAttempts:              max,
		RetryDelay:               time.Duration(delaySec) * time.Second,
		FailureLimit:             limit,
		WorkerFailureLimit:       workerLimit,
		WorkerFailureCooldown:    cooldown,
		WorkerFailureMaxCooldown: def.WorkerFailureMaxCooldown,
	}
}

// RetryDefaults returns the server-level fallback retry policy from config.
// Exported so the server can hand the same defaults to the REST layer for
// effective-policy reporting.
func (s *Scheduler) RetryDefaults() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:  s.cfg.DefaultMaxAttempts,
		RetryDelay:   s.cfg.RetryDelay,
		FailureLimit: s.cfg.DefaultFailureLimit,

		WorkerFailureLimit:       s.cfg.DefaultWorkerFailureLimit,
		WorkerFailureCooldown:    s.cfg.DefaultWorkerFailureCooldown,
		WorkerFailureMaxCooldown: s.cfg.WorkerFailureMaxCooldown,
	}
}
