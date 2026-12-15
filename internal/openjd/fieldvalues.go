// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import "strconv"

// valueRule says what a template key's value must be, checked on the raw
// document by findUnknownKeys' walk, where a value still has the type YAML or
// JSON gave it. The decoders turn a number or boolean into its text, so after
// decoding "name: 123" and "name: '123'" cannot be told apart.
type valueRule uint8

const (
	// ruleString is a string: a format string or any other string field
	// (Template Schemas §1.1.1, §5.2, §7.3). A number or boolean is refused
	// rather than converted to its text.
	ruleString valueRule = iota + 1
	// ruleDescription is a string of at least one character (§7.2).
	ruleDescription
	// ruleStringList is a list of strings.
	ruleStringList
	// ruleStringMap is a mapping whose values are strings, such as an
	// environment's variables.
	ruleStringMap
	// ruleTypedValue is a parameter's default: a string when the parameter's
	// type is STRING or PATH, and otherwise whatever the type takes.
	ruleTypedValue
	// ruleTypedList is a parameter's allowedValues or range list: a list of
	// strings when the parameter's type is STRING or PATH. A range given as
	// one string (a range expression) is the type's own concern.
	ruleTypedList
)

// stringRules marks keys of a schema object with a valueRule.
func stringRules(s *keySchema, rule valueRule, keys ...string) {
	if s.values == nil {
		s.values = make(map[string]valueRule, len(keys))
	}
	for _, k := range keys {
		s.values[k] = rule
	}
}

// checkValue records a finding in out for each part of v, the value of key k
// in the mapping m at ptr, that breaks rule.
func checkValue(out *unknownKeyTop, rule valueRule, m map[string]any, v any, ptr string) {
	switch rule {
	case ruleString:
		checkString(out, v, ptr)
	case ruleDescription:
		if v == "" {
			out.addAt(ptr, "must not be empty")
			return
		}
		checkString(out, v, ptr)
	case ruleStringList:
		checkStringList(out, v, ptr)
	case ruleStringMap:
		vars, _ := toMapOK(v)
		for name, val := range vars {
			checkString(out, val, ptr+"/"+escapePointerToken(name))
		}
	case ruleTypedValue:
		if typedAsString(m) {
			checkString(out, v, ptr)
		}
	case ruleTypedList:
		if typedAsString(m) {
			checkStringList(out, v, ptr)
		}
	}
}

// checkString records a finding when v is a number or boolean. Any other
// non-string (a mapping, a list) is the decoder's to report, and an absent or
// null value is the field's own required check.
func checkString(out *unknownKeyTop, v any, ptr string) {
	if kind := scalarKind(v); kind != "" {
		out.addAt(ptr, "must be a string, not "+kind)
	}
}

// checkStringList is checkString for each element of a list value.
func checkStringList(out *unknownKeyTop, v any, ptr string) {
	items, _ := toAnySlice(v)
	for i, item := range items {
		checkString(out, item, ptr+"/"+strconv.Itoa(i))
	}
}

// scalarKind names a number or boolean value as the message gives it, and
// gives "" for anything else.
func scalarKind(v any) string {
	switch v.(type) {
	case int, int64, uint64, float64:
		return "a number"
	case bool:
		return "a boolean"
	}
	return ""
}

// typedAsString reports whether the parameter definition m declares the type
// STRING or PATH, whose values are strings.
func typedAsString(m map[string]any) bool {
	raw, ok := m["type"].(string)
	if !ok {
		return false
	}
	if t, ok := parseJobParamType(raw); ok {
		return t == JobParamTypeString || t == JobParamTypePath
	}
	return false
}
