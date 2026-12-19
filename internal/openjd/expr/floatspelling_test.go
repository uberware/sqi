// SPDX-License-Identifier: AGPL-3.0-or-later

package expr_test

import (
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// TestFloat_KeepsSourceSpelling pins Expression Language §1.3.4: a float
// copied without modification renders as written, and any operation on it
// renders Python's repr. Param.V is a FLOAT parameter submitted as "3.500"
// (the expr1.3.4--float-passthrough fixture) and Param.Z one submitted as
// "-0.0". The expectations are the reference implementation's (openjd-model
// 0.15.0) except where a case's comment says otherwise.
func TestFloat_KeepsSourceSpelling(t *testing.T) {
	syms := expr.MapSymbols{
		"Param.V": expr.ValueFromText(expr.TFloat, "3.500", expr.PathPOSIX),
		"Param.Z": expr.ValueFromText(expr.TFloat, "-0.0", expr.PathPOSIX),
	}
	for _, tc := range []struct {
		src  string
		want string
	}{
		// Copied unchanged: the source text.
		{"1.50", "1.50"},
		{"1.5e3", "1.5e3"},
		{"1.5E3", "1.5E3"},
		{"1.5e-3", "1.5e-3"},
		{"1E+5", "1E+5"},
		{"1e-05", "1e-05"},
		{"1.50e0", "1.50e0"},
		// Leading zeros of the integer part are notation redundant to the
		// value and are removed, as for a FLOAT parameter (Template Schemas
		// §7.5, openjd-specifications#180); kept, [00.50] would not be JSON
		// (§2.2.1). The reference keeps them (baselined in
		// test/oracle/baseline.txt).
		{"00.50", "0.50"},
		{"01.5e3", "1.5e3"},
		{"00e0", "0e0"},
		{"string([00.50])", "[0.50]"},
		{"repr_json(00.50)", "0.50"},
		{"0.10", "0.10"},
		{"9223372036854775808.0", "9223372036854775808.0"},
		{"(1.50)", "1.50"},
		{"[1.50]", "[1.50]"},
		{"[1.50][0]", "1.50"},
		{"[1.50][0:1]", "[1.50]"},
		{"[1.50, 2]", "[1.50, 2.0]"},
		{"[1, 2.50]", "[1.0, 2.50]"},
		{"[1, 2.50][1]", "2.50"},
		{"[1.50] + [2.50]", "[1.50, 2.50]"},
		{"[1.50] * 2", "[1.50, 1.50]"},
		{"1.50 if true else 2.0", "1.50"},
		{"0.0 if false else 1.50", "1.50"},
		{"1.50 or 2.0", "1.50"},
		{"null or 1.50", "1.50"},
		{"max(1.50, 0.5)", "1.50"},
		{"min([1.50, 2.0])", "1.50"},
		{"sorted([2.50, 1.50])", "[1.50, 2.50]"},
		{"unique([1.50, 1.5])", "[1.50]"},
		{"flatten([[1.50]])", "[1.50]"},
		{"[x for x in [1.50]]", "[1.50]"},
		{"string(1.50)", "1.50"},
		{"repr_json([1.50])", "[1.50]"},
		{"Param.V", "3.500"},
		{"Param.V if true else 0.0", "3.500"},
		{"0.0 if false else Param.V", "3.500"},
		{"[Param.V][0]", "3.500"},

		// An operation: Python's repr.
		{"+1.50", "1.5"},
		{"+1.5e3", "1500.0"},
		{"-1.50", "-1.5"},
		{"--1.50", "1.5"},
		{"-9223372036854775809.0", "-9.223372036854776e+18"},
		{"1.5e3 + 0", "1500.0"},
		{"1.5e-3 + 0", "0.0015"},
		{"float(1.50)", "1.5"},
		{"abs(1.50)", "1.5"},
		{"sum([1.50])", "1.5"},
		{"1.50.round(1)", "1.5"},
		{"Param.V + 1", "4.5"},
		{"+Param.V", "3.5"},
		{"+Param.Z", "0.0"}, // §1.3.4: negative zero is normalized after every operation

		// An underscore is a reading aid, not part of a float's spelling, so a
		// literal written with one renders as repr.
		{"1_0.50", "10.5"},
		{"1_000.5", "1000.5"},
		{"1.5_0", "1.5"},

		// So is a point with no digit on one side. The reference keeps "1.e5"
		// (baselined in test/oracle/baseline.txt).
		{"1.", "1.0"},
		{"100.", "100.0"},
		{".5", "0.5"},
		{".5e1", "5.0"},
		{"1.e5", "100000.0"},
		{"[1.]", "[1.0]"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := expr.Eval(tc.src, syms, expr.TAny)
			if err != nil {
				t.Fatalf("Eval(%q): %v", tc.src, err)
			}
			if got := v.String(); got != tc.want {
				t.Errorf("Eval(%q) renders %q, want %q", tc.src, got, tc.want)
			}
		})
	}
}

// TestFloatLiteral_SpellingIsNotData pins that a carried spelling changes only
// rendering: two floats written differently still compare equal and compute
// the same.
func TestFloatLiteral_SpellingIsNotData(t *testing.T) {
	for _, src := range []string{
		"1.50 == 1.5",
		"[1.50] == [1.5]",
		"1.50 in [1.5]",
		"1.5e3 == 1500.0",
	} {
		v, err := expr.Eval(src, nil, expr.TAny)
		if err != nil {
			t.Fatalf("Eval(%q): %v", src, err)
		}
		if v.String() != "true" {
			t.Errorf("Eval(%q) = %s, want true", src, v)
		}
	}
}
