// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestRegexFunctions covers RFC 0006's six regex functions. Every expected
// value was produced by the reference implementation.
//
// The re_findall rows encode its most surprising rule: the result shape
// depends on the pattern's group count. Zero groups yields the full matches,
// one group yields that group's captures instead of the full matches, and two
// or more yields a list per match.
func TestRegexFunctions(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		want     string
		wantType string
	}{
		{"re_search finds anywhere", `re_search('asset_v042_final.abc', '_v(\d+)')`, `["_v042", "042"]`, "list[string]"},
		{"re_search with no groups", `re_search('hello123', '\d+')`, `["123"]`, "list[string]"},
		{"re_search misses", `re_search('abc', 'z')`, "null", "nulltype"},
		{"re_match anchors at the start", `re_match('v042_final', 'v(\d+)')`, `["v042", "042"]`, "list[string]"},
		{"re_match refuses a later match", `re_match('asset_v042', 'v(\d+)')`, "null", "nulltype"},
		{"re_findall no groups gives full matches", `re_findall('shot010_shot020', 'shot\d+')`, `["shot010", "shot020"]`, "list[string]"},
		{"re_findall one group gives that group", `re_findall('shot010_shot020', 'shot(\d+)')`, `["010", "020"]`, "list[string]"},
		{"re_findall two groups gives lists", `re_findall('v1.2 and v4.5', 'v(\d+)\.(\d+)')`, `[["1", "2"], ["4", "5"]]`, "list[list[string]]"},
		{"re_findall misses", `re_findall('abc', '\d')`, "[]", "list[string]"},
		{"re_sub replaces every match", `re_sub('frame_001', '\d+', '002')`, "frame_002", "string"},
		{"re_sub with no match", `re_sub('abc', '\d', 'x')`, "abc", "string"},
		{"re_escape quotes metacharacters", `re_escape('file[1].txt')`, `file\[1\]\.txt`, "string"},
		// regexp.QuoteMeta does not escape "-", which only means something
		// special inside a character class — but that is exactly the
		// context re_escape's own doc example
		// (re_escape("file[1].txt")) puts its output in when reused as a
		// literal. Python's re.escape and the reference both escape it.
		{"re_escape quotes the dash, which QuoteMeta misses", `re_escape('a-z')`, `a\-z`, "string"},
		// The dash quoted above actually neutralizes the range when spliced
		// back into a class: 'b' sits between 'a' and 'z' but must not
		// match, since the class now holds the three literal characters
		// 'a', '-' and 'z', not the range a-z.
		{"escaped dash stops it from forming a range in a class", `re_search('b', '[' + re_escape('a-z') + ']')`, "null", "nulltype"},
		{"re_split on a pattern", `re_split('a1b2c', '\d')`, `["a", "b", "c"]`, "list[string]"},
		{"re_split with maxsplit", `re_split('a1b2c', '\d', 1)`, `["a", "b2c"]`, "list[string]"},
		// RFC 0006: "at most maxsplit times", nothing defined below zero.
		// Python's re.split returns the string unsplit for a negative
		// maxsplit, and that is the ruling here — different
		// from split()/rsplit(), where negative means unlimited
		// because that is str.split's own rule (see reSplit's doc).
		{"negative maxsplit means no split at all", `re_split('a1b2c', '\d', -1)`, `["a1b2c"]`, "list[string]"},
		{"unicode digit class", `re_search('٣', '\d')`, `["٣"]`, "list[string]"},
		{"method form", `'hello123'.re_search('\d+')`, `["123"]`, "list[string]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Eval(tc.src, MapSymbols{}, TAny)
			if err != nil {
				t.Fatalf("Eval(%q) failed: %v", tc.src, err)
			}
			if got := v.String(); got != tc.want {
				t.Errorf("Eval(%q) = %q, want %q", tc.src, got, tc.want)
			}
			if got := v.Type.String(); got != tc.wantType {
				t.Errorf("Eval(%q) typed %s, want %s", tc.src, got, tc.wantType)
			}
		})
	}
}

// TestRegexFunctions_RejectPatterns confirms the scanner's refusals actually
// reach a caller, rather than the functions compiling the raw pattern with Go
// and getting Go's own answer.
func TestRegexFunctions_RejectPatterns(t *testing.T) {
	tests := []struct {
		src     string
		wantErr error
	}{
		{`re_search('abc', '')`, errEmptyPattern},
		{`re_split('abc', '')`, errEmptyPattern},
		{`re_split('abc', '', 2)`, errEmptyPattern},
		{`re_sub('abc', '', 'x')`, errEmptyPattern},
		{`re_search('abc', r'llo\z')`, errUnsupportedRegex},
		{`re_search('abc', r'foo(?=bar)')`, errUnsupportedRegex},
		{`re_search('abc', r'(?<=foo)bar')`, errUnsupportedRegex},
		{`re_search('abc', r'(a)\1')`, errUnsupportedRegex},
		{`re_search('abc', r'(?P<n>a)(?P=n)')`, errUnsupportedRegex},
		{`re_search('abc', r'\p{Nd}')`, errUnsupportedRegex},
		// Section 2.2.5: a Cc character other than tab, LF or CR in the
		// replacement, whether or not the pattern matches.
		{`re_sub('ab', '(a)', '\1')`, errControlCharacter},
		{`re_sub('a-b', '-', '\0')`, errControlCharacter},
		{`re_sub('a-b', '-', 'x\fy')`, errControlCharacter},
		{`re_sub('a-b', '-', '\v')`, errControlCharacter},
		{`re_sub('a-b', '-', '\x7f')`, errControlCharacter},
		{`re_sub('a-b', '-', '\x80')`, errControlCharacter},
		{`re_sub('a-b', '-', '\x85')`, errControlCharacter},
		{`re_sub('a-b', '-', '\x9f')`, errControlCharacter},
		{`re_sub('abc', '\d', '\x01')`, errControlCharacter},
	}
	for _, tc := range tests {
		t.Run(tc.src, func(t *testing.T) {
			_, err := Eval(tc.src, MapSymbols{}, TAny)
			if err == nil {
				t.Fatalf("Eval(%q) succeeded; want %v", tc.src, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Eval(%q) = %v, want it to wrap %v", tc.src, err, tc.wantErr)
			}
		})
	}
}

// TestReSub_RejectsGroupReferences pins RFC 0006's rule that re_sub's
// replacement is literal text and every group-reference spelling is an error.
//
// The backslash forms are raw strings: a non-raw '\1' decodes to U+0001, which
// TestRegexFunctions_RejectPatterns covers.
func TestReSub_RejectsGroupReferences(t *testing.T) {
	for _, src := range []string{
		`re_sub('frame_001', '\d+', r'\1')`,
		`re_sub('frame_001', '\d+', r'\g<1>')`,
		`re_sub('frame_001', '\d+', '$1')`,
		`re_sub('frame_001', '\d+', '${1}')`,
	} {
		t.Run(src, func(t *testing.T) {
			_, err := Eval(src, MapSymbols{}, TAny)
			if err == nil {
				t.Fatalf("Eval(%q) succeeded; want a group-reference rejection", src)
			}
			if !errors.Is(err, errGroupReference) {
				t.Errorf("Eval(%q) = %v, want it to wrap errGroupReference", src, err)
			}
		})
	}
}

// TestReSub_ControlCharacterHint pins the hint for the case the rule exists
// for: a group reference written in a non-raw string.
func TestReSub_ControlCharacterHint(t *testing.T) {
	_, err := Eval(`re_sub('ab', '(a)', '\1')`, MapSymbols{}, TAny)
	if err == nil {
		t.Fatal("Eval succeeded; want a control-character rejection")
	}
	want := `U+0001 (a non-raw '\1' decodes to U+0001; re_sub replacements are literal text and group references are not supported)`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to contain %q", err, want)
	}
	_, err = Eval(`re_sub('ab', 'a', '\x7f')`, MapSymbols{}, TAny)
	if err == nil || strings.Contains(err.Error(), "non-raw") {
		t.Errorf("error for U+007F = %v, want a rejection without the group-reference hint", err)
	}
}

// TestReSub_AllowsSomeControlCharacters pins what section 2.2.5's refusal
// (in TestRegexFunctions_RejectPatterns) leaves alone: tab, LF and CR may
// appear in a replacement, a non-raw octal escape that decodes to one of those
// or to a printable character is not caught, a character outside category Cc
// (NBSP, a format or line separator) is not caught, and the subject and
// pattern are not checked.
func TestReSub_AllowsSomeControlCharacters(t *testing.T) {
	tests := []struct {
		src  string
		want string
	}{
		{`re_sub('a,b', ',', '\t')`, "a\tb"},
		{`re_sub('a,b', ',', '\n')`, "a\nb"},
		{`re_sub('a,b', ',', '\r')`, "a\rb"},
		{`re_sub('a,b', ',', '\11')`, "a\tb"},
		{`re_sub('a,b', ',', '\12')`, "a\nb"},
		{`re_sub('a,b', ',', '\15')`, "a\rb"},
		{`re_sub('a,b', ',', '\101')`, "aAb"},
		{`re_sub('a,b', ',', '\xa0')`, "a\u00a0b"},
		{`re_sub('a,b', ',', '\u200b')`, "a\u200bb"},
		{`re_sub('a,b', ',', '\u2028')`, "a\u2028b"},
		{`re_sub('a\x01b', '\x01', '-')`, "a-b"},
		{`re_sub('\x7f', '\x7f', 'x')`, "x"},
	}
	for _, tt := range tests {
		t.Run(tt.src, func(t *testing.T) {
			v, err := Eval(tt.src, MapSymbols{}, TAny)
			if err != nil {
				t.Fatalf("Eval(%q): %v", tt.src, err)
			}
			if got := v.AsStr(); got != tt.want {
				t.Errorf("Eval(%q) = %q, want %q", tt.src, got, tt.want)
			}
		})
	}
}

// TestReSub_DollarIsLiteralOtherwise is the other half: Go's own
// ReplaceAllString would expand "$name", so re_sub must use the literal
// variant. A dollar that is not a group reference has to survive.
func TestReSub_DollarIsLiteralOtherwise(t *testing.T) {
	v, err := Eval(`re_sub('a1b', '\d', '$')`, MapSymbols{}, TAny)
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if got := v.String(); got != "a$b" {
		t.Errorf(`re_sub('a1b', '\d', '$') = %q, want "a$b"`, got)
	}
}

// TestReSub_BoundsBeforeAllocating pins that reSub bounds its output size
// arithmetically before building the replaced string, not after.
//
// The exploit shape is a pattern that matches zero-width at every position
// (so roughly len(s)+1 matches) times a repl long enough that the naive
// product is many gigabytes, even though s and repl are each, individually,
// unremarkable. Naively, re.ReplaceAllLiteralString would build that whole
// product — here, roughly 200,001 matches times a 32KB repl, on the order of
// 6GB — before any check on the result could run. (s does not need to be at
// the full maxStringBytes for this: growing repl costs a check-after-allocate
// implementation everything and reSub nothing, since reSub never touches
// repl's bytes until after the arithmetic bound already passed — only its
// length. A smaller s keeps this test's normal run fast without weakening
// what it proves.)
//
// Asserting only that an error comes back is not enough: that would also
// pass on check-after-allocate code, given a machine with room to actually
// build several gigabytes. The timeout is what makes this test prove the
// allocation never happens: correct code rejects this by pure arithmetic in
// well under a second, even under -race, while code that builds the
// oversized string first runs for several seconds and exceeds the deadline,
// even though its final answer would be the same error.
func TestReSub_BoundsBeforeAllocating(t *testing.T) {
	s := strings.Repeat("a", 200_000)
	repl := strings.Repeat("x", 32_768)

	done := make(chan struct{})
	var v Value
	var err error
	go func() {
		defer close(done)
		v, err = reSub(newEvalCtx("", nil, nil), s, `x*`, repl)
	}()

	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("reSub did not return within 8s; it is likely building the oversized replacement before checking its size, rather than bounding the size arithmetically first")
	}

	if err == nil {
		t.Fatalf("reSub(...) = %v, <nil>; want a too-large error", v)
	}
	if !errors.Is(err, errTooLarge) {
		t.Errorf("reSub(...) = %v, want it to wrap errTooLarge", err)
	}
}
