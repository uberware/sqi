// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"strings"
	"testing"
)

// TestReprSh pins sqi's quoting form, Python's shlex.quote. Section 2.2.6
// defines repr_sh by the words a POSIX shell reads back and names shlex.quote's
// output as conforming.
//
// The reference implementation produces different text for the same inputs, a
// strategy splicing double- and single-quoted segments: repr_sh("it's $HOME")
// gives `"it's "'$HOME'`. Both satisfy the property, so the difference is
// baselined.
func TestReprSh(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"safe string is bare", `repr_sh('hello')`, "hello"},
		{"safe punctuation is bare", `repr_sh('a/b_c-d.e')`, "a/b_c-d.e"},
		{"empty string", `repr_sh('')`, "''"},
		{"space forces quoting", `repr_sh('hello world')`, "'hello world'"},
		{"dollar is quoted not escaped", `repr_sh('plain $HOME')`, "'plain $HOME'"},
		{"single quote is spliced", `repr_sh("it's")`, `'it'"'"'s'`},
		{"non-ascii forces quoting", `repr_sh('café')`, "'café'"},
		{"control character other than NUL is quoted", `repr_sh('a\x01b')`, "'a\x01b'"},
		{"semicolon forces quoting", `repr_sh('a;b')`, "'a;b'"},
		{"list joins with spaces", `repr_sh(['echo', 'hello world'])`, "echo 'hello world'"},
		{"empty list", `repr_sh([])`, ""},
		{"method form", `'hello world'.repr_sh()`, "'hello world'"},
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
		})
	}
}

// TestReprSh_RejectsNUL pins section 2.2.6: a string or path holding U+0000
// cannot be a shell word, so repr_sh of it, or of a list holding it, is an
// error. TestReprSh shows another control character being quoted.
func TestReprSh_RejectsNUL(t *testing.T) {
	syms := MapSymbols{
		"Param.Dir":  Value{Type: TPath, s: "/a\x00b"},
		"Param.Dirs": List(TPath, []Value{{Type: TPath, s: "/c"}, {Type: TPath, s: "/a\x00b"}}),
	}
	for _, src := range []string{
		`repr_sh('a\x00b')`,
		`repr_sh('\0')`,
		`'a\x00'.repr_sh()`,
		`repr_sh(['a', 'b\x00'])`,
		`repr_sh(Param.Dir)`,
		`repr_sh(Param.Dirs)`,
	} {
		t.Run(src, func(t *testing.T) {
			_, err := Eval(src, syms, TAny)
			if !errors.Is(err, errShellNUL) {
				t.Errorf("Eval(%q) = %v, want it to wrap errShellNUL", src, err)
			}
		})
	}

	_, err := Eval(`repr_sh(['a', 'b', 'c\x00'])`, MapSymbols{}, TAny)
	if err == nil || !strings.Contains(err.Error(), "(list item 2)") {
		t.Errorf("error = %v, want it to name list item 2", err)
	}
}

// TestReprCmd covers RFC 0006's cmd.exe rules. Every expectation here is one of
// the specification's own worked examples, and the reference reproduces all of
// them, so this function is expected to carry no divergence.
//
// The newline stripping is a security rule, not formatting: cmd.exe has no
// escape for a literal newline inside a quoted argument, so anything after one
// would be read as a new command.
func TestReprCmd(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"simple string is bare", `repr_cmd('hello')`, "hello"},
		{"ampersand is quoted", `repr_cmd('a & b')`, `"a & b"`},
		{"caret is doubled", `repr_cmd('a ^ b')`, `"a ^^ b"`},
		{"percent is doubled", `repr_cmd('100%')`, `"100%%"`},
		{"quote is caret-escaped", `repr_cmd('say "hi"')`, `"say ^"hi^""`},
		{"bang is double-caret-escaped", `repr_cmd('hello!')`, `"hello^^!"`},
		{"newlines are stripped", `repr_cmd('a\nb')`, "ab"},
		{"list joins with spaces", `repr_cmd(['echo', 'hello & world'])`, `echo "hello & world"`},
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
		})
	}
}

func TestReprPwsh(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"string is single quoted", `repr_pwsh('hello')`, "'hello'"},
		{"embedded quote is doubled", `repr_pwsh('it\'s')`, "'it''s'"},
		{"int is bare", `repr_pwsh(42)`, "42"},
		{"negative int is bare", `repr_pwsh(-1)`, "-1"},
		{"float is bare", `repr_pwsh(1.5)`, "1.5"},
		{"true", `repr_pwsh(true)`, "$true"},
		{"false", `repr_pwsh(false)`, "$false"},
		{"list becomes an array literal", `repr_pwsh(['a', 'b'])`, "@('a', 'b')"},
		{"int list", `repr_pwsh([1, 2])`, "@(1, 2)"},
		{"empty list", `repr_pwsh([])`, "@()"},
		// A nested list must become a nested "@(...)" array literal, not
		// sqi's own list rendering ("[a]") quoted as a single PowerShell
		// string, which would give repr_pwsh([['a'],['b']]) =
		// "@('[a]', '[b]')" — a nested list of text, not a nested array.
		{"nested list becomes a nested array literal", `repr_pwsh([['a'], ['b']])`, "@(@('a'), @('b'))"},
		// Section 2.2.6, as restated by openjd-specifications#176: a
		// one-element list whose element is itself a list takes the unary
		// comma form, because "@(@(1, 2))" flattens to "@(1, 2)" under
		// PowerShell's array-flattening rules while "@(,@(1, 2))" preserves
		// the nesting. The rule is about the number of elements, not the
		// depth: a two-element list of lists needs no comma, and a
		// one-element list of scalars must not get one (@('a') is already
		// unambiguous, and @(,'a') would be a different thing to write).
		{"single nested list takes the unary comma form", `repr_pwsh([[1, 2]])`, "@(,@(1, 2))"},
		{"single nested EMPTY list takes the unary comma form", `repr_pwsh([[]])`, "@(,@())"},
		{"two nested lists take no comma", `repr_pwsh([[1, 2], [3]])`, "@(@(1, 2), @(3))"},
		{"single scalar element takes no comma", `repr_pwsh(['a'])`, "@('a')"},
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
		})
	}
}

// TestReprShell_PathAndRange covers the path and range_expr rows, with values
// taken from a symbol table.
func TestReprShell_PathAndRange(t *testing.T) {
	syms := MapSymbols{
		"Param.Dir":    Value{Type: TPath, s: "/a b/c"},
		"Param.Frames": Value{Type: TRangeExpr, s: "1-10"},
		"Param.Dirs": List(TPath, []Value{
			{Type: TPath, s: "/a b"},
			{Type: TPath, s: "/c"},
		}),
	}
	tests := []struct{ src, want string }{
		{`repr_sh(Param.Dir)`, "'/a b/c'"},
		{`repr_pwsh(Param.Dir)`, "'/a b/c'"},
		{`repr_pwsh(Param.Frames)`, "'1-10'"},
		// repr_sh's list[path] shape.
		{`repr_sh(Param.Dirs)`, "'/a b' /c"},
		// repr_cmd has no dedicated path row at all. Calling it on a path
		// relies entirely on promoteDefault's path -> string coercion
		// (section 1.2.3) running before Fn sees the argument.
		{`repr_cmd(Param.Dir)`, `"/a b/c"`},
	}
	for _, tc := range tests {
		t.Run(tc.src, func(t *testing.T) {
			v, err := Eval(tc.src, syms, TAny)
			if err != nil {
				t.Fatalf("Eval(%q) failed: %v", tc.src, err)
			}
			if got := v.String(); got != tc.want {
				t.Errorf("Eval(%q) = %q, want %q", tc.src, got, tc.want)
			}
		})
	}
}
