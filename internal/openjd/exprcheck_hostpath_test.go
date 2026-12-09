// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"strings"
	"testing"
)

// hostPathTemplate is a template with a TEMPLATE scope position (the job
// name), a step-level let, a step environment, a step script let, and the
// step's onRun args. Its one "%s" is filled with a YAML mapping fragment for
// the position under test; hostPathPositions lists them.
const hostPathTemplate = `specificationVersion: jobtemplate-2023-09
extensions: [EXPR]
name: %s
steps:
- name: Step1
  let:
  - root = path("C:\\a\\b")
  %s
  stepEnvironments:
  - name: Env1
    variables:
      V: %s
  script:
    let:
    - %s
    actions:
      onRun:
        command: python
        args:
        - %s
`

// hostPathCase fills hostPathTemplate with expression src at one position and
// leaves the others neutral.
func hostPathCase(t *testing.T, pos, src string) *JobTemplate {
	t.Helper()
	ref := `'{{ ` + src + ` }}'`
	name, attr, envVar, scriptLet, arg := "TestJob", "", "x", "frame = 1", "x"
	switch pos {
	case "name":
		name = ref
	case "hostRequirements":
		attr = "hostRequirements:\n    attributes:\n    - name: attr.worker.tag.x\n      anyOf: [" + ref + "]"
	case "envVar":
		envVar = ref
	case "scriptLet":
		scriptLet = "frame = " + src
	case "arg":
		arg = ref
	default:
		t.Fatalf("unknown position %q", pos)
	}
	return mustParseEXPR(t, fmt.Sprintf(hostPathTemplate, name, attr, envVar, scriptLet, arg))
}

// TestCheckTemplateExpressions_HostPathFormatUnknown pins the Expression
// Language's "Path Format" rule at both checks before the worker host is
// known, template validation (params nil) and job creation (params bound): a
// literal path in a host-context position, and a path a step-level let
// computes, are unresolved[path] there, so their properties are left for the
// worker. TEMPLATE scope positions evaluate them with POSIX semantics.
func TestCheckTemplateExpressions_HostPathFormatUnknown(t *testing.T) {
	tests := []struct {
		name, pos, src string
		wantErr        bool
	}{
		{"literal Windows path in an arg", "arg", `int(path("C:\\a\\5").name)`, false},
		{"literal Windows path in a script let", "scriptLet", `int(path("C:\\a\\5").name)`, false},
		{"literal Windows path in a step environment", "envVar", `path("C:\\a\\b").parts[2]`, false},
		{"step let path in an arg", "arg", `root.parts[2]`, false},
		{"step let path in a step environment", "envVar", `root.parts[2]`, false},
		{"relative_to of unrelated paths in an arg", "arg", `path("/a/b").relative_to(path("/x/y"))`, false},
		{"with_number on a string in an arg", "arg", `with_number("/out/f_%099d.exr", 1)`, false},
		{"type error in an arg", "arg", `path("/a").startswith("/")`, true},
		{"literal Windows path in the job name", "name", `int(path("C:\\a\\5").name)`, true},
		{"step let path in host requirements", "hostRequirements", `root.parts[2]`, true},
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
					t.Fatalf("%s at %s: no error, want one", tc.src, tc.pos)
				}
				if !tc.wantErr && len(errs) != 0 {
					var msgs []string
					for _, e := range errs {
						msgs = append(msgs, e.Pointer+": "+e.Message)
					}
					t.Fatalf("%s at %s: %s, want no error", tc.src, tc.pos, strings.Join(msgs, "; "))
				}
			})
		}
	}
}
