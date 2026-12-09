// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

// Submit-time limit checks, run with EnforceLimits on (the production
// default) against values that are only known once job parameters are bound.

import (
	"strconv"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// submitWithLimits submits tmpl with params on a fresh store, with
// EnforceLimits on, and returns Submit's error.
func submitWithLimits(t *testing.T, tmpl string, params map[string]string) error {
	t.Helper()
	st := fake.New()
	farmID, queueID := seedJobCapPrereqs(t, st)
	sub := NewSubmitterWithOptions(st, SubmitterOptions{EnforceLimits: true})
	_, err := sub.Submit(t.Context(), tmpl, store.TemplateFormatYAML, SubmitOptions{
		FarmID: farmID, QueueID: queueID, Parameters: params,
	})
	return err
}

// intListJSON renders the integers 1..n as a JSON array.
func intListJSON(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Itoa(i + 1)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// TestSubmit_RangeExprValueIsNotListCapped pins §3.4.1.1.1: the 1024-value cap
// bounds the <IntRangeList> form only, so a range field that evaluates to a
// range_expr (here a supplied RANGE_EXPR) may expand past it, while one that
// evaluates to a list (a supplied LIST[INT]) is still capped.
func TestSubmit_RangeExprValueIsNotListCapped(t *testing.T) {
	const rangeExprTmpl = `
specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: J
parameterDefinitions:
- name: Frames
  type: RANGE_EXPR
steps:
- name: S
  parameterSpace:
    taskParameterDefinitions:
    - name: F
      type: INT
      range: "{{RawParam.Frames}}"
  script:
    actions:
      onRun:
        command: echo
`
	const listTmpl = `
specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: J
parameterDefinitions:
- name: Values
  type: LIST[INT]
steps:
- name: S
  parameterSpace:
    taskParameterDefinitions:
    - name: F
      type: INT
      range: "{{Param.Values}}"
  script:
    actions:
      onRun:
        command: echo
`
	tests := []struct {
		name    string
		tmpl    string
		params  map[string]string
		wantErr bool
	}{
		{"range_expr past the cap", rangeExprTmpl, map[string]string{"Frames": "1-1025"}, false},
		{"list at the cap", listTmpl, map[string]string{"Values": intListJSON(1024)}, false},
		{"list past the cap", listTmpl, map[string]string{"Values": intListJSON(1025)}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := submitWithLimits(t, tc.tmpl, tc.params)
			switch {
			case tc.wantErr && err == nil:
				t.Fatal("Submit accepted the job; want the 1024-value cap to refuse it")
			case tc.wantErr && !strings.Contains(err.Error(), "at most 1024 values"):
				t.Fatalf("Submit error = %v; want the 1024-value cap", err)
			case !tc.wantErr && err != nil:
				t.Fatalf("Submit refused the job: %v", err)
			}
		})
	}
}

// TestSubmit_ResolvedLengthLimits pins the two length limits §1.1.1 and
// §3.4.2 measure after a format string is resolved: the job name (at most 128
// characters) and a STRING or PATH range value (at most 1024). A template whose
// literal text is short can exceed either once its parameters are bound.
func TestSubmit_ResolvedLengthLimits(t *testing.T) {
	const nameTmpl = `
specificationVersion: jobtemplate-2023-09
%sname: "x{{Param.N}}"
parameterDefinitions:
- name: N
  type: STRING
steps:
- name: S
  script:
    actions:
      onRun:
        command: echo
`
	const rangeTmpl = `
specificationVersion: jobtemplate-2023-09
%sname: J
parameterDefinitions:
- name: N
  type: STRING
steps:
- name: S
  parameterSpace:
    taskParameterDefinitions:
    - name: V
      type: STRING
      range: ["a", "x{{Param.N}}"]
  script:
    actions:
      onRun:
        command: echo
`
	tests := []struct {
		name    string
		tmpl    string
		n       int
		wantErr string
	}{
		{"job name at the limit", nameTmpl, 127, ""},
		{"job name past the limit", nameTmpl, 128, "name must be at most 128 characters"},
		{"long literal name that fits once resolved", strings.Replace(nameTmpl, `"x{{Param.N}}"`, `"`+strings.Repeat("x", 125)+`{{Param.N}}"`, 1), 1, ""},
		{"range value at the limit", rangeTmpl, 1023, ""},
		{"range value past the limit", rangeTmpl, 1024, "range value must be at most 1024 characters"},
	}
	for _, ext := range []string{"", "extensions: [EXPR]\n"} {
		for _, tc := range tests {
			t.Run(tc.name+" "+map[string]string{"": "base", "extensions: [EXPR]\n": "EXPR"}[ext], func(t *testing.T) {
				tmpl := strings.Replace(tc.tmpl, "%s", ext, 1)
				// A multi-byte character, so the limit is measured in
				// characters, not bytes.
				err := submitWithLimits(t, tmpl, map[string]string{"N": strings.Repeat("é", tc.n)})
				switch {
				case tc.wantErr == "" && err != nil:
					t.Fatalf("Submit refused the job: %v", err)
				case tc.wantErr != "" && err == nil:
					t.Fatalf("Submit accepted the job; want %q", tc.wantErr)
				case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
					t.Fatalf("Submit error = %v; want %q", err, tc.wantErr)
				}
			})
		}
	}
}
