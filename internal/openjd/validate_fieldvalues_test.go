// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"slices"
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
			tmpl := mustParse(t, tc.yaml)
			if tc.wantErr != "" {
				assertValidationContains(t, tmpl, tc.wantErr)
			} else if errs := openjd.Validate(tmpl); len(errs) > 0 {
				t.Fatalf("want valid, got %v", errs)
			}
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

// TestValidate_DescriptionText pins Template Schemas §7.2's rules for every
// description, environments included: at most 2048 characters, and no control
// characters other than newline, carriage return and tab.
func TestValidate_DescriptionText(t *testing.T) {
	long := strings.Repeat("d", 2049)
	stepEnv := func(desc string) string {
		return `specificationVersion: jobtemplate-2023-09
name: J
steps:
- name: S
  stepEnvironments:
  - {name: E, description: ` + desc + `, variables: {V: v}}
  script:
    actions:
      onRun:
        command: c
`
	}
	jobEnv := func(desc string) string {
		return oneStep("jobEnvironments:\n- {name: E, description: "+desc+", variables: {V: v}}\n", "")
	}
	runFieldValueCases(t, []fieldValueCase{
		{"job too long", oneStep("description: "+long+"\n", ""), "/description: must be at most 2048 characters (got 2049)"},
		{"job environment too long", jobEnv(long), "/jobEnvironments/0/description: must be at most 2048 characters (got 2049)"},
		{"step environment too long", stepEnv(long), "/steps/0/stepEnvironments/0/description: must be at most 2048 characters (got 2049)"},
		{"job environment control character", jobEnv(`"a\ab"`), "/jobEnvironments/0/description: must not contain control characters other than newline, carriage return, or tab (found U+0007)"},
		{"step environment control character", stepEnv(`"a\x1bb"`), "/steps/0/stepEnvironments/0/description: must not contain control characters other than newline, carriage return, or tab (found U+001B)"},
		{"job environment at the limit", jobEnv(strings.Repeat("d", 2048)), ""},
		{"step environment with line breaks and a tab", stepEnv(`"one\ntwo\r\n\tthree"`), ""},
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
		{"null", oneStep("", "        cancelation: null\n"), ""},
		{"TERMINATE", oneStep("", "        cancelation: {mode: TERMINATE}\n"), ""},
		{"NOTIFY_THEN_TERMINATE with a notify period", oneStep("", "        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: 30}\n"), ""},
		{"NOTIFY_THEN_TERMINATE alone", oneStep("", "        cancelation: {mode: NOTIFY_THEN_TERMINATE}\n"), ""},
	})
}

// TestValidate_NonFiniteFloatDefault pins that a FLOAT parameter's default,
// like its allowedValues and bounds, must be finite: a FLOAT value must be
// finite at submission, so such a default could never bind. Expression
// Language §1.3.4 states the bound under EXPR; sqi applies it to every
// template.
func TestValidate_NonFiniteFloatDefault(t *testing.T) {
	param := func(ext, def string) string {
		return oneStep(ext+"parameterDefinitions:\n- {name: F, type: FLOAT, default: "+def+"}\n", "")
	}
	const expr = "extensions: [EXPR]\n"
	runFieldValueCases(t, []fieldValueCase{
		{"inf under EXPR", param(expr, ".inf"), "/parameterDefinitions/0/default: default \"+Inf\" must be a finite number"},
		{"-inf under EXPR", param(expr, "-.inf"), "/parameterDefinitions/0/default: default \"-Inf\" must be a finite number"},
		{"nan under EXPR", param(expr, ".nan"), "/parameterDefinitions/0/default: default \"NaN\" must be a finite number"},
		{"inf without EXPR", param("", ".inf"), "/parameterDefinitions/0/default: default \"+Inf\" must be a finite number"},
		{"finite under EXPR", param(expr, "1.5"), ""},
		{"finite without EXPR", param("", "1.5"), ""},
	})
}

// fullTemplate has a {{key}} placeholder for each string field under test,
// which fillTemplate replaces with a valid string, a number or a boolean.
const fullTemplate = `specificationVersion: jobtemplate-2023-09
extensions: [EXPR, FEATURE_BUNDLE_1]
name: {{job_name}}
description: {{job_description}}
parameterDefinitions:
- name: S
  type: STRING
  description: {{param_description}}
  default: {{string_default}}
  allowedValues: [{{string_allowed}}, x]
  userInterface: {control: {{ui_control}}, label: {{ui_label}}, groupLabel: {{ui_group}}}
- name: P
  type: PATH
  default: {{path_default}}
  objectType: {{object_type}}
  dataFlow: {{data_flow}}
  userInterface:
    control: CHOOSE_INPUT_FILE
    fileFilters: [{label: {{filter_label}}, patterns: [{{filter_pattern}}]}]
- {name: R, type: RANGE_EXPR, default: {{range_expr_default}}}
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
    combination: {{combination}}
  hostRequirements:
    amounts: [{name: {{amount_name}}, min: 1}]
    attributes: [{name: {{attribute_name}}, anyOf: [{{attribute_any_of}}]}]
  stepEnvironments:
  - {name: SE, variables: {W: {{step_env_variable}}}}
  script:
    embeddedFiles:
    - {name: {{file_name}}, type: {{file_type}}, filename: {{file_filename}}, data: {{file_data}}, endOfLine: {{file_end_of_line}}}
    actions:
      onRun:
        command: {{command}}
        args: [{{arg}}]
        timeout: 60
        cancelation: {mode: {{cancel_mode}}, notifyPeriodInSeconds: 5}
- name: S2
  dependencies: [{dependsOn: {{depends_on}}}]
  script: {actions: {onRun: {command: c}}}
`

// fullTemplateFields gives each placeholder of fullTemplate a valid string and
// the pointer of the field it stands for.
var fullTemplateFields = []struct{ key, valid, ptr string }{
	{"job_name", "J", "/name"},
	{"job_description", "d", "/description"},
	{"param_description", "d", "/parameterDefinitions/0/description"},
	{"string_default", "x", "/parameterDefinitions/0/default"},
	{"string_allowed", "y", "/parameterDefinitions/0/allowedValues/0"},
	{"ui_control", "DROPDOWN_LIST", "/parameterDefinitions/0/userInterface/control"},
	{"ui_label", "L", "/parameterDefinitions/0/userInterface/label"},
	{"ui_group", "G", "/parameterDefinitions/0/userInterface/groupLabel"},
	{"path_default", "/a", "/parameterDefinitions/1/default"},
	{"object_type", "FILE", "/parameterDefinitions/1/objectType"},
	{"data_flow", "IN", "/parameterDefinitions/1/dataFlow"},
	{"filter_label", "Images", "/parameterDefinitions/1/userInterface/fileFilters/0/label"},
	{"filter_pattern", "'*.exr'", "/parameterDefinitions/1/userInterface/fileFilters/0/patterns/0"},
	{"range_expr_default", "1-5", "/parameterDefinitions/2/default"},
	{"env_name", "E", "/jobEnvironments/0/name"},
	{"env_description", "d", "/jobEnvironments/0/description"},
	{"env_variable", "v", "/jobEnvironments/0/variables/V"},
	{"step_name", "St", "/steps/0/name"},
	{"step_description", "d", "/steps/0/description"},
	{"string_range", "a", "/steps/0/parameterSpace/taskParameterDefinitions/0/range/0"},
	{"path_range", "/a", "/steps/0/parameterSpace/taskParameterDefinitions/1/range/0"},
	{"amount_name", "amount.worker.vcpu", "/steps/0/hostRequirements/amounts/0/name"},
	{"attribute_name", "attr.worker.os.family", "/steps/0/hostRequirements/attributes/0/name"},
	{"attribute_any_of", "linux", "/steps/0/hostRequirements/attributes/0/anyOf/0"},
	{"step_env_variable", "w", "/steps/0/stepEnvironments/0/variables/W"},
	{"file_name", "F", "/steps/0/script/embeddedFiles/0/name"},
	{"file_type", "TEXT", "/steps/0/script/embeddedFiles/0/type"},
	{"file_filename", "f.txt", "/steps/0/script/embeddedFiles/0/filename"},
	{"file_end_of_line", "LF", "/steps/0/script/embeddedFiles/0/endOfLine"},
	{"file_data", "d", "/steps/0/script/embeddedFiles/0/data"},
	{"command", "c", "/steps/0/script/actions/onRun/command"},
	{"arg", "a", "/steps/0/script/actions/onRun/args/0"},
	{"cancel_mode", "NOTIFY_THEN_TERMINATE", "/steps/0/script/actions/onRun/cancelation/mode"},
	{"combination", "T * TP * TI", "/steps/0/parameterSpace/combination"},
	{"depends_on", "St", "/steps/1/dependencies/0/dependsOn"},
}

// fillTemplate gives fullTemplate with every placeholder valid except
// override, which is value.
func fillTemplate(override, value string) string {
	out := fullTemplate
	for _, f := range fullTemplateFields {
		v := f.valid
		if f.key == override {
			v = value
		}
		out = strings.ReplaceAll(out, "{{"+f.key+"}}", v)
	}
	if strings.Contains(out, "{{") {
		panic("fullTemplate has a placeholder fullTemplateFields lacks")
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
	for _, f := range fullTemplateFields {
		cases = append(
			cases,
			fieldValueCase{f.key + " number", fillTemplate(f.key, "5"), f.ptr + ": must be a string, not a number"},
			fieldValueCase{f.key + " boolean", fillTemplate(f.key, "true"), f.ptr + ": must be a string, not a boolean"},
		)
	}
	runFieldValueCases(t, cases)
}

// TestBindJobParameters_NumericStringsRender pins Template Schemas §7.5 as
// revised by openjd-specifications#180: a numeric string binds as it renders,
// without notation redundant to its value.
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

// TestExpandParameterSpace_NumericRangeElementsRender pins that a numeric
// range list element renders as a parameter value does (TestRenderFloatString
// has the cases), as in the specification's
// 7.5--numeric-string-zeros-in-range-elements fixture.
func TestExpandParameterSpace_NumericRangeElementsRender(t *testing.T) {
	for _, tc := range []struct {
		typ             openjd.TaskParamType
		rangeList, want []string
	}{
		{openjd.TaskParamTypeFloat, []string{"03.500", "+4.25", "2.50E+2"}, []string{"3.500", "4.25", "2.50E+2"}},
		{openjd.TaskParamTypeInt, []string{"02", "+7", "00"}, []string{"2", "7", "0"}},
	} {
		ps := &openjd.StepParameterSpace{TaskParameterDefinitions: []openjd.TaskParamDefinition{{
			Name: "N", Type: tc.typ, RangeList: tc.rangeList,
		}}}
		rows, err := openjd.ExpandParameterSpace(ps)
		if err != nil {
			t.Fatalf("ExpandParameterSpace(%s): %v", tc.typ, err)
		}
		got := make([]string, len(rows))
		for i, row := range rows {
			got[i] = row["N"]
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s range %q expands to %q, want %q", tc.typ, tc.rangeList, got, tc.want)
		}
	}
}

// TestValidate_TimeoutTooLarge pins the same upper bound on a literal timeout
// as on one resolved from a format string: the worker counts nanoseconds in an
// int64, so a larger one would overflow and stop the action at once.
func TestValidate_TimeoutTooLarge(t *testing.T) {
	const at = "/steps/0/script/actions/onRun/timeout: must be at most 4294967296 seconds"
	runFieldValueCases(t, []fieldValueCase{
		{"at the bound", oneStep("", "        timeout: 4294967296\n"), ""},
		{"above the bound", oneStep("", "        timeout: 10000000000\n"), at},
		{"a string above the bound", oneStep("", "        timeout: \"10000000000\"\n"), at},
	})
}

// TestParse_CancelationMustBeAMapping pins that a cancelation written as
// anything else is refused rather than ignored, which would stop the action
// with no notice.
func TestParse_CancelationMustBeAMapping(t *testing.T) {
	for _, value := range []string{"NOTIFY_THEN_TERMINATE", "[TERMINATE]", "30"} {
		_, err := openjd.Parse([]byte(oneStep("", "        cancelation: "+value+"\n")), openjd.FormatYAML)
		if err == nil || !strings.Contains(err.Error(), "cancelation must be a mapping") {
			t.Errorf("cancelation: %s: err = %v, want it refused", value, err)
		}
	}
}
