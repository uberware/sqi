// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"strconv"
	"strings"
	"testing"

	"golang.org/x/text/unicode/runenames"
)

func TestUnicodeByName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  rune
	}{
		{"ascii letter", "LATIN SMALL LETTER A", 'a'},
		{"symbol", "BULLET", '•'},
		{"pictograph", "SNOWMAN", '☃'},
		{"astral plane", "GRINNING FACE", '\U0001F600'},
		{"accented latin", "LATIN SMALL LETTER E WITH ACUTE", 'é'},
		{"lookup is case insensitive", "snowman", '☃'},
		{"algorithmic cjk name", "CJK UNIFIED IDEOGRAPH-4E00", '一'},
		{"cjk name in any case", "cjk unified ideograph-4e00", '一'},
		{"cjk name outside the bmp", "CJK UNIFIED IDEOGRAPH-20000", '\U00020000'},
		{"first hangul syllable", "HANGUL SYLLABLE GA", '\uAC00'},
		{"hangul syllable with a trailing consonant", "HANGUL SYLLABLE GAG", '\uAC01'},
		{"hangul syllable with no leading consonant name", "HANGUL SYLLABLE A", '\uC544'},
		{"last hangul syllable", "HANGUL SYLLABLE HIH", '\uD7A3'},
		{"hangul syllable mid-table", "HANGUL SYLLABLE DALG", '\uB2ED'},
		{"hangul syllable with a compound vowel and trailing consonant", "HANGUL SYLLABLE PWILH", '\uD4DB'},
		{"cjk compatibility ideograph by its listed name", "CJK COMPATIBILITY IDEOGRAPH-F900", '\uF900'},
		{"hangul name in any case", "hangul syllable ga", '\uAC00'},
		{"control alias", "LINE FEED", '\n'},
		{"alternate alias", "BYTE ORDER MARK", '\uFEFF'},
		{"abbreviation alias", "NBSP", '\u00A0'},
		{"correction alias", "LATIN CAPITAL LETTER GHA", '\u01A2'},
		{"figment alias", "PADDING CHARACTER", '\u0080'},
		{"alias in any case", "byte order mark", '\uFEFF'},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := unicodeByName(tt.input)
			if !ok {
				t.Fatalf("unicodeByName(%q) not found", tt.input)
			}
			if got != tt.want {
				t.Errorf("unicodeByName(%q) = U+%04X; want U+%04X", tt.input, got, tt.want)
			}
		})
	}
}

func TestUnicodeByName_NotFound(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"nonsense", "NOT A REAL CHARACTER NAME"},
		{"placeholder names are not exposed", "<CJK IDEOGRAPH>"},
		{"cjk name outside the ideograph blocks", "CJK UNIFIED IDEOGRAPH-0041"},
		{"cjk name with three digits", "CJK UNIFIED IDEOGRAPH-4E0"},
		{"cjk name with six digits", "CJK UNIFIED IDEOGRAPH-004E00"},
		{"cjk unified name for a compatibility ideograph", "CJK UNIFIED IDEOGRAPH-F900"},
		{"cjk unified name for a unified ideograph in the compatibility block", "CJK UNIFIED IDEOGRAPH-FA0E"},
		{"hangul name with no syllable", "HANGUL SYLLABLE XYZ"},
		{"named sequence", "LATIN CAPITAL LETTER A WITH MACRON AND GRAVE"},
		{"surrounding space", " BULLET "},
		{"non-ascii letter that upper-cases to ascii", "latın small letter a"},
		{"empty", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if r, ok := unicodeByName(tt.input); ok {
				t.Errorf("unicodeByName(%q) = U+%04X, true; want not found", tt.input, r)
			}
		})
	}
}

// The aliases and the character names must come from one Unicode version, or
// an alias can name a character whose own name is unknown. When runenames
// gains a new version, add that version's NameAliases file and a build-tagged
// unicodename_aliases*.go to embed it.
func TestNameAliases_MatchRuneNamesVersion(t *testing.T) {
	first, _, _ := strings.Cut(nameAliases, "\n")
	if want := "# NameAliases-" + runenames.UnicodeVersion + ".txt"; first != want {
		t.Fatalf("the embedded NameAliases file starts %q; want %q (runenames is Unicode %s)", first, want, runenames.UnicodeVersion)
	}
}

// Each syllable's name is composed from these tables in order, so their sizes
// fix every syllable's code point (Unicode Standard section 3.12).
func TestHangulJamoTables(t *testing.T) {
	if l, v, tr := len(hangulLeading), len(hangulVowel), len(hangulTrailing); l != 19 || v != 21 || tr != 28 {
		t.Fatalf("jamo tables hold %d, %d and %d names; want 19, 21 and 28", l, v, tr)
	}
}

func TestUnicodeByName_EveryAlias(t *testing.T) {
	count := 0
	for line := range strings.SplitSeq(nameAliases, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		fields := strings.Split(line, ";")
		if len(fields) != 3 {
			t.Fatalf("malformed NameAliases line %q", line)
		}
		want, err := strconv.ParseUint(fields[0], 16, 32)
		if err != nil {
			t.Fatalf("NameAliases line %q: %v", line, err)
		}
		if got, ok := unicodeByName(fields[1]); !ok || got != rune(want) {
			t.Errorf("unicodeByName(%q) = U+%04X, %t; want U+%04X", fields[1], got, ok, want)
		}
		count++
	}
	if count == 0 {
		t.Fatal("the embedded NameAliases file holds no aliases")
	}
}

func TestLexString_NamedEscape(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"named escape", `'\N{BULLET}'`, "•"},
		{"named escape among text", `'a\N{SNOWMAN}b'`, "a☃b"},
		{"raw string does not decode it", `r'\N{BULLET}'`, `\N{BULLET}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toks, err := tokenize(tt.src)
			if err != nil {
				t.Fatalf("tokenize(%s): %v", tt.src, err)
			}
			if toks[0].s != tt.want {
				t.Errorf("value = %q; want %q", toks[0].s, tt.want)
			}
		})
	}
}

func TestLexString_NamedEscapeRejected(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantMsg string
	}{
		{"no braces", `'\Nx'`, "name in braces"},
		{"missing closing brace", `'\N{BULLET'`, "closing brace"},
		{"unknown name", `'\N{NOT A CHARACTER}'`, "unknown unicode character name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tokenize(tt.src)
			if err == nil {
				t.Fatalf("tokenize(%s) = nil error; want an error", tt.src)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %q; want it to contain %q", err.Error(), tt.wantMsg)
			}
		})
	}
}
