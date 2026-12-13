// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestFindAllStringSubmatchCount_IsFindAllKeptAndCounted pins that the
// counting variant finds what FindAllStringSubmatch finds, with the same
// steps, keeping only the first keep matches, on every engine.
func TestFindAllStringSubmatchCount_IsFindAllKeptAndCounted(t *testing.T) {
	tests := []struct {
		pattern, subject string
	}{
		{`(\w)(\d)`, "a1 b2 c3 d4 e5"},             // backtracker
		{`(\w)(\d)`, strings.Repeat("a1 ", 30000)}, // NFA
		{`^(a+)(b)`, "aaab"},                       // one-pass
		{`x*`, "abc"},                              // empty matches
		{`(a)|(b)`, "abcab"},                       // unset groups
		{`a` + strings.Repeat("()", 300), strings.Repeat("ab", 500)}, // many groups
		{`z`, "abc"}, // none
	}
	for _, tc := range tests {
		re := mustCompile(t, tc.pattern)
		for _, n := range []int{-1, 0, 1, 3, 100000} {
			want, err := re.FindAllStringSubmatch(NewWork(nil), tc.subject, n)
			if err != nil {
				t.Fatal(err)
			}
			wantSteps := stepsOf(t, re, call{run: func(re *Regexp, w *Work, s string) (any, error) {
				return re.FindAllStringSubmatch(w, s, n)
			}}, tc.subject)
			for _, keep := range []int{0, 1, len(want) - 1, len(want), len(want) + 1} {
				if keep < 0 {
					continue
				}
				w := NewWork(nil)
				got, found, err := re.FindAllStringSubmatchCount(w, tc.subject, keep, n)
				if err != nil {
					t.Fatal(err)
				}
				if found != len(want) {
					t.Errorf("%q n=%d keep=%d: found %d, want %d", tc.pattern, n, keep, found, len(want))
				}
				kept := want[:min(keep, len(want))]
				if len(kept) == 0 {
					kept = nil
				}
				if !reflect.DeepEqual(got, kept) {
					t.Errorf("%q n=%d keep=%d: kept %d matches, want the first %d", tc.pattern, n, keep, len(got), len(kept))
				}
				if w.Steps() != wantSteps {
					t.Errorf("%q n=%d keep=%d: steps %d, want %d", tc.pattern, n, keep, w.Steps(), wantSteps)
				}
			}
		}
	}
}

// TestFindAllStringSubmatchCount_StopsWithWork pins that a stopped Work
// returns nothing, with its error, before and during the call.
func TestFindAllStringSubmatchCount_StopsWithWork(t *testing.T) {
	re := mustCompile(t, quadratic)
	w := NewWork(stopAfter(10000))
	got, found, err := re.FindAllStringSubmatchCount(w, strings.Repeat("a", 5000), 10, -1)
	if !errors.Is(err, errStop) || got != nil || found != 0 {
		t.Fatalf("got %d matches, found %d, err %v; want none and errStop", len(got), found, err)
	}
	got, found, err = re.FindAllStringSubmatchCount(w, "a", 10, -1)
	if !errors.Is(err, errStop) || got != nil || found != 0 {
		t.Fatalf("after a stop: got %d matches, found %d, err %v; want none and errStop", len(got), found, err)
	}
}
