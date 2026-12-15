// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
)

// fieldValueCase is a template and what validating it must give: wantErr is
// "pointer: message substring" for a refusal, or empty for a valid template.
type fieldValueCase struct {
	name    string
	yaml    string
	wantErr string
}

func runFieldValueCases(t *testing.T, cases []fieldValueCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl, err := openjd.Parse([]byte(tc.yaml), openjd.FormatYAML)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			errs := openjd.Validate(tmpl)
			if tc.wantErr == "" {
				if len(errs) > 0 {
					t.Fatalf("want valid, got %v", errs)
				}
				return
			}
			for _, e := range errs {
				if strings.Contains(e.Error(), tc.wantErr) {
					return
				}
			}
			t.Fatalf("want an error containing %q, got %v", tc.wantErr, errs)
		})
	}
}

// oneStep is a template with one step whose onRun action has the given extra
// lines (indented to sit under onRun).
func oneStep(header, onRunExtra string) string {
	return `specificationVersion: jobtemplate-2023-09
name: J
` + header + `steps:
- name: S
  script:
    actions:
      onRun:
        command: c
` + onRunExtra
}

// TestValidate_EmptyDescription pins Template Schemas §7.2's minimum length of
// one character for every description.
func TestValidate_EmptyDescription(t *testing.T) {
	runFieldValueCases(t, []fieldValueCase{
		{"job", oneStep("description: ''\n", ""), "/description: must not be empty"},
		{"parameter", oneStep("parameterDefinitions:\n- {name: P, type: STRING, description: ''}\n", ""), "/parameterDefinitions/0/description: must not be empty"},
		{"job environment", oneStep("jobEnvironments:\n- {name: E, description: '', variables: {V: v}}\n", ""), "/jobEnvironments/0/description: must not be empty"},
		{"step", `specificationVersion: jobtemplate-2023-09
name: J
steps:
- name: S
  description: ''
  script:
    actions:
      onRun:
        command: c
`, "/steps/0/description: must not be empty"},
		{"absent", oneStep("", ""), ""},
		{"one character", oneStep("description: d\n", ""), ""},
	})
}

// TestValidate_CancelationMode pins Template Schemas §5.3: a cancelation is
// one of two forms, each identified by its mode, and the TERMINATE form has no
// other key.
func TestValidate_CancelationMode(t *testing.T) {
	runFieldValueCases(t, []fieldValueCase{
		{"missing mode", oneStep("", "        cancelation:\n          notifyPeriodInSeconds: 30\n"), "/steps/0/script/actions/onRun/cancelation/mode: required"},
		{"empty cancelation", oneStep("", "        cancelation: {}\n"), "/steps/0/script/actions/onRun/cancelation/mode: required"},
		{
			"TERMINATE with a notify period", oneStep("", "        cancelation:\n          mode: TERMINATE\n          notifyPeriodInSeconds: 30\n"),
			"/steps/0/script/actions/onRun/cancelation/notifyPeriodInSeconds: not allowed with mode TERMINATE",
		},
		{"TERMINATE", oneStep("", "        cancelation: {mode: TERMINATE}\n"), ""},
		{"NOTIFY_THEN_TERMINATE with a notify period", oneStep("", "        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: 30}\n"), ""},
		{"NOTIFY_THEN_TERMINATE alone", oneStep("", "        cancelation: {mode: NOTIFY_THEN_TERMINATE}\n"), ""},
	})
}

// TestValidate_NonFiniteFloatDefault pins Expression Language §1.3.4 under
// EXPR: a float is never infinite or NaN, so a FLOAT parameter whose default is
// one is invalid. The base schema states no such bound.
func TestValidate_NonFiniteFloatDefault(t *testing.T) {
	param := func(ext, def string) string {
		return oneStep(ext+"parameterDefinitions:\n- {name: F, type: FLOAT, default: "+def+"}\n", "")
	}
	const expr = "extensions: [EXPR]\n"
	runFieldValueCases(t, []fieldValueCase{
		{"inf under EXPR", param(expr, ".inf"), "/parameterDefinitions/0/default: must be finite"},
		{"-inf under EXPR", param(expr, "-.inf"), "/parameterDefinitions/0/default: must be finite"},
		{"nan under EXPR", param(expr, ".nan"), "/parameterDefinitions/0/default: must be finite"},
		{"finite under EXPR", param(expr, "1.5"), ""},
		{"inf without EXPR", param("", ".inf"), ""},
	})
}

// TestValidate_StepCount pins maxSteps: the specification sets no maximum, and
// sqi caps a job template at 1,000 steps.
func TestValidate_StepCount(t *testing.T) {
	steps := func(n int) string {
		var b strings.Builder
		b.WriteString("specificationVersion: jobtemplate-2023-09\nname: J\nsteps:\n")
		for i := range n {
			fmt.Fprintf(&b, "- name: S%d\n  script: {actions: {onRun: {command: c}}}\n", i)
		}
		return b.String()
	}
	runFieldValueCases(t, []fieldValueCase{
		{"151 steps", steps(151), ""},
		{"1000 steps", steps(1000), ""},
		{"1001 steps", steps(1001), "/steps: at most 1000 steps are allowed (got 1001)"},
	})
}

// fullTemplate exercises every string field with a placeholder token, X, that
// a case replaces with a number or a boolean.
const fullTemplate = `specificationVersion: jobtemplate-2023-09
name: {{job_name}}
description: {{job_description}}
parameterDefinitions:
- name: S
  type: STRING
  description: {{param_description}}
  default: {{string_default}}
  allowedValues: [{{string_allowed}}, x]
  userInterface: {control: DROPDOWN_LIST, label: {{ui_label}}, groupLabel: {{ui_group}}}
- name: P
  type: PATH
  default: {{path_default}}
  objectType: FILE
  dataFlow: IN
- {name: I, type: INT, default: 3, allowedValues: [3, 4]}
- {name: F, type: FLOAT, default: 1.5, minValue: 0}
jobEnvironments:
- name: {{env_name}}
  description: {{env_description}}
  variables: {V: {{env_variable}}}
steps:
- name: {{step_name}}
  description: {{step_description}}
  parameterSpace:
    taskParameterDefinitions:
    - {name: T, type: STRING, range: [{{string_range}}, b]}
    - {name: TP, type: PATH, range: [{{path_range}}]}
    - {name: TI, type: INT, range: [1, 2]}
  hostRequirements:
    amounts: [{name: {{amount_name}}, min: 1}]
    attributes: [{name: {{attribute_name}}, anyOf: [{{attribute_any_of}}]}]
  stepEnvironments:
  - {name: SE, variables: {W: {{step_env_variable}}}}
  script:
    embeddedFiles:
    - {name: {{file_name}}, type: TEXT, filename: {{file_filename}}, data: {{file_data}}}
    actions:
      onRun:
        command: {{command}}
        args: [{{arg}}]
        timeout: 60
        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: 5}
- name: S2
  dependencies: [{dependsOn: {{depends_on}}}]
  script: {actions: {onRun: {command: c}}}
`

// fullTemplateValid holds a valid string for every placeholder.
var fullTemplateValid = map[string]string{
	"job_name": "J", "job_description": "d", "param_description": "d", "string_default": "x",
	"string_allowed": "y", "ui_label": "L", "ui_group": "G", "path_default": "/a",
	"env_name": "E", "env_description": "d", "env_variable": "v", "step_name": "St",
	"step_description": "d", "string_range": "a", "path_range": "/a", "amount_name": "amount.worker.vcpu",
	"attribute_name": "attr.worker.os.family", "attribute_any_of": "linux", "step_env_variable": "w",
	"file_name": "F", "file_filename": "f.txt", "file_data": "d", "command": "c", "arg": "a", "depends_on": "St",
}

// fullTemplateFieldPointers is the pointer each placeholder's field has.
var fullTemplateFieldPointers = map[string]string{
	"job_name": "/name", "job_description": "/description",
	"param_description": "/parameterDefinitions/0/description", "string_default": "/parameterDefinitions/0/default",
	"string_allowed": "/parameterDefinitions/0/allowedValues/0", "ui_label": "/parameterDefinitions/0/userInterface/label",
	"ui_group": "/parameterDefinitions/0/userInterface/groupLabel", "path_default": "/parameterDefinitions/1/default",
	"env_name": "/jobEnvironments/0/name", "env_description": "/jobEnvironments/0/description",
	"env_variable": "/jobEnvironments/0/variables/V", "step_name": "/steps/0/name",
	"step_description":  "/steps/0/description",
	"string_range":      "/steps/0/parameterSpace/taskParameterDefinitions/0/range/0",
	"path_range":        "/steps/0/parameterSpace/taskParameterDefinitions/1/range/0",
	"amount_name":       "/steps/0/hostRequirements/amounts/0/name",
	"attribute_name":    "/steps/0/hostRequirements/attributes/0/name",
	"attribute_any_of":  "/steps/0/hostRequirements/attributes/0/anyOf/0",
	"step_env_variable": "/steps/0/stepEnvironments/0/variables/W",
	"file_name":         "/steps/0/script/embeddedFiles/0/name", "file_filename": "/steps/0/script/embeddedFiles/0/filename",
	"file_data": "/steps/0/script/embeddedFiles/0/data", "command": "/steps/0/script/actions/onRun/command",
	"arg": "/steps/0/script/actions/onRun/args/0", "depends_on": "/steps/1/dependencies/0/dependsOn",
}

func fillTemplate(override, value string) string {
	out := fullTemplate
	for k, v := range fullTemplateValid {
		if k == override {
			v = value
		}
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return out
}

// TestValidate_StringFieldsRefuseScalars pins Template Schemas §1.1.1, §5.2
// and §7.3: a field whose schema is a string, format strings included, takes
// only a YAML or JSON string. A number or boolean there is refused rather than
// converted to its text. Numeric fields and the values of numeric parameters
// still take numbers.
func TestValidate_StringFieldsRefuseScalars(t *testing.T) {
	runFieldValueCases(t, []fieldValueCase{{"every field a string", fillTemplate("", ""), ""}})
	var cases []fieldValueCase
	for field, ptr := range fullTemplateFieldPointers {
		cases = append(
			cases,
			fieldValueCase{field + " number", fillTemplate(field, "5"), ptr + ": must be a string, not a number"},
			fieldValueCase{field + " boolean", fillTemplate(field, "true"), ptr + ": must be a string, not a boolean"},
		)
	}
	runFieldValueCases(t, cases)
}

// TestBindJobParameters_NumericStringsRender pins Template Schemas §7.5: a
// numeric string binds as it renders, without notation redundant to its value.
// An INT renders as the integer it denotes; a FLOAT keeps its decimal places and
// exponent but not its leading zeros or a leading +.
func TestBindJobParameters_NumericStringsRender(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typ      openjd.JobParamType
		def      string
		provided string
		want     string
	}{
		{"INT default with leading zeros", openjd.JobParamTypeInt, "007", "", "7"},
		{"INT value with a plus", openjd.JobParamTypeInt, "1", "+7", "7"},
		{"INT zero", openjd.JobParamTypeInt, "00", "", "0"},
		{"FLOAT keeps decimal places", openjd.JobParamTypeFloat, "2.50", "", "2.50"},
		{"FLOAT drops leading zeros", openjd.JobParamTypeFloat, "03.500", "", "3.500"},
		{"FLOAT drops a plus", openjd.JobParamTypeFloat, "1", "+4.25", "4.25"},
		{"FLOAT keeps an exponent", openjd.JobParamTypeFloat, "2.50E+2", "", "2.50E+2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := openjd.JobParameter{Name: "N", Type: tc.typ, Default: &tc.def}
			var provided map[string]string
			if tc.provided != "" {
				provided = map[string]string{"N": tc.provided}
			}
			got, errs := openjd.BindJobParameters([]openjd.JobParameter{p}, provided)
			if len(errs) > 0 {
				t.Fatalf("BindJobParameters: %v", errs)
			}
			if got["N"] != tc.want {
				t.Errorf("bound %q, want %q", got["N"], tc.want)
			}
		})
	}
}

// TestExpandParameterSpace_NumericRangeElementsRender pins Template Schemas
// §7.5 for range list elements, as in the specification's
// 7.5--numeric-string-zeros-in-range-elements fixture.
func TestExpandParameterSpace_NumericRangeElementsRender(t *testing.T) {
	ps := &openjd.StepParameterSpace{TaskParameterDefinitions: []openjd.TaskParamDefinition{{
		Name: "W", Type: openjd.TaskParamTypeFloat,
		RangeList: []string{"2.50", "03.500", "0.50", "1.5", "2.50E+2", "1.0e-3", "+4.25", "-02.50", "1.5e-03"},
	}}}
	rows, err := openjd.ExpandParameterSpace(ps)
	if err != nil {
		t.Fatalf("ExpandParameterSpace: %v", err)
	}
	want := []string{"2.50", "3.500", "0.50", "1.5", "2.50E+2", "1.0e-3", "4.25", "-2.50", "1.5e-03"}
	for i, row := range rows {
		if row["W"] != want[i] {
			t.Errorf("row %d: W = %q, want %q", i, row["W"], want[i])
		}
	}

	ps = &openjd.StepParameterSpace{TaskParameterDefinitions: []openjd.TaskParamDefinition{{
		Name: "F", Type: openjd.TaskParamTypeInt, RangeList: []string{"1", "02", "003", "+7", "00"},
	}}}
	rows, err = openjd.ExpandParameterSpace(ps)
	if err != nil {
		t.Fatalf("ExpandParameterSpace: %v", err)
	}
	for i, want := range []string{"1", "2", "3", "7", "0"} {
		if rows[i]["F"] != want {
			t.Errorf("row %d: F = %q, want %q", i, rows[i]["F"], want)
		}
	}
}
