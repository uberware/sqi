// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp/syntax"
	"strconv"
	"strings"
	"testing"
)

// compiledInstructions is what Go's own compiler produces for a pattern: the
// figure regexProgramSize estimates without compiling.
func compiledInstructions(t *testing.T, pattern string) int {
	t.Helper()
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		t.Fatalf("syntax.Parse(%q): %v", pattern, err)
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		t.Fatalf("syntax.Compile(%q): %v", pattern, err)
	}
	return len(prog.Inst)
}

// estimateOf is regexProgramSize for a pattern given as text.
func estimateOf(t *testing.T, pattern string) int64 {
	t.Helper()
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		t.Fatalf("syntax.Parse(%q): %v", pattern, err)
	}
	return regexProgramSize(tree)
}

// TestRegexProgramSize_BoundsTheCompiledProgram pins the estimate against the
// program Go builds. It must never be below it, or a pattern past the
// limit would slip through and compile.
func TestRegexProgramSize_BoundsTheCompiledProgram(t *testing.T) {
	patterns := []string{
		`a`, `abc`, `(?i)abc`, `\d+`, `[a-z]`, `[^a]`, `.`, `(?s).`, `^`, `$`, `\b`,
		`(a)`, `(?:a)`, `(?P<n>a)`, `a*`, `a+`, `a?`, `a*?`, `(?:ab)*`, `(?:ab)+`,
		`a{3}`, `a{3,}`, `a{3,7}`, `a{0,5}`, `a{0,}`, `a{1,}`, `a{0}`, `a{0,0}`, `(?:ab){2,4}`,
		`a|b`, `a|b|c|d`, `ab|cd`, `(?:a|)`, `(?:|a)`, `(a|b)*c`, `x(?:y|z)+w`,
		`(?:(?:a{10}){10}){10}`, `(?:(a|b){3}c){4,6}`, `^frame_(\d{4})\.exr$`,
		`(?i)error`, `shot\d+\.exr`, `(?:a{100}){10}`, strings.Repeat(`a{1000}`, 30),
		`(?:^){1000}`, `(?:a?){1000}`, `(?:(a)){1000}`, `(?:x*){1000}`, `()`, `(?:)`,
		`(?:a{100}){0,}`, `(?:(?:ab){10}){0,}`, `(?:[a-z]{3}){0,}`, `(?:a{5}){2,}`, `(?:(?:a|b){4}){1,}`,
	}
	for _, p := range patterns {
		t.Run(p[:min(len(p), 30)], func(t *testing.T) {
			got := estimateOf(t, p)
			want := int64(compiledInstructions(t, p))
			if got < want {
				t.Errorf("regexProgramSize(%q) = %d, below the %d instructions Go compiles", p, got, want)
			}
		})
	}
}

// randomPattern builds a random pattern in Go's syntax from atoms and every
// operator regexProgramSize distinguishes, with counted repetitions small
// enough that Go's parser accepts the nesting.
func randomPattern(r *rand.Rand, depth int) string {
	atoms := []string{
		`a`, `ab`, `[a-z]`, `[^a]`, `\d`, `.`, `^`, `$`, `\b`, ``, `(?i)k`,
		`\pL`, `[\pL_\pN]`, `[^\pN]`, `(?i)[a-z]`, `(?i)\pL`,
	}
	if depth == 0 || r.IntN(3) == 0 {
		return atoms[r.IntN(len(atoms))]
	}
	sub := func() string { return randomPattern(r, depth-1) }
	lo := r.IntN(4)
	switch r.IntN(10) {
	case 0:
		return sub() + sub()
	case 1:
		return "(?:" + sub() + "|" + sub() + ")"
	case 2:
		return "(" + sub() + ")"
	case 3:
		return "(?:" + sub() + ")*"
	case 4:
		return "(?:" + sub() + ")+"
	case 5:
		return "(?:" + sub() + ")?"
	case 6:
		return "(?:" + sub() + "){" + strconv.Itoa(lo) + "}"
	case 7:
		return "(?:" + sub() + "){" + strconv.Itoa(lo) + ",}"
	case 8:
		return "(?:" + sub() + "){" + strconv.Itoa(lo) + "," + strconv.Itoa(lo+r.IntN(4)) + "}"
	default:
		return sub() + sub() + sub()
	}
}

// programUnits is what regexProgramSize must never be below: one unit per
// instruction, and for an instruction that matches a class, one per range it
// holds.
func programUnits(prog *syntax.Prog) int64 {
	var n int64
	for _, inst := range prog.Inst {
		n += max(int64(len(inst.Rune)/2), 1)
	}
	return n
}

// TestRegexProgramSize_NeverBelowTheCompiledProgram is the property the limit
// rests on, checked over seeded random patterns so that shapes no hand-picked
// list thought of are covered too.
func TestRegexProgramSize_NeverBelowTheCompiledProgram(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	checked := 0
	for range 20_000 {
		p := randomPattern(r, 4)
		tree, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			continue
		}
		prog, err := syntax.Compile(tree.Simplify())
		if err != nil {
			continue
		}
		checked++
		if got, want := regexProgramSize(tree), programUnits(prog); got < want {
			t.Fatalf("regexProgramSize(%q) = %d, below the %d instructions and ranges Go compiles", p, got, want)
		}
	}
	if checked < 10_000 {
		t.Fatalf("only %d random patterns parsed; the generator has drifted", checked)
	}
}

// TestCompilePattern_AcceptsWhatTheReferenceAccepts pins the other side of the
// limit: the largest pattern of each shape the reference implementation accepts
// (openjd-model 0.14.0) still compiles in sqi.
func TestCompilePattern_AcceptsWhatTheReferenceAccepts(t *testing.T) {
	branches := make([]string, 13649)
	for i := range branches {
		branches[i] = strconv.Itoa(i) + "x"
	}
	tests := map[string]string{
		"32 x a{1000}":          strings.Repeat(`a{1000}`, 32),
		"32 x (?:a{1000}){0,}":  strings.Repeat(`(?:a{1000}){0,}`, 32),
		"32760 x a|":            strings.Repeat(`a|`, 32760),
		"32763 x $":             strings.Repeat(`$`, 32763),
		"10921 x ()":            strings.Repeat(`()`, 10921),
		"16379 x (?:)":          strings.Repeat(`(?:)`, 16379),
		"20 x \\w":              strings.Repeat(`\w`, 20),
		"22 x \\W":              strings.Repeat(`\W`, 22),
		"204 x \\d":             strings.Repeat(`\d`, 204),
		"1541 x \\s":            strings.Repeat(`\s`, 1541),
		"1048 x [^a]":           strings.Repeat(`[^a]`, 1048),
		"1048 x .":              strings.Repeat(`.`, 1048),
		"13649-branch anchored": "^(?:" + strings.Join(branches, "|") + ")$",
		"a small real pattern":  `^frame_(\d{4})\.exr$`,
	}
	for name, pattern := range tests {
		t.Run(name, func(t *testing.T) {
			if _, _, err := compilePattern(pattern); err != nil {
				t.Errorf("compilePattern refused a pattern the reference accepts: %v", err)
			}
		})
	}
}

// TestCompilePattern_RefusesAnOversizedProgram pins maxRegexInstructions: a
// pattern whose program would be past it is an evaluation error.
func TestCompilePattern_RefusesAnOversizedProgram(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		refuse  bool
	}{
		{"60 x a{1000}", strings.Repeat(`a{1000}`, 60), true},
		{"3000 x a{1000}", strings.Repeat(`a{1000}`, 3000), true},
		{"3000 x (?:a{1000}){0,}", strings.Repeat(`(?:a{1000}){0,}`, 3000), true},
		{"60 x nested a{10}{10}{10}", strings.Repeat(`(?:(?:a{10}){10}){10}`, 60), true},
		// A class compiles to one instruction but keeps every range it holds,
		// and \w alone is several hundred.
		{"70 x \\w", strings.Repeat(`\w`, 70), true},
		{"20000 x \\W", strings.Repeat(`\W`, 20000), true},
		{"\\w{1000}", `\w{1000}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := compilePattern(tt.pattern)
			if !tt.refuse {
				if err != nil {
					t.Fatalf("compilePattern refused a pattern inside the limit: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("compilePattern accepted a pattern whose program is past the limit")
			}
			if !errors.Is(err, errTooLarge) {
				t.Errorf("error %v does not wrap errTooLarge", err)
			}
			if !strings.Contains(err.Error(), "regular expression") {
				t.Errorf("error %q does not say it is about a regular expression", err)
			}
		})
	}
}

// TestCompilePattern_RefusalAllocatesLittle pins that the refusal happens before
// the program is built, and for a pattern of many small nodes before it is even
// parsed, since parsing a long run of \W or "." alone costs hundreds of
// megabytes.
func TestCompilePattern_RefusalAllocatesLittle(t *testing.T) {
	for name, pattern := range map[string]string{
		"repetition":      strings.Repeat(`a{1000}`, 3000),
		"classes":         strings.Repeat(`\W`, 20000),
		"any characters":  strings.Repeat(`.`, 1_000_000),
		"empty groups":    strings.Repeat(`()`, 500_000),
		"end-of-line run": strings.Repeat(`$`, 1_000_000),
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			got := allocDelta(func() { _, _, err = compilePattern(pattern) })
			if err == nil {
				t.Fatal("compilePattern accepted the pattern")
			}
			if got > 16<<20 {
				t.Errorf("refusing the pattern allocated %d bytes, want under 16 MiB", got)
			}
		})
	}
}

// TestCompilePattern_ErrorsAreBounded pins that a refused pattern's error quotes
// an excerpt of it, not all of it: Go's own parse error embeds the whole
// pattern, which here is 100 KB.
func TestCompilePattern_ErrorsAreBounded(t *testing.T) {
	for name, pattern := range map[string]string{
		"unclosed group": "(" + strings.Repeat("a", 100_000),
		"too large":      strings.Repeat(`a{1000}`, 3000),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := compilePattern(pattern)
			if err == nil {
				t.Fatal("compilePattern accepted the pattern")
			}
			if got := len(err.Error()); got > 300 {
				t.Errorf("the error is %d bytes, want at most 300: %.200s", got, err)
			}
		})
	}
}

// TestEval_RegexMemoryAttackIsRefusedCheaply pins the memory attack end to end:
// eight distinct oversized patterns in one comprehension, within the default
// operation budget. The rows build the patterns from counted repetition,
// unbounded repetition and Unicode classes.
func TestEval_RegexMemoryAttackIsRefusedCheaply(t *testing.T) {
	for _, piece := range []string{`a{1000}`, `(?:a{1000}){0,}`, `\\W`} {
		src := fmt.Sprintf(`[re_match('a', ('%s' * 3000) + string(i)) for i in range(8)]`, piece)
		t.Run(piece, func(t *testing.T) {
			var err error
			got := allocDelta(func() {
				_, err = Eval(src, nil, TAny, WithOperationLimit(10_000), WithMemoryLimit(10_000_000))
			})
			if err == nil {
				t.Fatalf("Eval(%q) succeeded; want the regular expression refused as too large", src)
			}
			if !errors.Is(err, errTooLarge) {
				t.Errorf("Eval(%q) failed with %v; want errTooLarge", src, err)
			}
			if got > 32<<20 {
				t.Errorf("Eval(%q) allocated %d bytes, want under 32 MiB", src, got)
			}
		})
	}
}

// TestRECache_KeepsOnlyWhatFitsTheMemoryLimit pins that the cache's retained
// programs are bounded by the evaluation's memory limit, not only by entry
// count: a program too big for the budget is used for its call and then
// dropped. It never makes an evaluation fail.
func TestRECache_KeepsOnlyWhatFitsTheMemoryLimit(t *testing.T) {
	big := strings.Repeat(`a{1000}`, 40) // about 40,000 instructions, ~2.5 MB estimated
	tests := []struct {
		name     string
		limit    int64
		wantKept int
	}{
		{"the default server limit cannot hold it", 1_000_000, 0},
		{"the maximum server limit can", 10_000_000, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := `[re_match('b', p) for p in Param.Files]`
			v, ec := evalCtxFor(t, src, stringListSymbols(big, big, big), WithMemoryLimit(tt.limit))
			if got := v.String(); got != "[null, null, null]" {
				t.Errorf("evaluating %q = %s, want [null, null, null]", src, got)
			}
			if got := len(ec.re.entries); got != tt.wantKept {
				t.Errorf("the cache kept %d programs, want %d", got, tt.wantKept)
			}
			if ec.re.bytes > tt.limit {
				t.Errorf("the cache holds an estimated %d bytes, past the memory limit of %d", ec.re.bytes, tt.limit)
			}
			if wantCompiles := 3 - tt.wantKept*2; ec.re.compiles != wantCompiles {
				t.Errorf("compiled %d times, want %d", ec.re.compiles, wantCompiles)
			}
		})
	}
}

// TestRECache_ChargesEachKeptProgram pins the accounting: every kept entry adds
// its estimate, so the total is what decides the next admission.
func TestRECache_ChargesEachKeptProgram(t *testing.T) {
	_, ec := evalCtxFor(t, `[re_match('x', p) for p in Param.Files]`, stringListSymbols(`a+`, `b+`, `a+`))
	if got := len(ec.re.entries); got != 2 {
		t.Fatalf("the cache holds %d entries, want 2", got)
	}
	want := regexCacheBytes(`a+`, estimateOf(t, `a+`)) + regexCacheBytes(`b+`, estimateOf(t, `b+`))
	if ec.re.bytes != want {
		t.Errorf("the cache charged %d bytes, want %d", ec.re.bytes, want)
	}
}

// capturingBranches returns an alternation of n capturing branches that all
// match "a", so an NFA search runs n threads at once, each holding the 2n+2
// capture ints of the whole pattern.
func capturingBranches(n int) string {
	return "(?:" + strings.Repeat("(a)|", n-1) + "(a))"
}

// TestCompilePattern_RefusesUnboundedThreadMemory pins maxRegexThreadInts: a
// pattern whose NFA threads could hold more capture ints than it allows is an
// evaluation error before it matches anything, although its program is well
// inside maxRegexInstructions.
func TestCompilePattern_RefusesUnboundedThreadMemory(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		refuse  bool
	}{
		{"1000 capturing branches", capturingBranches(1000), false},
		{"100 groups and a 10000-rune literal", strings.Repeat("()", 100) + strings.Repeat("a", 10_000), false},
		{"3000 capturing branches", capturingBranches(3000), true},
		{"8000 groups and a 2000-rune literal", strings.Repeat("()", 8000) + strings.Repeat("a", 2000), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := compilePattern(tt.pattern)
			if !tt.refuse {
				if err != nil {
					t.Fatalf("compilePattern refused a pattern inside the limit: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("compilePattern accepted a pattern whose threads are past the limit")
			}
			if !errors.Is(err, errTooLarge) {
				t.Errorf("error %v does not wrap errTooLarge", err)
			}
			if !strings.Contains(err.Error(), "regular expression") {
				t.Errorf("error %q does not say it is about a regular expression", err)
			}
		})
	}
}

// TestEval_ThreadMemoryRefusedBeforeMatching pins end to end that a submitted
// pattern of thousands of capturing branches, within the memory limit and the
// instruction cap, is refused before it matches. Unrefused, it would allocate
// hundreds of megabytes of NFA threads at the first input position, before the
// step allowance or the deadline could stop it.
func TestEval_ThreadMemoryRefusedBeforeMatching(t *testing.T) {
	syms := MapSymbols{
		"Param.S": String(strings.Repeat("a", 1000)),
		"Param.P": String(capturingBranches(3000)),
	}
	var err error
	got := allocDelta(func() { _, err = evalSrc(t, "re_search(Param.S, Param.P)", syms) })
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("re_search error = %v, want one wrapping errTooLarge", err)
	}
	if got > 16<<20 {
		t.Errorf("refusing the pattern allocated %d bytes, want under 16 MiB", got)
	}
}
