// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// unboundedReFindAll is re_findall as it was before it stopped building
// matches past reFindAllKeep: every match up to maxElements+1 is built, then
// the same checks run. It is the reference reFindAll must agree with.
func unboundedReFindAll(ec evalCtx, s, pattern string) (Value, error) {
	re, err := ec.re.compile(pattern)
	if err != nil {
		return Value{}, err
	}
	matches, err := re.FindAllStringSubmatch(ec.m.regexWork("re_findall", len(s)), s, maxElements+1)
	if err != nil {
		return Value{}, err
	}
	if err := checkElementCount(len(matches)); err != nil {
		return Value{}, err
	}
	groups := re.NumSubexp()
	vals := make([]Value, 0, len(matches))
	switch groups {
	case 0:
		for _, m := range matches {
			vals = append(vals, String(m[0]))
		}
		return List(TString, vals), nil
	case 1:
		for _, m := range matches {
			vals = append(vals, String(m[1]))
		}
		return List(TString, vals), nil
	default:
		if _, err := checkRepeat(groups, int64(len(matches)), maxElements); err != nil {
			return Value{}, err
		}
		for _, m := range matches {
			inner := make([]Value, groups)
			for g := 1; g <= groups; g++ {
				inner[g-1] = String(m[g])
			}
			vals = append(vals, List(TString, inner))
		}
		return List(ListOf(TString), vals), nil
	}
}

// reFindAllAccepts is whether the checks re_findall makes accept n matches
// of a pattern with groups groups.
func reFindAllAccepts(groups, n int) bool {
	if checkElementCount(n) != nil {
		return false
	}
	if groups < 2 {
		return true
	}
	_, err := checkRepeat(groups, int64(n), maxElements)
	return err == nil
}

// TestReFindAll_KeepIsTheAcceptanceBound pins that reFindAllKeep is exactly
// the largest match count re_findall's checks accept, for every group count
// that matters: matches past it are refused, so they need not be built.
func TestReFindAll_KeepIsTheAcceptanceBound(t *testing.T) {
	for _, groups := range []int{0, 1, 2, 3, 7, 16, 7000, 24999, maxElements - 1, maxElements, maxElements + 1} {
		keep := reFindAllKeep(groups)
		if keep < 0 || keep > maxElements {
			t.Errorf("groups %d: keep = %d, outside [0, %d]", groups, keep, maxElements)
		}
		for _, n := range []int{0, 1, keep - 1, keep, keep + 1, keep + 2, maxElements, maxElements + 1} {
			if n < 0 {
				continue
			}
			if got, want := n <= keep, reFindAllAccepts(groups, n); got != want {
				t.Errorf("groups %d, %d matches: within keep %d = %v, accepted = %v", groups, n, keep, got, want)
			}
		}
	}
}

// TestReFindAll_SameAsBuildingEveryMatch pins that re_findall's value, error
// text and matching steps are those of building every match first, around
// the bound for many groups and in ordinary use.
func TestReFindAll_SameAsBuildingEveryMatch(t *testing.T) {
	// keep is 1,428 for 7,000 groups; the trailing b's raise the matching
	// allowance so the checks, not the work, refuse past it.
	many := strings.Repeat("()", 7000)
	tests := []struct {
		name, subject, pattern string
		slow                   bool // runs only without -race
	}{
		{"no groups", "ab12cd345", `\d+`, false},
		{"one group", "a=1, b=22", `(\w)=\d+`, false},
		{"two groups", "a=1, b=22", `(\w)=(\d+)`, false},
		{"no match", "abc", `(x)(y)`, false},
		{"many groups, few matches", strings.Repeat("a", 10), "a" + many, false},
		{"many groups, one past the bound", strings.Repeat("a", 1429) + strings.Repeat("b", 100000), "a" + many, false},
		{"many groups, two past the bound", strings.Repeat("a", 1430) + strings.Repeat("b", 100000), "a" + many, false},
		{"many groups, refused for work", strings.Repeat("a", 3000), many + "a", false},
		{"no groups, one past the element bound", strings.Repeat("a", maxElements), `x*`, true},
		{"one group, one past the element bound", strings.Repeat("a", maxElements), `()`, true},
	}
	opts := []Option{WithOperationLimit(1_000_000_000), WithMemoryLimit(1 << 40)}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.slow && raceEnabled {
				t.Skip("builds ten million matches; run without -race")
			}
			wantEC := newEvalCtx("", nil, opts)
			want, wantErr := unboundedReFindAll(wantEC, tc.subject, tc.pattern)
			gotEC := newEvalCtx("", nil, opts)
			got, gotErr := reFindAll(gotEC, tc.subject, tc.pattern)
			if errText(gotErr) != errText(wantErr) {
				t.Fatalf("error = %q, want %q", errText(gotErr), errText(wantErr))
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("value differs from building every match")
			}
			if gotEC.m.reWork == nil || wantEC.m.reWork == nil {
				t.Fatalf("no matching recorded (error %q)", errText(gotErr))
			}
			if g, w := gotEC.m.reWork.Steps(), wantEC.m.reWork.Steps(); g != w {
				t.Errorf("steps = %d, want %d", g, w)
			}
			t.Logf("error: %s", errText(gotErr))
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestReFindAll_RefusalBuildsNoMoreThanItCouldReturn pins that a pattern with
// many groups, matched many more times than re_findall can return, is refused
// without building every match: each one is 7,001 strings, and building them
// all reached 725 MB in 2 s at the server's defaults.
func TestReFindAll_RefusalBuildsNoMoreThanItCouldReturn(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation is not asserted under the race detector")
	}
	src := `re_findall('a' * 10000 + 'b' * 500000, 'a' + '()' * 7000)`
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _, err := runRegex(t, src, WithOperationLimit(10_000), WithMemoryLimit(1_000_000))
	runtime.ReadMemStats(&after)
	const want = "repeating 7000 elements 10000 times exceeds the limit of 10000000"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want one containing %q", err, want)
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("allocated %d MB", alloc>>20)
	// The 1,428 matches it could return are 160 MB of strings; all 10,000
	// were 1.1 GB, and their capture slices as much again.
	if alloc > 256<<20 {
		t.Errorf("allocated %d MB, want under 256 MB", alloc>>20)
	}
}
