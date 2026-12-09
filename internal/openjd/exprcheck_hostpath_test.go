// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"strings"
	"testing"
)

// hostPathTemplate is a template with one TEMPLATE scope position (the job
// name), a step-level let and host requirements, a step environment, a step
// script let, and the step's onRun args. Its "%s" verbs are filled in
// hostPathPosition order.
const hostPathTemplate = `specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: '%s'
steps:
- name: Step1
  let:
  - root = path("C:\\a\\b")
  hostRequirements:
    attributes:
    - name: attr.worker.tag.x
      anyOf: ['%s']
  stepEnvironments:
  - name: Env1
    variables:
      V: '%s'
  script:
    let:
    - 'frame = %s'
    actions:
      onRun:
        command: python
        args:
        - '%s'
`

type hostPathPosition int

const (
	posName hostPathPosition = iota
	posHostRequirements
	posEnvVar
	posScriptLet
	posArg
)

// hostPathCase fills hostPathTemplate with expression src at pos and neutral
// values everywhere else.
func hostPathCase(t *testing.T, pos hostPathPosition, src string) *JobTemplate {
	t.Helper()
	vals := []any{"TestJob", "x", "x", "1", "x"}
	if pos == posScriptLet {
		vals[pos] = src
	} else {
		vals[pos] = "{{ " + src + " }}"
	}
	return mustParseEXPR(t, fmt.Sprintf(hostPathTemplate, vals...))
}

// TestCheckTemplateExpressions_HostPathFormatUnknown pins the Expression
// Language's "Path Format" rule at both checks before the worker host is
// known, template validation (params nil) and job creation (params bound): a
// literal path in a host-context position, and a path a step-level let
// computes, are unresolved[path] there, so their properties are left for the
// worker. TEMPLATE scope positions evaluate them with POSIX semantics.
func TestCheckTemplateExpressions_HostPathFormatUnknown(t *testing.T) {
	tests := []struct {
		name    string
		pos     hostPathPosition
		src     string
		wantErr bool
	}{
		{"literal Windows path in an arg", posArg, `int(path("C:\\a\\5").name)`, false},
		{"apply_path_mapping in an arg", posArg, `int(apply_path_mapping("C:\\a\\5").name)`, false},
		{"literal Windows path in a script let", posScriptLet, `int(path("C:\\a\\5").name)`, false},
		{"literal Windows path in a step environment", posEnvVar, `path("C:\\a\\b").parts[2]`, false},
		{"step let path in an arg", posArg, `root.parts[2]`, false},
		{"step let path in a step environment", posEnvVar, `root.parts[2]`, false},
		{"type error in an arg", posArg, `path("/a").startswith("/")`, true},
		{"literal Windows path in the job name", posName, `int(path("C:\\a\\5").name)`, true},
		{"step let path in host requirements", posHostRequirements, `root.parts[2]`, true},
	}
	for _, phase := range []struct {
		name   string
		params map[string]string
	}{
		{"validation", nil},
		{"job creation", map[string]string{}},
	} {
		for _, tc := range tests {
			t.Run(phase.name+"/"+tc.name, func(t *testing.T) {
				errs := checkTemplateExpressions(hostPathCase(t, tc.pos, tc.src), phase.params)
				if tc.wantErr && len(errs) == 0 {
					t.Fatalf("%s at position %d: no error, want one", tc.src, tc.pos)
				}
				if !tc.wantErr && len(errs) != 0 {
					var msgs []string
					for _, e := range errs {
						msgs = append(msgs, e.Pointer+": "+e.Message)
					}
					t.Fatalf("%s at position %d: %s, want no error", tc.src, tc.pos, strings.Join(msgs, "; "))
				}
			})
		}
	}
}
