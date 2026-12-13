// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
)

// runRegex evaluates src with a context the test keeps, so it can read the
// meter's regex counters afterwards.
func runRegex(t *testing.T, src string, opts ...Option) (evalCtx, Value, error) {
	t.Helper()
	e, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse(%q): %v", src, err)
	}
	ec := newEvalCtx(e.src, nil, opts)
	v, err := evalNode(e.root, ec, TAny, 0)
	return ec, v, err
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
		{"findall", `re_findall('a' * 20000, 'a(?:a*X)?')`},
		{"split", `re_split('a' * 20000, 'a(?:a*X)?')`},
		{"sub", `re_sub('a' * 20000, 'a(?:a*X)?', 'b')`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			ec, _, err := runRegex(t, tc.src)
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, errTooLarge) {
				t.Fatalf("err = %v, want errTooLarge", err)
			}
			t.Logf("steps=%d elapsed=%s alloc=%d", ec.m.reWork.Steps(), elapsed, after.TotalAlloc-before.TotalAlloc)
			if !raceEnabled && elapsed > 200*time.Millisecond {
				t.Errorf("refusal took %s", elapsed)
			}
			if alloc := after.TotalAlloc - before.TotalAlloc; !raceEnabled && alloc > 32<<20 {
				t.Errorf("allocated %d bytes, want under 32 MiB", alloc)
			}
		})
	}
}

func TestRegexWork_LargeProgramPerByteIsRefused(t *testing.T) {
	start := time.Now()
	ec, _, err := runRegex(t, "re_search('a' * 100000, '"+strings.Repeat("[a-z]{1000}", 5)+"X')")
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
		_, _, err := runRegex(t, `re_findall('a' * 20000, 'a(?:a*X)?')`)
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
	if _, _, err := runRegex(t, `re_findall('a' * 20000, 'a(?:a*X)?')`); !errors.Is(err, errTooLarge) {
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
	// A subject of 'a' * 20000 against the quadratic pattern exceeds the
	// allowance in every function that scans it; re_match and re_search are
	// driven past it by a large program instead.
	big := strings.Repeat("[a-z]{1000}", 5) + "X"
	tests := []struct{ fn, src string }{
		{"re_findall", `re_findall('a' * 20000, 'a(?:a*X)?')`},
		{"re_split", `re_split('a' * 20000, 'a(?:a*X)?')`},
		{"re_sub", `re_sub('a' * 20000, 'a(?:a*X)?', 'b')`},
		{"re_search", "re_search('a' * 100000, '" + big + "')"},
		{"re_match", "re_match('a' * 100000, '" + big + "')"},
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
