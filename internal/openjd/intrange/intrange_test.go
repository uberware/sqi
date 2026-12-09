// SPDX-License-Identifier: AGPL-3.0-or-later

package intrange_test

import (
	"math"
	"testing"

	"github.com/uberware/sqi/internal/openjd/intrange"
)

func expand(t *testing.T, s string) []int {
	t.Helper()
	ranges, err := intrange.Parse(s)
	if err != nil {
		t.Fatalf("Parse(%q): unexpected error %v", s, err)
	}
	var out []int
	for _, r := range ranges {
		out = append(out, r.Iterate()...)
	}
	return out
}

func TestParse_SpecTable(t *testing.T) {
	tests := []struct {
		expr string
		want []int
	}{
		{"1 - 5", []int{1, 2, 3, 4, 5}},
		{"1 - -1", []int{1}},
		{"-1 - 1", []int{-1, 0, 1}},
		{"1-5:2", []int{1, 3, 5}},
		// Per-element concatenation in expression order, not the spec table's
		// "combined ... in increasing order": Parse's contract is to report
		// elements without combining them (see the package doc comment) — the
		// increasing-order merge belongs to a caller, so this is not a
		// transcription error against the spec's [1,2,3,4,5,10,12,14].
		{"10-15:2,1-5", []int{10, 12, 14, 1, 2, 3, 4, 5}},
		{"1-10:4", []int{1, 5, 9}},
		{"7", []int{7}},
		{"1,5,10", []int{1, 5, 10}},
		{" 1 , 2 ", []int{1, 2}},
		{"10-2:-3", []int{10, 7, 4}},
		{"1-10:-2", []int{1}},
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

func TestParseWithPolicy_ReproducesOpenJDStrictness(t *testing.T) {
	tests := []struct {
		expr    string
		wantErr string
	}{
		{"5-1", `range start (5) must be ≤ end (1)`},
		{"1-10:-2", `invalid step "-2": must be a positive integer`},
		{"1-10: -2 ", `invalid step " -2": must be a positive integer`},
	}
	policy := intrange.Policy{PositiveStepOnly: true, AscendingOnly: true}
	for _, tc := range tests {
		t.Run(tc.expr, func(t *testing.T) {
			_, err := intrange.ParseWithPolicy(tc.expr, policy)
			if err == nil {
				t.Fatalf("ParseWithPolicy(%q) = nil error, want %q", tc.expr, tc.wantErr)
			}
			if err.Error() != tc.wantErr {
				t.Fatalf("ParseWithPolicy(%q) error = %q, want %q", tc.expr, err.Error(), tc.wantErr)
			}
		})
	}
	// The same inputs are accepted without the policy.
	for _, tc := range tests {
		if _, err := intrange.Parse(tc.expr); err != nil {
			t.Fatalf("Parse(%q) = %v, want nil (the spec permits it)", tc.expr, err)
		}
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
// Both callers in this repository bound Count() before calling Iterate, so
// this covers a caller that does not.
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
