// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/uberware/sqi/internal/openjd/fmtstring"
)

// resolveHostRequirements resolves every format string in a step's host
// requirements (amount and attribute names, Template Schemas §3.3, amount
// bounds and attribute values) against the step's stepScope, and then applies
// the host-requirement constraints to the resolved values: a name's prefix,
// reserved scope and length, no two names alike, an amount bound that is a
// number.
//
// The scheduler compares what this returns with worker capabilities, so an
// unresolved "{{Param.Min}}" bound reaching it could never parse and the step
// could never be scheduled. hr is returned unchanged when it holds no format
// string, having already been validated as written. enforceLimits gates the
// size caps (name length, value counts) as validation does.
func resolveHostRequirements(
	b *templateBudget, sc stepScope, hr *HostRequirements, stepIdx int, enforceLimits bool,
) (*HostRequirements, ValidationErrors) {
	if !hostRequirementsHaveFormatStrings(hr) {
		return hr, nil
	}
	base := fmt.Sprintf("/steps/%d/hostRequirements", stepIdx)
	r := hostReqResolver{b: b, sc: sc}
	out := &HostRequirements{
		Amounts:    make([]AmountRequirement, len(hr.Amounts)),
		Attributes: make([]AttributeRequirement, len(hr.Attributes)),
	}
	for i, a := range hr.Amounts {
		ptr := fmt.Sprintf("%s/amounts/%d", base, i)
		a.Name = r.resolve(a.Name, ptr+"/name")
		a.Min = r.resolvePtr(a.Min, ptr+"/min")
		a.Max = r.resolvePtr(a.Max, ptr+"/max")
		out.Amounts[i] = a
	}
	for i, a := range hr.Attributes {
		ptr := fmt.Sprintf("%s/attributes/%d", base, i)
		a.Name = r.resolve(a.Name, ptr+"/name")
		a.AnyOf = r.resolveValues(a.Name, "anyOf", a.AnyOf, ptr)
		a.AllOf = r.resolveValues(a.Name, "allOf", a.AllOf, ptr)
		out.Attributes[i] = a
	}
	r.errs = append(r.errs, b.errs()...)
	if len(r.errs) > 0 || b.deadline() != nil {
		return nil, r.errs
	}

	errs := validateHostRequirements(*out, base, true, nil)
	if enforceLimits {
		errs = append(errs, validateHostRequirementLimits(*out, base)...)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return out, nil
}

// hostReqResolver resolves the format strings of one step's host requirements,
// collecting an error per position that fails.
type hostReqResolver struct {
	b    *templateBudget
	sc   stepScope
	errs ValidationErrors
}

// resolve resolves one host-requirement string as a string-valued format
// string, the way a range-list entry of a STRING task parameter is resolved.
func (r *hostReqResolver) resolve(s, ptr string) string {
	return r.resolveEntry(s, ptr, r.text)[0]
}

// resolvePtr resolves an amount bound. One that resolves to null was not given,
// so the result is nil.
func (r *hostReqResolver) resolvePtr(s *string, ptr string) *string {
	if s == nil {
		return nil
	}
	vals := r.resolveEntry(*s, ptr, r.optional)
	if len(vals) == 0 {
		return nil
	}
	return &vals[0]
}

// resolveValues resolves the anyOf or allOf (field) of the attribute named
// attr, whose pointer is attrPtr. Each entry resolves the way a range-list
// element of a STRING task parameter does: under EXPR an entry that is exactly
// "{{<expr>}}" is a list item (Expression Language §1.3.2), contributing
// nothing when it resolves to null and each member when it resolves to a list,
// so the result may be shorter or longer than vs. A field written with values
// that resolves to none is refused: it needs at least one value after
// resolution as it does when written (Template Schemas §3.3.2, §3.3 item 3).
func (r *hostReqResolver) resolveValues(attr, field string, vs []string, attrPtr string) []string {
	if len(vs) == 0 {
		return vs
	}
	ptr := attrPtr + "/" + field
	out := make([]string, 0, len(vs))
	for k, v := range vs {
		out = append(out, r.resolveEntry(v, fmt.Sprintf("%s/%d", ptr, k), r.listItem)...)
	}
	// An entry that fails keeps its written text, so out is empty only when
	// every entry resolved, to nothing.
	if len(out) == 0 {
		r.errs = append(r.errs, ValidationError{
			Pointer: ptr,
			Message: fmt.Sprintf("%s of %q has no values once resolved", field, attr),
		})
	}
	return out
}

// resolveEntry resolves one host-requirement entry to its values, charging
// one position under EXPR. eval ([hostReqResolver.text], optional or listItem)
// evaluates it. On an error it records the error and returns the entry
// as written.
func (r *hostReqResolver) resolveEntry(s, ptr string, eval func(string) ([]string, error)) []string {
	if !strings.Contains(s, "{{") || (r.sc.exprEnabled && !r.b.chargePositions(1, ptr)) {
		return []string{s}
	}
	vals, err := eval(s)
	if err != nil {
		if !r.b.recordDeadline(err) {
			r.errs = append(r.errs, ValidationError{Pointer: ptr, Message: err.Error()})
		}
		return []string{s}
	}
	// Substitution does not re-read its own output, so text that still looks
	// like a format string came from a parameter value. It is not a reference
	// to resolve later, and no capability name or value may contain it; the
	// name checks in resolveHostRequirements would otherwise take it for one
	// and skip it.
	for _, v := range vals {
		if strings.Contains(v, "{{") {
			r.errs = append(r.errs, ValidationError{
				Pointer: ptr,
				Message: fmt.Sprintf("resolved to %q, which still holds a format string", v),
			})
			return []string{s}
		}
	}
	return vals
}

// text evaluates s to exactly one string.
func (r *hostReqResolver) text(s string) ([]string, error) {
	v, err := resolveRangeListEntry(r.sc.exprEnabled, s, TaskParamTypeString, r.sc.syms, r.sc.scope, r.b.limits)
	return []string{v}, err
}

// optional is text, except that under EXPR a lone "{{<expr>}}" that is null
// has no value.
func (r *hostReqResolver) optional(s string) ([]string, error) {
	body, lone := fmtstring.LoneRef(s)
	if !lone || !r.sc.exprEnabled {
		return r.text(s)
	}
	v, err := evalLoneRef(body, r.sc.syms, targetAmountBound, r.b.limits.evalOptions()...)
	if err != nil || v.IsNull() {
		return nil, err
	}
	return []string{v.String()}, nil
}

// listItem evaluates s as a list item (resolveRangeListElement): under EXPR a
// lone "{{<expr>}}" has no value when it is null and one per member when it is
// a list. The number of values is bounded by the expression memory limit, and
// by the attribute value cap once resolved.
func (r *hostReqResolver) listItem(s string) ([]string, error) {
	return resolveRangeListElement(
		r.sc.exprEnabled, s, TaskParamTypeString, r.sc.syms, r.sc.scope, r.b.limits, math.MaxInt,
	)
}

// hostRequirementsHaveFormatStrings reports whether any name or value of hr
// holds a format-string reference.
func hostRequirementsHaveFormatStrings(hr *HostRequirements) bool {
	if hr == nil {
		return false
	}
	return slices.ContainsFunc(hostRequirementPositions(*hr, "", nil), func(p fmtPosition) bool {
		return strings.Contains(p.text, "{{")
	})
}
