// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"testing"
)

func TestValidate_BaseParamTypeRejectsInapplicableKeys(t *testing.T) {
	tests := []struct {
		name    string
		typ     string
		keys    string
		wantPtr string // empty = valid
	}{
		{"STRING minValue", "STRING", "minValue: 1", "/parameterDefinitions/0/minValue"},
		{"STRING maxValue", "STRING", "maxValue: 1", "/parameterDefinitions/0/maxValue"},
		{"PATH minValue", "PATH", "minValue: 1", "/parameterDefinitions/0/minValue"},
		{"INT minLength", "INT", "minLength: 1", "/parameterDefinitions/0/minLength"},
		{"INT maxLength", "INT", "maxLength: 1", "/parameterDefinitions/0/maxLength"},
		{"FLOAT minLength", "FLOAT", "minLength: 1", "/parameterDefinitions/0/minLength"},
		{"STRING minValue zero", "STRING", "minValue: 0", "/parameterDefinitions/0/minValue"},
		{"INT minLength zero", "INT", "minLength: 0", "/parameterDefinitions/0/minLength"},
		{"PATH maxValue", "PATH", "maxValue: 1", "/parameterDefinitions/0/maxValue"},
		{"FLOAT maxLength", "FLOAT", "maxLength: 1", "/parameterDefinitions/0/maxLength"},
		{"STRING item", "STRING", "item: {minLength: 1}", "/parameterDefinitions/0/item"},
		{"PATH item", "PATH", "item: {minLength: 1}", "/parameterDefinitions/0/item"},
		{"FLOAT item", "FLOAT", "item: {minValue: 1}", "/parameterDefinitions/0/item"},
		{"INT item", "INT", "item: {minValue: 1}", "/parameterDefinitions/0/item"},
		{"STRING minLength", "STRING", "minLength: 1", ""},
		{"PATH maxLength", "PATH", "maxLength: 9", ""},
		{"INT minValue", "INT", "minValue: 1", ""},
		{"FLOAT maxValue", "FLOAT", "maxValue: 9", ""},
		{"STRING allowedValues", "STRING", "allowedValues: [a]", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := fmt.Sprintf(`
specificationVersion: jobtemplate-2023-09
name: J
parameterDefinitions:
  - name: P
    type: %s
    %s
steps:
  - name: S
    script: { actions: { onRun: { command: r } } }
`, tc.typ, tc.keys)
			errs := validateYAML(t, tmpl)
			if tc.wantPtr == "" {
				if len(errs) != 0 {
					t.Fatalf("want valid, got %v", errs)
				}
				return
			}
			for _, e := range errs {
				if e.Pointer == tc.wantPtr {
					if want := "not valid on a parameter of type " + tc.typ; e.Message != want {
						t.Fatalf("message = %q, want %q", e.Message, want)
					}
					return
				}
			}
			t.Fatalf("want an error at %s, got %v", tc.wantPtr, errs)
		})
	}
}
