// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"time"

	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/openjd/fmtstring"
)

// ResolveActionTimings resolves, in place, the format-string timeouts,
// cancelation modes and notify periods (FEATURE_BUNDLE_1, Template Schemas §5
// and §5.3) of tmpl's job environments and of its step at stepIdx, with the
// job's bound parameters and its stored name, so each of those actions carries
// numbers a worker can apply. The other steps are left as parsed.
//
// Submit has already resolved and checked the same fields with the same
// values, so with lim the limits Submit enforced, an error here means the
// template or parameters changed after submission. lim's Deadline is not used.
// The scheduler calls this on the template it re-parses for each assignment,
// which is why the values are not stored.
func ResolveActionTimings(tmpl *JobTemplate, stepIdx int, params map[string]string, jobName string, lim ExprLimits) error {
	if stepIdx < 0 || stepIdx >= len(tmpl.Steps) {
		return fmt.Errorf("openjd: resolve action timing: step index %d out of range", stepIdx)
	}
	tmpl.jobName = &jobName
	lim.Deadline = time.Time{}
	errs, err := resolveActionTimings(tmpl, stepIdx, params, lim)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// allSteps is resolveActionTimings' stepIdx for every step.
const allSteps = -1

// resolveActionTimings resolves the format-string timing fields of tmpl's job
// environments and of its step at stepIdx (every step for allSteps) in place,
// and checks what they resolve to: a timeout and a notify period are positive
// integers, white space around them ignored (§7.5), the notify period at most
// 600, and a mode TERMINATE or NOTIFY_THEN_TERMINATE. Under EXPR a field
// written as one whole {{ }} expression that is null is treated as not given,
// and a null mode drops the cancelation (§5.3).
//
// A job environment's fields read the job parameters and Job.Name; a step's
// and its environments' also Step.Name and the step template's let-bound names
// (jobTimingSymbols, newStepScope). tmpl.jobName must be set. A template
// without FEATURE_BUNDLE_1 has no such fields: validation refuses them.
//
// The error is non-nil only when lim's deadline passed, which is the server
// giving up rather than the template's fault; the ValidationErrors are then
// incomplete.
func resolveActionTimings(tmpl *JobTemplate, stepIdx int, params map[string]string, lim ExprLimits) (ValidationErrors, error) {
	if !tmpl.hasExtension(ExtensionFeatureBundle1) {
		return nil, nil
	}
	r := timingResolver{
		tmpl: tmpl, params: params, lim: lim.orDefaults(), b: newTemplateBudget(lim),
		exprEnabled: tmpl.hasExtension("EXPR"),
		stepSyms:    map[*StepTemplate]expr.MapSymbols{},
	}
	if !r.exprEnabled {
		r.scope = paramScope(params)
	}
	resolve := func(a *Action, ptr string, step *StepTemplate) {
		if a.hasTimingExpr() {
			r.resolveAction(a, ptr, step)
		}
	}
	if stepIdx == allSteps {
		forEachAction(tmpl, resolve)
	} else {
		forEachEnvAction(tmpl.JobEnvironments, "/jobEnvironments", func(a *Action, ptr string) { resolve(a, ptr, nil) })
		forEachStepAction(&tmpl.Steps[stepIdx], stepIdx, resolve)
	}
	return tmpl.remapSimpleActionPointers(r.errs), r.b.deadline()
}

type timingResolver struct {
	tmpl        *JobTemplate
	params      map[string]string
	lim         ExprLimits
	b           *templateBudget
	exprEnabled bool
	scope       fmtstring.MapScope // the parameters' scope, without EXPR
	jobSyms     expr.MapSymbols
	stepSyms    map[*StepTemplate]expr.MapSymbols
	errs        ValidationErrors
}

// symbols returns the table step's (or, for nil, the job environments')
// timing fields resolve against, building it once.
func (r *timingResolver) symbols(step *StepTemplate) expr.MapSymbols {
	if !r.exprEnabled {
		return nil
	}
	if step == nil {
		if r.jobSyms == nil {
			r.jobSyms = jobTimingSymbols(r.tmpl, r.params)
		}
		return r.jobSyms
	}
	if syms, ok := r.stepSyms[step]; ok {
		return syms
	}
	// The step's let was checked at phase 2 with these values, so its errors
	// are not reported again.
	sc, _ := newStepScope(r.b, r.tmpl, step, r.params) //nolint:errcheck // reported by phase 2
	r.stepSyms[step] = sc.syms
	return sc.syms
}

func (r *timingResolver) resolveAction(a *Action, ptr string, step *StepTemplate) {
	syms := r.symbols(step)
	before := len(r.errs)
	if a.TimeoutExpr != nil {
		n, null := r.posInt(*a.TimeoutExpr, ptr+"/timeout", syms)
		a.TimeoutSeconds, a.TimeoutExpr, a.TimeoutSet = n, nil, !null
	}
	c := a.Cancelation
	if c == nil {
		return
	}
	if c.NotifyPeriodExpr != nil {
		n, null := r.posInt(*c.NotifyPeriodExpr, ptr+"/cancelation/notifyPeriodInSeconds", syms)
		c.NotifyPeriodSeconds, c.NotifyPeriodExpr, c.NotifyPeriodSet = n, nil, !null
	}
	if c.ModeExpr != nil {
		mptr := ptr + "/cancelation/mode"
		v, null, ok := r.resolve(*c.ModeExpr, mptr, targetMode, syms)
		switch {
		case !ok:
		case null:
			a.Cancelation = nil
			return
		case v == string(CancelModeTerminate) || v == string(CancelModeNotifyThenTerminate):
			c.Mode, c.ModeExpr = CancelationMode(v), nil
		default:
			r.errs = append(r.errs, ValidationError{
				Pointer: mptr,
				Message: fmt.Sprintf("must resolve to TERMINATE or NOTIFY_THEN_TERMINATE (got %q)", v),
			})
		}
	}
	if len(r.errs) == before {
		r.errs = append(r.errs, validateCancelation(c, ptr)...)
	}
}

// posInt resolves a timeout or notify period to a positive integer, reporting
// an error at ptr for anything else. null reports an EXPR null.
func (r *timingResolver) posInt(text, ptr string, syms expr.MapSymbols) (n int, null bool) {
	v, null, ok := r.resolve(text, ptr, targetTimeout, syms)
	if !ok || null {
		return 0, null
	}
	i, err := expr.ParseIntString(v)
	if err != nil || i < 1 || i > maxTimeoutSeconds {
		r.errs = append(r.errs, ValidationError{
			Pointer: ptr,
			Message: fmt.Sprintf("must resolve to a positive whole number of seconds (got %q)", v),
		})
		return 0, false
	}
	return int(i), false
}

// maxTimeoutSeconds bounds a timeout, and a notify period before its own limit
// is checked, so a huge number cannot overflow an int or a time.Duration on the
// worker. It is more than a century.
const maxTimeoutSeconds = 1 << 32

// resolve resolves one timing field's text, recording any error at ptr. ok is
// false when an error was recorded.
func (r *timingResolver) resolve(text, ptr string, target expr.Type, syms expr.MapSymbols) (value string, null, ok bool) {
	value, null, err := r.eval(text, target, syms)
	if err != nil {
		if !r.b.recordDeadline(err) {
			r.errs = append(r.errs, ValidationError{Pointer: ptr, Message: err.Error()})
		}
		return "", false, false
	}
	return value, null, true
}

// eval resolves text. Under EXPR a whole-field expression is evaluated at
// target and may be null; anything else resolves as a string-valued format
// string.
func (r *timingResolver) eval(text string, target expr.Type, syms expr.MapSymbols) (value string, null bool, err error) {
	if !r.exprEnabled {
		value, err = fmtstring.Resolve(text, r.scope)
		return value, false, err
	}
	if body, lone := fmtstring.LoneRef(text); lone {
		v, err := evalLoneRef(body, syms, target, r.lim.evalOptions()...)
		if err != nil || v.IsNull() {
			return "", err == nil, err
		}
		return v.String(), false, nil
	}
	value, err = resolveFormatStringExpr(text, syms, expr.TAny, r.lim.evalOptions()...)
	return value, false, err
}
