// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"fmt"
	"math"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/uberware/sqi/internal/openjd/expr/internal/rematch"
)

// errGroupReference is RFC 0006's rule that re_sub's replacement is literal
// text: "group references (\1, \g<1>, $1, ${1}) are not supported and are
// errors".
var errGroupReference = errors.New("group references in a replacement string are not supported")

// errControlCharacter is section 2.2.5's rule that re_sub's replacement may
// not contain a control character other than tab, LF or CR.
var errControlCharacter = errors.New("a replacement string may not contain a control character")

// reFuncs is RFC 0006's regular-expression group.
//
// Every pattern goes through translatePattern (repattern.go) before it reaches
// the engine, a fork of Go's regexp (internal/rematch) that counts its steps
// so a match can be refused past the evaluation's allowance (regexAllowance).
// The translation is required: Go's regexp is neither Python's re nor Rust's
// regex, and RFC 0006 defines the accepted dialect as the
// intersection of those two. See translatePattern's comment for the three
// directions in which they differ.
//
// Caching: every row that compiles a pattern takes FnCtx rather than Fn, so it
// can reach this evaluation's compiled-pattern cache (recache.go). That is a
// speed property only — section 1.3.10's charges are applied by callShape
// (ops.go) around the whole call, so a cached compile costs exactly what an
// uncached one costs.
//
// Cost: section 1.3.10 rule 3 names "regex functions" outright, so every row
// here declares Cost{ArgBytes: []int{0}} on the subject string (the value being
// matched against), never the pattern or the replacement/repl text. re_findall
// and re_split each produce a list, and charge no ResultElements for it: the
// number of matches does not move the count. See cost_misc_internal_test.go;
// where the reference counts differently, test/oracle/baseline-ops.txt.
var reFuncs = map[string][]Shape{
	// re_match and re_search differ only in anchoring. Both return the full
	// match at index 0 followed by the capture groups, or null.
	"re_match": {
		{Params: []Type{TString, TString}, Ret: UnionOf(ListOf(TString), TNull), Cost: Cost{ArgBytes: []int{0}}, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			return reFind(ec, args[0].AsStr(), args[1].AsStr(), "re_match")
		}},
	},
	"re_search": {
		{Params: []Type{TString, TString}, Ret: UnionOf(ListOf(TString), TNull), Cost: Cost{ArgBytes: []int{0}}, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			return reFind(ec, args[0].AsStr(), args[1].AsStr(), "re_search")
		}},
	},
	// re_findall's result shape depends on the pattern's group count, which is
	// a runtime value, so its declared return is a union. RFC 0006: full
	// matches with no group, the single group's captures with one, a list per
	// match with two or more.
	//
	// ArgBytes on the subject only -- not ResultElements, despite producing a
	// list: the reference's count tracks the subject's byte length, not the
	// match count.
	"re_findall": {
		{Params: []Type{TString, TString}, Ret: UnionOf(ListOf(TString), ListOf(ListOf(TString))), Cost: Cost{ArgBytes: []int{0}}, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			return reFindAll(ec, args[0].AsStr(), args[1].AsStr())
		}},
	},
	"re_sub": {
		{Params: []Type{TString, TString, TString}, Ret: TString, Cost: Cost{ArgBytes: []int{0}}, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			return reSub(ec, args[0].AsStr(), args[1].AsStr(), args[2].AsStr())
		}},
	},
	"re_escape": {
		{Params: []Type{TString}, Ret: TString, Cost: Cost{ArgBytes: []int{0}}, Fn: func(args []Value) (Value, error) {
			quoted := reEscape(args[0].AsStr())
			if err := checkStringBytes(len(quoted)); err != nil {
				return Value{}, err
			}
			return String(quoted), nil
		}},
	},
	// re_split: ArgBytes on the subject only, same reasoning as re_findall,
	// in both the 2-arg (unlimited) and 3-arg (maxsplit) forms.
	"re_split": {
		{Params: []Type{TString, TString}, Ret: ListOf(TString), Cost: Cost{ArgBytes: []int{0}}, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			return reSplit(ec, args[0].AsStr(), args[1].AsStr(), reSplitUnlimited)
		}},
		{Params: []Type{TString, TString, TInt}, Ret: ListOf(TString), Cost: Cost{ArgBytes: []int{0}}, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			return reSplit(ec, args[0].AsStr(), args[1].AsStr(), args[2].AsInt())
		}},
	},
}

// pySpecialChars is Python's own set of characters re.escape treats as
// special (Lib/re/__init__.py's _special_chars_map): the regex
// metacharacters plus the five ASCII whitespace bytes that matter under
// re.VERBOSE, which re.escape escapes unconditionally, not only in verbose
// mode. Go's regexp.QuoteMeta escapes only "\.+*?()|[]{}^$" — it misses "-",
// "&", "~" and "#", none of which are regexp.QuoteMeta metacharacters in
// Go's own dialect, but "-" is one everywhere it can appear: inside a
// character class. re_escape('a-z') fed back into a class, "[" + ... + "]",
// must produce a class holding the three literal characters 'a', '-' and
// 'z', not the range a-z: re_search('b', '[' + re_escape('a-z') + ']') must
// not match, and with regexp.QuoteMeta's escaping it does.
const pySpecialChars = "()[]{}?*+-|^$\\.&~# \t\n\r\v\f"

// reEscape is RFC 0006's re_escape: "escape regex metacharacters for literal
// matching". The specification names no algorithm, but the two engines
// named elsewhere for the dialect agree on one — Python's re.escape and the
// reference both escape the same set, pySpecialChars — so that is what this
// reproduces rather than Go's narrower regexp.QuoteMeta.
func reEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < utf8.RuneSelf && strings.ContainsRune(pySpecialChars, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// reSplitUnlimited is what the two-argument re_split shape (no maxsplit given)
// passes for "unlimited splits". It has to be a sentinel distinct from every
// maxsplit a template can pass: RFC 0006 says "at most maxsplit
// times", and a negative maxsplit means Python's re.split rule — no split at
// all, not unlimited — so -1 cannot double as the unlimited marker.
// math.MaxInt64 is never clamped down to by any real string length, so it
// always takes the "no explicit limit" path in reSplit below.
const reSplitUnlimited int64 = math.MaxInt64

// compilePattern translates and compiles, so no caller ever hands Go a raw
// spec-dialect pattern.
//
// It is the uncached primitive. Every function below reaches it through
// evalCtx.re.compile (recache.go) instead, so a pattern repeated within one
// evaluation — the comprehension case — is translated and compiled once. Call
// this directly only from a context that has no cache to consult.
//
// It also returns the program-size estimate, which the cache charges for
// keeping the result. The size is checked twice before anything is compiled:
// roughly on the translated text before Go parses it (translatedPreParseSize),
// then on the parsed tree (regexProgramSize). See maxRegexInstructions. The
// compiled program is then checked against maxRegexThreadInts, before anything
// matches.
func compilePattern(pattern string) (*rematch.Regexp, int64, error) {
	translated, err := translatePattern(pattern)
	if err != nil {
		return nil, 0, err
	}
	if err := checkRegexSize(pattern, translatedPreParseSize(translated)); err != nil {
		return nil, 0, err
	}
	tree, err := syntax.Parse(translated, syntax.Perl)
	if err != nil {
		return nil, 0, regexParseError(pattern, err)
	}
	size := regexProgramSize(tree)
	if err := checkRegexSize(pattern, size); err != nil {
		return nil, 0, err
	}
	re, err := rematch.Compile(translated)
	if err != nil {
		return nil, 0, regexParseError(pattern, err)
	}
	if err := checkRegexThreads(pattern, re.NFAThreadInts()); err != nil {
		return nil, 0, err
	}
	return re, size, nil
}

// reFind backs re_match and re_search, named by fn. re_match restricts the
// match to the start of the string, which is its whole difference from
// re_search.
func reFind(ec evalCtx, s, pattern, fn string) (Value, error) {
	anchored := fn == "re_match"
	re, err := ec.re.compile(pattern)
	if err != nil {
		return Value{}, err
	}
	// Go's search is leftmost, so if any match starts at offset 0 the one it
	// finds starts at 0. That makes "the leftmost match begins at 0" an exact
	// test for Python's re.match anchoring — no second, anchored search is
	// needed.
	loc, err := re.FindStringSubmatchIndex(ec.m.regexWork(fn, len(s)), s)
	if err != nil {
		return Value{}, err
	}
	if len(loc) == 0 || (anchored && loc[0] != 0) {
		return Value{Type: TNull}, nil
	}
	// loc holds one (start, end) byte-offset pair per group, in the same
	// order FindStringSubmatch would return the strings themselves — a
	// non-participating group's pair is (-1, -1). Deriving the strings from
	// these offsets directly avoids a second regex pass over s.
	n := len(loc) / 2
	if err := checkElementCount(n); err != nil {
		return Value{}, err
	}
	vals := make([]Value, n)
	for i := range n {
		start, end := loc[2*i], loc[2*i+1]
		if start < 0 {
			vals[i] = String("")
		} else {
			vals[i] = String(s[start:end])
		}
	}
	return List(TString, vals), nil
}

// reFindAll backs re_findall, whose result shape depends on the group count.
func reFindAll(ec evalCtx, s, pattern string) (Value, error) {
	return reFindAllKeeping(ec, s, pattern, reFindAllKeep)
}

// reFindAllKeeping is reFindAll building no more than keep(groups) matches
// for a pattern with groups groups. Its tests pass a keep past maxElements to
// build every match.
func reFindAllKeeping(ec evalCtx, s, pattern string, keep func(groups int) int) (Value, error) {
	re, err := ec.re.compile(pattern)
	if err != nil {
		return Value{}, err
	}
	// Bounded at the point of allocation: a zero-width pattern can match at
	// every byte position, so an unbounded -1 here would build up to
	// maxStringBytes+1 submatch slices before checkElementCount below ever
	// runs. maxElements+1 lets the engine itself stop at the bound.
	//
	// The engine builds no more matches than the checks below can accept
	// (reFindAllKeep) but goes on counting to maxElements+1, so the checks see
	// the same count and the matching the same steps as if every match were
	// built, and a refusal reads the same. Building every match costs
	// groups+1 strings each, which is large for a pattern with thousands of
	// groups.
	groups := re.NumSubexp()
	matches, found, err := re.FindAllStringSubmatchCount(ec.m.regexWork("re_findall", len(s)), s,
		keep(groups), maxElements+1)
	if err != nil {
		return Value{}, err
	}
	if err := checkElementCount(found); err != nil {
		return Value{}, err
	}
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
		// This branch builds one inner list per match, so the quantity that
		// matters is the product len(matches)*groups, not len(matches) alone
		// — a pattern with a large capturing-group count can hold
		// len(matches) small while the product is still enormous.
		// checkRepeat guards that product itself, before any inner list is
		// allocated; see its own doc for why forming the product first and
		// checking the result is not a check at all.
		if _, err := checkRepeat(groups, int64(found), maxElements); err != nil {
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

// reFindAllKeep is the most matches re_findall can return for a pattern with
// groups groups: checkElementCount refuses more than maxElements, and for two
// or more groups checkRepeat refuses more than maxRepeats(groups, maxElements).
func reFindAllKeep(groups int) int {
	if groups < 2 {
		return maxElements
	}
	return int(maxRepeats(groups, maxElements))
}

// reSub backs re_sub. The replacement is literal: RFC 0006 states that group
// references are errors, so this rejects all four spellings and then uses
// Go's literal replacement, which does not expand "$1" either. A replacement
// holding a control character is also an error (rejectControlCharacters).
//
// The output size is bounded arithmetically, before any replacement is ever
// built. re.FindAllStringIndex allocates only byte-offset pairs, so counting
// matches and summing their matched-byte lengths is cheap regardless of what
// repl is. re.ReplaceAllLiteralString, by contrast, materializes the whole
// result first — and a pattern that matches zero-width at every position, on
// a string already at maxStringBytes, times a multi-KB repl, would allocate
// gigabytes before a check on the result could ever run. That is the same
// hazard replaceAll (funcsstrfind.go) already guards against for plain
// string replacement.
func reSub(ec evalCtx, s, pattern, repl string) (Value, error) {
	if err := rejectGroupReferences(repl); err != nil {
		return Value{}, err
	}
	if err := rejectControlCharacters(repl); err != nil {
		return Value{}, err
	}
	re, err := ec.re.compile(pattern)
	if err != nil {
		return Value{}, err
	}
	// Bounded even while only counting: an unbounded -1 here would let a
	// zero-width pattern enumerate maxStringBytes+1 matches before anything
	// downstream could object.
	locs, err := re.FindAllStringIndex(ec.m.regexWork("re_sub", len(s)), s, maxElements+1)
	if err != nil {
		return Value{}, err
	}
	if err := checkElementCount(len(locs)); err != nil {
		return Value{}, err
	}
	var matchedBytes int
	for _, loc := range locs {
		matchedBytes += loc[1] - loc[0]
	}
	// checkRepeat guards the multiplication itself, not just its result — see
	// its own doc for why forming len(repl)*len(locs) directly and checking
	// afterward is not a check at all.
	replTotal, err := checkRepeat(len(repl), int64(len(locs)), maxStringBytes)
	if err != nil {
		return Value{}, err
	}
	outLen := int64(len(s)-matchedBytes) + replTotal
	if err := checkStringBytes(int(outLen)); err != nil {
		return Value{}, err
	}
	out, err := re.ReplaceAllLiteralString(ec.m.regexWork("re_sub", len(s)), s, repl)
	if err != nil {
		return Value{}, err
	}
	return String(out), nil
}

// rejectGroupReferences refuses the four spellings RFC 0006 names.
func rejectGroupReferences(repl string) error {
	for i := 0; i < len(repl); i++ {
		switch repl[i] {
		case '\\':
			if i+1 < len(repl) && (isDigitByte(repl[i+1]) || strings.HasPrefix(repl[i+1:], "g<")) {
				return fmt.Errorf("%w: %q", errGroupReference, repl)
			}
			i++
		case '$':
			if i+1 < len(repl) && (isDigitByte(repl[i+1]) || repl[i+1] == '{') {
				return fmt.Errorf("%w: %q", errGroupReference, repl)
			}
		}
	}
	return nil
}

// rejectControlCharacters refuses a replacement holding a character of Unicode
// general category Cc (U+0000 to U+001F and U+007F to U+009F) other than tab,
// LF and CR. It runs whether or not the pattern matches. It catches a group
// reference written in a non-raw string: '\1' decodes to U+0001, so U+0001 to
// U+0007 get a hint naming that cause.
func rejectControlCharacters(repl string) error {
	for _, r := range repl {
		if !unicode.IsControl(r) || r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		if r >= 1 && r <= 7 {
			return fmt.Errorf("%w: %U (a non-raw '\\%d' decodes to %U; "+
				"re_sub replacements are literal text and group references are not supported)",
				errControlCharacter, r, r, r)
		}
		return fmt.Errorf("%w: %U", errControlCharacter, r)
	}
	return nil
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// reSplit backs re_split. RFC 0006 documents maxsplit as "at most maxsplit
// times" and defines nothing below zero; Python's re.split — the function
// RFC 0006's dialect is built against — returns the string unsplit for a
// negative maxsplit, and that is the ruling here too: a negative maxsplit
// means no split at all.
//
// This differs from split()/rsplit() (funcsstrsplit.go); do not change one to
// match the other. There a negative maxsplit does mean unlimited, which is
// correct because those functions follow
// str.split's own convention, a different Python method with a different
// rule for the same-shaped argument. The reference discards the string
// entirely for a negative re_split maxsplit ("[]"), which is wrong under any
// reading of the spec text and is baselined as the reference's own bug.
func reSplit(ec evalCtx, s, pattern string, maxsplit int64) (Value, error) {
	re, err := ec.re.compile(pattern)
	if err != nil {
		return Value{}, err
	}
	if maxsplit < 0 {
		return List(TString, []Value{String(s)}), nil
	}
	// Bounded even in the unlimited case (maxsplit == reSplitUnlimited): Go's
	// own -1 sentinel to Split would let a zero-width pattern split into
	// maxStringBytes+1 parts before the size is ever checked. maxElements+1
	// lets the engine itself stop at the bound, so the existing
	// checkElementCount call below reports the overflow rather than merely
	// observing it after an unbounded split already ran.
	n := maxElements + 1
	if maxsplit < int64(maxElements) {
		// Go counts result parts where RFC 0006 counts splits, so the limit is
		// one higher. maxsplit is clamped to the string length first: it
		// arrives as an arbitrary int64 and could otherwise overflow int.
		if maxsplit > int64(len(s)) {
			maxsplit = int64(len(s))
		}
		n = int(maxsplit) + 1
	}
	parts, err := re.Split(ec.m.regexWork("re_split", len(s)), s, n)
	if err != nil {
		return Value{}, err
	}
	if err := checkElementCount(len(parts)); err != nil {
		return Value{}, err
	}
	vals := make([]Value, len(parts))
	for i, p := range parts {
		vals[i] = String(p)
	}
	return List(TString, vals), nil
}
