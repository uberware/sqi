// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"slices"
	"testing"
)

// leafKeysWithoutValueRule are the leaf keys of the key table that have no
// valueRule, by "object/key", each reviewed: a field that is not a plain
// string, or one whose values are checked elsewhere.
var leafKeysWithoutValueRule = map[string]string{
	"/$schema":                                 "ignored by the specification",
	"action/timeout":                           "a number or format string",
	"amount requirement/min":                   "a number or format string",
	"amount requirement/max":                   "a number or format string",
	"cancelation method/notifyPeriodInSeconds": "a number or format string",
	"chunks/defaultTaskCount":                  "a number or format string",
	"chunks/targetRuntimeSeconds":              "a number or format string",
	"embedded file/runnable":                   "a boolean",
	"item constraint/allowedValues":            "a list parameter's item values, typed by the item",
	"item constraint/item":                     "a nested item constraint",
	"item constraint/minLength":                "a number",
	"item constraint/maxLength":                "a number",
	"item constraint/minValue":                 "a number",
	"item constraint/maxValue":                 "a number",
	"job parameter definition/minLength":       "a number",
	"job parameter definition/maxLength":       "a number",
	"job parameter definition/minValue":        "a number",
	"job parameter definition/maxValue":        "a number",
	"path delivery settings/pattern":           "an SQI_PATH_TRANSLATION setting, decoded by its own block",
	"path delivery settings/variable":          "an SQI_PATH_TRANSLATION setting, decoded by its own block",
	"user interface/decimals":                  "a number",
	"user interface/singleStepDelta":           "a number",
}

// TestKeySchemas_LeafKeysReviewedForValueRules fails when a leaf key of the
// key table has neither a valueRule nor an entry in leafKeysWithoutValueRule,
// so a string field added to the table is not left accepting a number or
// boolean unnoticed.
func TestKeySchemas_LeafKeysReviewedForValueRules(t *testing.T) {
	seen := map[*keySchema]bool{}
	var unreviewed []string
	used := map[string]bool{}
	var walk func(s *keySchema)
	walk = func(s *keySchema) {
		if seen[s] {
			return
		}
		seen[s] = true
		for k, c := range s.keys {
			if c != nil {
				walk(c.schema)
				continue
			}
			if _, ok := s.values[k]; ok {
				continue
			}
			name := s.object + "/" + k
			if _, ok := leafKeysWithoutValueRule[name]; ok {
				used[name] = true
			} else {
				unreviewed = append(unreviewed, name)
			}
		}
	}
	walk(templateKeySchema)
	for _, c := range extensionBlockKeySchemas {
		walk(c.schema)
	}
	slices.Sort(unreviewed)
	for _, name := range unreviewed {
		t.Errorf("leaf key %s has no valueRule: give it one in buildKeySchemas, or list it in leafKeysWithoutValueRule", name)
	}
	for name := range leafKeysWithoutValueRule {
		if !used[name] {
			t.Errorf("leafKeysWithoutValueRule lists %s, which is not a leaf key without a valueRule", name)
		}
	}
}
