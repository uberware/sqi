// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"strconv"
	"strings"
	"unicode"
)

// TrimNumericSpace removes the white space a numeric string may carry around
// its number. Template Schemas §7.5 allows it on every <intstring>,
// <floatstring> and their positive forms, and RFC 0005 §1.2.3 on a string
// converted to int or float, so " 7 " is 7 and "2.5\n" is 2.5. White space
// inside the number is not removed, so "1 000" still fails to parse.
//
// White space is the Unicode White_Space property, which is exactly the set
// unicode.IsSpace tests. It is not what the isspace() function tests: that one
// is Python's str.isspace and also accepts U+001C–U+001F, which §7.5 names as
// not white space here.
//
// Every package that reads a numeric string uses this one definition, so the
// worker, the server and the expression evaluator agree on what a number is.
func TrimNumericSpace(s string) string {
	return strings.TrimFunc(s, unicode.IsSpace)
}

// ParseIntString reads an <intstring> (Template Schemas §7.5): a base-10
// integer with any white space around it ignored.
func ParseIntString(s string) (int64, error) { return strconv.ParseInt(TrimNumericSpace(s), 10, 64) }

// ParseFloatString reads a <floatstring> (Template Schemas §7.5): a number with
// any white space around it ignored.
func ParseFloatString(s string) (float64, error) { return strconv.ParseFloat(TrimNumericSpace(s), 64) }

// RenderIntString gives an <intstring> as it renders into text: the decimal
// form of the integer it denotes, so "007" and "+7" are "7" (Template Schemas
// §7.5 as revised by openjd-specifications#180). s must parse as an integer;
// one that does not is returned unchanged.
func RenderIntString(s string) string {
	n, err := ParseIntString(s)
	if err != nil {
		return s
	}
	return strconv.FormatInt(n, 10)
}

// RenderFloatString gives a <floatstring> as it renders into text (Template
// Schemas §7.5 as revised by openjd-specifications#180): notation redundant to
// the value is removed and notation the value was written in is kept. White
// space around it, a leading + and leading zeros of the integer part are
// removed, except the one zero before a decimal point or exponent ("0.50"
// stays, "02.50" is "2.50"); decimal places and the exponent are kept as
// written ("2.50E+2" stays). s must parse as a float.
func RenderFloatString(s string) string {
	s = TrimNumericSpace(s)
	sign := ""
	switch {
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	case strings.HasPrefix(s, "-"):
		sign, s = "-", s[1:]
	}
	i := 0
	for i+1 < len(s) && s[i] == '0' && s[i+1] >= '0' && s[i+1] <= '9' {
		i++
	}
	return sign + s[i:]
}
