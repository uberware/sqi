// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"fmt"
	"slices"
)

// scopedSymbols binds one name on top of a parent table, for the duration of a
// comprehension's body.
//
// It implements Symbols rather than extending the interface: Symbols is
// implemented by internal/openjd, the conformance harness and every test, so
// adding a method would be a breaking change for a need that is entirely
// internal to this package.
type scopedSymbols struct {
	parent Symbols
	name   string
	val    Value
}

// Lookup implements Symbols.
func (s *scopedSymbols) Lookup(name string) (Value, bool) {
	if name == s.name {
		return s.val, true
	}
	return s.parent.Lookup(name)
}

// iterableElem reports the element type of an iterable, and whether the type is
// iterable at all.
//
// Section 1.3.7 describes comprehensions as "transforming and filtering lists",
// so list[T] and range_expr are the only iterables. A range_expr yields int
// because section 1.2.3 converts it to list[int] losslessly. A string is not
// iterable: the spec never defines iterating one, and section
// 2.1.2 makes "in" on a string a substring test, so treating it as a sequence
// of characters here would invent semantics.
//
// A list's element type loses its nulltype member (section 1.2.1), which only
// means the list may be empty; evalListComp gives the result the empty form
// back (hasEmptyForm). The empty list[nulltype] keeps nulltype.
//
// A union is iterable only when every member is, and its element type is the
// unification of the members' own. That is stricter than the member-wise rule
// a subscript, a slice and a call apply to a union (unionResultType,
// memberwise.go), and than section 1.3.7 as revised by spec #245, which lets a
// member that cannot be iterated contribute nothing.
//
// It is stated here rather than delegated to listElem, which answers a
// different question. listElem skips a union's non-list members, so it calls
// "list[int] | nulltype" a list and "range_expr | list[string]" a
// list[string] — the second of those is not loose acceptance but a wrong
// inferred type, since the value may be a range_expr yielding int.
// "range_expr | list[int]", the union this package manufactures for a sliced
// range_expr (sliceResultType), passes the every-member rule below: both
// members yield int.
func iterableElem(t Type) (Type, bool) {
	t = unwrapUnresolved(t)
	switch t.Code {
	case CodeList:
		if len(t.Params) == 1 {
			return withoutNullMember(t.Params[0]), true
		}
	case CodeRangeExpr:
		// Section 1.2.3 converts a range_expr to list[int] losslessly.
		return TInt, true
	case CodeUnion:
		return unionIterableElem(t)
	}
	return Type{}, false
}

// hasEmptyForm reports whether t is a list whose union element type has a
// nulltype member, or a union with such a member: a list that iterableElem
// gives an element type without nulltype, though it may be empty.
func hasEmptyForm(t Type) bool {
	t = unwrapUnresolved(t)
	switch t.Code {
	case CodeList:
		return len(t.Params) == 1 && t.Params[0].Code == CodeUnion &&
			slices.ContainsFunc(t.Params[0].Params, isCode(CodeNull))
	case CodeUnion:
		return slices.ContainsFunc(t.Params, hasEmptyForm)
	}
	return false
}

// unionIterableElem applies the every-member rule to a union receiver,
// unifying the members' element types with section 1.2.6's own unification
// (unifyElemPair) so that "list[int] | list[float]" iterates as float rather
// than being refused for naming two list types.
func unionIterableElem(t Type) (Type, bool) {
	// UnionOf normalizes a union to at least two members, so this is
	// unreachable through the constructors; it is here because the loop below
	// would otherwise index an empty slice.
	if len(t.Params) == 0 {
		return Type{}, false
	}
	acc, ok := iterableElem(t.Params[0])
	if !ok {
		return Type{}, false
	}
	for _, member := range t.Params[1:] {
		elem, ok := iterableElem(member)
		if !ok {
			return Type{}, false
		}
		if acc, ok = unifyElemPair(acc, elem); !ok {
			return Type{}, false
		}
	}
	return acc, true
}

// evalListComp evaluates a list comprehension (spec section 1.3.7).
//
// The element expression is an identity position for the target type, like a
// list literal's elements, so a list[T] target flows inward to it — on both the
// resolved path (runComp's coerce call) and the unresolved one (unresolvedComp),
// exactly as evalListLit's target flows into both of its own. The filter gets
// TBool and the iterable gets TAny.
func evalListComp(n *ListComp, ec evalCtx, target Type, depth int) (Value, error) {
	iter, err := evalNode(n.Iter, ec, TAny, depth+1)
	if err != nil {
		return Value{}, err
	}
	elemType, ok := iterableElem(iter.Type)
	if !ok {
		return Value{}, errorAt(ec.src, n.Iter.Pos(), "a %s cannot be iterated", iter.Type)
	}
	// Section 1.3.7: "A loop variable that shadows an existing binding is an
	// error." The <UserIdentifier> rule the parser enforces already prevents
	// colliding with a spec-defined symbol like Param; this catches the cases
	// that can collide — a "let" binding, or an enclosing loop variable.
	//
	// This is only as precise as the caller's table: expr has no scope
	// information, so a caller that binds names which are not in scope at
	// this expression will produce a false rejection. See doc.go.
	if _, bound := ec.syms.Lookup(n.Var); bound {
		return Value{}, errorAt(ec.src, n.VarOffset,
			"the loop variable %q shadows an existing binding", n.Var)
	}

	elemTarget := listElemTarget(target)
	if iter.IsUnresolved() {
		out, err := unresolvedComp(n, ec, elemTarget, elemType, depth)
		if err != nil {
			return Value{}, err
		}
		ec.m.release(iter) // rule 2: consumed determining the comprehension's own placeholder result
		if hasEmptyForm(iter.Type) {
			// The loop variable lost the iterable's nulltype member, but a
			// run over the empty form still builds the empty list.
			elem := unwrapUnresolved(out.Type).Params[0]
			return Unresolved(ListOf(UnionOf(elem, TNull))), nil
		}
		return out, nil
	}

	// Reserve rule 2's per-element charge before iterItems expands anything.
	// runComp charges it below, but only once the items exist, and for a
	// range_expr iterable "exist" means a full expansion: [x for x in
	// range_expr("1-10000000")] would materialize ten million values and
	// only then report 10,000,001 operations against a limit of 10,000.
	//
	// reserveIterable, not elementCount: elementCount expands a multi-sub-range
	// range_expr to produce its answer, so the reservation itself would do the
	// work it is meant to avert, and on the success path iterItems would expand
	// it a second time, with identical operation counts. reserveIterable is
	// arithmetic (rangeexpr.go).
	//
	// The charge still comes from runComp's own chargeElements(len(items)),
	// which is exact, so an evaluation that survives this is charged the same
	// total as without the reservation -- see meter.reserve.
	if err := reserveIterable(ec, iter); err != nil {
		return Value{}, wrapAt(ec.src, n.Iter.Pos(), err)
	}
	items, err := iterItems(iter)
	if err != nil {
		return Value{}, wrapAt(ec.src, n.Iter.Pos(), err)
	}
	// rule 2/3: the iterable, consumed producing items. Its own elements are
	// never separately tracked: a list receiver's items alias its own backing
	// slice (AsList copies nothing, so they are already counted inside iter's
	// own sizeOf), and a range_expr's items are freshly built ints that were
	// never passed through evalNode's allocation point at all. Either way,
	// releasing the whole iterable here accounts for its contribution in one
	// shot; nothing downstream needs to touch it again.
	ec.m.release(iter)
	// This reads as running after iterItems, but iterItems itself allocates
	// nothing new to check retroactively here: a list's items are the value's
	// own backing slice (AsList copies nothing), and a range_expr already
	// checked its own count against this same bound while expanding (rangeInts
	// self-checks before any Value exists). What this call guards is runComp's
	// own upcoming allocations below, sized by len(items): the "before any
	// allocation" contract, applied to the allocations downstream of this
	// line.
	if err := checkElementCount(len(items)); err != nil {
		return Value{}, wrapAt(ec.src, n.Offset, err)
	}
	return runComp(n, ec, elemTarget, elemType, items, depth)
}

// unresolvedComp handles an iterable with no value: the body is type-checked
// once with the loop variable bound to a placeholder, and the result is a
// placeholder list. There is nothing to iterate and no length to bound.
//
// It is also runComp's fallback when a concrete iterable's filter or element
// turns out unresolved partway through (which element survives, or what it
// produces, is no longer decidable) — elemType is the iterable's element type
// either way, computed once by evalListComp and threaded through rather than
// re-derived from whatever partial results runComp happened to collect.
func unresolvedComp(n *ListComp, ec evalCtx, elemTarget, elemType Type, depth int) (Value, error) {
	scoped := ec
	scoped.syms = &scopedSymbols{parent: ec.syms, name: n.Var, val: Unresolved(elemType)}
	if n.Cond != nil {
		if err := checkCompFilter(n, scoped, depth); err != nil {
			return Value{}, err
		}
	}
	v, err := evalNode(n.Elem, scoped, elemTarget, depth+1)
	if err != nil {
		return Value{}, err
	}
	// Mirrors evalListLit's own unresolved path (list.go): the target's element
	// type wins when there is one, exactly as coerce() makes it win below on the
	// resolved path — the element expression's own inferred type decides it only
	// when the target leaves it open (CodeAny).
	elem := elemTarget
	if elem.Code == CodeAny {
		elem = unwrapUnresolved(v.Type)
	} else if _, cerr := coerceUnresolved(v, elem); cerr != nil {
		// An incompatible element — a bool element against a
		// list[int] target, say — is reported here exactly as coerce() would
		// report it on the resolved path, rather than silently accepted
		// because there is no concrete value yet to check against the target.
		return Value{}, wrapAt(ec.src, n.Elem.Pos(), cerr)
	}
	ec.m.release(v) // rule 2: consumed determining the placeholder's element type only
	return Unresolved(ListOf(elem)), nil
}

// runComp iterates a concrete iterable, applying the filter and collecting
// element values.
//
// A filter that cannot be decided — an unresolved condition — makes the whole
// result a placeholder, because which elements survive is unknown. That
// mirrors how evalCond and evalCompare treat an unresolved condition, right
// down to reusing the same must-be-a-bool check (see evalCompFilter).
func runComp(n *ListComp, ec evalCtx, elemTarget, elemType Type, items []Value, depth int) (Value, error) {
	// Section 1.3.10 rule 2 names list comprehensions first: iterating every
	// element of the iterable adds the number of elements. Charged against the
	// full iterable (items), not whatever survives the filter, matching the
	// spec's own worked example: [x * 2 for x in range(100)] charges 100 here
	// regardless of what the (absent) filter would have kept.
	if err := ec.m.chargeElements(len(items)); err != nil {
		return Value{}, err
	}
	out, types, unresolved, err := collectCompElements(n, ec, elemTarget, items, depth)
	if err != nil {
		return Value{}, err
	}
	if unresolved {
		// rule 2: every element already accumulated in `out` was allocated by
		// evalNode inside collectCompElements, but the whole batch is
		// abandoned in favor of unresolvedComp's own placeholder result --
		// none of it survives.
		for _, v := range out {
			ec.m.release(v)
		}
		return unresolvedComp(n, ec, elemTarget, elemType, depth)
	}
	return buildCompResult(n, ec, elemTarget, out, types)
}

// collectCompElements runs the per-item loop: applying the filter and
// evaluating the element expression for every item that survives it. Split out
// of runComp to keep that function under the repo's complexity cap.
//
// unresolved is true when the filter or an element turned out to have no value
// partway through -- the caller falls back to unresolvedComp in that case, and
// out holds whatever was accumulated before the break, for the caller to
// release.
func collectCompElements(n *ListComp, ec evalCtx, elemTarget Type, items []Value, depth int) (out []Value, types []Type, unresolved bool, err error) {
	out = make([]Value, 0, len(items))
	types = make([]Type, 0, len(items))
	for _, item := range items {
		scoped := ec
		scoped.syms = &scopedSymbols{parent: ec.syms, name: n.Var, val: item}
		if n.Cond != nil {
			keep, known, ferr := evalCompFilter(n, scoped, depth)
			if ferr != nil {
				return nil, nil, false, ferr
			}
			if !known {
				return out, types, true, nil
			}
			if !keep {
				continue
			}
		}
		v, verr := evalNode(n.Elem, scoped, elemTarget, depth+1)
		if verr != nil {
			return nil, nil, false, verr
		}
		if v.IsUnresolved() {
			// rule 2: this element triggered the switch to the unresolved path
			// and is abandoned right along with everything already in `out`
			// -- it never makes it into unresolvedComp's placeholder.
			ec.m.release(v)
			return out, types, true, nil
		}
		out = append(out, v)
		types = append(types, v.Type)
	}
	return out, types, false, nil
}

// buildCompResult unifies the produced elements' types (when the target left
// that open), coerces each element, and builds the result list. Split out of
// runComp to keep that function under the repo's complexity cap.
func buildCompResult(n *ListComp, ec evalCtx, elemTarget Type, out []Value, types []Type) (Value, error) {
	elem := elemTarget
	if elem.Code == CodeAny {
		var ok bool
		elem, ok = unifyElemTypes(types)
		if !ok {
			return Value{}, errorAt(ec.src, n.Offset,
				"the elements this comprehension produces have incompatible types: %s", joinTypes(types))
		}
	}
	// §1.3.7: "A result that would nest lists three levels deep is an error."
	if listNestsTooDeep(elem) {
		return Value{}, errorAt(ec.src, n.Offset, "%s", errThreeLevels)
	}
	converted := make([]Value, len(out))
	for i, v := range out {
		c, err := coerce(v, elem)
		if err != nil {
			return Value{}, wrapAt(ec.src, n.Elem.Pos(), err)
		}
		converted[i] = c
	}
	// rule 3: every produced element is absorbed into the list being built.
	// Release the exact pre-coercion values evalNode allocated (out), not the
	// coerced converted[] -- see evalListLit's identical reasoning (list.go).
	// Each element stays live from its own creation until this point, which is
	// exactly what lets a comprehension accumulate many live elements at once
	// (see TestMemoryLimit_CatchesCumulativeWorkThatTheFloorDoesNot) rather
	// than being released one at a time as it is produced.
	for _, v := range out {
		ec.m.release(v)
	}
	return List(elem, converted), nil
}

// evalCompFilter evaluates the filter for one element. known is false when the
// condition has no value yet but could still turn out to be a bool at runtime —
// mirroring evalCond's identical two checks (eval.go): an unresolved condition
// that could be a bool defers the decision, but one that could never be a bool
// (section 1.2.2's "any" placeholder for an untyped "let" binding, say) is
// rejected immediately rather than silently deferred forever.
func evalCompFilter(n *ListComp, ec evalCtx, depth int) (keep, known bool, err error) {
	c, err := evalNode(n.Cond, ec, TBool, depth+1)
	if err != nil {
		return false, false, err
	}
	if c.IsUnresolved() {
		if !includes(c.Type, CodeBool) {
			return false, false, errorAt(ec.src, n.Cond.Pos(),
				"a comprehension filter must be a bool, found %s", c.Type)
		}
		ec.m.release(c) // rule 2: consumed determining the filter is unresolved
		return false, false, nil
	}
	if c.Type.Code != CodeBool {
		return false, false, errorAt(ec.src, n.Cond.Pos(),
			"a comprehension filter must be a bool, found %s", c.Type)
	}
	keep = c.AsBool()
	ec.m.release(c) // rule 2: consumed extracting the plain bool; the filter value itself is discarded
	return keep, true, nil
}

// checkCompFilter type-checks a filter without a concrete element, for the
// unresolved path. It rejects a filter that cannot possibly be a bool, using
// includes rather than an exact code match — the same question evalCond asks of
// an unresolved condition — so a filter whose declared type is "any" or a union
// naming bool among other members is accepted rather than rejected outright.
func checkCompFilter(n *ListComp, ec evalCtx, depth int) error {
	c, err := evalNode(n.Cond, ec, TBool, depth+1)
	if err != nil {
		return err
	}
	if !includes(c.Type, CodeBool) {
		return errorAt(ec.src, n.Cond.Pos(),
			"a comprehension filter must be a bool, found %s", c.Type)
	}
	ec.m.release(c) // rule 2: consumed determining the filter's declared type only
	return nil
}

// reserveIterable refuses a comprehension whose iterable cannot fit the
// remaining operation budget, before iterItems materializes it.
//
// A list is already materialized, so its own length is the exact figure and
// costs nothing to obtain. A range_expr is not, and counting it is not free
// either -- reserveRangeExprExpansion (rangeexpr.go) settles it arithmetically
// rather than by expanding. Any other type is rejected by iterItems itself a
// line later, and reserves nothing here.
func reserveIterable(ec evalCtx, iter Value) error {
	switch iter.Type.Code {
	case CodeList:
		return ec.m.reserveElements(len(iter.AsList()))
	case CodeRangeExpr:
		return reserveRangeExprExpansion(ec, iter)
	}
	return nil
}

// iterItems materializes an iterable's elements. A range_expr is expanded,
// which enforces the size bound as a side effect.
func iterItems(iter Value) ([]Value, error) {
	switch iter.Type.Code {
	case CodeList:
		return iter.AsList(), nil
	case CodeRangeExpr:
		ints, err := rangeInts(iter)
		if err != nil {
			return nil, err
		}
		return intValues(ints), nil
	}
	return nil, fmt.Errorf("a %s cannot be iterated", iter.Type)
}
