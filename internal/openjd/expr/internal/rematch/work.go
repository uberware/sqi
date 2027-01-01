// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import "math"

// CheckInterval is how many steps an engine takes between calls to a Work's
// check function. A check can come late by one engine's granularity: one
// input position for the NFA (at most twice the program's length, plus one,
// and the capture copies of the threads that position starts), one program
// length for the backtracker and the one-pass matcher.
const CheckInterval = 4096

// searchSetupSteps is what each search is charged before it matches, for the
// work of starting one: a pooled machine or bit state, its queues and capture
// slices. On the NFA over 1 MB (go1.26.7, Apple M2 Max), a pattern that
// matches at every byte (x*, the empty pattern, \b, a) starts one search per
// byte, and each start costs 35-40 ns beyond its counted steps, about 11
// steps at the 3.5 ns per step of ordinary matching; FindAll and Split
// allocate a result per match on top, about 25 ns more. 16 covers the first
// and most of the second.
const searchSetupSteps = 16

// visitedWordsPerStep is how many words of its visited bits the backtracker
// clears for one step: clearing 256 bytes takes about as long as a step of
// matching (a few ns).
const visitedWordsPerStep = 64

// capIntsPerStep is how many capture-slice ints the engines fill or copy for
// one step. On the NFA (go1.26.7, Apple M2 Max), copying costs 0.14-0.25 ns
// an int, so 32 ints cost about one 3.5 ns step; at 32, patterns of 100 to
// 8,300 groups run at 4.1-7.8 ns a step against 2.8-5.8 for ordinary ones (a
// value of 16 overcharges: 2.3-3.2 ns). Where thousands of threads' slices
// outgrow the caches, memory speed sets the cost: about 20 ns a step with a
// 12 MB cache and dual-channel DDR4. A pattern with at most 14 groups (at most
// 30 ints, the whole match included) is charged nothing.
const capIntsPerStep = 32

// capSteps is what filling or copying a capture slice of ncap ints costs.
func capSteps(ncap int) int64 {
	return int64(ncap / capIntsPerStep)
}

// Work counts the steps matching takes and stops it when a check refuses.
//
// A step is one unit of matching work, at least one per program instruction
// an engine executes, so the count grows with the work done and is the same
// on every run of the same calls. One Work is passed to every call that
// draws on the same allowance; it is not safe for concurrent use.
type Work struct {
	steps int64                   // steps taken so far
	next  int64                   // steps at which check is next called
	check func(steps int64) error // nil: never stop
	err   error                   // the first error check returned
}

// NewWork returns a Work that calls check with the steps taken so far every
// CheckInterval steps and once at the end of each call. The first non-nil
// error check returns stops the call in progress, is returned by it, and is
// returned by every later call on the Work without matching. A nil check
// never stops matching; steps are still counted.
func NewWork(check func(steps int64) error) *Work {
	w := &Work{check: check, next: CheckInterval}
	if check == nil {
		w.next = math.MaxInt64
	}
	return w
}

// Steps returns the steps taken so far by every call on w.
func (w *Work) Steps() int64 {
	return w.steps
}

// Err returns the first error w's check returned, or nil.
func (w *Work) Err() error {
	return w.err
}

// spend adds n steps and reports whether matching must stop.
func (w *Work) spend(n int64) bool {
	w.steps += n
	return w.steps >= w.next && w.poll()
}

// refill is spend that also returns how many more steps the engine may take
// before the next check (meaningless if it must stop). It repeats spend's body
// rather than calling it, which keeps it within the inlining budget.
func (w *Work) refill(n int64) (room int64, stop bool) {
	w.steps += n
	stop = w.steps >= w.next && w.poll()
	return w.next - w.steps, stop
}

// poll calls check and reports whether matching must stop. Engines call it
// when steps reach next.
func (w *Work) poll() bool {
	if w.err != nil {
		return true
	}
	if w.check == nil {
		w.next = math.MaxInt64
		return false
	}
	if err := w.check(w.steps); err != nil {
		w.err = err
		return true
	}
	w.next = w.steps + CheckInterval
	return false
}

// finish is the check every public match method makes as it returns, so a
// call too short to reach a periodic check is still judged. It returns Err.
func (w *Work) finish() error {
	if w.err == nil && w.check != nil {
		w.poll()
	}
	return w.err
}
