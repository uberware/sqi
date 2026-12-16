// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"strings"
	"testing"
)

// unionSyms are placeholders for the union tests: every one is unresolved, so a
// conditional over Param.C has the union of its branches' types.
func unionSyms() MapSymbols {
	return MapSymbols{
		"Param.C":  Unresolved(TBool),
		"Param.I":  Unresolved(TInt),
		"Param.J":  Unresolved(TInt),
		"Param.F":  Unresolved(TFloat),
		"Param.S":  Unresolved(TString),
		"Param.P":  Unresolved(TPath),
		"Param.N":  Unresolved(ListOf(TString)),
		"Param.K":  Unresolved(ListOf(TInt)),
		"Param.LL": Unresolved(ListOf(ListOf(TInt))),
		"Param.R":  Unresolved(TRangeExpr),
		"Param.A":  Unresolved(TAny),
		"Param.LA": Unresolved(ListOf(TAny)),
		"Param.V":  Unresolved(ListOf(UnionOf(TInt, TFloat, TNull))),
		"Param.E":  Unresolved(ListOf(TNull)),
		"Param.LN": Unresolved(ListOf(UnionOf(ListOf(TInt), TNull))),
	}
}

type unionCase struct {
	src      string
	wantType string // the result's type, when the expression is accepted
	wantErr  string // a substring of the error, when it is refused
}

func runUnionCases(t *testing.T, cases []unionCase) {
	t.Helper()
	syms := unionSyms()
	for _, tc := range cases {
		t.Run(tc.src, func(t *testing.T) {
			v, err := Eval(tc.src, syms, TAny)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("Eval(%q) = %s, want an error containing %q", tc.src, v.Type, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Eval(%q) error = %q, want it to contain %q", tc.src, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Eval(%q): %v", tc.src, err)
			}
			if got := v.Type.String(); got != tc.wantType {
				t.Fatalf("Eval(%q) type = %s, want %s", tc.src, got, tc.wantType)
			}
		})
	}
}

// TestUnionReceiver_SubscriptAndSlice checks that a union receiver is
// subscripted or sliced one member at a time, a member that cannot be
// subscripted contributes nothing, and the receiver is refused only when no
// member can be (section 1.2.1, list types with union element types).
func TestUnionReceiver_SubscriptAndSlice(t *testing.T) {
	runUnionCases(t, []unionCase{
		{src: "(Param.I if Param.C else [1, 2])[0]", wantType: "unresolved[int]"},
		{src: "(Param.I if Param.C else 'ab')[0]", wantType: "unresolved[string]"},
		{src: "(Param.I if Param.C else [1])[0:1]", wantType: "unresolved[list[int]]"},
		{src: "(Param.P if Param.C else 'ab')[0]", wantType: "unresolved[string]"},
		{src: "(Param.P if Param.C else 'ab')[0:1]", wantType: "unresolved[string]"},
		// The spec's own example: "(names if flag else counts)[0] has type
		// string | int".
		{src: "(Param.N if Param.C else Param.K)[0]", wantType: "unresolved[int | string]"},
		// list[int] | list[float] has the forms list[int] and list[float], so
		// indexing it gives int | float: a run that takes the list[int] gets
		// an int.
		{src: "([1, 2] if Param.C else [3.0])[0]", wantType: "unresolved[float | int]"},
		// No member can be subscripted: every run fails.
		{src: "(Param.I if Param.C else Param.F)[0]", wantErr: "cannot be subscripted"},
		{src: "(Param.I if Param.C else Param.F)[0:1]", wantErr: "cannot be sliced"},
		{src: "(Param.I if Param.C else Param.P)[0]", wantErr: "cannot be subscripted"},
	})
}

// TestUnionIndex_Memberwise checks that a subscript index or a slice bound
// whose type is a union is typed one member at a time, like any other union
// argument (section 1.2.1): it is accepted when one of its forms is an int, and
// refused only when none is. A run that takes another form fails when it runs.
func TestUnionIndex_Memberwise(t *testing.T) {
	runUnionCases(t, []unionCase{
		{src: "Param.K[(1 if Param.C else 2.0)]", wantType: "unresolved[int]"},
		{src: "Param.K[Param.I if Param.C else Param.F]", wantType: "unresolved[int]"},
		{src: "Param.N[Param.I if Param.C else Param.S]", wantType: "unresolved[string]"},
		{src: "'abc'[Param.I if Param.C else Param.F]", wantType: "unresolved[string]"},
		{src: "Param.R[Param.I if Param.C else Param.F]", wantType: "unresolved[int]"},
		{src: "Param.K[0:(Param.I if Param.C else Param.F)]", wantType: "unresolved[list[int]]"},
		{src: "Param.K[(Param.I if Param.C else Param.F):]", wantType: "unresolved[list[int]]"},
		{src: "Param.K[::(Param.I if Param.C else Param.S)]", wantType: "unresolved[list[int]]"},
		{src: "Param.K[Param.I if Param.C else None]", wantType: "unresolved[int]"},
		{src: "Param.K[0:(Param.I if Param.C else None)]", wantType: "unresolved[list[int]]"},
		{src: "Param.K[None:Param.I]", wantType: "unresolved[list[int]]"},
		{src: "Param.K[None]", wantErr: "a subscript index must be an int, found nulltype"},
		{src: "Param.K[Param.F if Param.C else Param.S]", wantErr: "a subscript index must be an int, found unresolved[float | string]"},
		{src: "Param.K[0:(Param.F if Param.C else Param.S)]", wantErr: "a slice component must be an int, found unresolved[float | string]"},
		// A known index has one form.
		{src: "[1, 2][1 if False else 2.0]", wantErr: "a subscript index must be an int, found float"},
		{src: "[1, 2][0:(1 if False else 2.0)]", wantErr: "a slice component must be an int, found float"},
	})
}

// TestIndexNullableList checks that indexing or iterating a list[S | nulltype]
// gives S, and that indexing the empty form list[nulltype] gives noreturn, so
// it contributes nothing to a union (section 1.2.1, and section 2.1.7's
// __getitem__(list[nulltype], int) -> noreturn).
func TestIndexNullableList(t *testing.T) {
	runUnionCases(t, []unionCase{
		{src: "Param.V[0]", wantType: "unresolved[float | int]"},
		{src: "Param.V[Param.I] + 1", wantType: "unresolved[float | int]"},
		{src: "(Param.V if Param.C else Param.N)[0]", wantType: "unresolved[float | int | string]"},
		{src: "(Param.E if Param.C else Param.K)[0]", wantType: "unresolved[int]"},
		{src: "Param.E[0]", wantType: "unresolved[noreturn]"},
		{src: "Param.V[0:1]", wantType: "unresolved[list[float | int | nulltype]]"},
		{src: "Param.LN[0]", wantType: "unresolved[list[int]]"},
		{src: "[][Param.I]", wantType: "unresolved[noreturn]"},
		// The loop variable is float | int, and the result keeps the empty
		// form, so concatenating a list[string] still has a list[string] form
		// (section 1.3.7).
		{src: "[x for x in Param.V]", wantType: "unresolved[list[float | int | nulltype]]"},
		{src: "[x.round() for x in Param.V if x > 1]", wantType: "unresolved[list[int?]]"},
		{src: "([x for x in Param.V] + ['a'])[0].upper()", wantType: "unresolved[string]"},
		// Iterating the empty form does nothing, and its element type stays
		// nulltype.
		{src: "[x for x in Param.E]", wantType: "unresolved[list[nulltype]]"},
	})
}

// TestUnionOperand_MemberwiseDispatch checks that an operand or argument whose
// type is a union is typed one member at a time, the result is the union of
// the forms that match, and the call is refused only when none does (section
// 1.2.1).
func TestUnionOperand_MemberwiseDispatch(t *testing.T) {
	runUnionCases(t, []unionCase{
		// Binary operators. The four expressions spec PR #195's fixtures use.
		{src: "((Param.I if Param.C else ['a']) * 2)[0]", wantType: "unresolved[string]"},
		{src: "Param.R[::Param.I] * 2", wantType: "unresolved[list[int]]"},
		{src: "1 + (1 if Param.C else 'a')", wantType: "unresolved[int]"},
		{src: "len(Param.R[5:9])", wantType: "unresolved[int]"},
		{src: "(Param.I if Param.C else Param.S) + 1", wantType: "unresolved[int]"},
		{src: "(Param.I if Param.C else Param.S) * 2", wantType: "unresolved[int | string]"},
		{src: "(Param.I if Param.C else Param.F) + 1", wantType: "unresolved[float | int]"},
		{src: "Param.I ** Param.I + 1", wantType: "unresolved[float | int]"},
		{src: "(Param.I if Param.C else Param.S) < 3", wantType: "unresolved[bool]"},
		{src: "(Param.I if Param.C else Param.S) + Param.F", wantType: "unresolved[float]"},
		// Both operands unions: every pair of forms is tried.
		{src: "(Param.I if Param.C else Param.S) + (Param.I if Param.C else Param.S)", wantType: "unresolved[int | string]"},
		{src: "(Param.I if Param.C else True) + 'x'", wantErr: "unsupported operand types for +: unresolved[bool | int] and string"},
		// Unary operators.
		{src: "-(Param.I if Param.C else Param.S)", wantType: "unresolved[int]"},
		{src: "-(Param.I if Param.C else Param.F)", wantType: "unresolved[float | int]"},
		{src: "not (Param.I if Param.C else Param.S)", wantErr: "unsupported operand type for not: unresolved[int | string]"},
		// Functions, methods and properties.
		{src: "len(Param.I if Param.C else Param.S)", wantType: "unresolved[int]"},
		{src: "(Param.N if Param.C else Param.K)[0].upper()", wantType: "unresolved[string]"},
		{src: "(Param.I if Param.C else Param.S).upper()", wantType: "unresolved[string]"},
		{src: "(Param.I if Param.C else Param.F).upper()", wantErr: `no signature of "upper" accepts (unresolved[float | int])`},
		{src: "(Param.I if Param.C else Param.P).name", wantType: "unresolved[string]"},
		{src: "flatten(Param.LL if Param.C else [])[0] + 1", wantType: "unresolved[int]"},
		// Section 1.2.4's method-receiver rule applies per form: the path form
		// cannot be a startswith receiver, the string form can.
		{src: "(Param.P if Param.C else Param.S).startswith('/')", wantType: "unresolved[bool]"},
		{src: "Param.P.startswith('/')", wantErr: `no signature of "startswith"`},
		// round's two rows apply per form, so an int x keeps its int result
		// even with ndigits known positive.
		{src: "round(Param.I if Param.C else Param.F, 2)", wantType: "unresolved[float | int]"},
		{src: "round(Param.I if Param.C else Param.F, 2).round()", wantType: "unresolved[int]"},
		// A list with a union element type has one form per member, the empty
		// form included: the spec's sum example.
		{src: "sum(Param.V)", wantType: "unresolved[float | int]"},
	})
}

// TestListMembership_ElementType checks that membership is section 2.1.3's
// __contains__(list[T], T), so the item and the list's elements must share T,
// reached by section 1.2.6's unification (int/float, path/string, applied
// through nested lists). The empty list admits any item.
func TestListMembership_ElementType(t *testing.T) {
	runUnionCases(t, []unionCase{
		{src: `"1" in [1, 2]`, wantErr: "unsupported operand types for in: string and list[int]"},
		{src: `"a" not in [1]`, wantErr: "unsupported operand types for not in: string and list[int]"},
		{src: "True in [1]", wantErr: "unsupported operand types for in"},
		{src: `1 in ["1"]`, wantErr: "unsupported operand types for in"},
		{src: "[1] in [['a']]", wantErr: "unsupported operand types for in"},
		{src: "Param.I in Param.N", wantErr: "unsupported operand types for in"},
		{src: "None in [1]", wantErr: "unsupported operand types for in"},
		{src: "[1] in [1]", wantErr: "unsupported operand types for in"},
		{src: "1 in [[1]]", wantErr: "unsupported operand types for in"},
		{src: "1 in [[]]", wantErr: "unsupported operand types for in"},
		{src: "True in [1.0]", wantErr: "unsupported operand types for in"},
		{src: "None in []", wantType: "bool"},
		{src: "[1] in [[]]", wantType: "bool"},
		{src: "2.0 in [1, 2, 3]", wantType: "bool"},
		{src: "1 in [1.0, 2.0]", wantType: "bool"},
		{src: `path("/a") in ["/a"]`, wantType: "bool"},
		{src: `"/a" in [path("/a")]`, wantType: "bool"},
		{src: "[1] in [[1.0]]", wantType: "bool"},
		{src: "1 in []", wantType: "bool"},
		{src: "[] in [[1]]", wantType: "bool"},
		{src: "Param.S in Param.N", wantType: "unresolved[bool]"},
		{src: "Param.A in [1]", wantType: "unresolved[bool]"},
		{src: "1 in Param.LA", wantType: "unresolved[bool]"},
		{src: "(Param.I if Param.C else Param.S) in Param.N", wantType: "unresolved[bool]"},
		{src: "2 in Param.R", wantType: "unresolved[bool]"},
		// An element type that is not known admits any other at any depth.
		{src: "Param.LA in [[1]]", wantType: "unresolved[bool]"},
		{src: "Param.LA in Param.LL", wantType: "unresolved[bool]"},
		{src: "[Param.A] in [[1]]", wantType: "unresolved[bool]"},
		{src: "[Param.A] in Param.LL", wantType: "unresolved[bool]"},
	})
}

// TestListLiteral_UnionElement checks that a list literal with a union-typed
// element is typed one member at a time, like any other union argument: the
// element type is the union of the unifications that succeed, and the literal
// is refused only when none does.
func TestListLiteral_UnionElement(t *testing.T) {
	runUnionCases(t, []unionCase{
		{src: "[Param.I ** Param.J + 1, 2]", wantType: "unresolved[list[float | int]]"},
		{src: "[(Param.I if Param.C else Param.F) + 1, 2.0]", wantType: "unresolved[list[float]]"},
		{src: "[([1, 2] if Param.C else [3.0])[0], 1]", wantType: "unresolved[list[float | int]]"},
		{src: "max([Param.I * (1 if Param.C else 0.5), 0])", wantType: "unresolved[float | int]"},
		{src: "[2, Param.I if Param.C else Param.S]", wantType: "unresolved[list[int]]"},
		{src: "[Param.I if Param.C else Param.S, 'a']", wantType: "unresolved[list[string]]"},
		{src: "[Param.P if Param.C else Param.I, 'a']", wantType: "unresolved[list[string]]"},
		{src: "[Param.K if Param.C else Param.N, [1.0]]", wantType: "unresolved[list[list[float]]]"},
		{src: "[Param.I if Param.C else Param.S, Param.F if Param.C else Param.P]", wantType: "unresolved[list[float | string]]"},
		{src: "[Param.I if Param.C else Param.F, [1]]", wantErr: "the elements of this list have incompatible types"},
		{src: "[Param.S if Param.C else Param.P, 1]", wantErr: "the elements of this list have incompatible types"},
	})
}

// TestListMembership_Values checks the values the unified membership rows give.
func TestListMembership_Values(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"2.0 in [1, 2, 3]", "true"},
		{"2.5 in [1, 2]", "false"},
		{"1 in [1.0, 2.0]", "true"},
		{"2.5 not in [1, 2]", "true"},
		{`path("/a") in ["/a"]`, "true"},
		{`"/a" in [path("/a")]`, "true"},
		{`"/b" not in [path("/a")]`, "true"},
		{"[1] in [[1.0]]", "true"},
		{"1 in []", "false"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := Eval(tc.src, MapSymbols{}, TAny)
			if err != nil {
				t.Fatalf("Eval(%q): %v", tc.src, err)
			}
			if got := v.String(); got != tc.want {
				t.Fatalf("Eval(%q) = %s, want %s", tc.src, got, tc.want)
			}
		})
	}
}

// TestTypeForms pins the forms section 1.2.1 counts for each kind of type.
func TestTypeForms(t *testing.T) {
	for _, tc := range []struct {
		in   Type
		want string
	}{
		{TInt, "int"},
		{Unresolved(TInt).Type, "int"},
		{UnionOf(TInt, TString), "int, string"},
		{Unresolved(UnionOf(TInt, TString)).Type, "int, string"},
		{ListOf(TInt), "list[int]"},
		{ListOf(UnionOf(TInt, TFloat, TNull)), "list[float], list[int], list[nulltype]"},
		{UnionOf(ListOf(TInt), ListOf(TString)), "list[int], list[string]"},
		{ListOf(ListOf(UnionOf(TInt, TString))), "list[list[int]], list[list[string]]"},
	} {
		forms := typeForms(tc.in)
		if got := joinTypes(forms); got != tc.want {
			t.Errorf("typeForms(%s) = %s, want %s", tc.in, got, tc.want)
		}
		if hasForms(tc.in) != (len(forms) > 1) {
			t.Errorf("hasForms(%s) = %v, want %v", tc.in, hasForms(tc.in), len(forms) > 1)
		}
	}
}

// TestMemberwise_PastTheCombinationCap falls back to whole-type matching, which
// accepts a call every member fits and refuses one only some members fit.
func TestMemberwise_PastTheCombinationCap(t *testing.T) {
	members := []Type{TInt, TFloat, TString, TBool, TPath, ListOf(TInt), ListOf(TString), TRangeExpr, ListOf(TFloat)}
	wide := Unresolved(UnionOf(members...))
	syms := MapSymbols{"Param.W": wide, "Param.C": Unresolved(TBool), "Param.I": Unresolved(TInt), "Param.F": Unresolved(TFloat)}
	// 9 × 9 = 81 combinations, past maxFormCombinations. Section 1.2.1 would
	// accept it, since a run with two ints succeeds, but past the cap
	// whole-type matching requires every member to match and refuses it. No
	// real template has a union this wide.
	if _, err := Eval("Param.W + Param.W", syms, TAny); err == nil {
		t.Fatal("Param.W + Param.W: no error past the cap, want whole-type matching to refuse it")
	}
	// Within the cap the same union dispatches member-wise.
	v, err := Eval("Param.W + 1", syms, TAny)
	if err != nil {
		t.Fatalf("Param.W + 1: %v", err)
	}
	if got := v.Type.String(); got != "unresolved[float | int]" {
		t.Fatalf("Param.W + 1 type = %s, want unresolved[float | int]", got)
	}
	// A two-member union squared stays within the cap.
	v, err = Eval("(Param.I if Param.C else Param.F) * (Param.I if Param.C else Param.F)", syms, TAny)
	if err != nil {
		t.Fatalf("product: %v", err)
	}
	if got := v.Type.String(); got != "unresolved[float | int]" {
		t.Fatalf("product type = %s, want unresolved[float | int]", got)
	}
}

// TestMemberwise_OperationLimitIsReported checks that a member-wise call past
// the operation limit reports the limit, not a type error.
func TestMemberwise_OperationLimitIsReported(t *testing.T) {
	syms := unionSyms()
	for _, src := range []string{
		"len(Param.I if Param.C else Param.S) + len(Param.I if Param.C else Param.S)",
		"-(Param.I if Param.C else Param.S) + -(Param.I if Param.C else Param.S)",
		"((Param.I if Param.C else Param.S) + 1) + ((Param.I if Param.C else Param.S) + 1)",
	} {
		t.Run(src, func(t *testing.T) {
			_, err := Eval(src, syms, TAny, WithOperationLimit(1))
			if !errors.Is(err, errOperationLimit) {
				t.Fatalf("Eval(%q) with a limit of 1: err = %v, want the operation limit", src, err)
			}
		})
	}
}
