// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/openjd/expr/internal/rematch"
)

// quadraticBytes and largeProgramBytes size the subjects of the refusal tests:
// 'a' * quadraticBytes against quadraticPattern, and 'a' * largeProgramBytes
// against largeProgramPattern. Without -race they are the sizes the time and
// allocation bounds are asserted at. Under -race, which asserts neither bound
// (see raceEnabled), each is the smallest round size that crosses the
// allowance by about twice (4,000 bytes take 32,144,029 steps against an
// allowance of 14,000,000; 6,000 bytes 35,017,018 against 16,000,000), so a
// refusal costs little more than the allowance's floor.
var (
	quadraticBytes    = sizeForRace(20_000, 4_000)
	largeProgramBytes = sizeForRace(100_000, 6_000)
)

const quadraticPattern = `a(?:a*X)?`

// largeProgramPattern compiles to about 5,000 instructions, run at every byte.
var largeProgramPattern = strings.Repeat("[a-z]{1000}", 5) + "X"

// sizeForRace returns full, or race under the race detector.
func sizeForRace(full, race int) int {
	if raceEnabled {
		return race
	}
	return full
}

// quadraticCall is fn matching quadraticPattern against 'a' * quadraticBytes,
// followed by extra, the rest of the argument list.
func quadraticCall(fn, extra string) string {
	return fmt.Sprintf("%s('a' * %d, '%s'%s)", fn, quadraticBytes, quadraticPattern, extra)
}

// largeProgramCall is fn matching largeProgramPattern against
// 'a' * largeProgramBytes.
func largeProgramCall(fn string) string {
	return fmt.Sprintf("%s('a' * %d, '%s')", fn, largeProgramBytes, largeProgramPattern)
}

// runRegex evaluates src with a context the test keeps, so it can read the
// meter's regex counters afterwards.
func runRegex(t *testing.T, src string, opts ...Option) (evalCtx, Value, error) {
	t.Helper()
	return evalInCtx(t, src, nil, TAny, opts...)
}

func TestRegexAllowance_Arithmetic(t *testing.T) {
	tests := []struct {
		scanned int64
		want    int64
	}{
		{0, 10_000_000},
		{1, 10_001_000},
		{990_000, 1_000_000_000},
		{990_001, 1_000_000_000},
		{math.MaxInt64, 1_000_000_000},
	}
	for _, tc := range tests {
		if got := regexAllowance(tc.scanned); got != tc.want {
			t.Errorf("regexAllowance(%d) = %d, want %d", tc.scanned, got, tc.want)
		}
	}
}

func TestRegexWork_QuadraticIsRefusedFast(t *testing.T) {
	tests := []struct{ name, src string }{
		{"findall", quadraticCall("re_findall", "")},
		{"split", quadraticCall("re_split", "")},
		{"sub", quadraticCall("re_sub", ", 'b'")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ec evalCtx
			var err error
			var elapsed time.Duration
			alloc := allocDelta(func() {
				start := time.Now()
				ec, _, err = runRegex(t, tc.src)
				elapsed = time.Since(start)
			})
			if !errors.Is(err, errTooLarge) {
				t.Fatalf("err = %v, want errTooLarge", err)
			}
			t.Logf("steps=%d elapsed=%s alloc=%d", ec.m.reWork.Steps(), elapsed, alloc)
			// The meter stops a match within a check interval of the
			// allowance, on any host. Matching the whole subject takes well
			// over that.
			if limit := regexAllowance(ec.m.reScanned) + 2*rematch.CheckInterval; ec.m.reWork.Steps() > limit {
				t.Errorf("refused after %d steps, want at most %d", ec.m.reWork.Steps(), limit)
			}
			// The time bound is for work the meter does not count.
			if !raceEnabled && elapsed > time.Second {
				t.Errorf("refusal took %s", elapsed)
			}
			if !raceEnabled && alloc > 32<<20 {
				t.Errorf("allocated %d bytes, want under 32 MiB", alloc)
			}
		})
	}
}

func TestRegexWork_LargeProgramPerByteIsRefused(t *testing.T) {
	start := time.Now()
	ec, _, err := runRegex(t, largeProgramCall("re_search"))
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	t.Logf("steps=%d elapsed=%s", ec.m.reWork.Steps(), time.Since(start))
	if !raceEnabled && time.Since(start) > time.Second {
		t.Errorf("refusal took %s", time.Since(start))
	}
}

func TestRegexWork_LinearLargeProgramSucceeds(t *testing.T) {
	ec, v, err := runRegex(t, `re_search('a' * 100000, '[a-z]{300}X')`)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !v.Type.Equal(TNull) {
		t.Errorf("value = %v, want null", v)
	}
	t.Logf("steps=%d allowance=%d", ec.m.reWork.Steps(), regexAllowance(ec.m.reScanned))
}

func TestRegexWork_SubAccruesTwice(t *testing.T) {
	tests := []struct {
		src  string
		want int64
	}{
		{`re_sub('abc', 'b', 'x')`, 6},
		{`re_findall('abc', 'b')`, 3},
	}
	for _, tc := range tests {
		ec, _, err := runRegex(t, tc.src)
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		if ec.m.reScanned != tc.want {
			t.Errorf("%s: reScanned = %d, want %d", tc.src, ec.m.reScanned, tc.want)
		}
	}
}

func TestRegexAllowance_ComprehensionOfSmallCallsFits(t *testing.T) {
	ec, _, err := runRegex(t, `[re_match(s, '(\w+)_(\d+)') for s in ['shot_0010'] * 10000]`,
		WithOperationLimit(1_000_000))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	allowance := regexAllowance(ec.m.reScanned)
	if steps := ec.m.reWork.Steps(); steps > allowance/10 {
		t.Errorf("steps = %d, want <= %d", steps, allowance/10)
	}
}

func TestRegexWork_DeadlineInsideAMatch(t *testing.T) {
	const src = `re_findall('a' * 2000, 'a(?:a*X)?')`
	full, _, err := runRegex(t, src)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	fullSteps := full.m.reWork.Steps()

	// The clock reads t0 until the first regex call has made its work counter,
	// then jumps past the deadline, so only a check made from inside the match
	// can see it.
	t0 := time.Now()
	var m *meter
	clock := func() time.Time {
		if m == nil || m.reWork == nil {
			return t0
		}
		return t0.Add(2 * time.Second)
	}
	capture := func(ec *evalCtx) { m = ec.m }
	ec, _, err := runRegex(t, src, capture, WithDeadline(t0.Add(time.Second)), WithClock(clock))
	if !errors.Is(err, ErrDeadlineExceeded) {
		t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
	}
	if got := ec.m.reWork.Steps(); got >= fullSteps {
		t.Errorf("stopped at %d steps, full run is %d: the clock was not read inside the match", got, fullSteps)
	}
}

func TestRegexWork_RefusalIsTheSameEveryRun(t *testing.T) {
	var first string
	for i := range 3 {
		_, _, err := runRegex(t, quadraticCall("re_findall", ""))
		if !errors.Is(err, errTooLarge) {
			t.Fatalf("run %d: err = %v", i, err)
		}
		if i == 0 {
			first = err.Error()
		} else if err.Error() != first {
			t.Errorf("run %d: %q != %q", i, err.Error(), first)
		}
	}
}

func TestRegexWork_RefusalDoesNotLeakIntoTheNextEvaluation(t *testing.T) {
	if _, _, err := runRegex(t, quadraticCall("re_findall", "")); !errors.Is(err, errTooLarge) {
		t.Fatalf("setup: err = %v", err)
	}
	_, v, err := runRegex(t, `re_findall('aaa', 'a(?:a*X)?')`)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(v.AsList()) != 3 {
		t.Errorf("value = %v, want three matches", v)
	}
}

func TestRegexWork_RefusalNamesTheFunction(t *testing.T) {
	// The quadratic pattern exceeds the allowance in every function that
	// scans its subject; re_match and re_search are driven past it by a large
	// program instead.
	tests := []struct{ fn, src string }{
		{"re_findall", quadraticCall("re_findall", "")},
		{"re_split", quadraticCall("re_split", "")},
		{"re_sub", quadraticCall("re_sub", ", 'b'")},
		{"re_search", largeProgramCall("re_search")},
		{"re_match", largeProgramCall("re_match")},
	}
	for _, tc := range tests {
		t.Run(tc.fn, func(t *testing.T) {
			_, _, err := runRegex(t, tc.src)
			if !errors.Is(err, errTooLarge) {
				t.Fatalf("err = %v, want errTooLarge", err)
			}
			for _, want := range []string{tc.fn + ":", "regular-expression matching work", "steps against an allowance of"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
		})
	}
}
