// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
)

// TestParse_FloatNumbersRenderAsPythonRepr pins Template Schemas §2.4 as
// revised by openjd-specifications#214: a FLOAT value given as a number has no
// text of its own and is written as Python's repr(float) writes it, so
// `default: 2` is 2.0, while a value given as a string keeps its text.
func TestParse_FloatNumbersRenderAsPythonRepr(t *testing.T) {
	src := `specificationVersion: jobtemplate-2023-09
name: J
parameterDefinitions:
- {name: A, type: FLOAT, default: 2}
- {name: B, type: FLOAT, default: 1.0e+20}
- {name: C, type: FLOAT, default: 0.00001}
- {name: S, type: FLOAT, default: "2"}
- {name: R, type: FLOAT, default: 2, allowedValues: [2, "3", 4.5]}
- {name: I, type: INT, default: 2}
steps:
- name: S
  parameterSpace:
    taskParameterDefinitions:
    - {name: F, type: FLOAT, range: [0.5, 1.0, "1.50", 2]}
  script:
    actions:
      onRun:
        command: c
`
	tmpl := mustParse(t, src)
	if errs := openjd.Validate(tmpl); len(errs) > 0 {
		t.Fatalf("Validate: %v", errs)
	}
	wantDefaults := map[string]string{"A": "2.0", "B": "1e+20", "C": "1e-05", "S": "2", "R": "2.0", "I": "2"}
	for _, p := range tmpl.ParameterDefinitions {
		if p.Default == nil || *p.Default != wantDefaults[p.Name] {
			t.Errorf("parameter %s default = %v, want %q", p.Name, p.Default, wantDefaults[p.Name])
		}
	}
	if got, want := tmpl.ParameterDefinitions[4].AllowedValues, []string{"2.0", "3", "4.5"}; !slices.Equal(got, want) {
		t.Errorf("FLOAT allowedValues = %q, want %q", got, want)
	}

	rows, err := openjd.ExpandParameterSpace(tmpl.Steps[0].ParameterSpace)
	if err != nil {
		t.Fatalf("ExpandParameterSpace: %v", err)
	}
	got := make([]string, len(rows))
	for i, row := range rows {
		got[i] = row["F"]
	}
	if want := []string{"0.5", "1.0", "1.50", "2.0"}; !slices.Equal(got, want) {
		t.Errorf("FLOAT range expands to %q, want %q", got, want)
	}
}

// TestValidate_FloatDefaultInAllowedValuesComparesNumbers pins that a FLOAT
// default is checked against allowedValues by value, as a submitted value is
// (BindJobParameters): a number written once as a number and once as a string
// is the same value, though only the number is rewritten as repr.
func TestValidate_FloatDefaultInAllowedValuesComparesNumbers(t *testing.T) {
	param := func(def, allowed string) string {
		return oneStep("parameterDefinitions:\n- {name: P, type: FLOAT, default: "+def+", allowedValues: "+allowed+"}\n", "")
	}
	runFieldValueCases(t, []fieldValueCase{
		{"number default, string allowed", param("2", "['2', 3]"), ""},
		{"string default, number allowed", param("'2'", "[2, 3]"), ""},
		{"spelled differently", param("'2.50'", "[2.5]"), ""},
		{"not allowed", param("2", "[3, '4']"), "/parameterDefinitions/0/default: default \"2.0\" is not one of allowedValues"},
	})
}

// TestParse_ListFloatItemAllowedValuesRenderAsPythonRepr pins that a
// LIST[FLOAT] item's allowedValues given as numbers are written as repr, as a
// FLOAT parameter's allowedValues and a LIST[FLOAT] element are.
func TestParse_ListFloatItemAllowedValuesRenderAsPythonRepr(t *testing.T) {
	tmpl := mustParse(t, oneStep("extensions: [EXPR]\nparameterDefinitions:\n- name: L\n  type: LIST[FLOAT]\n  item: {allowedValues: [2, '2.50']}\n", ""))
	if got, want := tmpl.ParameterDefinitions[0].Item.AllowedValues, []string{"2.0", "2.50"}; !slices.Equal(got, want) {
		t.Errorf("item.allowedValues = %q, want %q", got, want)
	}
}

// TestParse_LargeIntegerDefault pins that an integer YAML decodes as a uint64
// (past the int64 range) is read as a number rather than refused as a
// non-scalar: an INT parameter reports it out of range, and a FLOAT one takes
// it as Python's float() would.
func TestParse_LargeIntegerDefault(t *testing.T) {
	tmpl := mustParse(t, oneStep("parameterDefinitions:\n- {name: F, type: FLOAT, default: 18446744073709551615}\n- {name: I, type: INT, default: 18446744073709551615}\n", ""))
	if got := *tmpl.ParameterDefinitions[0].Default; got != "1.8446744073709552e+19" {
		t.Errorf("FLOAT default = %q, want 1.8446744073709552e+19", got)
	}
	assertValidationContains(t, tmpl, "/parameterDefinitions/1/default")
}

// TestParse_JSONFloatNumbersRenderAsPythonRepr pins the same rule for a JSON
// template, whose decoder gives every number as a float64.
func TestParse_JSONFloatNumbersRenderAsPythonRepr(t *testing.T) {
	src := `{"specificationVersion": "jobtemplate-2023-09", "name": "J",
"parameterDefinitions": [{"name": "A", "type": "FLOAT", "default": 2}, {"name": "I", "type": "INT", "default": 2}],
"steps": [{"name": "S", "script": {"actions": {"onRun": {"command": "c"}}}}]}`
	tmpl, err := openjd.Parse([]byte(src), openjd.FormatJSON)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := *tmpl.ParameterDefinitions[0].Default; got != "2.0" {
		t.Errorf("FLOAT default = %q, want 2.0", got)
	}
	if got := *tmpl.ParameterDefinitions[1].Default; got != "2" {
		t.Errorf("INT default = %q, want 2", got)
	}
}

// TestValidate_ListItemAllowedValuesRefuseScalars pins that a LIST[STRING] or
// LIST[PATH] parameter's item.allowedValues holds strings, as its default
// does, while a numeric list's holds numbers.
func TestValidate_ListItemAllowedValuesRefuseScalars(t *testing.T) {
	param := func(typ, allowed string) string {
		return oneStep("extensions: [EXPR]\nparameterDefinitions:\n- name: L\n  type: "+typ+"\n  item:\n    allowedValues: "+allowed+"\n", "")
	}
	runFieldValueCases(t, []fieldValueCase{
		{"LIST[STRING] number", param("LIST[STRING]", "[a, 1]"), "/parameterDefinitions/0/item/allowedValues/1: must be a string, not a number"},
		{"LIST[PATH] boolean", param("LIST[PATH]", "[true]"), "/parameterDefinitions/0/item/allowedValues/0: must be a string, not a boolean"},
		{"LIST[STRING] strings", param("LIST[STRING]", "[a, '1']"), ""},
		{"LIST[INT] numbers", param("LIST[INT]", "[1, 2]"), ""},
	})
}

// TestValidate_PathTranslationSettingsRefuseScalars pins that a path
// delivery's pattern and variable are strings.
func TestValidate_PathTranslationSettingsRefuseScalars(t *testing.T) {
	src := oneStep("extensions: [SQI_PATH_TRANSLATION]\nSQI_PATH_TRANSLATION:\n  deliveries:\n  - environment: {variable: 5}\n", "")
	runFieldValueCases(t, []fieldValueCase{
		{"variable", src, "/SQI_PATH_TRANSLATION/deliveries/0/environment/variable: must be a string, not a number"},
	})
}

// TestValidate_RefusedScalarReportedOnce pins that a number or boolean where a
// string belongs is reported once, as itself, and not again by a later check
// that read its text.
func TestValidate_RefusedScalarReportedOnce(t *testing.T) {
	for _, tc := range []struct{ name, yaml, ptr string }{
		{"cancelation mode", oneStep("", "        cancelation: {mode: 5}\n"), "/steps/0/script/actions/onRun/cancelation/mode"},
		{"extension", oneStep("extensions: [5]\n", ""), "/extensions/0"},
		{"let", "specificationVersion: jobtemplate-2023-09\nname: J\nextensions: [EXPR]\nsteps:\n- name: S\n  let: [5]\n  script:\n    actions:\n      onRun:\n        command: c\n", "/steps/0/let/0"},
		{"combination", "specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n- name: S\n  parameterSpace:\n    taskParameterDefinitions:\n    - {name: A, type: INT, range: [1]}\n    combination: 5\n  script:\n    actions:\n      onRun:\n        command: c\n", "/steps/0/parameterSpace/combination"},
		{"attribute anyOf", "specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n- name: S\n  hostRequirements:\n    attributes:\n    - {name: attr.worker.os.family, anyOf: [1]}\n  script:\n    actions:\n      onRun:\n        command: c\n", "/steps/0/hostRequirements/attributes/0/anyOf/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var at []string
			for _, e := range openjd.Validate(mustParse(t, tc.yaml)) {
				if e.Pointer == tc.ptr {
					at = append(at, e.Message)
				}
			}
			if len(at) != 1 || !strings.HasPrefix(at[0], "must be a string, not ") {
				t.Errorf("errors at %s = %q, want only the refusal", tc.ptr, at)
			}
		})
	}
}

// TestParse_NonScalarMessagesNameTheKind pins that a mapping or list where a
// scalar belongs is refused naming what the field takes: a string field says
// "a string", not "a string, number, or boolean".
func TestParse_NonScalarMessagesNameTheKind(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"args", oneStep("", "        args: [{a: 1}]\n"), "args[0] must be a string"},
		{"env variable", oneStep("jobEnvironments:\n- name: E\n  variables: {V: [1]}\n", ""), `variable "V" must be a string`},
		{"embedded data", "specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n- name: S\n  script:\n    embeddedFiles:\n    - {name: F, type: TEXT, data: {a: 1}}\n    actions:\n      onRun:\n        command: c\n", "embeddedFiles[0].data must be a string"},
		{"anyOf", "specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n- name: S\n  hostRequirements:\n    attributes:\n    - {name: attr.x, anyOf: [[1]]}\n  script:\n    actions:\n      onRun:\n        command: c\n", "anyOf[0] must be a string"},
		{"range", "specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n- name: S\n  parameterSpace:\n    taskParameterDefinitions:\n    - {name: A, type: INT, range: [{}]}\n  script:\n    actions:\n      onRun:\n        command: c\n", "range[0] must be a string or a number"},
		{"allowedValues", oneStep("parameterDefinitions:\n- {name: P, type: INT, allowedValues: [{a: 1}]}\n", ""), "allowedValues[0] must be a string or a number"},
		{"item allowedValues", oneStep("extensions: [EXPR]\nparameterDefinitions:\n- name: P\n  type: LIST[INT]\n  item: {allowedValues: [[1]]}\n", ""), "item.allowedValues[0] must be a string or a number"},
		{"STRING default", oneStep("parameterDefinitions:\n- {name: P, type: STRING, default: {a: 1}}\n", ""), "default must be a string"},
		{"PATH allowedValues", oneStep("parameterDefinitions:\n- {name: P, type: PATH, allowedValues: [[a]]}\n", ""), "allowedValues[0] must be a string"},
		{"LIST[STRING] item allowedValues", oneStep("extensions: [EXPR]\nparameterDefinitions:\n- name: P\n  type: LIST[STRING]\n  item: {allowedValues: [[a]]}\n", ""), "item.allowedValues[0] must be a string"},
		{"LIST[LIST[INT]] inner allowedValues", oneStep("extensions: [EXPR]\nparameterDefinitions:\n- name: P\n  type: LIST[LIST[INT]]\n  item: {item: {allowedValues: [{}]}}\n", ""), "item.item.allowedValues[0] must be a string or a number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := openjd.Parse([]byte(tc.yaml), openjd.FormatYAML)
			if err == nil {
				t.Fatal("Parse accepted the template")
			}
			if !strings.HasSuffix(err.Error(), tc.want) {
				t.Errorf("Parse error = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestValidate_FloatRangeMustBeFinite pins that a FLOAT task parameter's range
// holds finite numbers, as a FLOAT default and value must.
func TestValidate_FloatRangeMustBeFinite(t *testing.T) {
	rangeOf := func(r string) string {
		return "specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n- name: S\n  parameterSpace:\n    taskParameterDefinitions:\n    - {name: A, type: FLOAT, range: " + r + "}\n  script:\n    actions:\n      onRun:\n        command: c\n"
	}
	runFieldValueCases(t, []fieldValueCase{
		{"yaml inf", rangeOf("[1, .inf]"), "/steps/0/parameterSpace/taskParameterDefinitions/0/range/1: value \"+Inf\" must be a finite number"},
		{"yaml nan", rangeOf("[.nan]"), "/steps/0/parameterSpace/taskParameterDefinitions/0/range/0: value \"NaN\" must be a finite number"},
		{"string inf", rangeOf("['-inf']"), "must be a finite number"},
		{"finite", rangeOf("[1, 2.5]"), ""},
	})
}
