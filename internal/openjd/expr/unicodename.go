// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/unicode/runenames"
)

// The name aliases come from the Unicode Character Database's
// NameAliases-<version>.txt, embedded unchanged so its copyright and
// terms-of-use header travel with it; each data line is
// "code point;alias;type". runenames picks its Unicode version by Go release,
// so nameAliases is declared in one build-tagged file per version
// (unicodename_aliases*.go). TestNameAliases_MatchRuneNamesVersion checks that
// the embedded file's version is runenames.UnicodeVersion.

const (
	// cjkIdeographPrefix is the name Unicode gives CJK unified ideographs by
	// rule; runenames does not spell these names out.
	cjkIdeographPrefix = "CJK UNIFIED IDEOGRAPH-"
	// hangulSyllablePrefix starts the name Unicode composes for each Hangul
	// syllable from its jamo (Unicode Standard section 3.12).
	hangulSyllablePrefix = "HANGUL SYLLABLE "
	hangulSyllableBase   = 0xAC00
)

// The jamo short names that compose a Hangul syllable's name: a leading
// consonant, a vowel and an optional trailing consonant (Jamo.txt).
var (
	hangulLeading  = []string{"G", "GG", "N", "D", "DD", "R", "M", "B", "BB", "S", "SS", "", "J", "JJ", "C", "K", "T", "P", "H"}
	hangulVowel    = []string{"A", "AE", "YA", "YAE", "EO", "E", "YEO", "YE", "O", "WA", "WAE", "OE", "YO", "U", "WEO", "WE", "WI", "YU", "EU", "YI", "I"}
	hangulTrailing = []string{"", "G", "GG", "GS", "N", "NJ", "NH", "D", "L", "LG", "LM", "LB", "LS", "LT", "LP", "LH", "M", "B", "BS", "S", "SS", "NG", "J", "C", "K", "T", "P", "H"}
)

var (
	runeNamesOnce sync.Once
	runeNames     map[string]rune
)

// unicodeByName maps a Unicode character name to its rune, for the \N{name}
// string escape (section 1.1.5). It accepts a character's name, the name
// Unicode gives CJK unified ideographs and Hangul syllables by rule, and a
// formal name alias of any type. A named sequence is not a character and is
// not accepted. Names are compared without regard to ASCII case, as Python
// does; surrounding space is part of the name, so "\N{ BULLET }" is unknown.
//
// golang.org/x/text/unicode/runenames maps runes to names, so the reverse map
// is built by inverting it, then adding the 11,172 Hangul syllable names and
// the aliases: about 47,000 entries. That is done lazily, once per process,
// and only by an expression that uses the escape.
func unicodeByName(name string) (rune, bool) {
	upper, ok := asciiUpper(name)
	if !ok || upper == "" {
		return 0, false
	}
	if r, ok := cjkIdeographByName(upper); ok {
		return r, true
	}
	runeNamesOnce.Do(buildRuneNames)
	r, ok := runeNames[upper]
	return r, ok
}

// asciiUpper upper-cases an ASCII name. Every Unicode character name and alias
// is ASCII, so a name holding any other character is reported as not ASCII.
func asciiUpper(s string) (string, bool) {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	return strings.ToUpper(s), true
}

func buildRuneNames() {
	runeNames = make(map[string]rune)
	// runenames gives a placeholder such as "<CJK Ideograph>" or "<Hangul
	// Syllable>" for a character named by rule, so those are skipped here.
	for r := rune(0); r <= utf8.MaxRune; r++ {
		name := runenames.Name(r)
		if name == "" || strings.HasPrefix(name, "<") {
			continue
		}
		runeNames[name] = r
	}
	s := rune(hangulSyllableBase)
	for _, l := range hangulLeading {
		for _, v := range hangulVowel {
			for _, t := range hangulTrailing {
				runeNames[hangulSyllablePrefix+l+v+t] = s
				s++
			}
		}
	}
	for line := range strings.SplitSeq(nameAliases, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		code, rest, _ := strings.Cut(line, ";")
		alias, _, _ := strings.Cut(rest, ";")
		v, err := strconv.ParseUint(code, 16, 32)
		if err != nil || v > utf8.MaxRune || alias == "" {
			continue
		}
		runeNames[alias] = rune(v)
	}
}

// cjkIdeographByName resolves the "CJK UNIFIED IDEOGRAPH-<hex>" name form,
// which takes four or five hexadecimal digits. The code point is confirmed
// against runenames, so a well-formed name for a code point that is not an
// ideograph is still rejected.
func cjkIdeographByName(name string) (rune, bool) {
	hex, ok := strings.CutPrefix(name, cjkIdeographPrefix)
	if !ok || (len(hex) != 4 && len(hex) != 5) {
		return 0, false
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, false
	}
	r := rune(v) //nolint:gosec // G115: five hex digits at most, so v fits in a rune
	if !strings.HasPrefix(runenames.Name(r), "<CJK") {
		return 0, false
	}
	return r, true
}
