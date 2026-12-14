// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestFindAllStringSubmatchCount_IsFindAllKeptAndCounted pins that keep
// changes only how many matches are returned: the count, the steps and the
// kept matches are the same as with no bound, on every engine.
// FindAllStringSubmatch is the call with no bound, so this compares the
// counting variant with itself; TestRematch_MatchesStdlib in package expr
// checks the matches against the standard library.
func TestFindAllStringSubmatchCount_IsFindAllKeptAndCounted(t *testing.T) {
	// Past the backtracker's 32,768-byte input limit for (\w)(\d), so the NFA
	// runs; under -race just past it.
	nfaRepeats := 30000
	if raceEnabled {
		nfaRepeats = 12000
	}
	nfaSubject := strings.Repeat("a1 ", nfaRepeats)
	if got := engineFor(mustCompile(t, `(\w)(\d)`), nfaSubject); got != engineNFA {
		t.Fatalf("engine = %s, want %s", got, engineNFA)
	}
	tests := []struct {
		pattern, subject string
	}{
		{`(\w)(\d)`, "a1 b2 c3 d4 e5"}, // backtracker
		{`(\w)(\d)`, nfaSubject},       // NFA
		{`^(a+)(b)`, "aaab"},           // one-pass
		{`x*`, "abc"},                  // empty matches
		{`(a)|(b)`, "abcab"},           // unset groups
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
