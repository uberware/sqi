// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestParseIntRangeExpr_HugeRange is the resource-exhaustion guard: a range
// whose arithmetic value count exceeds maxRangeValues must return an error
// without materializing the slice (no OOM), and must do so quickly.
func TestParseIntRangeExpr_HugeRange(t *testing.T) {
	cases := []struct {
		name string
		expr string
	}{
		{"contiguous huge", "1-2000000000"},
		{"stepped huge", "1-2000000000:2"},
		{"summed across elements huge", "1-9000000,1-9000000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, err := parseIntRangeExpr(tc.expr); err == nil {
					t.Errorf("parseIntRangeExpr(%q): expected error, got nil", tc.expr)
				}
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("parseIntRangeExpr(%q) did not return promptly (possible OOM/unbounded allocation)", tc.expr)
			}
		})
	}
}

// TestParseIntRangeExpr_InBoundsUnchanged confirms normal ranges expand
// exactly. Template Schemas §3.4.1.1.1 combines the elements "to form a list of
// values in increasing order", whatever order they are written in and whichever
// way each one steps; the rows marked "spec" are its own example table. Its
// "1 - -1" row is left out: the conformance fixtures and the reference
// implementation refuse a range whose step points away from its end.
func TestParseIntRangeExpr_InBoundsUnchanged(t *testing.T) {
	cases := []struct {
		expr string
		want []int
	}{
		{"1 - 5", []int{1, 2, 3, 4, 5}},                          // spec
		{"-1 - 1", []int{-1, 0, 1}},                              // spec
		{"1-5:2", []int{1, 3, 5}},                                // spec
		{"10-15:2,1-5", []int{1, 2, 3, 4, 5, 10, 12, 14}},        // spec: increasing, not as written
		{"1-10:4", []int{1, 5, 9}},                               // spec
		{"1-10:4,10-15", []int{1, 5, 9, 10, 11, 12, 13, 14, 15}}, // spec
		{"1-10:2", []int{1, 3, 5, 7, 9}},
		{"1,5,10", []int{1, 5, 10}},
		{"10,5,1", []int{1, 5, 10}},
		{"1-5,3-7", []int{1, 2, 3, 4, 5, 6, 7}}, // dedupe across overlap
		{"-2-2", []int{-2, -1, 0, 1, 2}},
		{"10-1:-1", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}}, // negative step
		{"10-1:-3", []int{1, 4, 7, 10}},                   // the set is anchored at the start
		{"-1--10:-1", []int{-10, -9, -8, -7, -6, -5, -4, -3, -2, -1}},
		{"20-15:-5,1-3", []int{1, 2, 3, 15, 20}},
	}
	for _, tc := range cases {
		got, err := parseIntRangeExpr(tc.expr)
		if err != nil {
			t.Fatalf("parseIntRangeExpr(%q): unexpected error %v", tc.expr, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("parseIntRangeExpr(%q) = %v, want %v", tc.expr, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("parseIntRangeExpr(%q) = %v, want %v", tc.expr, got, tc.want)
			}
		}
	}
}

// TestValidateIntRangeExpr_MatchesParse locks in the equivalence that lets the
// submit path use validateIntRangeExpr instead of parseIntRangeExpr: for any
// expression cheap enough to fully expand, the two must agree on success/failure
// and produce byte-identical error strings. (Large in-bounds ranges, where
// parseIntRangeExpr would materialize, are covered separately below.)
func TestValidateIntRangeExpr_MatchesParse(t *testing.T) {
	exprs := []string{
		"1-5",
		"1-10:2",
		"1,5,10",
		"1-5,3-7",      // dedupe across overlap
		"-2-2",         // negatives
		"bad-",         // parse error
		"5-1",          // counts down with a positive step -> parse error
		"10-1:-1",      // negative step
		"1-10:0",       // zero step -> parse error
		",,",           // empty elements -> parse error
		"",             // empty expression
		"1-2000000000", // too large -> errRangeTooLarge (guarded before allocation)
	}
	for _, expr := range exprs {
		t.Run(expr, func(t *testing.T) {
			_, perr := parseIntRangeExpr(expr)
			verr := validateIntRangeExpr(expr)
			switch {
			case perr == nil && verr != nil:
				t.Fatalf("validateIntRangeExpr(%q) = %v, want nil (parseIntRangeExpr succeeded)", expr, verr)
			case perr != nil && verr == nil:
				t.Fatalf("validateIntRangeExpr(%q) = nil, want error %q", expr, perr.Error())
			case perr != nil && verr != nil && perr.Error() != verr.Error():
				t.Fatalf("validateIntRangeExpr(%q) error = %q, want %q (identical to parseIntRangeExpr)", expr, verr.Error(), perr.Error())
			}
		})
	}

	// The too-large failure must wrap errRangeTooLarge so callers can match it.
	if err := validateIntRangeExpr("1-2000000000"); !errors.Is(err, errRangeTooLarge) {
		t.Errorf("validateIntRangeExpr huge: error = %v, want wrapping errRangeTooLarge", err)
	}
}

// TestValidateIntRangeExpr_LargeInBoundsNoMaterialize is the efficiency
// guard: a range whose value count equals maxRangeValues is valid but
// must validate without materializing the ~maxRangeValues-element slice (the
// reason the submit path calls validateIntRangeExpr rather than
// parseIntRangeExpr). It must return nil promptly.
func TestValidateIntRangeExpr_LargeInBoundsNoMaterialize(t *testing.T) {
	const expr = "1-10000000" // exactly maxRangeValues values: in bounds, valid
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = validateIntRangeExpr(expr)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("validateIntRangeExpr(%q) did not return promptly (slice materialized?)", expr)
	}
	if err != nil {
		t.Fatalf("validateIntRangeExpr(%q) = %v, want nil", expr, err)
	}
}

// TestParseAndValidateIntRangeExpr_ErrorStringsUnchanged pins the exact error
// strings parseIntRangeExpr and validateIntRangeExpr produce, as literals.
// TestValidateIntRangeExpr_MatchesParse compares the two functions with each
// other, so it stays green if both drift together (e.g. in a change to
// range.go or internal/openjd/intrange); this test catches that drift. The
// strings must stay byte-identical, since callers (e.g. job submission
// validation) surface them verbatim.
func TestParseAndValidateIntRangeExpr_ErrorStringsUnchanged(t *testing.T) {
	cases := []struct {
		expr string
		want string
	}{
		{"", `openjd: range expression is empty`},
		{",,", `openjd: range expression ",,": empty element (two commas in a row, or a comma at the start or end)`},
		{"bad-", `openjd: range expression "bad-": invalid range start "bad"`},
		{"5-1", `openjd: range expression "5-1": range 5-1 counts down, so its step must be negative`},
		{"1-10:-2", `openjd: range expression "1-10:-2": range 1-10 counts up, so its step must be positive`},
		{"1-10:0", `openjd: range expression "1-10:0": invalid step "0": must be a non-zero integer`},
		{"1-10:x", `openjd: range expression "1-10:x": invalid step "x": must be a non-zero integer`},
		{"7:2", `openjd: range expression "7:2": step (2) requires a range, not a single value`},
		// errRangeTooLarge carries no "openjd: range expression" prefix of
		// its own, because its call sites add one; otherwise the prefix
		// would appear twice. An intentional change to any string in this
		// table has to be recorded here.
		{"1-2000000000", `openjd: range expression "1-2000000000": expands to too many values (limit 10000000)`},
	}
	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			_, perr := parseIntRangeExpr(tc.expr)
			if perr == nil {
				t.Fatalf("parseIntRangeExpr(%q) = nil error, want %q", tc.expr, tc.want)
			}
			if perr.Error() != tc.want {
				t.Fatalf("parseIntRangeExpr(%q) error = %q, want %q", tc.expr, perr.Error(), tc.want)
			}

			verr := validateIntRangeExpr(tc.expr)
			if verr == nil {
				t.Fatalf("validateIntRangeExpr(%q) = nil error, want %q", tc.expr, tc.want)
			}
			if verr.Error() != tc.want {
				t.Fatalf("validateIntRangeExpr(%q) error = %q, want %q", tc.expr, verr.Error(), tc.want)
			}
		})
	}
}

// TestIntRangeHasOverlap_ScalesToManySubRanges pins that the detector is not a
// pairwise scan. 200,000 single-value sub-ranges is about 1.3 MB of template,
// inside the request body limit; a pairwise comparison of them is 2·10^10
// steps, so returning promptly is the property under test.
func TestIntRangeHasOverlap_ScalesToManySubRanges(t *testing.T) {
	const n = 200_000
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		// Written in descending order so a detector that only compares
		// neighbors in written order cannot pass by accident.
		fmt.Fprintf(&b, "%d", 2*(n-i))
	}
	disjoint := b.String()
	for _, tc := range []struct {
		expr string
		want bool
	}{
		{disjoint, false},
		{disjoint + ",4", true},
	} {
		done := make(chan struct{})
		var overlap bool
		var err error
		go func() {
			defer close(done)
			overlap, err = intRangeHasOverlap(tc.expr)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("intRangeHasOverlap over %d sub-ranges did not return promptly", n)
		}
		if err != nil || overlap != tc.want {
			t.Errorf("intRangeHasOverlap(%d sub-ranges) = %v, %v; want %v", n, overlap, err, tc.want)
		}
	}
}

// TestIntRangeHasOverlap_Internal covers the overlap detector. Template Schemas
// §3.4.1.1.1 measures overlap on each element's span (smallest to largest
// value in its set, not its written endpoints), so interleaved stepped ranges
// that share no value still overlap, and a written end past the last value
// does not. A huge range must be evaluated without OOM.
func TestIntRangeHasOverlap_Internal(t *testing.T) {
	cases := []struct {
		expr        string
		wantOverlap bool
		wantErr     bool
	}{
		{"1-5,3-7", true, false},  // overlapping sub-ranges
		{"1-5,5-10", true, false}, // share endpoint 5
		{"1-5,6-10", false, false},
		{"1,2,3,2", true, false},        // duplicate single value
		{"1-10:2,2-10:2", true, false},  // interleaved: no shared value, but the spans 1-9 and 2-10 meet
		{"1-9:2,2-10:2", true, false},   // the specification's own interleaved example
		{"1-10:4,10-15", false, false},  // span of 1-10:4 is 1-9, so its written end 10 is free
		{"1-10:4,9-15", true, false},    // span 1-9 meets 9
		{"19-23:5,20-25", false, false}, // span of 19-23:5 is the single value 19
		{"10-15,1-10:4", false, false},  // order of the elements does not matter
		// The span arithmetic must not overflow when an element covers most of
		// int64: end - start is past MaxInt64 here. The span of the first
		// element ends at 9223372036854775805; 804 is inside it (but not in its
		// set) and 806 is past it.
		{"-9223372036854775807-9223372036854775807:4,9223372036854775804", true, false},
		{"-9223372036854775807-9223372036854775807:4,9223372036854775806", false, false},
		{"1-10:2,1-10:2", true, false}, // identical stepped ranges
		{"1-10:2,3-12:2", true, false}, // stepped, same step but different alignment, shares 3,5,7,9
		{"{{Param.N}}", false, false},  // format ref skipped
		{"1-2000000000", false, false}, // huge but disjoint single element: no overlap, no OOM
		{"bad-", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			done := make(chan struct{})
			var overlap bool
			var err error
			go func() {
				defer close(done)
				overlap, err = intRangeHasOverlap(tc.expr)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("intRangeHasOverlap(%q) did not return promptly", tc.expr)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("intRangeHasOverlap(%q): expected error", tc.expr)
				}
				return
			}
			if err != nil {
				t.Fatalf("intRangeHasOverlap(%q): unexpected error %v", tc.expr, err)
			}
			if overlap != tc.wantOverlap {
				t.Fatalf("intRangeHasOverlap(%q) = %v, want %v", tc.expr, overlap, tc.wantOverlap)
			}
		})
	}
}
