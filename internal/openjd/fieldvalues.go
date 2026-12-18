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
	// ruleItemValues is a list parameter's item constraint. When the parameter
	// holding it is a list of strings (LIST[STRING], LIST[PATH]), the item's
	// allowedValues is a ruleStringList; any other list's values are checked
	// against its element type by validation.
	ruleItemValues

	// ruleTyped, added to a rule, applies it only when the parameter
	// definition holding the key declares a string-valued type (STRING, PATH,
	// RANGE_EXPR): a parameter's default, allowedValues or range is otherwise
	// whatever its type takes. A range given as one string (a range
	// expression) is the type's own concern.
	ruleTyped valueRule = 1 << 7
)

// stringRules marks keys of a schema object with a valueRule. Every key must
// already be one of the object's keys.
func stringRules(s *keySchema, rule valueRule, keys ...string) {
	if s.values == nil {
		s.values = make(map[string]valueRule, len(keys))
	}
	for _, k := range keys {
		if _, ok := s.keys[k]; !ok {
			panic("openjd: value rule for " + k + ", which the " + s.object + " schema does not define")
		}
		s.values[k] = rule
	}
}

// checkValue records a finding in out for each part of v, the value of the key
// at parent/token in the mapping m, that breaks rule. A pointer is built only
// for a finding.
func checkValue(out *unknownKeyTop, rule valueRule, m map[string]any, v any, parent, token string) {
	if rule&ruleTyped != 0 {
		if !typedAsString(m) {
			return
		}
		rule &^= ruleTyped
	}
	switch rule {
	case ruleString:
		checkString(out, v, parent, token)
	case ruleDescription:
		if v == "" {
			out.add(parent, token, unknownKey{Message: "must not be empty"})
			return
		}
		checkString(out, v, parent, token)
	case ruleStringList:
		items, _ := toAnySlice(v)
		for i, item := range items {
			if kind := scalarKind(item); kind != "" {
				out.add(parent+"/"+token, strconv.Itoa(i), unknownKey{Message: notStringMessage(kind)})
			}
		}
	case ruleStringMap:
		vars, _ := toMapOK(v)
		for name, val := range vars {
			if kind := scalarKind(val); kind != "" {
				out.add(parent+"/"+token, escapePointerToken(name), unknownKey{Message: notStringMessage(kind)})
			}
		}
	case ruleItemValues:
		item, _ := toMapOK(v)
		if allowed, ok := item["allowedValues"]; ok && typedAsStringList(m) {
			checkValue(out, ruleStringList, item, allowed, parent+"/"+token, "allowedValues")
		}
	}
}

// checkString records a finding when v is a number or boolean. Any other
// non-string (a mapping, a list) is the decoder's to report, and an absent or
// null value is the field's own required check.
func checkString(out *unknownKeyTop, v any, parent, token string) {
	if kind := scalarKind(v); kind != "" {
		out.add(parent, token, unknownKey{Message: notStringMessage(kind)})
	}
}

func notStringMessage(kind string) string { return "must be a string, not " + kind }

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

// withoutRefusedRepeats drops each error at a pointer where the key walk
// refused the value, other than the refusal itself. The decoders read a
// refused number or boolean as its text, so a later check of the same field
// (a cancelation mode, an attribute value) would report the one mistake again
// in other words: `mode: 5` is not a string, and not "TERMINATE" either.
func withoutRefusedRepeats(errs ValidationErrors, found []unknownKey) ValidationErrors {
	refused := make(map[string]string)
	for _, k := range found {
		if k.Message != "" {
			refused[k.Pointer] = k.Message
		}
	}
	if len(refused) == 0 {
		return errs
	}
	out := errs[:0]
	for _, e := range errs {
		if msg, ok := refused[e.Pointer]; ok && e.Message != msg {
			continue
		}
		out = append(out, e)
	}
	return out
}

// typedAsStringList reports whether the parameter definition m declares a list
// of strings: LIST[STRING] or LIST[PATH] (RFC 0007).
func typedAsStringList(m map[string]any) bool {
	raw, ok := m["type"].(string)
	if !ok {
		return false
	}
	t, ok := parseJobParamType(raw)
	return ok && (t == JobParamTypeListString || t == JobParamTypeListPath)
}

// typedAsString reports whether the parameter definition m declares a type
// whose values are strings: STRING, PATH or RANGE_EXPR (§2.10).
func typedAsString(m map[string]any) bool {
	raw, ok := m["type"].(string)
	if !ok {
		return false
	}
	t, ok := parseJobParamType(raw)
	return ok && (t == JobParamTypeString || t == JobParamTypePath || t == JobParamTypeRangeExpr)
}
