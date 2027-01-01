// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import (
	"math"
	"strings"
	"testing"
	"time"
)

// alternation returns n two-rune branches, each starting with its own
// non-ASCII rune, so an NFA search starts n threads at every position.
func alternation(n int) string {
	var sb strings.Builder
	sb.WriteString("(?:")
	for i := range n {
		if i > 0 {
			sb.WriteByte('|')
		}
		sb.WriteRune(rune(0x100 + i))
		sb.WriteByte('b')
	}
	sb.WriteByte(')')
	return sb.String()
}

// executeSteps runs one doExecute with ncap capture slots on a fresh Work and
// returns its steps and result.
func executeSteps(re *Regexp, s string, ncap int) (int64, []int) {
	w := NewWork(nil)
	got := re.doExecute(w, nil, nil, s, 0, ncap, nil)
	return w.Steps(), got
}

// TestWork_ChargesCaptureCopies pins what a search pays for its capture
// slices. The same search run with every capture slot and with none takes
// the same path through the same program, so the difference in steps is the
// capture charge alone: capSteps(ncap) for each slice the engine fills or
// copies whole.
func TestWork_ChargesCaptureCopies(t *testing.T) {
	const groups = 63 // 128 capture slots
	captures := strings.Repeat("()", groups)
	ncap := 2 * (groups + 1)
	per := capSteps(ncap)
	if per == 0 {
		t.Fatalf("capSteps(%d) = 0; the test needs a charged size", ncap)
	}
	tests := []struct {
		name    string
		pattern string
		subject string
		engine  engine
		match   bool
		// slices is how many whole capture slices the search fills or copies.
		slices int64
		// path is the steps recording captures adds to the search itself: the
		// backtracker pushes and pops a job to restore each capture it records
		// (two per group at each of 1,001 start positions here).
		path int64
	}{
		// doExecute: the result slice is filled once and copied out once.
		{"one-pass", "^" + captures + "a*b$", strings.Repeat("a", 5000) + "b", engineOnePass, true, 2, 0},
		// reset fills two slices; nothing matches, so nothing is copied.
		{"backtracker", captures + "[xy]Q", strings.Repeat("a", 1000), engineBacktrack, false, 3, 2 * groups * 1001},
		// One thread started, so one copy, at each of the 5,001 positions.
		{"nfa no match", captures + "[xy]Q", strings.Repeat("a", 5000), engineNFA, false, 2 + 5001, 0},
		// Threads start at the 5,003 positions up to the end, and the match
		// is copied once.
		{"nfa match", captures + "[xy]Q", strings.Repeat("a", 5000) + "xQ", engineNFA, true, 2 + 5003 + 1, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			re := mustCompile(t, tc.pattern)
			if got := engineFor(re, tc.subject); got != tc.engine {
				t.Fatalf("engine = %s, want %s", got, tc.engine)
			}
			with, loc := executeSteps(re, tc.subject, ncap)
			without, _ := executeSteps(re, tc.subject, 0)
			if (loc != nil) != tc.match {
				t.Fatalf("matched = %v, want %v", loc != nil, tc.match)
			}
			if got, want := with-without, tc.slices*per+tc.path; got != want {
				t.Errorf("capture charge = %d steps (%d with, %d without), want %d (%d slices x %d)",
					got, with, without, want, tc.slices, per)
			}
		})
	}
}

// TestWork_OrdinaryCapturesAreFree pins that patterns with at most 14 groups
// (30 ints, the whole match included) pay nothing for their capture slices.
func TestWork_OrdinaryCapturesAreFree(t *testing.T) {
	if got := capSteps(2 * 16); got != 1 {
		t.Errorf("capSteps(32) = %d, want 1", got)
	}
	if got := capSteps(2 * 15); got != 0 {
		t.Errorf("capSteps(30) = %d, want 0", got)
	}
}

// findAll and findFirst are the calls nsPerStep times.
func findAll(re *Regexp, s string) func(*Work) error {
	return func(w *Work) error {
		_, err := re.FindAllStringSubmatch(w, s, -1)
		return err
	}
}

func findFirst(re *Regexp, s string) func(*Work) error {
	return func(w *Work) error {
		_, err := re.FindStringSubmatchIndex(w, s)
		return err
	}
}

// nsPerStep times call, best of three, and divides by its steps.
func nsPerStep(t *testing.T, call func(*Work) error) (float64, int64) {
	t.Helper()
	best := time.Duration(math.MaxInt64)
	var steps int64
	for range 3 {
		w := NewWork(nil)
		start := time.Now()
		err := call(w)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		best = min(best, elapsed)
		steps = w.Steps()
	}
	return float64(best.Nanoseconds()) / float64(steps), steps
}

// nsPerBareCopy times, best of three, copying one slice of ncap ints into each
// of n others in turn, as a search keeping n such slices does, and returns the
// time for each 32 ints. The 32 must not come from capSteps: a baseline divided
// by the charge under test would grow with an undercharge and hide it.
func nsPerBareCopy(ncap, n int) float64 {
	src := make([]int, ncap)
	slices := make([][]int, n)
	for i := range slices {
		slices[i] = make([]int, ncap)
	}
	const total = 1 << 27 // ints copied in each timing
	rounds := max(1, total/(ncap*n))
	best := time.Duration(math.MaxInt64)
	for range 3 {
		start := time.Now()
		for range rounds {
			for _, dst := range slices {
				copy(dst, src)
			}
		}
		best = min(best, time.Since(start))
	}
	return float64(best.Nanoseconds()) / (float64(rounds*n) * float64(ncap) / 32)
}

// TestWork_CaptureHeavyCostsAboutAsMuchPerStep pins that a step costs about
// the same whatever the pattern's capture count. Uncharged, a search starting
// thousands of threads that each copy thousands of capture slots would count
// one step per thread and run at hundreds of ns per step against the 3-6 of
// ordinary matching.
//
// Thousands of large capture slices outgrow the CPU caches, so a copy step
// runs at the speed of the machine's memory, which can be more than 3x an
// ordinary step. A pattern that dear must be within 3x a bare copy of slices of
// the same size and number.
func TestWork_CaptureHeavyCostsAboutAsMuchPerStep(t *testing.T) {
	if raceEnabled {
		t.Skip("timing is not asserted under the race detector")
	}
	ordinary := mustCompile(t, `[a-z]{30}X`)
	base, _ := nsPerStep(t, findAll(ordinary, benchSubject(1<<20)))
	tests := []struct {
		name    string
		pattern string
		subject string
		call    func(*Regexp, string) func(*Work) error
		// slices is how many capture slices the search keeps at once: one for
		// each thread, or for each match findAll returns.
		slices int
	}{
		{"2000 groups, 2000 branches", strings.Repeat("()", 2000) + alternation(2000), strings.Repeat("a", 200), findFirst, 2000},
		{"5000 groups, 5000 branches", strings.Repeat("()", 5000) + alternation(5000), strings.Repeat("a", 40), findFirst, 5000},
		{"500 groups, 500 branches", strings.Repeat("()", 500) + alternation(500), strings.Repeat("a", 5000), findFirst, 500},
		{"100 groups in sequence", strings.Repeat("([a-z])", 100) + "X", strings.Repeat("a", 20000), findAll, 100},
		{"7000 groups, findall", strings.Repeat("()", 7000) + "a", strings.Repeat("a", 2000), findAll, 2000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			re := mustCompile(t, tc.pattern)
			got, steps := nsPerStep(t, tc.call(re, tc.subject))
			t.Logf("%.2f ns/step over %d steps; ordinary %.2f ns/step; ratio %.2f", got, steps, base, got/base)
			if got <= 3*base {
				return
			}
			bare := nsPerBareCopy(re.matchcap, tc.slices)
			t.Logf("a bare copy costs %.2f ns per 32 ints; ratio %.2f", bare, got/bare)
			if got > 3*bare {
				t.Errorf("%.2f ns/step, more than 3x both an ordinary step (%.2f) and a bare copy (%.2f)", got, base, bare)
			}
		})
	}
}
