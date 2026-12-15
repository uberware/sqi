// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import "errors"

// Member-wise dispatch of union-typed arguments (section 1.2.1, "list types
// with union element types").
//
// A union-typed value is some one of its members at run time, and a list type
// whose element type is a union is some one of its forms: list[int | string]
// is a list[int] or a list[string], and list[int | float | nulltype] is a
// list[int], a list[float] or the empty list[nulltype]. The specification
// types a call with such an argument one form at a time: "The call has the
// union of the return types of the forms that match, and is an error when none
// matches." So (names if flag else counts)[0].upper() is a string, from the run
// that takes names, rather than an error because an int has no upper().
//
// Only an unresolved argument can have more than one form: a value's own type
// is never a union, and a list value's element type never is either.

// maxFormCombinations bounds how many combinations of argument forms one call
// tries. A union has a handful of members in any real template, so the bound
// is far above what a template reaches; past it the call is matched on its
// whole argument types instead, as it was before member-wise dispatch, which
// accepts a subset of what member-wise dispatch would and can never accept an
// expression every run fails.
const maxFormCombinations = 64

// typeForms lists the forms of a type: the types a value of it can have at run
// time, as section 1.2.1 counts them. A placeholder's forms are its
// constraint's. A union's forms are its members' forms, and a list's forms are
// one list per form of its element type. Every other type is its own one form.
func typeForms(t Type) []Type {
	if c, ok := unresolvedConstraint(t); ok {
		return typeForms(c)
	}
	switch t.Code {
	case CodeUnion:
		var out []Type
		for _, m := range t.Params {
			out = append(out, typeForms(m)...)
		}
		return out
	case CodeList:
		if len(t.Params) != 1 {
			return []Type{t}
		}
		elems := typeForms(t.Params[0])
		if len(elems) == 1 {
			return []Type{t}
		}
		out := make([]Type, len(elems))
		for i, e := range elems {
			out[i] = ListOf(e)
		}
		return out
	}
	return []Type{t}
}

// argForms lists each argument's forms, and reports whether member-wise
// dispatch applies: some argument has more than one form, and the
// combinations stay within maxFormCombinations.
func argForms(args []Value) ([][]Type, bool) {
	if !anyHasForms(args) {
		return nil, false
	}
	forms := make([][]Type, len(args))
	combinations := 1
	for i, a := range args {
		if !a.IsUnresolved() {
			forms[i] = []Type{a.Type}
			continue
		}
		forms[i] = typeForms(a.Type)
		combinations *= len(forms[i])
		if combinations > maxFormCombinations {
			return nil, false
		}
	}
	return forms, combinations > 1
}

// anyHasForms reports whether some unresolved argument has more than one form,
// without allocating: every operator and call with an unresolved argument
// asks, and almost none has a union argument.
func anyHasForms(args []Value) bool {
	for _, a := range args {
		if a.IsUnresolved() && hasForms(a.Type) {
			return true
		}
	}
	return false
}

// hasForms reports whether t has more than one form (see typeForms).
func hasForms(t Type) bool {
	t = unwrapUnresolved(t)
	switch t.Code {
	case CodeUnion:
		return true
	case CodeList:
		return len(t.Params) == 1 && hasForms(t.Params[0])
	}
	return false
}

// dispatchForms types a call member-wise. It matches every combination of the
// arguments' forms against shapes and returns the union of the result types of
// the combinations that match, unresolved. ok is false when none matches.
//
// A form argument is the original value when the form is the argument's own
// type, so a Shape.RetOf can still read a known value (round's ndigits), and a
// placeholder of the form otherwise.
func dispatchForms(shapes []Shape, args []Value, forms [][]Type, exactFirst bool) (Value, bool) {
	types := make([]Type, len(args))
	formArgs := make([]Value, len(args))
	idx := make([]int, len(args))
	var results []Type
	for {
		for i, a := range args {
			f := forms[i][idx[i]]
			types[i] = f
			if unwrapUnresolved(a.Type).Equal(f) {
				formArgs[i] = a
			} else {
				formArgs[i] = Unresolved(f)
			}
		}
		if s, b, ok := matchShapesExactFirst(shapes, types, exactFirst); ok {
			results = append(results, unwrapUnresolved(unresolvedResult(s, b, formArgs).Type))
		}
		if !nextCombination(idx, forms) {
			break
		}
	}
	if len(results) == 0 {
		return Value{}, false
	}
	return Unresolved(UnionOf(results...)), true
}

// nextCombination advances idx, an odometer over forms, and reports false once
// every combination has been visited.
func nextCombination(idx []int, forms [][]Type) bool {
	for i := len(idx) - 1; i >= 0; i-- {
		idx[i]++
		if idx[i] < len(forms[i]) {
			return true
		}
		idx[i] = 0
	}
	return false
}

// membershipAdmits is the membership rows' Shape.Admit. Section 2.1.3 gives
// list membership the signature __contains__(list: list[T], item: T), so the
// item and the list's elements share one type variable, reached by section
// 1.2.6's unification: int with float, path with string, and both through
// nested lists. "2.0 in [1, 2, 3]" is true and '"1" in [1, 2]' is refused
// (spec PR #231's fixture). The empty list, whose element type is nulltype,
// admits any item, and an element or item whose type is not known (any) admits
// any other.
//
// The rows bind the item and the element to two variables and check them here,
// rather than binding one shared variable, so that a match converts nothing:
// a shared variable would have callShape coerce the whole list to the unified
// element type (list[int] to list[float] for "2.0 in [1, 2, 3]") before
// containsElem's cross-type equality, which answers the question without it.
func membershipAdmits(b bindings) bool {
	item, _ := b.get(CodeVarT)
	elem, _ := b.get(CodeVarT1)
	if elem.Code == CodeNull || item.Equal(elem) {
		return true
	}
	if isAnyType(item) || isAnyType(elem) {
		return true
	}
	_, ok := unifyElemPair(item, elem)
	return ok
}

// isAnyType reports whether t is a type that is not known: any, or a
// placeholder constrained to nothing more.
func isAnyType(t Type) bool {
	return t.Code == CodeAny || t.Code == CodeUnresolved && len(t.Params) == 0
}

// errNoFormMatches is applyMemberwise's report that no combination of the
// arguments' forms matched any shape. Each caller turns it into its own
// "unsupported operand" or "no signature" message.
var errNoFormMatches = errors.New("no form of the arguments matches")

// applyMemberwise is the member-wise path of a call, an operator or a
// property. tried is false when it does not apply, because no argument has
// more than one form (or the forms are past maxFormCombinations), and the
// caller then matches the whole argument types as usual. Otherwise err is
// errNoFormMatches when no combination of forms matched, and when one did the
// call is charged as any call with an unresolved argument is: one operation,
// because it was dispatched although nothing ran (see doc.go). A charge past
// the limit is returned as it is.
func applyMemberwise(ec evalCtx, shapes []Shape, args []Value, exactFirst bool) (out Value, tried bool, err error) {
	forms, applies := argForms(args)
	if !applies {
		return Value{}, false, nil
	}
	v, ok := dispatchForms(shapes, args, forms, exactFirst)
	if !ok {
		return Value{}, true, errNoFormMatches
	}
	if err := ec.m.charge(1); err != nil {
		return Value{}, true, err
	}
	return v, true, nil
}
