// SPDX-License-Identifier: AGPL-3.0-or-later

package intrange_test

import (
	"math"
	"slices"
	"testing"

	"github.com/uberware/sqi/internal/openjd/intrange"
)

func expand(t *testing.T, s string) []int {
	t.Helper()
	ranges, err := intrange.Parse(s)
	if err != nil {
		t.Fatalf("Parse(%q): unexpected error %v", s, err)
	}
	total := 0
	for _, r := range ranges {
		total += r.Count()
	}
	return intrange.Values(ranges, total)
}

func TestParse_SpecTable(t *testing.T) {
	tests := []struct {
		expr string
		want []int
	}{
		{"1 - 5", []int{1, 2, 3, 4, 5}},
		{"-1 - 1", []int{-1, 0, 1}},
		{"1-5:2", []int{1, 3, 5}},
		{"10-15:2,1-5", []int{1, 2, 3, 4, 5, 10, 12, 14}},
		{"1-10:4", []int{1, 5, 9}},
		{"7", []int{7}},
		{"1,5,10", []int{1, 5, 10}},
		{" 1 , 2 ", []int{1, 2}},
		{"10-2:-3", []int{4, 7, 10}},
		{"5-5:-1", []int{5}},
	}
	for _, tc := range tests {
		t.Run(tc.expr, func(t *testing.T) {
			got := expand(t, tc.expr)
			if len(got) != len(tc.want) {
				t.Fatalf("expand(%q) = %v, want %v", tc.expr, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("expand(%q) = %v, want %v", tc.expr, got, tc.want)
				}
			}
		})
	}
}

func TestParse_Errors(t *testing.T) {
	tests := []string{
		"", "   ", "bad-", "1-x", "1-10:0", "1-10:x", "7:2",
		// Section 3.4.1's grammar has no empty <Element>.
		"1,,3", "1,2,", ",1", "1, ,2", ",", ",,",
		// Nor a <SkipRange> without its <Skip>.
		"1-2:", "1-2: ", "7:",
	}
	for _, expr := range tests {
		t.Run(expr, func(t *testing.T) {
			if _, err := intrange.Parse(expr); err == nil {
				t.Fatalf("Parse(%q) = nil error, want an error", expr)
			}
		})
	}
}

// TestParse_AcceptsNegativeSteps pins that a range counting down with a
// negative step is valid (base/jobs/3.4.1--descending-range-negative-step).
func TestParse_AcceptsNegativeSteps(t *testing.T) {
	tests := []struct {
		expr string
		want intrange.Range
	}{
		{"10-1:-1", intrange.Range{Start: 10, End: 1, Step: -1}},
		{"10-1: -2 ", intrange.Range{Start: 10, End: 1, Step: -2}},
		{"-5--14:-2", intrange.Range{Start: -5, End: -14, Step: -2}},
	}
	for _, tc := range tests {
		t.Run(tc.expr, func(t *testing.T) {
			got, err := intrange.Parse(tc.expr)
			if err != nil {
				t.Fatalf("Parse(%q) = %v, want nil (the spec permits it)", tc.expr, err)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("Parse(%q) = %v, want [%v]", tc.expr, got, tc.want)
			}
		})
	}
}

func TestRange_CountMatchesIterate(t *testing.T) {
	tests := []intrange.Range{
		{Start: 1, End: 5, Step: 1},
		{Start: -5, End: 5, Step: 1},
		{Start: 1, End: 10, Step: 4},
		{Start: 1, End: -1, Step: 1},  // start > end: the set is {start}
		{Start: 10, End: 2, Step: -3}, // descending
		{Start: 1, End: 10, Step: -2}, // negative step, ascending bounds: {start}
	}
	for _, r := range tests {
		t.Run(r.String(), func(t *testing.T) {
			if got, want := r.Count(), len(r.Iterate()); got != want {
				t.Fatalf("%v: Count() = %d, len(Iterate()) = %d", r, got, want)
			}
		})
	}
}

// TestRange_IterateStopsWhenCountSaturates covers Iterate's early-out: a range
// whose Count saturates to math.MaxInt cannot be materialized on any machine,
// so Iterate returns nothing rather than appending until the process is killed.
// Production code expands through Values after bounding the total itself, so
// this covers a caller of Iterate that does not.
//
// Every case uses a huge step. With the early-out removed, these ranges walk
// to their break condition in three iterations and the test fails cleanly by
// returning values instead of nil. A unit-step saturating range would instead
// allocate until the machine ran out of memory, the same reasoning
// TestListOperators_RepeatOverflow states for its own omitted case.
func TestRange_IterateStopsWhenCountSaturates(t *testing.T) {
	tests := []intrange.Range{
		// End-Start overflows the subtraction; the step spans the whole range.
		{Start: math.MinInt, End: math.MaxInt, Step: math.MaxInt},
		{Start: -(1 << 62), End: 1 << 62, Step: 1 << 62},
	}
	for _, r := range tests {
		t.Run(r.String(), func(t *testing.T) {
			if got := r.Count(); got != math.MaxInt {
				t.Fatalf("Count() = %d, want math.MaxInt — this case no longer reaches the early-out", got)
			}
			if got := r.Iterate(); got != nil {
				t.Fatalf("Iterate() returned %d values, want nil for a range that cannot be materialized", len(got))
			}
		})
	}
}

func TestRange_CountSaturatesOnOverflow(t *testing.T) {
	tests := []intrange.Range{
		// End-Start overflows the int subtraction outright.
		{Start: -(1 << 62), End: 1 << 62, Step: 1},
		// The subtraction itself doesn't overflow (span lands exactly on
		// math.MinInt), but negating that span to normalize a negative step
		// would wrap straight back to itself instead of becoming positive.
		{Start: 1 << 62, End: -(1 << 62), Step: -1},
	}
	for _, r := range tests {
		t.Run(r.String(), func(t *testing.T) {
			if got := r.Count(); got != math.MaxInt {
				t.Fatalf("Count() = %d, want math.MaxInt (%d) as the saturated value", got, math.MaxInt)
			}
		})
	}
}

// TestParse_RefusesAStepPointingAwayFromTheEnd pins the conformance fixtures'
// rule (base/jobs/3.4.1--simple-range-descending.invalid,
// --wrong-step-direction.invalid, --adv-*-descending.invalid), which the
// reference implementation shares: a range whose step points away from its end
// is an error, not the start alone.
func TestParse_RefusesAStepPointingAwayFromTheEnd(t *testing.T) {
	tests := []struct {
		expr, wantErr string
	}{
		{"5-1", "range 5-1 counts down, so its step must be negative"},
		{"1 - -1", "range 1 - -1 counts down, so its step must be negative"},
		{"10-6:2", "range 10-6 counts down, so its step must be negative"},
		{"1-10:-1", "range 1-10 counts up, so its step must be positive"},
		{"1-5,10-6", "range 10-6 counts down, so its step must be negative"},
	}
	for _, tc := range tests {
		t.Run(tc.expr, func(t *testing.T) {
			_, err := intrange.Parse(tc.expr)
			if err == nil {
				t.Fatalf("Parse(%q) = nil error, want %q", tc.expr, tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Fatalf("Parse(%q) error = %q, want %q", tc.expr, err.Error(), tc.wantErr)
			}
		})
	}
}

// TestValues_SingleElementMatchesSort pins Values' single-element path, which
// reverses a negative step's values instead of sorting them: every case gives
// what sorting and compacting the element's values gives.
func TestValues_SingleElementMatchesSort(t *testing.T) {
	for _, text := range []string{
		"1-5", "1-10000:7", "1-5:2", "7", "-5--1", "5-5",
		"10-1:-1", "10-1:-3", "-1--5:-2", "5-5:-1",
	} {
		t.Run(text, func(t *testing.T) {
			rs, err := intrange.Parse(text)
			if err != nil || len(rs) != 1 {
				t.Fatalf("intrange.Parse(%q) = %v, %v; want one element", text, rs, err)
			}
			want := rs[0].Iterate()
			slices.Sort(want)
			want = slices.Compact(want)
			if got := intrange.Values(rs, rs[0].Count()); !slices.Equal(got, want) {
				t.Fatalf("Values(%q) = %v, want %v", text, got, want)
			}
		})
	}
}
