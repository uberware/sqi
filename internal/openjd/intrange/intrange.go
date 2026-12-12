// SPDX-License-Identifier: AGPL-3.0-or-later

// Package intrange implements the OpenJD base specification's <IntRangeExpr>
// grammar (2023-09 Template Schemas, section 3.4.1.1.1): the succinct
// "1,3,7-10:2" form used for frame ranges.
//
// It is a leaf shared by internal/openjd (task-parameter expansion) and
// internal/openjd/expr (the EXPR extension's range_expr values), which read the
// grammar the same way.
package intrange

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Range is one element of a range expression: a stepped sequence of integers
// anchored at Start. Step is non-zero and may be negative.
type Range struct {
	Start int
	End   int
	Step  int
}

// String renders the range in the grammar's own notation, for test names and
// diagnostics.
func (r Range) String() string {
	if r.Start == r.End {
		return strconv.Itoa(r.Start)
	}
	if r.Step == 1 {
		return fmt.Sprintf("%d-%d", r.Start, r.End)
	}
	return fmt.Sprintf("%d-%d:%d", r.Start, r.End, r.Step)
}

// Count returns how many integers the range yields, computed arithmetically
// without allocating — the allocation-free equivalent of len(r.Iterate()), with
// one exception at the top of the scale: a count that saturates (below) is one
// Iterate declines to materialize at all, so it answers nil rather than that
// many values.
//
// The specification's set is {x} union {x+mn : m in Z+, x+mn <= y if n > 0,
// x+mn >= y if n < 0}, so the start is always a member and the count is never
// zero. If the span, or the arithmetic needed to turn it into a count, would
// overflow, Count saturates to math.MaxInt, which exceeds any caller's bound.
func (r Range) Count() int {
	step := r.Step
	if step == 0 {
		step = 1
	}
	span := r.End - r.Start
	// This overflow check must run before the sign-mismatch check below: when
	// End-Start itself overflows, the wrapped span can carry a sign that
	// disagrees with step's, which would make that check fire first and
	// return 1 for a range far larger than any bound.
	if span > 0 && r.End < r.Start || span < 0 && r.End > r.Start {
		// Subtraction overflowed; the range is far larger than any bound.
		return math.MaxInt
	}
	if (span > 0) != (step > 0) {
		// The end is on the far side of the start from the step's direction, so
		// no term beyond the start qualifies. Parse refuses such an element, so
		// only a Range built by hand reaches this.
		return 1
	}
	if span == math.MinInt && step == -1 {
		// Go defines MinInt/-1 to wrap back to MinInt rather than panic (the
		// two's-complement quotient equals the dividend), which the direct
		// division below would silently accept as a tiny count. The range is
		// already larger than any bound.
		return math.MaxInt
	}
	// span and step share a sign (checked above), so truncating division
	// already yields the correct positive term count without negating either
	// operand — negating math.MinInt would silently wrap back to itself and
	// corrupt the result, which is the same overflow hazard as above, one
	// step later in the arithmetic.
	count := span / step
	if count == math.MaxInt {
		// The +1 below would overflow back to math.MinInt.
		return math.MaxInt
	}
	return count + 1
}

// Iterate yields every integer in the range, in the order the step defines.
//
// A range whose [Range.Count] saturates to math.MaxInt cannot be materialized
// on any machine, so Iterate returns nil for it rather than trying: the loops
// below would otherwise append until the process ran out of memory. Callers
// that expand a whole expression use [Values], after bounding the total
// themselves (internal/openjd's sumRangeCounts, internal/openjd/expr's
// rangeInts); the early-out gives a caller of Iterate that omits the bound an
// empty result instead of an out-of-memory kill. It is a
// backstop, not a substitute for the bound: a range of, say, ten billion values
// does not saturate and is returned in full, one int per value.
func (r Range) Iterate() []int {
	if r.Count() == math.MaxInt {
		return nil
	}
	return r.appendValues(make([]int, 0, min(r.Count(), 1024)))
}

// appendValues appends the range's integers to dst in the order the step
// defines. The caller bounds [Range.Count] first.
func (r Range) appendValues(dst []int) []int {
	step := r.Step
	if step == 0 {
		step = 1
	}
	if step > 0 {
		for v := r.Start; v <= r.End || v == r.Start; v += step {
			dst = append(dst, v)
			if v > math.MaxInt-step {
				break
			}
		}
		return dst
	}
	for v := r.Start; v >= r.End || v == r.Start; v += step {
		dst = append(dst, v)
		if v < math.MinInt-step {
			break
		}
	}
	return dst
}

// Values returns the integers the elements rs stand for, combined as section
// 3.4.1.1.1 combines them: in increasing order, each once. total is the sum of
// the elements' [Range.Count]s, which the caller has already checked against
// its own bound, and sizes the result. Values has no backstop like Iterate's:
// it materializes every value, and a total past what memory holds panics in
// make.
//
// A single element is an arithmetic progression, already strictly monotonic,
// so it is reversed when its step is negative rather than sorted. Several may
// be written in any order and may overlap, so they are sorted and compacted.
func Values(rs []Range, total int) []int {
	out := make([]int, 0, total)
	for _, r := range rs {
		out = r.appendValues(out)
	}
	if len(rs) == 1 {
		if rs[0].Step < 0 {
			slices.Reverse(out)
		}
		return out
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Parse reads a range expression into its elements. A range may count down
// with a negative step ("10-1:-1"), but its step must point from its start
// toward its end. It does not expand the elements: a caller bounds the sum of
// their [Range.Count]s and expands them with [Values].
func Parse(s string) ([]Range, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("range expression is empty")
	}
	var ranges []Range
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			// Section 3.4.1's grammar has no empty <Element>.
			return nil, errors.New("empty element (two commas in a row, or a comma at the start or end)")
		}
		r, err := parseElement(part)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, r)
	}
	return ranges, nil
}

// parseElement reads one comma-separated element: a bare integer, a range, or a
// range with a step.
func parseElement(s string) (Range, error) {
	stepText := ""
	if idx := strings.LastIndex(s, ":"); idx >= 0 {
		stepText = s[idx+1:]
		s = s[:idx]
		if strings.TrimSpace(stepText) == "" {
			// <SkipRange> requires a <Skip> after the colon.
			return Range{}, errors.New(`empty step after ":"`)
		}
	}
	start, end, isRange, err := splitRange(s)
	if err != nil {
		return Range{}, err
	}
	if !isRange {
		if stepText != "" {
			return Range{}, fmt.Errorf("step (%s) requires a range, not a single value", stepText)
		}
		return Range{Start: start, End: start, Step: 1}, nil
	}
	step, err := parseStep(stepText)
	if err != nil {
		return Range{}, err
	}
	// The step must point from the start toward the end. The conformance
	// fixtures (base/jobs/3.4.1--simple-range-descending.invalid,
	// --wrong-step-direction.invalid) and the reference implementation refuse a
	// range that steps away from its end, although section 3.4.1.1.1's formula
	// and its "1 - -1" example would make it the start alone
	// (openjd-specifications#248).
	switch {
	case start > end && step > 0:
		return Range{}, fmt.Errorf("range %s counts down, so its step must be negative", strings.TrimSpace(s))
	case start < end && step < 0:
		return Range{}, fmt.Errorf("range %s counts up, so its step must be positive", strings.TrimSpace(s))
	}
	return Range{Start: start, End: end, Step: step}, nil
}

// parseStep reads an element's step suffix. The error string reaches users
// verbatim through internal/openjd/range.go;
// TestParseAndValidateIntRangeExpr_ErrorStringsUnchanged pins it.
func parseStep(stepText string) (int, error) {
	if stepText == "" {
		return 1, nil
	}
	step, err := strconv.Atoi(strings.TrimSpace(stepText))
	if err != nil || step == 0 {
		return 0, fmt.Errorf("invalid step %q: must be a non-zero integer", stepText)
	}
	return step, nil
}

// splitRange splits "start-end" into its bounds, or reports a bare integer. The
// separator is the first "-" after position 0, since position 0 can only be the
// start's own sign.
func splitRange(s string) (start, end int, isRange bool, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, false, errors.New("empty value in range expression")
	}
	sepIdx := -1
	for i := 1; i < len(s); i++ {
		if s[i] == '-' {
			sepIdx = i
			break
		}
	}
	if sepIdx < 0 {
		n, parseErr := strconv.Atoi(s)
		if parseErr != nil {
			return 0, 0, false, fmt.Errorf("invalid integer %q", s)
		}
		return n, 0, false, nil
	}
	st, parseErr := strconv.Atoi(strings.TrimSpace(s[:sepIdx]))
	if parseErr != nil {
		return 0, 0, false, fmt.Errorf("invalid range start %q", s[:sepIdx])
	}
	en, parseErr := strconv.Atoi(strings.TrimSpace(s[sepIdx+1:]))
	if parseErr != nil {
		return 0, 0, false, fmt.Errorf("invalid range end %q", s[sepIdx+1:])
	}
	return st, en, true, nil
}
