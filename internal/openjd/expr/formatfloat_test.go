// SPDX-License-Identifier: AGPL-3.0-or-later

package expr_test

import (
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// TestFormatFloat pins Python's repr(float) for a float with no source text:
// a FLOAT value given as a number (Template Schemas §2.4, Expression Language
// §1.3.4). The cases are the specification's float-number fixtures.
func TestFormatFloat(t *testing.T) {
	for _, tc := range []struct {
		f    float64
		want string
	}{
		{2, "2.0"},
		{0.5, "0.5"},
		{-3, "-3.0"},
		{1e20, "1e+20"},
		{1e16, "1e+16"},
		{1e15, "1000000000000000.0"},
		{1000000000000000.25, "1000000000000000.2"},
		{0.00001, "1e-05"},
		{0.0001, "0.0001"},
		{0.1, "0.1"},
	} {
		if got := expr.FormatFloat(tc.f); got != tc.want {
			t.Errorf("FormatFloat(%v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}

// TestValueFromText_ListFloatNumberItems pins that a LIST[FLOAT] item given
// as a JSON number has no text to keep and renders as Python's repr, while an
// item given as a string keeps its text.
func TestValueFromText_ListFloatNumberItems(t *testing.T) {
	typ := expr.ListOf(expr.TFloat)
	v := expr.ValueFromText(typ, `[2, 100000000000000000000, 0.00001, "2.50"]`, expr.PathPOSIX)
	if got, want := v.String(), "[2.0, 1e+20, 1e-05, 2.50]"; got != want {
		t.Errorf("LIST[FLOAT] renders %q, want %q", got, want)
	}
}
