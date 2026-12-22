// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

// Tests for the FEATURE_BUNDLE_1 extension (RFC 0004; Template Schemas §1.1,
// §3.1, §3.3.1, §3.5, §4.1, §5, §5.3, §6.1, §7.1 and §8): raised limits,
// format strings in an action's timeout and cancelation and in an amount's
// bounds, an embedded file's endOfLine, and the python/bash/cmd/powershell/node
// SimpleAction sugar.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

const fb1 = "extensions: [FEATURE_BUNDLE_1]"

// fb1Template is a one-step template with the given extensions line,
// parameter definitions (YAML list items, indented two spaces) and step body
// (indented four spaces, below "- name: Step1").
func fb1Template(ext, params, step string) string {
	var b strings.Builder
	b.WriteString("specificationVersion: jobtemplate-2023-09\n")
	if ext != "" {
		b.WriteString(ext + "\n")
	}
	b.WriteString("name: FB1\n")
	if params != "" {
		b.WriteString("parameterDefinitions:\n" + params + "\n")
	}
	b.WriteString("steps:\n- name: Step1\n" + step + "\n")
	return b.String()
}

// errAt returns the first error at pointer ptr, and whether there is one.
func errAt(errs openjd.ValidationErrors, ptr string) (openjd.ValidationError, bool) {
	for _, e := range errs {
		if e.Pointer == ptr {
			return e, true
		}
	}
	return openjd.ValidationError{}, false
}

// hasErrAt reports whether errs holds an error at ptr.
func hasErrAt(errs openjd.ValidationErrors, ptr string) bool {
	_, ok := errAt(errs, ptr) //nolint:errcheck // only whether one exists
	return ok
}

func assertErrAt(t *testing.T, errs openjd.ValidationErrors, ptr, substr string) {
	t.Helper()
	e, ok := errAt(errs, ptr)
	if !ok {
		t.Fatalf("no error at %s; got %v", ptr, errs)
	}
	if !strings.Contains(e.Message, substr) {
		t.Fatalf("error at %s = %q, want it to contain %q", ptr, e.Message, substr)
	}
}

func assertNoErrors(t *testing.T, src string) *openjd.JobTemplate {
	t.Helper()
	tmpl := mustParse(t, src)
	if errs := openjd.Validate(tmpl); len(errs) != 0 {
		t.Fatalf("Validate() = %v, want no errors", errs)
	}
	return tmpl
}

func TestRegistry_FeatureBundle1(t *testing.T) {
	ext, ok := openjd.LookupExtension(openjd.ExtensionFeatureBundle1)
	if !ok {
		t.Fatal("FEATURE_BUNDLE_1 is not registered")
	}
	if ext.Origin != openjd.OriginOfficial || ext.Status != openjd.StatusSupported {
		t.Errorf("entry = %+v, want official and supported", ext)
	}
	if ext.DocPath != "docs/openjd-extensions/feature-bundle-1.md" {
		t.Errorf("DocPath = %q", ext.DocPath)
	}
	// Worker-enforced: an embedded file's endOfLine AUTO is the host's own
	// line ending, which only a worker that knows the extension writes.
	if ext.StepBlock || !ext.WorkerEnforced {
		t.Errorf("entry = %+v: FEATURE_BUNDLE_1 is a worker-enforced, non-step-block extension", ext)
	}
}

// ── SimpleAction (§8) ───────────────────────────────────────────────────────

// TestSimpleAction_Desugars pins §8's expansion for each interpreter key: an
// embedded TEXT file holding the script, run by the interpreter with the
// key's argument prefix, the file, then the template's own args.
func TestSimpleAction_Desugars(t *testing.T) {
	tests := []struct {
		key, command, ext string
		prefix            []string
	}{
		{"bash", "bash", ".sh", nil},
		{"python", "python", ".py", nil},
		{"node", "node", ".js", nil},
		{"cmd", "cmd", ".bat", []string{"/C"}},
		{"powershell", "powershell", ".ps1", []string{"-File"}},
	}
	for _, tc := range tests {
		t.Run(tc.key, func(t *testing.T) {
			tmpl := assertNoErrors(t, fb1Src(fb1Template(fb1, "", fmt.Sprintf(`  %s:
    args: ["--flag", "{{Param.X}}"]
    timeout: 30
    cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: 5}
    script: |
      hello`, tc.key))).replaceParams("- {name: X, type: STRING, default: x}"))
			s := tmpl.Steps[0]
			if s.SimpleAction == nil || s.SimpleAction.Interpreter != tc.key {
				t.Fatalf("SimpleAction = %+v, want interpreter %q", s.SimpleAction, tc.key)
			}
			if s.Script == nil || len(s.Script.EmbeddedFiles) != 1 {
				t.Fatalf("desugared script = %+v, want one embedded file", s.Script)
			}
			f := s.Script.EmbeddedFiles[0]
			if f.Name != openjd.SimpleActionFileName || f.Type != openjd.EmbeddedFileTypeText || f.Data != "hello\n" || !f.Runnable {
				t.Errorf("embedded file = %+v", f)
			}
			if f.Filename != "Step1"+tc.ext {
				t.Errorf("filename = %q, want %q", f.Filename, "Step1"+tc.ext)
			}
			if f.EndOfLine != "AUTO" {
				t.Errorf("endOfLine = %q, want AUTO", f.EndOfLine)
			}
			a := s.Script.Actions.OnRun
			want := append(append(slices.Clone(tc.prefix), "{{Task.File."+openjd.SimpleActionFileName+"}}"), "--flag", "{{Param.X}}")
			if a.Command != tc.command || !slices.Equal(a.Args, want) {
				t.Errorf("onRun = %q %q, want %q %q", a.Command, a.Args, tc.command, want)
			}
			if !a.TimeoutSet || a.TimeoutSeconds != 30 {
				t.Errorf("timeout = %d (set %v), want 30", a.TimeoutSeconds, a.TimeoutSet)
			}
			if a.Cancelation == nil || a.Cancelation.Mode != openjd.CancelModeNotifyThenTerminate || a.Cancelation.NotifyPeriodSeconds != 5 {
				t.Errorf("cancelation = %+v", a.Cancelation)
			}
		})
	}
}

// fb1Src is a template from fb1Template; replaceParams adds parameter
// definitions to it.
type fb1Src string

func (s fb1Src) replaceParams(params string) string {
	return strings.Replace(string(s), "name: FB1\n", "name: FB1\nparameterDefinitions:\n"+params+"\n", 1)
}

// TestSimpleAction_FilenameFromStepName pins the generated file's name: the
// step name with every character outside [A-Za-z0-9_-] replaced by "_", cut
// so the filename with its extension stays within the base 64-character
// filename limit.
func TestSimpleAction_FilenameFromStepName(t *testing.T) {
	long := strings.Repeat("a", 300)
	tests := []struct{ step, want string }{
		{"Render Beauty/Pass", "Render_Beauty_Pass.sh"},
		{"Ünïcode-ok_1", "_n_code-ok_1.sh"},
		{long, strings.Repeat("a", 61) + ".sh"},
	}
	for _, tc := range tests {
		src := fmt.Sprintf("specificationVersion: jobtemplate-2023-09\n%s\nname: J\nsteps:\n- name: %q\n  bash:\n    script: echo hi\n", fb1, tc.step)
		tmpl := assertNoErrors(t, src)
		if got := tmpl.Steps[0].Script.EmbeddedFiles[0].Filename; got != tc.want {
			t.Errorf("step %.20q: filename = %q, want %q", tc.step, got, tc.want)
		}
	}
}

// TestSimpleAction_Let pins that a SimpleAction's let: (EXPR) becomes the
// desugared script's let, visible in its script and args.
func TestSimpleAction_Let(t *testing.T) {
	tmpl := assertNoErrors(t, fb1Template("extensions: [EXPR, FEATURE_BUNDLE_1]", "", `  bash:
    let: ["msg = 'hi'"]
    args: ["{{ msg }}"]
    script: echo "{{ msg }}"`))
	if got := tmpl.Steps[0].Script.Let; !slices.Equal(got, []string{"msg = 'hi'"}) {
		t.Errorf("desugared let = %q", got)
	}
}

func TestSimpleAction_Errors(t *testing.T) {
	tests := []struct {
		name, ext, params, step, ptr, want string
	}{
		{"without the extension", "", "", "  python:\n    script: print()", "/steps/0/python", "requires declaring the FEATURE_BUNDLE_1 extension"},
		{"with script", fb1, "", "  python:\n    script: print()\n  script:\n    actions:\n      onRun: {command: echo}", "/steps/0/python", "cannot be combined with script"},
		{"two keys", fb1, "", "  python:\n    script: print()\n  bash:\n    script: echo", "/steps/0", "only one of python, bash, cmd, powershell or node"},
		{"missing script", fb1, "", "  python:\n    args: [--version]", "/steps/0/python/script", "required"},
		{"empty script", fb1, "", "  python:\n    script: ''", "/steps/0/python/script", "required"},
		{"actions inside", fb1, "", "  python:\n    script: print()\n    actions: {onRun: {command: echo}}", "/steps/0/python/actions", "unknown field"},
		{"embeddedFiles inside", fb1, "", "  python:\n    script: print()\n    embeddedFiles: [{name: e, type: TEXT, data: x}]", "/steps/0/python/embeddedFiles", "unknown field"},
		{"empty args", fb1, "", "  bash:\n    args: []\n    script: echo", "/steps/0/bash/args", "at least one"},
		{"undeclared arg reference", fb1, "", "  bash:\n    args: ['{{Param.Missing}}']\n    script: echo", "/steps/0/bash/args/0", "Param.Missing"},
		{"undeclared script reference", fb1, "", "  bash:\n    script: echo {{Param.Missing}}", "/steps/0/bash/script", "Param.Missing"},
		{"zero timeout", fb1, "", "  bash:\n    timeout: 0\n    script: echo", "/steps/0/bash/timeout", "positive"},
		{"bad cancelation mode", fb1, "", "  bash:\n    cancelation: {mode: NOPE}\n    script: echo", "/steps/0/bash/cancelation/mode", "TERMINATE"},
		{"let without EXPR", fb1, "", "  bash:\n    let: ['x = 1']\n    script: echo", "/steps/0/bash/let", "EXPR"},
		{"let reads Task.File", "extensions: [EXPR, FEATURE_BUNDLE_1]", "", "  bash:\n    let: ['x = Task.File." + openjd.SimpleActionFileName + "']\n    script: echo", "/steps/0/bash/let/0", "Task.File"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := fb1Template(tc.ext, tc.params, tc.step)
			tmpl, err := openjd.Parse([]byte(src), openjd.FormatYAML)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			errs := openjd.Validate(tmpl)
			assertErrAt(t, errs, tc.ptr, tc.want)
			for _, e := range errs {
				if strings.Contains(e.Pointer, "/script/actions") || strings.Contains(e.Pointer, "/script/embeddedFiles") {
					t.Errorf("error points into the generated script: %v", e)
				}
			}
		})
	}
}

// ── Format-string timeout and cancelation (§5, §5.3) ─────────────────────────

func actionStep(action string) string {
	return "  script:\n    actions:\n      onRun:\n        command: echo\n" + action
}

const timeoutParams = "- {name: T, type: INT, default: 60}\n- {name: S, type: STRING, default: ' 60 '}\n- {name: P, type: PATH, default: /tmp}"

func TestActionTiming_FormatStringsNeedTheExtension(t *testing.T) {
	tests := []struct{ name, action, ptr string }{
		{"timeout", "        timeout: '{{Param.T}}'", "/steps/0/script/actions/onRun/timeout"},
		{"notify period", "        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: '{{Param.T}}'}", "/steps/0/script/actions/onRun/cancelation/notifyPeriodInSeconds"},
		{"mode", "        cancelation: {mode: '{{Param.S}}'}", "/steps/0/script/actions/onRun/cancelation/mode"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := openjd.Validate(mustParse(t, fb1Template("", timeoutParams, actionStep(tc.action))))
			assertErrAt(t, errs, tc.ptr, "format string requires declaring the FEATURE_BUNDLE_1 extension")
			// With the extension the same template is valid.
			assertNoErrors(t, fb1Template(fb1, timeoutParams, actionStep(tc.action)))
		})
	}
}

// TestActionTiming_LiteralStringsNeedNoExtension pins that a quoted literal
// number is still a number without the extension, as the reference
// implementation reads it.
func TestActionTiming_LiteralStringsNeedNoExtension(t *testing.T) {
	tmpl := assertNoErrors(t, fb1Template("", "", actionStep("        timeout: '30'\n        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: ' 9 '}")))
	a := tmpl.Steps[0].Script.Actions.OnRun
	if a.TimeoutSeconds != 30 || a.Cancelation.NotifyPeriodSeconds != 9 {
		t.Errorf("timeout %d notify %d, want 30 and 9", a.TimeoutSeconds, a.Cancelation.NotifyPeriodSeconds)
	}
}

// TestActionTiming_JobCreationScope pins that timeout and cancelation are
// resolved when the Job is created (§7.4), so only job-creation values are in
// scope: a host value, a task value or an undeclared parameter is rejected.
func TestActionTiming_JobCreationScope(t *testing.T) {
	tests := []struct{ name, ext, step, ptr string }{
		{"Session value", fb1, actionStep("        timeout: '{{Session.WorkingDirectory}}'"), "/steps/0/script/actions/onRun/timeout"},
		{"Task.File", fb1, "  script:\n    embeddedFiles: [{name: f, type: TEXT, data: x}]\n    actions:\n      onRun:\n        command: echo\n        timeout: '{{Task.File.f}}'", "/steps/0/script/actions/onRun/timeout"},
		{"undeclared parameter", fb1, actionStep("        timeout: '{{Param.Missing}}'"), "/steps/0/script/actions/onRun/timeout"},
		{"EXPR host function", "extensions: [EXPR, FEATURE_BUNDLE_1]", actionStep("        timeout: '{{ len(apply_path_mapping(Param.P)) }}'"), "/steps/0/script/actions/onRun/timeout"},
		{"EXPR Session value", "extensions: [EXPR, FEATURE_BUNDLE_1]", actionStep("        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: '{{ len(Session.WorkingDirectory) }}'}"), "/steps/0/script/actions/onRun/cancelation/notifyPeriodInSeconds"},
		{"EXPR wrong type", "extensions: [EXPR, FEATURE_BUNDLE_1]", actionStep("        timeout: '{{ [1] }}'"), "/steps/0/script/actions/onRun/timeout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := openjd.Validate(mustParse(t, fb1Template(tc.ext, timeoutParams, tc.step)))
			if !hasErrAt(errs, tc.ptr) {
				t.Fatalf("no error at %s; got %v", tc.ptr, errs)
			}
		})
	}
}

func TestActionTiming_EnvironmentTimeoutScope(t *testing.T) {
	src := `specificationVersion: jobtemplate-2023-09
` + fb1 + `
name: J
parameterDefinitions: [{name: T, type: INT, default: 60}]
jobEnvironments:
- name: Env
  script:
    embeddedFiles: [{name: setup, type: TEXT, data: x}]
    actions:
      onEnter: {command: echo, timeout: '{{Param.T}}'}
      onExit: {command: echo, timeout: '{{Env.File.setup}}'}
steps:
- name: S
  script: {actions: {onRun: {command: echo}}}
`
	errs := openjd.Validate(mustParse(t, src))
	if hasErrAt(errs, "/jobEnvironments/0/script/actions/onEnter/timeout") {
		t.Errorf("a job parameter in onEnter's timeout was rejected: %v", errs)
	}
	if !hasErrAt(errs, "/jobEnvironments/0/script/actions/onExit/timeout") {
		t.Errorf("Env.File in onExit's timeout was accepted: %v", errs)
	}
}

// ── Job creation ────────────────────────────────────────────────────────────

func submitFB1(t *testing.T, src string, params map[string]string) (*openjd.SubmitResult, error) {
	t.Helper()
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitterWithOptions(st, openjd.SubmitterOptions{EnforceLimits: true})
	return sub.Submit(t.Context(), src, store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID: farmID, QueueID: queueID, Parameters: params,
	})
}

func assertSubmitRefused(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Submit() succeeded, want an error containing %q", want)
	}
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Fatalf("Submit() error %v is not a SubmitValidationError", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("Submit() error = %v, want it to contain %q", err, want)
	}
}

// TestSubmit_ActionTimingIsCheckedWhenResolved pins §5 and §5.3: the resolved
// timeout and notify period must be positive integers (white space around
// them ignored, §7.5), the notify period at most 600, and a resolved mode one
// of the two forms.
func TestSubmit_ActionTimingIsCheckedWhenResolved(t *testing.T) {
	const params = "- {name: V, type: STRING}"
	tests := []struct {
		name, ext, action, value, want string
	}{
		{"timeout ok", fb1, "        timeout: '{{Param.V}}'", " 60 ", ""},
		{"timeout zero", fb1, "        timeout: '{{Param.V}}'", "0", "/steps/0/script/actions/onRun/timeout"},
		{"timeout text", fb1, "        timeout: '{{Param.V}}'", "soon", "/steps/0/script/actions/onRun/timeout"},
		{"timeout fraction", fb1, "        timeout: '{{Param.V}}'", "1.5", "/steps/0/script/actions/onRun/timeout"},
		{"notify ok", fb1, "        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: '{{Param.V}}'}", "600", ""},
		{"notify over cap", fb1, "        cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: '{{Param.V}}'}", "601", "at most 600"},
		{"mode ok", fb1, "        cancelation: {mode: '{{Param.V}}'}", "TERMINATE", ""},
		{"mode bad", fb1, "        cancelation: {mode: '{{Param.V}}'}", "STOP", "/steps/0/script/actions/onRun/cancelation/mode"},
		{"mode terminate with period", fb1, "        cancelation: {mode: '{{Param.V}}', notifyPeriodInSeconds: 5}", "TERMINATE", "not allowed with mode TERMINATE"},
		{"EXPR timeout ok", "extensions: [EXPR, FEATURE_BUNDLE_1]", "        timeout: '{{ int(Param.V) * 2 }}'", "30", ""},
		{"EXPR timeout negative", "extensions: [EXPR, FEATURE_BUNDLE_1]", "        timeout: '{{ int(Param.V) - 31 }}'", "30", "/steps/0/script/actions/onRun/timeout"},
		{"EXPR null timeout", "extensions: [EXPR, FEATURE_BUNDLE_1]", "        timeout: \"{{ None if Param.V == 'x' else 5 }}\"", "x", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := submitFB1(t, fb1Template(tc.ext, params, actionStep(tc.action)), map[string]string{"V": tc.value})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Submit() error = %v", err)
				}
				return
			}
			assertSubmitRefused(t, err, tc.want)
		})
	}
}

// TestResolveActionTimings pins the exported resolver the scheduler applies to
// the template it re-parses for each assignment: every format-string timeout,
// notify period and mode becomes its value, and an EXPR null drops the field.
func TestResolveActionTimings(t *testing.T) {
	src := `specificationVersion: jobtemplate-2023-09
extensions: [EXPR, FEATURE_BUNDLE_1]
name: J
parameterDefinitions:
- {name: T, type: INT, default: 60}
- {name: M, type: STRING, default: NOTIFY_THEN_TERMINATE}
jobEnvironments:
- name: Env
  script:
    actions:
      onEnter: {command: echo, timeout: '{{ Param.T + 1 }}'}
steps:
- name: S
  stepEnvironments:
  - name: SEnv
    script:
      actions:
        onExit: {command: echo, timeout: "{{ None if Step.Name == 'S' else 3 }}"}
  script:
    actions:
      onRun:
        command: echo
        timeout: '{{Param.T}}'
        cancelation: {mode: '{{Param.M}}', notifyPeriodInSeconds: '{{ Param.T // 2 }}'}
`
	tmpl := mustParse(t, src)
	if err := openjd.ResolveActionTimings(tmpl, 0, map[string]string{"T": "60", "M": "NOTIFY_THEN_TERMINATE"}, "J", openjd.ExprLimits{}); err != nil {
		t.Fatalf("ResolveActionTimings: %v", err)
	}
	if a := tmpl.JobEnvironments[0].Script.Actions.OnEnter; a.TimeoutSeconds != 61 || a.TimeoutExpr != nil {
		t.Errorf("onEnter timeout = %d (expr %v), want 61", a.TimeoutSeconds, a.TimeoutExpr)
	}
	if a := tmpl.Steps[0].StepEnvironments[0].Script.Actions.OnExit; a.TimeoutSet || a.TimeoutSeconds != 0 {
		t.Errorf("onExit timeout = %d (set %v), want a null that drops the field", a.TimeoutSeconds, a.TimeoutSet)
	}
	a := tmpl.Steps[0].Script.Actions.OnRun
	if a.TimeoutSeconds != 60 {
		t.Errorf("onRun timeout = %d, want 60", a.TimeoutSeconds)
	}
	if c := a.Cancelation; c == nil || c.Mode != openjd.CancelModeNotifyThenTerminate || c.NotifyPeriodSeconds != 30 {
		t.Errorf("onRun cancelation = %+v, want NOTIFY_THEN_TERMINATE 30", c)
	}
}

// TestResolveActionTimings_OnlyTheAssignedStep pins that the scheduler's call
// resolves the job environments and the step it assigns, and leaves every
// other step as parsed.
func TestResolveActionTimings_OnlyTheAssignedStep(t *testing.T) {
	src := `specificationVersion: jobtemplate-2023-09
extensions: [FEATURE_BUNDLE_1]
name: J
parameterDefinitions:
- {name: T, type: INT, default: 60}
jobEnvironments:
- name: Env
  script:
    actions:
      onEnter: {command: echo, timeout: '{{Param.T}}'}
steps:
- name: A
  script:
    actions:
      onRun: {command: echo, timeout: '{{Param.T}}'}
- name: B
  script:
    actions:
      onRun: {command: echo, timeout: '{{Param.T}}'}
`
	tmpl := mustParse(t, src)
	if err := openjd.ResolveActionTimings(tmpl, 1, map[string]string{"T": "60"}, "J", openjd.ExprLimits{}); err != nil {
		t.Fatalf("ResolveActionTimings: %v", err)
	}
	if a := tmpl.JobEnvironments[0].Script.Actions.OnEnter; a.TimeoutSeconds != 60 {
		t.Errorf("job environment timeout = %d, want 60", a.TimeoutSeconds)
	}
	if a := tmpl.Steps[1].Script.Actions.OnRun; a.TimeoutSeconds != 60 || a.TimeoutExpr != nil {
		t.Errorf("step B timeout = %d (expr %v), want 60", a.TimeoutSeconds, a.TimeoutExpr)
	}
	if a := tmpl.Steps[0].Script.Actions.OnRun; a.TimeoutExpr == nil || a.TimeoutSeconds != 0 {
		t.Errorf("step A timeout = %d (expr %v), want it left unresolved", a.TimeoutSeconds, a.TimeoutExpr)
	}
	if err := openjd.ResolveActionTimings(tmpl, 2, nil, "J", openjd.ExprLimits{}); err == nil {
		t.Error("ResolveActionTimings(step 2 of 2) = nil, want an out-of-range error")
	}
}

// ── Amount bounds (§3.3.1) ───────────────────────────────────────────────────

func TestAmountBounds_FormatStringsNeedTheExtension(t *testing.T) {
	for _, key := range []string{"min", "max"} {
		step := fmt.Sprintf("  hostRequirements:\n    amounts: [{name: amount.custom.x, %s: '{{Param.T}}'}]\n%s", key, actionStep(""))
		errs := openjd.Validate(mustParse(t, fb1Template("", timeoutParams, step)))
		assertErrAt(t, errs, "/steps/0/hostRequirements/amounts/0/"+key, "format string requires declaring the FEATURE_BUNDLE_1 extension")
		assertNoErrors(t, fb1Template(fb1, timeoutParams, step))
	}
}

// TestSubmit_AmountBoundWhiteSpace pins §7.5: white space around a resolved
// amount bound is ignored, and what is stored is the number.
func TestSubmit_AmountBoundWhiteSpace(t *testing.T) {
	step := "  hostRequirements:\n    amounts: [{name: amount.custom.x, min: '{{Param.Min}}', max: '{{Param.Max}}'}]\n" + actionStep("")
	res, err := submitFB1(t, fb1Template(fb1, "- {name: Min, type: STRING}\n- {name: Max, type: STRING}", step),
		map[string]string{"Min": " 1 ", "Max": "\t2.5 "})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	a := res.Steps[0].HostRequirements.Amounts[0]
	if a.Min == nil || *a.Min != "1" || a.Max == nil || *a.Max != "2.5" {
		t.Errorf("stored amount = %v %v, want 1 and 2.5", a.Min, a.Max)
	}
}

// ── endOfLine (§6.1) ─────────────────────────────────────────────────────────

func TestEndOfLine_NeedsTheExtension(t *testing.T) {
	step := "  script:\n    embeddedFiles: [{name: f, type: TEXT, data: x, endOfLine: LF}]\n    actions: {onRun: {command: echo}}"
	errs := openjd.Validate(mustParse(t, fb1Template("", "", step)))
	assertErrAt(t, errs, "/steps/0/script/embeddedFiles/0/endOfLine", "requires declaring the FEATURE_BUNDLE_1 extension")
	assertNoErrors(t, fb1Template(fb1, "", step))
}

// TestEndOfLine_DefaultsToAUTO pins §6.1's default under the extension: a file
// that gives no endOfLine is written with the host's line endings, so the
// worker is told AUTO. Without the extension the base rule stands (data is
// written exactly as it appears), which the worker reads from an empty value.
func TestEndOfLine_DefaultsToAUTO(t *testing.T) {
	step := "  script:\n    embeddedFiles: [{name: f, type: TEXT, data: x}]\n    actions: {onRun: {command: echo}}"
	for _, tc := range []struct{ ext, want string }{{fb1, "AUTO"}, {"", ""}} {
		tmpl := assertNoErrors(t, fb1Template(tc.ext, "", step))
		if got := tmpl.Steps[0].Script.EmbeddedFiles[0].EndOfLine; got != tc.want {
			t.Errorf("ext %q: endOfLine = %q, want %q", tc.ext, got, tc.want)
		}
	}
}

// TestEndOfLine_AUTOWithoutTheExtension pins that a template giving
// endOfLine: AUTO without the extension parses to an empty endOfLine, so its
// data is written exactly as it appears, and that validation reports only the
// missing declaration.
func TestEndOfLine_AUTOWithoutTheExtension(t *testing.T) {
	step := "  script:\n    embeddedFiles: [{name: f, type: TEXT, data: x, endOfLine: AUTO}]\n    actions: {onRun: {command: echo}}"
	tmpl := mustParse(t, fb1Template("", "", step))
	if got := tmpl.Steps[0].Script.EmbeddedFiles[0].EndOfLine; got != "" {
		t.Errorf("endOfLine = %q, want empty (written as given)", got)
	}
	errs := openjd.Validate(tmpl)
	if len(errs) != 1 {
		t.Fatalf("Validate = %v, want only the missing declaration", errs)
	}
	assertErrAt(t, errs, "/steps/0/script/embeddedFiles/0/endOfLine", "requires declaring the FEATURE_BUNDLE_1 extension")
}

func TestEndOfLine_Values(t *testing.T) {
	for _, v := range []string{"AUTO", "LF", "CRLF"} {
		assertNoErrors(t, fb1Template(fb1, "", "  script:\n    embeddedFiles: [{name: f, type: TEXT, data: x, endOfLine: "+v+"}]\n    actions: {onRun: {command: echo}}"))
	}
	errs := openjd.Validate(mustParse(t, fb1Template(fb1, "", "  script:\n    embeddedFiles: [{name: f, type: TEXT, data: x, endOfLine: CR}]\n    actions: {onRun: {command: echo}}")))
	assertErrAt(t, errs, "/steps/0/script/embeddedFiles/0/endOfLine", "AUTO, LF or CRLF")
}

// ── Raised limits ───────────────────────────────────────────────────────────

func TestLimits_RaisedByTheExtension(t *testing.T) {
	params := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "- {name: P%d, type: INT, default: 1}\n", i)
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	ident := func(n int) string { return "a" + strings.Repeat("b", n-1) }
	tests := []struct {
		name     string
		build    func(n int) string
		base, fb int
		ptr      string
	}{
		{"parameter count", func(n int) string { return fb1Template("%s", params(n), actionStep("")) }, 50, 200, "/parameterDefinitions"},
		{"job name", func(n int) string {
			return fmt.Sprintf("specificationVersion: jobtemplate-2023-09\n%%s\nname: %s\nsteps:\n- name: S\n%s\n", strings.Repeat("J", n), actionStep(""))
		}, 128, 512, "/name"},
		{"step name", func(n int) string {
			return fmt.Sprintf("specificationVersion: jobtemplate-2023-09\n%%s\nname: J\nsteps:\n- name: %s\n%s\n", strings.Repeat("s", n), actionStep(""))
		}, 64, 512, "/steps/0/name"},
		{"environment name", func(n int) string {
			return fmt.Sprintf("specificationVersion: jobtemplate-2023-09\n%%s\nname: J\njobEnvironments: [{name: %s, variables: {A: b}}]\nsteps:\n- name: S\n%s\n", strings.Repeat("e", n), actionStep(""))
		}, 64, 512, "/jobEnvironments/0/name"},
		{"parameter name", func(n int) string {
			return fb1Template("%s", "- {name: "+ident(n)+", type: INT, default: 1}", actionStep(""))
		}, 64, 512, "/parameterDefinitions/0/name"},
		{"embedded file name", func(n int) string {
			return fb1Template("%s", "", "  script:\n    embeddedFiles: [{name: "+ident(n)+", type: TEXT, data: x}]\n    actions: {onRun: {command: echo}}")
		}, 64, 512, "/steps/0/script/embeddedFiles/0/name"},
		{"embedded filename", func(n int) string {
			return fb1Template("%s", "", "  script:\n    embeddedFiles: [{name: f, filename: "+strings.Repeat("f", n)+", type: TEXT, data: x}]\n    actions: {onRun: {command: echo}}")
		}, 64, 256, "/steps/0/script/embeddedFiles/0/filename"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check := func(ext string, n int, wantErr bool) {
				t.Helper()
				src := strings.Replace(tc.build(n), "%s", ext, 1)
				errs := openjd.Validate(mustParse(t, src))
				if got := hasErrAt(errs, tc.ptr); got != wantErr {
					t.Errorf("ext %q, size %d: error at %s = %v, want %v (%v)", ext, n, tc.ptr, got, wantErr, errs)
				}
			}
			check("", tc.base, false)
			check("", tc.base+1, true)
			check(fb1, tc.fb, false)
			check(fb1, tc.fb+1, true)
		})
	}
}

// TestSubmit_ResolvedJobNameLimit pins §1.1.1: the 512-character limit applies
// to the name once its format string is resolved.
func TestSubmit_ResolvedJobNameLimit(t *testing.T) {
	src := "specificationVersion: jobtemplate-2023-09\n" + fb1 + "\nname: '{{Param.N}}'\nparameterDefinitions: [{name: N, type: STRING}]\nsteps:\n- name: S\n" + actionStep("")
	if _, err := submitFB1(t, src, map[string]string{"N": strings.Repeat("A", 512)}); err != nil {
		t.Fatalf("512 characters: %v", err)
	}
	_, err := submitFB1(t, src, map[string]string{"N": strings.Repeat("A", 513)})
	assertSubmitRefused(t, err, "at most 512 characters")
}
