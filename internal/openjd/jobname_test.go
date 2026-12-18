// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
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
