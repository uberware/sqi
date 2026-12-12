// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"fmt"
	"regexp/syntax"
	"strconv"
	"unicode/utf8"
)

// Bytes the regex cache charges for one compiled program, as an estimate of what
// Go retains for it. Measured on Go 1.26: about 50 bytes per instruction across
// literal, class, capture and repetition shapes, and a few hundred bytes for a
// small pattern's fixed structures.
const (
	regexInstBytes  int64 = 64
	regexFixedBytes int64 = 1024
)

// regexSizeCeiling is where regexProgramSize stops counting. Anything past
// maxRegexInstructions is refused, so the exact figure beyond it only matters
// for the error message, and saturating keeps the arithmetic from overflowing.
const regexSizeCeiling int64 = 1 << 40

// regexProgramSize estimates how many instructions Go's compiler builds for a
// parsed pattern, without building them.
//
// It follows regexp/syntax's Simplify and Compile: a counted repetition is
// written out in full (x{n,m} is n copies of x followed by m-n optional
// copies), an alternation adds one instruction per extra branch, a capture two,
// and every program starts with a fail and ends with a match instruction. The
// estimate is never below the real count, so a pattern under the limit by this
// measure is under it in fact, and stays within about a factor of two of it.
func regexProgramSize(re *syntax.Regexp) int64 {
	return satAdd(2, regexNodeSize(re))
}

func regexNodeSize(re *syntax.Regexp) int64 {
	switch re.Op {
	case syntax.OpLiteral:
		return max(int64(len(re.Rune)), 1)
	case syntax.OpCapture:
		return satAdd(regexNodeSize(re.Sub[0]), 2)
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest:
		// Go compiles a star whose body can match empty as (x+)?, one
		// instruction more than the plain loop.
		return satAdd(regexNodeSize(re.Sub[0]), 2)
	case syntax.OpRepeat:
		return regexRepeatSize(re)
	case syntax.OpConcat:
		var n int64
		for _, sub := range re.Sub {
			n = satAdd(n, regexNodeSize(sub))
		}
		return max(n, 1)
	case syntax.OpAlternate:
		n := int64(len(re.Sub))
		for _, sub := range re.Sub {
			n = satAdd(n, regexNodeSize(sub))
		}
		return n
	default:
		// Character classes, any-character, the empty-width assertions, an
		// empty match and no-match each compile to one instruction.
		return 1
	}
}

// regexRepeatSize is x{min,max}, written out as Simplify writes it.
func regexRepeatSize(re *syntax.Regexp) int64 {
	s := regexNodeSize(re.Sub[0])
	lo := int64(re.Min)
	if re.Max == -1 {
		// x{n,} is n-1 copies of x followed by x+.
		return satAdd(satMul(lo, s), 2)
	}
	hi := int64(re.Max)
	if hi == 0 {
		return 1
	}
	return satAdd(satMul(lo, s), satMul(hi-lo, satAdd(s, 1)))
}

func satAdd(a, b int64) int64 {
	if a >= regexSizeCeiling-b {
		return regexSizeCeiling
	}
	return a + b
}

func satMul(a, b int64) int64 {
	if a != 0 && b > regexSizeCeiling/a {
		return regexSizeCeiling
	}
	return min(a*b, regexSizeCeiling)
}

// regexCacheBytes is what the cache charges against the memory limit for
// keeping one compiled pattern: the pattern text, the program estimate priced
// per instruction, and a fixed overhead.
func regexCacheBytes(pattern string, insts int64) int64 {
	return int64(len(pattern)) + regexFixedBytes + satMul(insts, regexInstBytes)
}

// regexExcerptBytes is how much of a refused pattern an error quotes. A pattern
// can be megabytes long, and an error message should not be.
const regexExcerptBytes = 40

// truncatedQuote quotes a pattern for an error message, cut to its first
// regexExcerptBytes bytes on a character boundary.
func truncatedQuote(pattern string) string {
	if len(pattern) <= regexExcerptBytes {
		return strconv.Quote(pattern)
	}
	cut := regexExcerptBytes
	for cut > 0 && !utf8.RuneStart(pattern[cut]) {
		cut--
	}
	return fmt.Sprintf("%q… (%d bytes)", pattern[:cut], len(pattern))
}
