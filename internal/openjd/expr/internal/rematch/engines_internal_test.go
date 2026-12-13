// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type engine string

const (
	engineOnePass   engine = "onepass"
	engineBacktrack engine = "backtrack"
	engineNFA       engine = "nfa"
)

// engineFor reports which matcher doExecute picks for s, mirroring its
// dispatch order, so a row can prove the engine it was written to exercise.
func engineFor(re *Regexp, s string) engine {
	switch {
	case re.onepass != nil:
		return engineOnePass
	case len(s) < re.maxBitStateLen:
		return engineBacktrack
	default:
		return engineNFA
	}
}

// TestRematch_EachEngineIsExercised pins one row per matcher and checks the
// result against the standard library, so a change that silently routed
// every input down one engine would fail here rather than go unnoticed.
func TestRematch_EachEngineIsExercised(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		subject string
		want    engine
	}{
		{"onepass", `^a+b$`, "aaab", engineOnePass},
		{"onepass with captures", `^(a+)(b)$`, "aaab", engineOnePass},
		{"backtrack", `(a|ab)(c|bcd)`, "abcd", engineBacktrack},
		{"nfa, program too large to backtrack", `(?:ab|a){300}`, strings.Repeat("a", 300), engineNFA},
		{"nfa, input too long to backtrack", `(a|ab)(c|bcd)`, strings.Repeat("a", 40000) + "bcd", engineNFA},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			re, err := Compile(tc.pattern)
			if err != nil {
				t.Fatal(err)
			}
			if got := engineFor(re, tc.subject); got != tc.want {
				t.Fatalf("engine = %s, want %s (maxBitStateLen %d)", got, tc.want, re.maxBitStateLen)
			}
			std := regexp.MustCompile(tc.pattern)
			got, err := re.FindStringSubmatchIndex(NewWork(nil), tc.subject)
			if err != nil {
				t.Fatal(err)
			}
			if want := std.FindStringSubmatchIndex(tc.subject); !reflect.DeepEqual(got, want) {
				t.Errorf("FindStringSubmatchIndex = %v, want %v", got, want)
			}
			all, err := re.FindAllStringIndex(NewWork(nil), tc.subject, -1)
			if err != nil {
				t.Fatal(err)
			}
			if want := std.FindAllStringIndex(tc.subject, -1); !reflect.DeepEqual(all, want) {
				t.Errorf("FindAllStringIndex = %v, want %v", all, want)
			}
		})
	}
}
