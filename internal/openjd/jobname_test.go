// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// submitNamed submits tmpl with params and an optional job-name override.
func submitNamed(t *testing.T, tmpl, name string, params map[string]string) (*openjd.SubmitResult, error) {
	t.Helper()
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	return openjd.NewSubmitter(st).Submit(t.Context(), tmpl, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID: farmID, QueueID: queueID, Name: name, Parameters: params,
	})
}

// TestSubmit_JobNameIsResolved pins §1.1.1: a job's name is a format string,
// and the job is named by its resolved value. The worker's Job.Name is the
// stored name, so this is also what §7.3.1's Job.Name reads.
func TestSubmit_JobNameIsResolved(t *testing.T) {
	const tmpl = `
specificationVersion: jobtemplate-2023-09
%s
name: %s
parameterDefinitions:
- {name: Shot, type: STRING, default: sh010}
steps:
- name: S
  script:
    actions:
      onRun:
        command: echo
`
	tests := []struct {
		name, ext, jobName, override string
		params                       map[string]string
		want                         string
	}{
		{"base reference", "", `"{{Param.Shot}}-render"`, "", map[string]string{"Shot": "sh020"}, "sh020-render"},
		{"base default", "", `"{{Param.Shot}}-render"`, "", nil, "sh010-render"},
		{"EXPR expression", "extensions: [EXPR]", `"{{ Param.Shot.upper() }}-render"`, "", nil, "SH010-render"},
		{"literal name", "", "Plain", "", nil, "Plain"},
		{"override wins", "", `"{{Param.Shot}}-render"`, "Mine", nil, "Mine"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := strings.Replace(strings.Replace(tmpl, "%s", tc.ext, 1), "%s", tc.jobName, 1)
			res, err := submitNamed(t, src, tc.override, tc.params)
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			if res.Job.Name != tc.want {
				t.Errorf("job name = %q, want %q", res.Job.Name, tc.want)
			}
		})
	}
}

// TestSubmit_JobNameIsChecked pins §1.1.1's rules on the name a job is stored
// under: at least one character and no Cc character, whether it is the
// template's resolved name or the submitter's override. An override replaces
// the template's name, so only the override is measured.
func TestSubmit_JobNameIsChecked(t *testing.T) {
	const tmpl = `
specificationVersion: jobtemplate-2023-09
%s
name: "%s{{Param.Shot}}"
parameterDefinitions:
- {name: Shot, type: STRING, default: sh010}
steps:
- name: S
  script:
    actions:
      onRun:
        command: echo
`
	long := strings.Repeat("x", 200)
	tests := []struct {
		name, prefix, shot, override string
		wantErr                      string
	}{
		{"resolves empty", "", "", "", "/name: name must not be empty once resolved"},
		{"resolves to a line feed", "", "a\nb", "", "/name: must not contain control characters (found U+000A)"},
		{"resolves to U+0001", "", "a\x01b", "", "/name: must not contain control characters (found U+0001)"},
		{"override with a control character", "", "sh010", "a\x01b", "name: must not contain control characters (found U+0001)"},
		{"override too long", "", "sh010", strings.Repeat("é", 129), "name must be at most 128 characters (got 129)"},
		{"override replaces a long template name", long, "sh010", "short", ""},
		{"override replaces an empty template name", "", "", "short", ""},
	}
	for _, ext := range []string{"", "extensions: [EXPR]"} {
		for _, tc := range tests {
			label := map[string]string{"": "base", "extensions: [EXPR]": "EXPR"}[ext]
			t.Run(tc.name+" "+label, func(t *testing.T) {
				src := strings.Replace(strings.Replace(tmpl, "%s", ext, 1), "%s", tc.prefix, 1)
				res, err := submitNamed(t, src, tc.override, map[string]string{"Shot": tc.shot})
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("Submit() error = %v", err)
					}
					if res.Job.Name != tc.override {
						t.Errorf("job name = %q, want %q", res.Job.Name, tc.override)
					}
					return
				}
				if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
					t.Fatalf("Submit() error = %v, want a SubmitValidationError", err)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Submit() error = %v, want it to contain %q", err, tc.wantErr)
				}
			})
		}
	}
}

// stepNameTemplate places Job.Name and Step.Name in a step's parameter space,
// its host requirements and its let: block.
const stepNameTemplate = `
specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: "{{Param.Shot}}-render"
parameterDefinitions:
- {name: Shot, type: STRING, default: sh010}
steps:
- name: Render
  let:
  - both = Job.Name + '/' + Step.Name
  hostRequirements:
    attributes:
    - name: attr.custom
      anyOf: ["{{ Step.Name.lower() }}", "{{ Job.Name }}"]
  parameterSpace:
    taskParameterDefinitions:
    - name: V
      type: STRING
      range: ["{{ Step.Name }}", "{{ Job.Name }}", "{{ both }}"]
  script:
    actions:
      onRun:
        command: echo
`

// TestValidate_JobAndStepNameInStepPositions pins §7.3.1's symbol table:
// Step.Name is available in a step's hostRequirements and parameterSpace, and
// Job.Name in every format string but the job's own name.
func TestValidate_JobAndStepNameInStepPositions(t *testing.T) {
	tmpl := mustParse(t, stepNameTemplate)
	if errs := openjd.Validate(tmpl); len(errs) != 0 {
		t.Fatalf("Validate() = %v, want no errors", errs)
	}
}

// TestSubmit_JobAndStepNameResolveInStepPositions pins that the two names
// resolve at Job creation to the job's resolved name and the step's name,
// through the step's let: block too.
func TestSubmit_JobAndStepNameResolveInStepPositions(t *testing.T) {
	tests := []struct {
		name, override string
		job            string
	}{
		{"template name", "", "sh020-render"},
		{"override", "Mine", "Mine"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := submitNamed(t, stepNameTemplate, tc.override, map[string]string{"Shot": "sh020"})
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			var got []string
			for _, task := range res.Tasks {
				got = append(got, task.Parameters["V"])
			}
			slices.Sort(got)
			want := []string{"Render", tc.job, tc.job + "/Render"}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("task values = %q, want %q", got, want)
			}
			hr := res.Steps[0].HostRequirements
			if hr == nil || len(hr.Attributes) != 1 || !slices.Equal(hr.Attributes[0].AnyOf, []string{"render", tc.job}) {
				t.Errorf("stored host requirements = %+v, want anyOf [render %s]", hr, tc.job)
			}
		})
	}
}

// TestValidate_JobAndStepNameStillRefusedInJobName pins the exception: the
// job's own name may reference neither.
func TestValidate_JobAndStepNameStillRefusedInJobName(t *testing.T) {
	for _, sym := range []string{"Job.Name", "Step.Name"} {
		t.Run(sym, func(t *testing.T) {
			src := strings.Replace(stepNameTemplate, `name: "{{Param.Shot}}-render"`, `name: "{{ `+sym+` }}"`, 1)
			assertValidationContains(t, mustParse(t, src), `unknown symbol "`+sym+`"`)
		})
	}
}
