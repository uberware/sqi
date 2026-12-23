// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// This file holds the FEATURE_BUNDLE_1 extension (RFC 0004) checks that are
// not part of another check: what needs the extension declared, and the
// limits it raises. The SimpleAction expansion is in simpleaction.go, and the
// resolution of format-string timeouts and cancelations in actiontiming.go.

// nameLimits are the length and count limits FEATURE_BUNDLE_1 raises.
type nameLimits struct {
	// identifier caps an <Identifier>: a job parameter's name and an embedded
	// file's name (§7.1).
	identifier int
	// filename caps an embedded file's filename (§6.1.1).
	filename int
	// jobName caps the job's name once resolved (§1.1.1).
	jobName int
	// stepName and envName cap a step's and an environment's name (§3.1,
	// §4.1).
	stepName, envName int
	// jobParams caps parameterDefinitions (§1.1).
	jobParams int
}

var (
	baseNameLimits = nameLimits{
		identifier: maxIdentifierLen, filename: maxEmbeddedFilenameLen, jobName: maxJobNameLen,
		stepName: maxStepNameLen, envName: maxEnvNameLen, jobParams: maxJobParameterDefinitions,
	}
	featureBundle1NameLimits = nameLimits{
		identifier: 512, filename: 256, jobName: 512,
		stepName: 512, envName: 512, jobParams: 200,
	}
)

// nameLimitsFor returns the limits that apply to t.
func nameLimitsFor(t *JobTemplate) nameLimits {
	if t != nil && t.hasExtension(ExtensionFeatureBundle1) {
		return featureBundle1NameLimits
	}
	return baseNameLimits
}

// needsFeatureBundle1 is the error for a feature used without the extension.
func needsFeatureBundle1(what string) string {
	return what + " requires declaring the FEATURE_BUNDLE_1 extension in extensions"
}

// formatStringNeedsFB1 is the error for a format string in a timing field or
// an amount without the extension.
var formatStringNeedsFB1 = needsFeatureBundle1("a format string")

// endOfLineValues are §6.1's endOfLine values.
var endOfLineValues = []string{"AUTO", "LF", "CRLF"}

// validateFeatureBundle1 reports each FEATURE_BUNDLE_1 feature t uses without
// declaring the extension, the endOfLine values, the SimpleAction rules, and,
// for a template without EXPR, the references in its format-string timeouts
// and cancelations. Those are resolved when the Job is created (Template
// Schemas §7.4), so they may read only the job parameters: not Session.*,
// Task.* or Env.File.*, which exist only on the host. Under EXPR the
// expression checker covers the same positions (checkActionTimingExpressions).
func validateFeatureBundle1(t *JobTemplate, exprDeclared bool, params map[string]bool) ValidationErrors {
	declared := t.hasExtension(ExtensionFeatureBundle1)
	var errs ValidationErrors
	forEachAction(t, func(a *Action, ptr string, _ *StepTemplate) {
		for _, f := range actionTimingFields(a, ptr) {
			if !declared {
				errs = append(errs, ValidationError{Pointer: f.ptr, Message: formatStringNeedsFB1})
			}
			if !exprDeclared {
				errs = append(errs, validateFormatString(f.text, f.ptr, ScopeJob, refNames{params: params})...)
			}
		}
	})
	forEachEmbeddedFile(t, func(f *EmbeddedFile, ptr string) {
		if !f.endOfLineSet {
			return
		}
		if !declared {
			errs = append(errs, ValidationError{Pointer: ptr + "/endOfLine", Message: needsFeatureBundle1("endOfLine")})
			return
		}
		if !slices.Contains(endOfLineValues, f.EndOfLine) {
			errs = append(errs, ValidationError{
				Pointer: ptr + "/endOfLine",
				Message: fmt.Sprintf("must be AUTO, LF or CRLF (got %q)", f.EndOfLine),
			})
		}
	})
	if !declared {
		errs = append(errs, amountFormatStringErrs(t)...)
	}
	return append(errs, validateSimpleActions(t, declared)...)
}

// amountFormatStringErrs reports each amount min or max of t that is a format
// string, which needs FEATURE_BUNDLE_1 (§5.2).
func amountFormatStringErrs(t *JobTemplate) ValidationErrors {
	var errs ValidationErrors
	needs := func(v *string, ptr string) {
		if v != nil && isFormatString(*v) {
			errs = append(errs, ValidationError{Pointer: ptr, Message: formatStringNeedsFB1})
		}
	}
	for i, s := range t.Steps {
		if s.HostRequirements == nil {
			continue
		}
		for j, a := range s.HostRequirements.Amounts {
			ptr := fmt.Sprintf("/steps/%d/hostRequirements/amounts/%d", i, j)
			needs(a.Min, ptr+"/min")
			needs(a.Max, ptr+"/max")
		}
	}
	return errs
}

// validateSimpleActions checks §8's rules on each step's SimpleAction keys:
// the extension is declared, the step has one of them and no script. The
// SimpleAction's own fields are checked through the script it expands into,
// with each error pointed back at the field (simpleActionPointer).
func validateSimpleActions(t *JobTemplate, declared bool) ValidationErrors {
	var errs ValidationErrors
	for i, s := range t.Steps {
		if s.SimpleAction == nil {
			continue
		}
		ptr := fmt.Sprintf("/steps/%d/%s", i, s.SimpleAction.Interpreter)
		if !declared {
			errs = append(errs, ValidationError{Pointer: ptr, Message: needsFeatureBundle1("the " + s.SimpleAction.Interpreter + " action")})
		}
		if len(s.SimpleActionKeys) > 1 {
			errs = append(errs, ValidationError{
				Pointer: fmt.Sprintf("/steps/%d", i),
				Message: fmt.Sprintf("a step may declare only one of python, bash, cmd, powershell or node (got %s)",
					strings.Join(s.SimpleActionKeys, ", ")),
			})
		}
		if s.scriptSet {
			errs = append(errs, ValidationError{
				Pointer: ptr,
				Message: "cannot be combined with script; a step declares either script or one of python, bash, cmd, powershell or node",
			})
		}
		a := s.SimpleAction.Action
		errs = append(errs, requireNonEmptyIfSet(a.ArgsSet, len(a.Args), ptr+"/args", "argument")...)
	}
	return errs
}

// timingField is one format-string timeout, notify period or mode, and the
// type a whole-field EXPR expression in it is evaluated at.
type timingField struct {
	text, ptr string
	target    expr.Type
}

// hasTimingExpr reports whether a has a format-string timing field.
func (a *Action) hasTimingExpr() bool {
	c := a.Cancelation
	return a.TimeoutExpr != nil || (c != nil && (c.ModeExpr != nil || c.NotifyPeriodExpr != nil))
}

// actionTimingFields returns a's format-string timing fields.
func actionTimingFields(a *Action, ptr string) []timingField {
	var out []timingField
	if a.TimeoutExpr != nil {
		out = append(out, timingField{*a.TimeoutExpr, ptr + "/timeout", targetTimeout})
	}
	if c := a.Cancelation; c != nil {
		if c.ModeExpr != nil {
			out = append(out, timingField{*c.ModeExpr, ptr + "/cancelation/mode", targetMode})
		}
		if c.NotifyPeriodExpr != nil {
			out = append(out, timingField{*c.NotifyPeriodExpr, ptr + "/cancelation/notifyPeriodInSeconds", targetTimeout})
		}
	}
	return out
}

// forEachAction calls fn with every action of t and its pointer: each job
// environment's, then each step's environments' and its onRun action. step is
// nil for a job environment's action.
func forEachAction(t *JobTemplate, fn func(a *Action, ptr string, step *StepTemplate)) {
	forEachEnvAction(t.JobEnvironments, "/jobEnvironments", func(a *Action, ptr string) { fn(a, ptr, nil) })
	for i := range t.Steps {
		forEachStepAction(&t.Steps[i], i, fn)
	}
}

// forEachStepAction calls fn with each action of s, the step at index i: its
// environments' and its onRun action.
func forEachStepAction(s *StepTemplate, i int, fn func(a *Action, ptr string, step *StepTemplate)) {
	forEachEnvAction(s.StepEnvironments, fmt.Sprintf("/steps/%d/stepEnvironments", i), func(a *Action, ptr string) { fn(a, ptr, s) })
	if s.Script != nil {
		fn(&s.Script.Actions.OnRun, fmt.Sprintf("/steps/%d/script/actions/onRun", i), s)
	}
}

// forEachEnvAction calls fn with each environment's onEnter and onExit action
// and its pointer, base being the pointer of envs.
func forEachEnvAction(envs []Environment, base string, fn func(a *Action, ptr string)) {
	for i := range envs {
		sc := envs[i].Script
		if sc == nil {
			continue
		}
		ptr := fmt.Sprintf("%s/%d/script/actions", base, i)
		if sc.Actions.OnEnter != nil {
			fn(sc.Actions.OnEnter, ptr+"/onEnter")
		}
		if sc.Actions.OnExit != nil {
			fn(sc.Actions.OnExit, ptr+"/onExit")
		}
	}
}

// forEachEmbeddedFile calls fn with every embedded file of t and its pointer.
func forEachEmbeddedFile(t *JobTemplate, fn func(f *EmbeddedFile, ptr string)) {
	files := func(fs []EmbeddedFile, base string) {
		for i := range fs {
			fn(&fs[i], fmt.Sprintf("%s/embeddedFiles/%d", base, i))
		}
	}
	envFiles := func(envs []Environment, base string) {
		for i, e := range envs {
			if e.Script != nil {
				files(e.Script.EmbeddedFiles, fmt.Sprintf("%s/%d/script", base, i))
			}
		}
	}
	envFiles(t.JobEnvironments, "/jobEnvironments")
	for i, s := range t.Steps {
		envFiles(s.StepEnvironments, fmt.Sprintf("/steps/%d/stepEnvironments", i))
		if s.Script != nil {
			files(s.Script.EmbeddedFiles, fmt.Sprintf("/steps/%d/script", i))
		}
	}
}
