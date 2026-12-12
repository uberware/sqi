// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"regexp/syntax"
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
// program Go actually builds. It must never be below it, or a pattern past the
// limit would slip through and compile; and it must stay close to it, or a
// pattern well inside the limit would be refused.
func TestRegexProgramSize_BoundsTheCompiledProgram(t *testing.T) {
	patterns := []string{
		`a`, `abc`, `(?i)abc`, `\d+`, `[a-z]`, `[^a]`, `.`, `(?s).`, `^`, `$`, `\b`,
		`(a)`, `(?:a)`, `(?P<n>a)`, `a*`, `a+`, `a?`, `a*?`, `(?:ab)*`, `(?:ab)+`,
		`a{3}`, `a{3,}`, `a{3,7}`, `a{0,5}`, `a{0,}`, `a{1,}`, `a{0}`, `a{0,0}`, `(?:ab){2,4}`,
		`a|b`, `a|b|c|d`, `ab|cd`, `(?:a|)`, `(?:|a)`, `(a|b)*c`, `x(?:y|z)+w`,
		`(?:(?:a{10}){10}){10}`, `(?:(a|b){3}c){4,6}`, `^frame_(\d{4})\.exr$`,
		`(?i)error`, `shot\d+\.exr`, `(?:a{100}){10}`, strings.Repeat(`a{1000}`, 30),
		`(?:^){1000}`, `(?:a?){1000}`, `(?:(a)){1000}`, `(?:x*){1000}`, `()`, `(?:)`,
	}
	for _, p := range patterns {
		t.Run(p[:min(len(p), 30)], func(t *testing.T) {
			got := estimateOf(t, p)
			want := int64(compiledInstructions(t, p))
			if got < want {
				t.Errorf("regexProgramSize(%q) = %d, below the %d instructions Go compiles", p, got, want)
			}
			if got > 2*want+2 {
				t.Errorf("regexProgramSize(%q) = %d, more than twice the %d instructions Go compiles", p, got, want)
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
		// The reference accepts 30 of these and refuses 40; sqi accepts both.
		{"30 x a{1000}", strings.Repeat(`a{1000}`, 30), false},
		{"40 x a{1000}", strings.Repeat(`a{1000}`, 40), false},
		{"60 x a{1000}", strings.Repeat(`a{1000}`, 60), true},
		{"3000 x a{1000}", strings.Repeat(`a{1000}`, 3000), true},
		{"60 x nested a{10}{10}{10}", strings.Repeat(`(?:(?:a{10}){10}){10}`, 60), true},
		{"a small real pattern", `^frame_(\d{4})\.exr$`, false},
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
// the program is built.
func TestCompilePattern_RefusalAllocatesLittle(t *testing.T) {
	pattern := strings.Repeat(`a{1000}`, 3000)
	var err error
	got := allocDelta(func() { _, _, err = compilePattern(pattern) })
	if err == nil {
		t.Fatal("compilePattern accepted a 3,000,000-instruction pattern")
	}
	if got > 16<<20 {
		t.Errorf("refusing the pattern allocated %d bytes, want under 16 MiB", got)
	}
}

// TestEval_RegexMemoryAttackIsRefusedCheaply is the reported attack end to end:
// eight distinct oversized patterns in one comprehension, within the default
// operation budget, used to peak at a 1.76 GB heap.
func TestEval_RegexMemoryAttackIsRefusedCheaply(t *testing.T) {
	src := `[re_match('a', ('a{1000}' * 3000) + string(i)) for i in range(8)]`
	var err error
	got := allocDelta(func() { _, err = Eval(src, nil, TAny, WithOperationLimit(10_000)) })
	if err == nil {
		t.Fatalf("Eval(%q) succeeded; want the regular expression refused as too large", src)
	}
	if !errors.Is(err, errTooLarge) {
		t.Errorf("Eval(%q) failed with %v; want errTooLarge", src, err)
	}
	if got > 32<<20 {
		t.Errorf("Eval(%q) allocated %d bytes, want under 32 MiB", src, got)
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
