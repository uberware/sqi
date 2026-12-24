// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

// matcher.go implements worker-to-task eligibility checking.
//
// # Capability name conventions
//
// The OpenJD hostRequirements block declares requirements using dot-separated
// capability names. sqi defines the following well-known names; all others are
// treated as custom worker tag lookups via the "attr.worker.tag.<key>" prefix.
//
// Amount requirements (quantifiable, compared as float64):
//
//	amount.worker.vcpu            → worker.CPUCount
//	amount.worker.memory          → worker.RAMMb
//	amount.worker.gpu             → worker.GPUInfo.Count
//	amount.worker.gpu.memory      → worker.GPUInfo.VRAMMb (per-device; all GPUs assumed identical)
//	amount.worker.disk.scratch    → worker.ScratchGB
//	amount.worker.usagepool.<n>   → usage pool named n must have capacity
//
// gpu.memory matches against the per-device VRAM of a worker's homogeneous
// GPU pool (see [store.GPUInfo]). A worker with mixed GPU models should
// advertise the lowest per-device VRAM to avoid over-scheduling. Per-device
// heterogeneous matching is not supported.
//
// Attribute requirements (categorical, compared as strings):
//
//	attr.worker.os.family         → osFamily(worker.OS)  ("darwin" → "macos")
//	attr.worker.os.version        → worker.OSVersion
//	attr.worker.cpu.arch          → cpuArch(worker.Arch)  ("amd64" → "x86_64")
//	attr.worker.computelocation   → worker.ComputeLocation
//	attr.worker.tag.<key>         → worker.Tags[key]  (empty if absent)
//
// # Matching rules
//
// A worker is eligible for a task when all of the following hold:
//  1. Farm membership: worker.FarmID == "" (any farm) or worker.FarmID == job.FarmID
//  2. Queue affinity: worker.QueueIDs is empty (any queue) or contains job.QueueID
//  3. Compute-location affinity: step.ComputeLocation == "" (any) or matches worker.ComputeLocation
//  4. Amount requirements: all are satisfied by the worker's hardware values
//  5. Attribute requirements: all AnyOf/AllOf constraints are satisfied
//  6. Usage pool availability: all required pools have remaining capacity

import (
	"strconv"
	"strings"

	"github.com/uberware/sqi/internal/store"
)

// matchRejection describes why a worker failed eligibility. Its String form is
// the reason text returned by [WorkerEligibleWithReason].
type matchRejection int

const (
	rejectNone                 matchRejection = iota
	rejectFarm                                // worker not in the job's farm
	rejectQueue                               // worker queue affinity excludes this job's queue
	rejectComputeLocation                     // worker not in the required compute location
	rejectAmountRequirement                   // worker lacks required hardware capacity
	rejectAttributeRequirement                // worker missing required capability attribute
	rejectUsagePool                           // required usage pool is at capacity
)

func (r matchRejection) String() string {
	switch r {
	case rejectFarm:
		return "farm mismatch"
	case rejectQueue:
		return "queue affinity"
	case rejectComputeLocation:
		return "compute location mismatch"
	case rejectAmountRequirement:
		return "amount requirement not met"
	case rejectAttributeRequirement:
		return "attribute requirement not met"
	case rejectUsagePool:
		return "usage pool at capacity"
	default:
		return "eligible"
	}
}

// WorkerEligible reports whether worker w can run a task that belongs to step s
// and job j, given the current usage pool state.
//
// pools maps pool name → [store.UsagePool].
// activeCounts maps pool name → current active claim count.
//
// Both maps may be nil or empty when no usage pools exist.
func WorkerEligible(
	worker store.Worker,
	job store.Job,
	step store.Step,
	pools map[string]store.UsagePool,
	activeCounts map[string]int,
) bool {
	reason, ok := workerEligible(worker, job, step, pools, activeCounts)
	_ = reason // the rejection reason is only returned by WorkerEligibleWithReason
	return ok
}

// WorkerEligibleWithReason is the same as [WorkerEligible] but also returns a
// human-readable rejection reason for diagnostic logging.
func WorkerEligibleWithReason(
	worker store.Worker,
	job store.Job,
	step store.Step,
	pools map[string]store.UsagePool,
	activeCounts map[string]int,
) (reason string, eligible bool) {
	r, ok := workerEligible(worker, job, step, pools, activeCounts)
	return r.String(), ok
}

// workerEligible is the implementation shared by both exported wrappers.
func workerEligible(
	worker store.Worker,
	job store.Job,
	step store.Step,
	pools map[string]store.UsagePool,
	activeCounts map[string]int,
) (matchRejection, bool) {
	if r, ok := stepMatchesWorker(worker, job.FarmID, job.QueueID, step); !ok {
		return r, false
	}

	// ── 6. Usage pools ────────────────────────────────────────────────────────
	if _, blocked := firstBlockedPool(stepPools(step), pools, activeCounts); blocked {
		return rejectUsagePool, false
	}

	return rejectNone, true
}

// stepMatchesWorker is workerEligible's checks other than usage pools: farm,
// queue, compute location, host amounts and attributes, in that order.
func stepMatchesWorker(
	worker store.Worker,
	farmID, queueID string,
	step store.Step,
) (matchRejection, bool) {
	// ── 1. Farm membership ────────────────────────────────────────────────────
	// An empty worker FarmID means the worker is unaffiliated and accepts
	// tasks from any farm (analogous to how an empty scheduler FarmID means
	// "manage all farms"). A non-empty worker FarmID must match the job's farm.
	if !worker.InFarm(farmID) {
		return rejectFarm, false
	}

	// ── 2. Queue affinity ─────────────────────────────────────────────────────
	// A worker with no queue list accepts tasks from any queue in its farm.
	// A worker with a list takes only the queues it names.
	if !worker.ServesQueue(queueID) {
		return rejectQueue, false
	}

	// ── 3. Compute-location affinity ─────────────────────────────────────────
	if step.ComputeLocation != "" && step.ComputeLocation != worker.ComputeLocation {
		return rejectComputeLocation, false
	}

	// ── 4–5. Host requirements ────────────────────────────────────────────────
	if step.HostRequirements != nil {
		if r, ok := checkAmounts(step.HostRequirements.Amounts, worker); !ok {
			return r, false
		}
		if r, ok := checkAttributes(step.HostRequirements.Attributes, worker); !ok {
			return r, false
		}
	}

	return rejectNone, true
}

// ── Amount requirements ───────────────────────────────────────────────────────

// workerAmountValue maps well-known amount capability names to functions that
// read the corresponding integer value from a [store.Worker].
// Names not present in this map resolve to zero (treated as unsatisfied if a
// non-zero minimum is required).
var workerAmountValue = map[string]func(store.Worker) int{
	store.AmountVCPU:      func(w store.Worker) int { return w.CPUCount },
	store.AmountMemory:    func(w store.Worker) int { return w.RAMMb },
	store.AmountGPU:       func(w store.Worker) int { return w.GPUInfo.Count },
	store.AmountGPUMemory: func(w store.Worker) int { return w.GPUInfo.VRAMMb },
	store.AmountScratch:   func(w store.Worker) int { return w.ScratchGB },
}

// checkAmounts evaluates all amount requirements against the worker's hardware
// values, returning the first rejection reason encountered.
// Usage pool requirements (prefixed "amount.worker.usagepool.") are handled
// separately by [firstBlockedPool] and skipped here.
func checkAmounts(
	amts []store.StepAmountRequirement,
	worker store.Worker,
) (matchRejection, bool) {
	for _, req := range amts {
		// Usage pool amounts are handled by firstBlockedPool. Capability names are
		// case-insensitive (OpenJD jobtemplate-2023-09), so match the prefix and
		// look up the well-known name case-insensitively.
		if hasPrefixFold(req.Name, "amount.worker.usagepool.") {
			continue
		}

		fn, known := workerAmountValue[strings.ToLower(req.Name)]
		var val int
		if known {
			val = fn(worker)
		}
		// Unknown amount names are treated as zero — if the requirement has a
		// min > 0, the worker fails.

		if !satisfiesAmount(req, val) {
			return rejectAmountRequirement, false
		}
	}
	return rejectNone, true
}

// satisfiesAmount returns true when workerVal is within the [Min, Max] range
// declared by req. Nil bounds are treated as unbounded.
func satisfiesAmount(req store.StepAmountRequirement, workerVal int) bool {
	fval := float64(workerVal)

	if req.Min != nil {
		minVal, err := strconv.ParseFloat(*req.Min, 64)
		if err != nil || fval < minVal {
			return false
		}
	}
	if req.Max != nil {
		maxVal, err := strconv.ParseFloat(*req.Max, 64)
		if err != nil || fval > maxVal {
			return false
		}
	}
	return true
}

// ── Attribute requirements ────────────────────────────────────────────────────

// workerAttributeValue returns the value of the named attribute on worker.
// Handles well-known names and falls back to the worker's Tags map for custom
// attributes declared via the "attr.worker.tag.<key>" convention.
// Capability names are case-insensitive in full (OpenJD jobtemplate-2023-09), so
// the well-known names, the tag namespace prefix and the tag key are all matched
// case-insensitively.
func workerAttributeValue(worker store.Worker, name string) string {
	switch strings.ToLower(name) {
	case "attr.worker.os.family":
		return osFamily(worker.OS)
	case "attr.worker.os.version":
		return worker.OSVersion
	case "attr.worker.cpu.arch":
		return cpuArch(worker.Arch)
	case "attr.worker.computelocation":
		return worker.ComputeLocation
	default:
		if key, ok := cutPrefixFold(name, "attr.worker.tag."); ok {
			v, _ := tagValueFold(worker.Tags, key)
			return v
		}
		return ""
	}
}

// osFamily translates a worker's self-reported OS into the token OpenJD's
// reserved attr.worker.os.family attribute is spelled with.
//
// The worker reports runtime.GOOS (internal/worker/capabilities, probe.OS).
// GOOS agrees with the specification on "linux" and "windows", but says
// "darwin" where the specification says "macos". The template validator
// accepts only {linux, windows, macos} (internal/openjd's
// reservedAttributeAllowed), so "macos" is the only spelling a template can
// carry for a Mac and "darwin" is mapped to it.
//
// The mapping is one-way: this attribute carries the specification's family,
// so "darwin" in a requirement does not match. A template that wants the GOOS
// spelling uses attr.worker.tag.os, which capabilities.Detect populates
// verbatim.
//
// The normalization happens here and not at registration because
// store.Worker.OS is surfaced raw in the REST API, the web UI and
// `sqi-worker capabilities`, and is copied into the "os" capability tag.
func osFamily(workerOS string) string {
	family := strings.ToLower(workerOS)
	if family == "darwin" {
		return "macos"
	}
	return family
}

// cpuArch translates a worker's self-reported CPU architecture into the token
// OpenJD's reserved attr.worker.cpu.arch attribute is spelled with.
//
// The worker reports runtime.GOARCH, which says "amd64" where the
// specification says "x86_64" and agrees on "arm64". internal/openjd validates
// the attribute against {x86_64, arm64}.
//
// An unreported architecture stays "" and matches nothing, so x86_64 work is
// never dispatched to a host of unknown architecture. The mapping is one-way,
// for [osFamily]'s reason: "amd64" in a requirement does not match.
func cpuArch(workerArch string) string {
	arch := strings.ToLower(workerArch)
	if arch == "amd64" {
		return "x86_64"
	}
	return arch
}

// tagValueFold returns the value of the worker tag whose key matches key
// case-insensitively, and whether there is one. An exact match is preferred;
// otherwise keys are compared with EqualFold.
func tagValueFold(tags map[string]string, key string) (string, bool) {
	if v, ok := tags[key]; ok {
		return v, true
	}
	for k, v := range tags {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

// hasPrefixFold reports whether s begins with prefix, compared case-insensitively.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// cutPrefixFold removes a case-insensitive prefix from s, returning the remainder
// (with its original case preserved) and whether the prefix was present.
func cutPrefixFold(s, prefix string) (string, bool) {
	if hasPrefixFold(s, prefix) {
		return s[len(prefix):], true
	}
	return "", false
}

// checkAttributes evaluates all attribute requirements against the worker,
// returning the first rejection reason encountered.
func checkAttributes(attrs []store.StepAttributeRequirement, worker store.Worker) (matchRejection, bool) {
	for _, req := range attrs {
		val := workerAttributeValue(worker, req.Name)

		if len(req.AnyOf) > 0 {
			matched := false
			for _, accepted := range req.AnyOf {
				if strings.EqualFold(val, accepted) {
					matched = true
					break
				}
			}
			if !matched {
				return rejectAttributeRequirement, false
			}
		}

		for _, required := range req.AllOf {
			if !strings.EqualFold(val, required) {
				return rejectAttributeRequirement, false
			}
		}
	}
	return rejectNone, true
}

// ── Usage pool requirements ───────────────────────────────────────────────────

// firstBlockedPool returns the lowercased name of the first pool in poolNames
// that is not configured or is at capacity, and true; or "" and false when
// none is. A pool is at capacity when its active claim count has reached
// MaxConcurrent, which is unlimited when <= 0; a pool not found in pools is
// treated as having zero capacity, blocking assignment.
func firstBlockedPool(
	poolNames []string,
	pools map[string]store.UsagePool,
	activeCounts map[string]int,
) (string, bool) {
	for _, name := range poolNames {
		// pools and activeCounts are keyed by lowercased pool name (see
		// buildUsageContext); pool names are case-insensitive per OpenJD.
		lk := strings.ToLower(name)
		pool, ok := pools[lk]
		if !ok {
			// Pool not configured — treat as at capacity to prevent over-subscription.
			return lk, true
		}
		if pool.MaxConcurrent <= 0 {
			continue
		}
		if activeCounts[lk] >= pool.MaxConcurrent {
			return lk, true
		}
	}
	return "", false
}
