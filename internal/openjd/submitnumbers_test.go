// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// TestSubmit_NumberParameters pins Template Schemas §2.4 and Expression
// Language §1.3.4 for submitted values: a FLOAT value submitted as a number
// has no text of its own and binds as Python's repr(float) writes it, while a
// value submitted as text keeps its text, and a number for any other type
// binds as its text.
func TestSubmit_NumberParameters(t *testing.T) {
	const tmpl = `
specificationVersion: jobtemplate-2023-09
name: J
parameterDefinitions:
- {name: F, type: FLOAT, default: 1}
- {name: I, type: INT, default: 1}
- {name: S, type: STRING, default: s}
- {name: A, type: FLOAT, default: 3, allowedValues: [3]}
steps:
- name: S
  script:
    actions:
      onRun:
        command: echo
`
	tests := []struct {
		name    string
		param   string
		value   string
		number  bool
		want    string
		wantErr string
	}{
		{"FLOAT integer", "F", "3", true, "3.0", ""},
		{"FLOAT small", "F", "0.00001", true, "1e-05", ""},
		{"FLOAT large", "F", "1e20", true, "1e+20", ""},
		{"FLOAT trailing zero", "F", "3.50", true, "3.5", ""},
		{"FLOAT negative zero", "F", "-0", true, "-0.0", ""},
		{"FLOAT capital exponent", "F", "1E5", true, "100000.0", ""},
		{"FLOAT text keeps its text", "F", "3", false, "3", ""},
		{"FLOAT text keeps its decimals", "F", "3.50", false, "3.50", ""},
		{"INT number", "I", "3", true, "3", ""},
		{"INT fractional number", "I", "3.5", true, "", "/parameterValues/I"},
		{"STRING number", "S", "3", true, "3", ""},
		{"FLOAT allowedValues by value", "A", "3", true, "3.0", ""},
		{"FLOAT out of range", "F", "1e400", true, "", "/parameterValues/F: value \"1e400\" is not a valid FLOAT"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New()
			farmID, queueID := seedSubmitPrereqs(t, st)
			opts := openjd.SubmitOptions{
				FarmID: farmID, QueueID: queueID,
				Parameters: map[string]string{tc.param: tc.value},
			}
			if tc.number {
				opts.NumberParameters = map[string]bool{tc.param: true}
			}
			res, err := openjd.NewSubmitter(st).Submit(t.Context(), tmpl, store.TemplateFormatYAML, opts)
			if tc.wantErr != "" {
				if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
					t.Fatalf("Submit() error = %v, want a SubmitValidationError", err)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Submit() error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			if got := res.Job.Parameters[tc.param]; got != tc.want {
				t.Errorf("bound %s = %q, want %q", tc.param, got, tc.want)
			}
		})
	}
}
