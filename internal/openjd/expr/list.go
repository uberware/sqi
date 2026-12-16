// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// evalListLit evaluates a list literal, inferring its element type per spec
// section 1.2.6.
//
// There are two paths, and which one runs depends on whether a target type
// reached this node. With a target of list[T] every element is coerced to T;
// without one the elements' own types are unified by section 1.2.6's rules and
// then coerced to the result. This is one of the three places a target flows
// inward (see evalNode).
func evalListLit(n *ListLit, ec evalCtx, target Type, depth int) (Value, error) {
	elemTarget := listElemTarget(target)
	vals := make([]Value, 0, len(n.Elems))
	types := make([]Type, 0, len(n.Elems))
	unresolved := false
	for _, node := range n.Elems {
		v, err := evalNode(node, ec, elemTarget, depth)
		if err != nil {
			return Value{}, err
		}
		// Section 1.2.6: "A null/None value cannot be an element of a list
		// literal. Including null in a list is always an error." This is
		// separate from the empty-list rule, which gives "[]" the element type
		// nulltype without any element being null.
		if v.IsNull() {
			return Value{}, errorAt(ec.src, node.Pos(), "null cannot be an element of a list")
		}
		if v.IsUnresolved() {
			unresolved = true
		}
		vals = append(vals, v)
		types = append(types, v.Type)
	}

	elem := elemTarget
	if elem.Code == CodeAny {
		var ok bool
		elem, ok = unifyElemTypes(types)
		if !ok {
			return Value{}, errorAt(ec.src, n.Offset,
				"the elements of this list have incompatible types: %s", joinTypes(types))
		}
	}
	if err := checkElementCount(len(vals)); err != nil {
		return Value{}, wrapAt(ec.src, n.Offset, err)
	}
	if listNestsTooDeep(elem) {
		return Value{}, errorAt(ec.src, n.Offset, "%s", errThreeLevels)
	}
	// An element with no value means the list has no complete payload, so the
	// whole literal is a placeholder of the inferred type. Its elements were
	// still type-checked above, which is the point.
	if unresolved {
		// rule 2: every element was allocated by evalNode above, but the
		// placeholder returned here carries no payload of its own -- they are
		// consumed and discarded, not absorbed into a container.
		for _, v := range vals {
			ec.m.release(v)
		}
		return Unresolved(ListOf(elem)), nil
	}
	out := make([]Value, len(vals))
	for i, v := range vals {
		// A range_expr element meeting a list[int] element type expands here,
		// and nothing charges for it: "[range_expr('1-10000000')]" against a
		// list[list[int]] target would build ten million values before the
		// memory limit caught it. See reserveRangeExprCoercion (rangeexpr.go).
		if err := reserveRangeExprCoercion(ec, v, elem); err != nil {
			return Value{}, wrapAt(ec.src, n.Elems[i].Pos(), err)
		}
		coerced, err := coerce(v, elem)
		if err != nil {
			return Value{}, wrapAt(ec.src, n.Elems[i].Pos(), err)
		}
		out[i] = coerced
	}
	// rule 3: every element is absorbed into the list being built -- sizeOf
	// (meter.go) already counts a list's elements recursively. Release the
	// exact pre-coercion values evalNode allocated (vals), not the coerced
	// out[]: a coercion that changed a value's size must not silently drift
	// the live total.
	for _, v := range vals {
		ec.m.release(v)
	}
	return List(elem, out), nil
}

// errThreeLevels is the message for a list value that would nest three levels.
const errThreeLevels = "lists cannot nest three levels deep"

// listNestsTooDeep reports whether a list whose elements have type elem would
// nest lists three levels deep. RFC 0005 §1.2.1: the T of list[T] can be
// list[S], but S cannot be a list. A union element nests too deep when any of
// its members does.
func listNestsTooDeep(elem Type) bool {
	elem = unwrapUnresolved(elem)
	if elem.Code == CodeUnion {
		return slices.ContainsFunc(elem.Params, listNestsTooDeep)
	}
	if elem.Code != CodeList || len(elem.Params) != 1 {
		return false
	}
	return includes(unwrapUnresolved(elem.Params[0]), CodeList)
}

// listElemTarget returns the element type a list literal should coerce its
// elements to, or TAny when the target does not name exactly one list type.
//
// Section 1.2.6 says "with a target type context containing exactly one list[T]
// type" — a union naming two different list types does not qualify, because
// there would be no single T to aim at.
func listElemTarget(target Type) Type {
	if c, ok := unresolvedConstraint(target); ok {
		return listElemTarget(c)
	}
	if elem, ok := listElem(target); ok {
		return elem
	}
	// listElem already handles a union internally — "exactly one list type
	// across the members" — and reports ok=false for zero or for more than one
	// differing list member, so there is no further disambiguation to do here:
	// any target that reaches this point has no single T to aim at.
	return TAny
}

// unifyElemTypes implements section 1.2.6's rules 2 to 7: the element type of a
// list literal evaluated with no target type.
//
// An empty list is list[nulltype] (rule 6), which coerces to list[T] for any T.
func unifyElemTypes(ts []Type) (Type, bool) {
	if len(ts) == 0 {
		return TNull, true
	}
	acc := unwrapUnresolved(ts[0])
	for _, t := range ts[1:] {
		var ok bool
		acc, ok = unifyElemForms(acc, unwrapUnresolved(t))
		if !ok {
			return Type{}, false
		}
	}
	return acc, true
}

// unifyElemForms is unifyElemPair for element types that may be unions, typed
// one member at a time as section 1.2.1 types any union argument
// (memberwise.go): the union of the unifications of each pair of forms that
// succeed, and incompatible only when none does. "[x, 2]" with x an int | float
// is a list[float | int]: a list[int] from the runs where x is an int and a
// list[float] from the others.
func unifyElemForms(a, b Type) (Type, bool) {
	if !hasForms(a) && !hasForms(b) {
		return unifyElemPair(a, b)
	}
	var results []Type
	for _, af := range typeForms(a) {
		for _, bf := range typeForms(b) {
			if u, ok := unifyElemPair(af, bf); ok {
				results = append(results, u)
			}
		}
	}
	if len(results) == 0 {
		return Type{}, false
	}
	return UnionOf(results...), true
}

// unifyElemPair combines two element types into the one that holds both, or
// reports that they are incompatible (rule 7).
func unifyElemPair(a, b Type) (Type, bool) {
	if a.Equal(b) {
		return a, true
	}
	// Rule 2: a mix of int and float is list[float].
	if isNumericPair(a, b) {
		return TFloat, true
	}
	// Rule 3: a mix of path and string is list[string].
	if isPathStringPair(a, b) {
		return TString, true
	}
	// Rules 4 and 5 are rules 2 and 3 one level down (list[int] with
	// list[float] gives list[list[float]], list[path] with list[string] gives
	// list[list[string]]), so they are the same function applied to the element
	// types. list[nulltype] is the empty literal and adopts the other side's
	// element type.
	aElem, aIsList := listElem(a)
	bElem, bIsList := listElem(b)
	if aIsList && bIsList {
		switch {
		case aElem.Code == CodeNull:
			return b, true
		case bElem.Code == CodeNull:
			return a, true
		}
		elem, ok := unifyElemPair(aElem, bElem)
		if !ok {
			return Type{}, false
		}
		return ListOf(elem), true
	}
	return Type{}, false
}

// isNumericPair reports whether a and b are int and float in some order.
func isNumericPair(a, b Type) bool {
	return a.Code == CodeInt && b.Code == CodeFloat || a.Code == CodeFloat && b.Code == CodeInt
}

// isPathStringPair reports whether a and b are path and string in some order.
func isPathStringPair(a, b Type) bool {
	return a.Code == CodePath && b.Code == CodeString || a.Code == CodeString && b.Code == CodePath
}

// evalIndex evaluates a subscript (spec section 2.1.7). The receiver may be a
// list, a string or a range_expr; a path is explicitly excluded by section
// 1.3.8.
//
// An index out of bounds is an error here, unlike a slice,
// whose bounds are clamped (section 2.1.8).
func evalIndex(n *Index, ec evalCtx, depth int) (Value, error) {
	recv, err := evalNode(n.X, ec, TAny, depth)
	if err != nil {
		return Value{}, err
	}
	idx, err := evalNode(n.Idx, ec, TInt, depth)
	if err != nil {
		return Value{}, err
	}
	if !isIntish(idx) {
		return Value{}, errorAt(ec.src, n.Idx.Pos(),
			"a subscript index must be an int, found %s", idx.Type)
	}
	elem, err := indexResultType(recv.Type)
	if err != nil {
		return Value{}, wrapAt(ec.src, n.Offset, err)
	}
	// Subscript is not Shape-dispatched (indexValue is called directly), so
	// rule 1 is charged here rather than by callShape. Charged once the
	// receiver type is known to be subscriptable -- mirroring
	// applyBinary/applyUnary, which charge nothing for an "unsupported
	// operand" rejection but charge rule 1 unconditionally past that point,
	// including when an operand is unresolved and nothing runs.
	//
	// That flat 1 is not the whole charge. __getitem__ is not one of rule 2's
	// named iterating functions (shape.go's specNamedIteratingFunctions), but
	// that list is not exhaustive -- slice.go says so,
	// because string(list) and list(range_expr) are unnamed and charged. And
	// a subscript touches exactly one element only for a list receiver: a
	// string receiver runs []rune(recv.AsStr()), decoding every byte of the
	// whole string to find rune boundaries, and a range_expr receiver runs
	// rangeInts, which fully expands the range -- neither has a cheaper path
	// in this package's representations, and neither depends on the index.
	// At a flat 1, Param.S[0] on a 500,000-byte string would charge 1, and
	// Param.R[0] on range_expr("1-1000000") would charge 1 while expanding a
	// million integers, where the slice form of each identical expression
	// charges 1,954 and 1,000,001.
	//
	// So the charge is receiver-kind-dependent, as slice.go's sliceValue is
	// for the same three receivers, and each
	// branch charges before indexValue does the work it prices, so an
	// exhausted budget stops that work rather than billing for it:
	//
	//   - list: nothing beyond rule 1. AsList returns the backing slice with
	//     no copy (value.go), so a list subscript touches one
	//     element and iterate nothing.
	//   - string: rule 3 on the receiver's bytes, ceil(len/256).
	//   - range_expr: rule 2 on the receiver's element count, from
	//     rangeExprCount -- arithmetic for a single sub-range, and for two or
	//     more a bounded expansion rather than a free one (rangeexpr.go).
	//
	// See cost_eval_internal_test.go.
	if err := ec.m.charge(1); err != nil {
		return Value{}, err
	}
	// Either operand missing means the result is typed but has no value. A
	// bounds check is impossible and must not be attempted: whether the index
	// is in range is not knowable until the value exists.
	if recv.IsUnresolved() || idx.IsUnresolved() {
		ec.m.release(recv) // rule 2: consumed determining the result is unresolved
		ec.m.release(idx)  // rule 2
		return Unresolved(elem), nil
	}
	if err := chargeIndexReceiver(ec, recv); err != nil {
		return Value{}, err
	}
	out, err := indexValue(recv, idx.AsInt())
	if err != nil {
		return Value{}, wrapAt(ec.src, n.Offset, err)
	}
	// rule 2: receiver and index, consumed by the subscript. Aliasing needs no
	// special case here -- "[1,2,3][0]" releases the whole list (which already
	// counted the element inside it via sizeOf's recursion) and evalNode then
	// allocates the returned element fresh on the way out, so it is counted
	// exactly once afterward even though it started out living inside recv.
	ec.m.release(recv)
	ec.m.release(idx)
	return out, nil
}

// isIntish reports whether v can serve as an index or a slice bound: an int,
// or a placeholder constrained to an int or to a union with an int member. A
// union is typed one member at a time (section 1.2.1), so
// "Param.K[1 if c else 2.0]" is accepted and a run that takes the float fails
// then, when the index has a value whose type is not int. A union's members are
// never unions themselves (UnionOf flattens them), so checking them is checking
// its forms.
func isIntish(v Value) bool {
	t := unwrapUnresolved(v.Type)
	if t.Code == CodeUnion {
		return slices.ContainsFunc(t.Params, isCode(CodeInt))
	}
	return t.Code == CodeInt
}

// isCode returns a predicate reporting whether a type's code is c.
func isCode(c Code) func(Type) bool {
	return func(t Type) bool { return t.Code == c }
}

// indexedElement gives the type indexing a list of element type elem produces.
// The empty form list[nulltype] has no element, so indexing it is noreturn
// (section 2.1.7's __getitem__(list[nulltype], int) -> noreturn), and any other
// element type loses its nulltype member (withoutNullMember).
func indexedElement(elem Type) Type {
	if elem.Code == CodeNull {
		return TNoReturn
	}
	return withoutNullMember(elem)
}

// withoutNullMember drops the nulltype member of a list's union element type,
// which indexing and iterating the list do (section 1.2.1): a list value never
// holds null, and the member only means the list may be empty.
func withoutNullMember(elem Type) Type {
	isNull := isCode(CodeNull)
	if elem.Code != CodeUnion || !slices.ContainsFunc(elem.Params, isNull) {
		return elem
	}
	return UnionOf(slices.DeleteFunc(slices.Clone(elem.Params), isNull)...)
}

// indexResultType gives the type a subscript of recv produces, per section
// 2.1.7's three signatures. It is the type half of evalIndex, split out so that
// a receiver with no value still yields a typed result.
func indexResultType(recv Type) (Type, error) {
	switch t := unwrapUnresolved(recv); t.Code {
	case CodeList:
		return indexedElement(t.Params[0]), nil
	case CodeString:
		return TString, nil
	case CodeRangeExpr:
		return TInt, nil
	case CodeUnion:
		return unionResultType(t, indexResultType)
	case CodePath:
		return Type{}, errors.New(
			"a path cannot be subscripted; use its parts to get its components as a list",
		)
	default:
		return Type{}, errNotSubscriptable(t)
	}
}

// errNotSubscriptable is the single place the "cannot be subscripted" wording
// lives. Both indexResultType (the type-level check) and indexValue (the
// value-level fallback) report it, and the relationship between the two is
// worth stating rather than leaving as two identical-looking literals: the
// type check runs first, on every path into a subscript, so indexValue's own
// default is unreachable — it exists because Go requires the function to
// return something after the switch, not because a receiver can reach it.
func errNotSubscriptable(t Type) error {
	return fmt.Errorf("a %s cannot be subscripted", t)
}

// unionResultType answers a subscript's or a slice's result type for a union
// receiver by section 1.2.1's member-wise rule (memberwise.go): the union of
// the members' results, a member that cannot be subscripted (or sliced)
// contributing nothing, and the first member's error when none can be. So
// "(names if flag else counts)[0]" is a string | int, and a
// "list[int] | list[float]" receiver gives float | int.
func unionResultType(t Type, fn func(Type) (Type, error)) (Type, error) {
	var results []Type
	var firstErr error
	for _, member := range t.Params {
		r, err := fn(member)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		results = append(results, r)
	}
	if len(results) == 0 {
		if firstErr == nil {
			// UnionOf normalizes a union to at least two members, so a union
			// with none is unreachable through the constructors.
			return Type{}, fmt.Errorf("a %s names no member type", t)
		}
		return Type{}, firstErr
	}
	return UnionOf(results...), nil
}

// chargeIndexReceiver charges the section 1.3.10 cost of the work indexValue is
// about to do, which is not uniform across the three receiver kinds -- see
// evalIndex's own comment for the ruling, and
// slice.go's sliceValue for the identical receiver-kind split on the slice
// side. It runs before indexValue, so an exhausted budget stops the decode or
// the expansion rather than billing for it afterwards.
//
// A list receiver charges nothing here: rule 1, charged by evalIndex, is its
// whole cost.
func chargeIndexReceiver(ec evalCtx, recv Value) error {
	switch recv.Type.Code {
	case CodeString:
		// rule 3: []rune below touches every byte of the receiver.
		return ec.m.chargeBytes(recv.AsStr())
	case CodeRangeExpr:
		// rule 2: rangeInts below expands the receiver in full. The
		// reservation comes first because rangeExprCount is itself an
		// expansion for two or more sub-ranges -- see
		// reserveRangeExprExpansion (rangeexpr.go).
		if err := reserveRangeExprExpansion(ec, recv); err != nil {
			return err
		}
		n, err := rangeExprCount(recv)
		if err != nil {
			return err
		}
		return ec.m.chargeElements(n)
	}
	return nil
}

// indexValue performs the subscript on a receiver that has one.
func indexValue(recv Value, i int64) (Value, error) {
	switch recv.Type.Code {
	case CodeList:
		elems := recv.AsList()
		at, ok := normalizeIndex(i, int64(len(elems)))
		if !ok {
			return Value{}, fmt.Errorf("index %d is out of bounds for a list of %d", i, len(elems))
		}
		return elems[at], nil
	case CodeString:
		runes := []rune(recv.AsStr())
		at, ok := normalizeIndex(i, int64(len(runes)))
		if !ok {
			return Value{}, fmt.Errorf("index %d is out of bounds for a string of %d characters", i, len(runes))
		}
		return String(string(runes[at])), nil
	case CodeRangeExpr:
		ints, err := rangeInts(recv)
		if err != nil {
			return Value{}, err
		}
		at, ok := normalizeIndex(i, int64(len(ints)))
		if !ok {
			return Value{}, fmt.Errorf("index %d is out of bounds for a range of %d values", i, len(ints))
		}
		return Int(ints[at]), nil
	}
	// Unreachable: indexResultType has already rejected every receiver this
	// switch does not handle. See errNotSubscriptable.
	return Value{}, errNotSubscriptable(recv.Type)
}

// normalizeIndex resolves a possibly negative index against a length, reporting
// false when it falls outside. Section 2.1.7: "-1 is the last element".
func normalizeIndex(i, length int64) (int64, bool) {
	if i < 0 {
		i += length
	}
	if i < 0 || i >= length {
		return 0, false
	}
	return i, true
}

// joinTypes renders a list of types for an error message.
func joinTypes(ts []Type) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.String()
	}
	return strings.Join(names, ", ")
}
