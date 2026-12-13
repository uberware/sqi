// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"fmt"
	"regexp/syntax"
	"strconv"
	"sync"
	"unicode/utf8"
)

// Bytes the regex cache charges for one unit of regexProgramSize, and for one
// compiled program's fixed structures. Measured on Go 1.26: about 50 bytes per
// instruction across literal, class, capture and repetition shapes, up to about
// 1.35 times that when Go also builds a one-pass program for an anchored
// pattern, and a few hundred bytes for a small pattern's fixed structures.
const (
	regexInstBytes  int64 = 96
	regexFixedBytes int64 = 1024
)

// regexProgramSize estimates the size of the program Go's compiler builds for a
// parsed pattern, without building it, in instructions plus character-class
// ranges.
//
// It follows regexp/syntax's Simplify and Compile: a counted repetition is
// written out in full (x{n,m} is n copies of x followed by m-n optional
// copies), an alternation adds one instruction per extra branch, a capture two,
// and every program starts with a fail and ends with a match instruction. A
// character class compiles to one instruction but keeps every range it holds,
// and the Unicode classes the shorthands translate to hold hundreds, so a class
// counts as its number of ranges. The estimate is never below the instruction
// count, so a pattern under the limit by this measure is under it in fact; for
// nested loops that can match empty it may be several times over.
//
// The arithmetic cannot overflow. Go's parser refuses a tree past about 3.3
// million instructions and nested repetition past 1,000, and the largest class
// is about 560,000 ranges, so the product stays near 10^12, far inside int64.
func regexProgramSize(re *syntax.Regexp) int64 {
	return 2 + regexNodeSize(re)
}

func regexNodeSize(re *syntax.Regexp) int64 {
	switch re.Op {
	case syntax.OpLiteral:
		return max(int64(len(re.Rune)), 1)
	case syntax.OpCapture:
		return regexNodeSize(re.Sub[0]) + 2
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest:
		// Go compiles a star whose body can match empty as (x+)?, one
		// instruction more than the plain loop.
		return regexNodeSize(re.Sub[0]) + 2
	case syntax.OpRepeat:
		return regexRepeatSize(re)
	case syntax.OpCharClass:
		return max(int64(len(re.Rune)/2), 1)
	case syntax.OpAnyCharNotNL:
		// Compiled as a class of two ranges, everything below and above "\n".
		return 2
	case syntax.OpConcat:
		var n int64
		for _, sub := range re.Sub {
			n += regexNodeSize(sub)
		}
		return max(n, 1)
	case syntax.OpAlternate:
		n := int64(len(re.Sub))
		for _, sub := range re.Sub {
			n += regexNodeSize(sub)
		}
		return n
	default:
		// Any-character, the empty-width assertions, an empty match and
		// no-match each compile to one instruction.
		return 1
	}
}

// regexRepeatSize is x{min,max}, written out as Simplify writes it.
func regexRepeatSize(re *syntax.Regexp) int64 {
	s := regexNodeSize(re.Sub[0])
	lo := int64(re.Min)
	if re.Max == -1 {
		// x{n,} is n-1 copies of x followed by x+, and x{0,} is x*: either way
		// at least one copy of x.
		return max(lo, 1)*s + 2
	}
	hi := int64(re.Max)
	if hi == 0 {
		return 1
	}
	return lo*s + (hi-lo)*(s+1)
}

// regexCacheBytes is what the cache charges against the memory limit for
// keeping one compiled pattern: the pattern text, the program estimate priced
// per unit, and a fixed overhead.
func regexCacheBytes(pattern string, insts int64) int64 {
	return int64(len(pattern)) + regexFixedBytes + insts*regexInstBytes
}

// regexExcerptBytes is how much of a refused pattern an error quotes. A pattern
// can be megabytes long, and an error message should not be.
const regexExcerptBytes = 40

// regexExcerpt is s cut to its first regexExcerptBytes bytes on a character
// boundary, and whether it was cut.
func regexExcerpt(s string) (string, bool) {
	if len(s) <= regexExcerptBytes {
		return s, false
	}
	cut := regexExcerptBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// truncatedQuote quotes a pattern for an error message, cut to its first
// regexExcerptBytes bytes.
func truncatedQuote(pattern string) string {
	head, cut := regexExcerpt(pattern)
	if !cut {
		return strconv.Quote(pattern)
	}
	return fmt.Sprintf("%q… (%d bytes)", head, len(pattern))
}

// regexParseError reports a pattern Go's parser refused. Go's own error embeds
// the offending text, which for some codes is the whole pattern, so it is cut
// to an excerpt the same way.
func regexParseError(pattern string, err error) error {
	if se, ok := errors.AsType[*syntax.Error](err); ok {
		head, cut := regexExcerpt(se.Expr)
		if cut {
			head += "…"
		}
		err = &syntax.Error{Code: se.Code, Expr: head}
	}
	return fmt.Errorf("invalid regular expression %s: %w", truncatedQuote(pattern), err)
}

// translatedPreParseSize bounds what Go's parser will build for a translated
// pattern, from the text alone, so a pattern too large to parse cheaply is
// refused before it is parsed.
//
// regexProgramSize sees a pattern only once Go's parser has built its tree, and
// the parser spends its own memory first: a few hundred bytes for each node, and
// for each Unicode property class every range of the property. A million copies
// of "." allocate about 280 MB, and 20,000 of \W, whose translation is
// [^\p{L}_\p{N}], over 400 MB. So this counts, without parsing, one unit per
// byte that can start a node (each of . ^ $ | ( ) [ \ * + ? {) and the ranges of
// each property class.
//
// It is a guard, not the estimate, and it stays under the limit for the largest
// pattern of every shape measured against the reference implementation, whose
// own source limit is 64 KiB: 32,760 copies of "a|", 16,379 of "(?:)", 1,541 of
// \s. It over-counts where Go merges nodes, most visibly an alternation of
// shorthand classes, which Go folds into one class: (?:\w|\w|…) is refused past
// about 70 branches where the reference accepts thousands. No real template
// writes one.
//
// translatePattern refuses \p and \P in a template's pattern, so every property
// class in its output is one it wrote for a shorthand (\d, \w, \s and their
// negations).
func translatedPreParseSize(translated string) int64 {
	var n int64
	for i := 0; i < len(translated); i++ {
		switch translated[i] {
		case '.', '^', '$', '|', '(', ')', '[', '*', '+', '?', '{':
			n++
		case '\\':
			n++
			if i+1 >= len(translated) {
				continue
			}
			i++ // the escaped character, so "\\p" is a backslash and a p
			c := translated[i]
			if (c != 'p' && c != 'P') || i+1 >= len(translated) || translated[i+1] != '{' {
				continue
			}
			end := i + 2
			for end < len(translated) && translated[end] != '}' {
				end++
			}
			n += propertyRanges(translated[i+2 : end])
		}
	}
	return n
}

// propertyRangeTable is how many ranges Go's parser builds for \p{name}, for
// the four names translatePattern writes (see unicodeWordSet, unicodeSpaceSet
// and its \d rewrite).
var propertyRangeTable = sync.OnceValue(func() map[string]int64 {
	table := map[string]int64{}
	for _, name := range []string{"L", "N", "Nd", "Zs"} {
		re, err := syntax.Parse(`\p{`+name+`}`, syntax.Perl)
		if err != nil {
			panic("expr: Go's parser refused \\p{" + name + "}: " + err.Error())
		}
		table[name] = max(int64(len(re.Rune)/2), 1)
	}
	return table
})

// propertyRanges is how many ranges Go's parser builds for \p{name}. A name
// the translation does not write cannot occur, and is counted as the largest.
func propertyRanges(name string) int64 {
	table := propertyRangeTable()
	if n, ok := table[name]; ok {
		return n
	}
	return table["L"]
}
