// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import "slices"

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
//
// Subscript and slice are not shape-dispatched and apply the same rule in
// unionResultType (list.go).

// maxFormCombinations bounds how many combinations of argument forms one call
// tries, far above what a real template reaches. Past it the call is matched
// on its whole argument types (argCost's unionArgValueCost), which accepts a
// subset of what member-wise dispatch would.
const maxFormCombinations = 64

// typeForms lists the forms of a type. A placeholder's forms are its
// constraint's, a union's are its members' forms, and a list's are one list
// per form of its element type. Every other type is its own one form.
func typeForms(t Type) []Type {
	if c, ok := unresolvedConstraint(t); ok {
		return typeForms(c)
	}
	switch t.Code {
	case CodeUnion:
		// UnionOf leaves no union or placeholder among the members, so the
		// members are the forms unless one is a list with forms of its own.
		if !slices.ContainsFunc(t.Params, hasForms) {
			return t.Params
		}
		out := make([]Type, 0, len(t.Params))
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

// argForms lists each argument's forms, and reports false when the
// combinations exceed maxFormCombinations. The caller has established that
// some argument has more than one form (hasArgForms).
func argForms(args []Value) ([][]Type, bool) {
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
	return forms, true
}

// hasArgForms reports whether v is an argument with more than one form. Every
// operator and call with an unresolved argument asks before building
// anything, and almost none has a union argument.
func hasArgForms(v Value) bool {
	return v.IsUnresolved() && hasForms(v.Type)
}

// anyHasArgForms is hasArgForms over a call's arguments.
func anyHasArgForms(args []Value) bool {
	return slices.ContainsFunc(args, hasArgForms)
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
	results := make([]Type, 0, len(forms[0]))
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
	switch len(results) {
	case 0:
		return Value{}, false
	case 1:
		return Unresolved(results[0]), true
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

// applyMemberwise types a call, an operator or a property member-wise when
// some argument has more than one form. ok is false when it does not apply
// (past maxFormCombinations) or no combination of forms matched; the caller
// then matches the whole argument types, which accepts a subset of what
// member-wise dispatch does, so it reports the caller's own no-match error. A
// match is charged as any call with an unresolved argument is: one operation,
// because it was dispatched although nothing ran (see doc.go).
func applyMemberwise(ec evalCtx, shapes []Shape, args []Value, exactFirst bool) (Value, bool, error) {
	forms, ok := argForms(args)
	if !ok {
		return Value{}, false, nil
	}
	v, ok := dispatchForms(shapes, args, forms, exactFirst)
	if !ok {
		return Value{}, false, nil
	}
	if err := ec.m.charge(1); err != nil {
		return Value{}, false, err
	}
	return v, true, nil
}
