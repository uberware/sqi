// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"strings"
	"testing"
)

// hostPathTemplate is a template with one TEMPLATE scope position (the job
// name), a PATH job parameter, a job environment, a step-level let and host
// requirements, a step environment, a step script let, and the step's onRun
// args. Its "%s" verbs are filled in hostPathPosition order.
const hostPathTemplate = `specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: '%s'
parameterDefinitions:
- name: Out
  type: PATH
jobEnvironments:
- name: JobEnv
  variables:
    J: '%s'
steps:
- name: Step1
  let:
  - root = path("C:\\a\\b")
  - out = Param.Out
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
	posJobEnvVar
	posHostRequirements
	posEnvVar
	posScriptLet
	posArg
)

// hostPathCase fills hostPathTemplate with expression src at pos and neutral
// values everywhere else.
func hostPathCase(t *testing.T, pos hostPathPosition, src string) *JobTemplate {
	t.Helper()
	vals := []any{"TestJob", "x", "x", "x", "1", "x"}
	if pos == posScriptLet {
		vals[pos] = src
	} else {
		vals[pos] = "{{ " + src + " }}"
	}
	return mustParseEXPR(t, fmt.Sprintf(hostPathTemplate, vals...))
}

// hostPathPhases are the two checks made before the worker host is known:
// template validation, with no parameter values, and job creation, with Out
// bound to a path whose last component is not an integer.
var hostPathPhases = []struct {
	name   string
	params map[string]string
}{
	{"validation", nil},
	{"job creation", map[string]string{"Out": "/x/abc"}},
}

// checkHostPathCase checks src at pos and fails the test unless it is
// rejected exactly when wantErr is set.
func checkHostPathCase(t *testing.T, pos hostPathPosition, src string, params map[string]string, wantErr bool) {
	t.Helper()
	errs := checkTemplateExpressions(hostPathCase(t, pos, src), params)
	if wantErr && len(errs) == 0 {
		t.Fatalf("%s at position %d: no error, want one", src, pos)
	}
	if !wantErr && len(errs) != 0 {
		var msgs []string
		for _, e := range errs {
			msgs = append(msgs, e.Pointer+": "+e.Message)
		}
		t.Fatalf("%s at position %d: %s, want no error", src, pos, strings.Join(msgs, "; "))
	}
}

// TestCheckTemplateExpressions_HostPathFormatUnknown pins the Expression
// Language's "Path Format" rule at both checks made before the worker host is
// known: a literal path in a host-context position, and a path a step-level
// let computes, are unresolved[path] there, so their properties are left for
// the worker. TEMPLATE scope positions evaluate them with POSIX semantics.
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
		{"literal Windows path in a job environment", posJobEnvVar, `path("C:\\a\\b").parts[2]`, false},
		{"step let path in an arg", posArg, `root.parts[2]`, false},
		{"step let path in a step environment", posEnvVar, `root.parts[2]`, false},
		{"type error in an arg", posArg, `path("/a").startswith("/")`, true},
		// The branch taken depends on the host, so the conditional's type is
		// int | string. + is typed one member at a time, and the int member
		// adds, so the arg is accepted: on a host where the path is absolute
		// it runs (spec PR #195's expr1.2.1--host-scope-path-format-is-the-workers).
		{"branch on a literal path's property in an arg", posArg, `(1 if path("/a").is_absolute() else "s") + 1`, false},
		// No member of int | float has upper(), so every host fails it.
		{"no branch of a host-dependent conditional fits", posArg, `(1 if path("/a").is_absolute() else 2.0).upper()`, true},
		{"literal Windows path in the job name", posName, `int(path("C:\\a\\5").name)`, true},
		{"step let path in host requirements", posHostRequirements, `root.parts[2]`, true},
	}
	for _, phase := range hostPathPhases {
		for _, tc := range tests {
			t.Run(phase.name+"/"+tc.name, func(t *testing.T) {
				checkHostPathCase(t, tc.pos, tc.src, phase.params, tc.wantErr)
			})
		}
	}
}

// TestCheckTemplateExpressions_HostPathParam pins how a PATH job parameter is
// checked in a host-context position. Param.<name> itself is checked as the
// submitted path at job creation, so a property it cannot have is rejected
// there. Bound in a step-level let, it is a path value that let computed, so
// it is unresolved in the step's script like any other.
func TestCheckTemplateExpressions_HostPathParam(t *testing.T) {
	tests := []struct {
		name               string
		src                string
		wantErrJobCreation bool
	}{
		{"Param directly", `int(Param.Out.name)`, true},
		{"through a step let", `int(out.name)`, false},
	}
	for _, phase := range hostPathPhases {
		for _, tc := range tests {
			t.Run(phase.name+"/"+tc.name, func(t *testing.T) {
				checkHostPathCase(t, posArg, tc.src, phase.params, tc.wantErrJobCreation && phase.params != nil)
			})
		}
	}
}
