// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"slices"
	"strings"
)

// Op identifies an operator. The same value names an operator in the tree and
// keys the dispatch tables in ops.go, so there is one operator vocabulary
// rather than two that can drift.
type Op int

// The operator constants. Each names one operator that a tree node can
// carry.
const (
	OpAdd Op = iota
	OpSub
	OpMul
	OpDiv
	OpFloorDiv
	OpMod
	OpPow
	OpNeg
	OpPos
	OpNot
	OpAnd
	OpOr
	OpLt
	OpGt
	OpLe
	OpGe
	OpEq
	OpNe
	OpIn
	OpNotIn
)

var opNames = map[Op]string{
	OpAdd:      "+",
	OpSub:      "-",
	OpMul:      "*",
	OpDiv:      "/",
	OpFloorDiv: "//",
	OpMod:      "%",
	OpPow:      "**",
	OpNeg:      "-",
	OpPos:      "+",
	OpNot:      "not",
	OpAnd:      "and",
	OpOr:       "or",
	OpLt:       "<",
	OpGt:       ">",
	OpLe:       "<=",
	OpGe:       ">=",
	OpEq:       "==",
	OpNe:       "!=",
	OpIn:       "in",
	OpNotIn:    "not in",
}

func (o Op) String() string {
	if name, ok := opNames[o]; ok {
		return name
	}
	return "unknown operator"
}

// Node is one node in a parsed expression tree.
//
// Every node records the byte offset in the source it came from, so an
// evaluation error can blame the operator that failed rather than the start of
// the expression. For an operation node the offset is the operator's own.
type Node interface {
	// Pos returns the byte offset in the source where this node begins.
	Pos() int
	node()
}

// IntLit is an integer literal.
type IntLit struct {
	Offset int
	// Val is math.MinInt64 only for the literal 2**63, which the parser
	// accepts only as the direct operand of a unary minus; evalUnary returns it
	// as the negation's result (EXPR section 2.1.1).
	Val int64
}

// FloatLit is a floating-point literal.
type FloatLit struct {
	Offset int
	Val    float64
	// Text is the literal as written, which the value renders as while it is
	// copied unchanged (Expression Language §1.3.4). It is empty for a literal
	// written with an underscore separator or a point with no digit on one
	// side, which renders as Python's repr (floatLiteralText).
	Text string
}

// StringLit is a string literal, with escape sequences already expanded.
type StringLit struct {
	Offset int
	Val    string
}

// BoolLit is True/true or False/false (spec sections 1.1.1 and 1.1.4).
type BoolLit struct {
	Offset int
	Val    bool
}

// NullLit is None or null (spec sections 1.1.1 and 1.1.4).
type NullLit struct {
	Offset int
}

// Name is a dotted value reference such as Param.Foo or Task.Param.Frame.
// Parts holds the dot-separated segments in order and is never empty.
type Name struct {
	Offset int
	Parts  []string
}

// String returns the fully qualified dotted name.
func (n *Name) String() string { return strings.Join(n.Parts, ".") }

// Unary is a prefix operation: OpNeg, OpPos or OpNot.
type Unary struct {
	Offset int
	Op     Op
	X      Node
}

// Binary is an arithmetic, string or comparison operation whose behavior
// comes from the dispatch table in ops.go.
type Binary struct {
	Offset int
	Op     Op
	L, R   Node
}

// Compare is a comparison chain (spec section 1.3.6). "1 < 2 < 3" holds three
// operands and two operators; len(Operands) is always len(Ops)+1. Chains are
// one node rather than nested Binary nodes because each intermediate value
// must be evaluated exactly once.
//
// OpOffsets holds the byte offset of each operator in Ops, in order, so
// len(OpOffsets) is always len(Ops) too: OpOffsets[i] is where Ops[i] sits in
// the source, letting the evaluator blame the specific link in the chain that
// failed rather than the chain's first operator.
type Compare struct {
	// Offset is the byte offset of the first comparison operator in the
	// chain. It is what Pos() returns and is unrelated to which link, if any,
	// fails during evaluation — see OpOffsets for that.
	Offset    int
	Ops       []Op
	Operands  []Node
	OpOffsets []int
}

// Logical is "and" or "or" (spec section 2.1.6). These are not in the
// dispatch table: they short-circuit and return one of their operands rather
// than a bool, so they cannot be expressed as a Shape with a fixed return type.
type Logical struct {
	Offset int
	Op     Op
	L, R   Node
}

// Cond is the conditional expression "Then if If else Else"
// (spec section 1.3.5).
type Cond struct {
	Offset         int
	Then, If, Else Node
}

// ListLit is a list literal (spec section 1.1.2). Elems is empty for "[]",
// whose type is list[nulltype] (section 1.2.6).
type ListLit struct {
	// Offset is the byte offset of the opening "[".
	Offset int
	Elems  []Node
}

// Index is a subscript, "X[Idx]" (spec section 2.1.7).
type Index struct {
	// Offset is the byte offset of the "[", so an out-of-bounds error blames
	// the subscript rather than the start of the expression.
	Offset int
	X, Idx Node
}

// Slice is a slice, "X[Start:Stop:Step]" (spec sections 1.3.8 and 2.1.8).
//
// An absent component is nil, which is distinct from an explicit one: section
// 1.3.8 defaults start to 0 or to the end and stop to the length or to
// -length-1, depending on the sign of the step, so a zero value could not carry
// the distinction.
type Slice struct {
	// Offset is the byte offset of the "[".
	Offset int
	X      Node
	Start  Node
	Stop   Node
	Step   Node
}

// ListComp is a list comprehension (spec section 1.3.7):
// "[" Elem "for" Var "in" Iter ("if" Cond)? "]".
//
// Cond is nil when the comprehension has no filter. Section 1.3.7 permits
// exactly one filter and no second "for" — Python's multi-generator form is
// rejected by the parser, not represented here.
type ListComp struct {
	// Offset is the byte offset of the opening "[".
	Offset int
	Elem   Node
	// Var is the loop variable, which section 1.3.7 requires to be a
	// <UserIdentifier> so it cannot shadow a spec-defined symbol like Param.
	Var string
	// VarOffset is where Var sits in the source, so a shadowing error blames
	// the variable rather than the opening bracket.
	VarOffset int
	Iter      Node
	Cond      Node
}

// Access is a property access, "X.Attr" (spec section 1.3.3, where a property
// p resolves to the function __property_p__).
//
// It is produced only when the receiver is not a Name — "[1,2].len" or
// "(x).y". A dotted name keeps all its segments inside one Name node, and
// resolution splits it, so "Param.File.stem" produces no Access.
type Access struct {
	// Offset is the byte offset of the ".".
	Offset int
	X      Node
	Attr   string
}

// Call is a call, "Callee(Args...)" (spec section 1.3.3).
//
// Callee carries the un-split callee: a Name whose segments resolution walks,
// or an Access whose X is the receiver. Which of those it is decides whether
// section 1.2.4's receiver coercion restriction applies, so the distinction
// must survive parsing rather than being desugared away here.
type Call struct {
	// Offset is the byte offset of the "(".
	Offset int
	Callee Node
	Args   []Node
}

// Pos returns the byte offset in the source where this literal begins.
func (n *IntLit) Pos() int { return n.Offset }

// Pos returns the byte offset in the source where this literal begins.
func (n *FloatLit) Pos() int { return n.Offset }

// Pos returns the byte offset in the source where this literal begins.
func (n *StringLit) Pos() int { return n.Offset }

// Pos returns the byte offset in the source where this literal begins.
func (n *BoolLit) Pos() int { return n.Offset }

// Pos returns the byte offset in the source where this literal begins.
func (n *NullLit) Pos() int { return n.Offset }

// Pos returns the byte offset in the source where this name begins.
func (n *Name) Pos() int { return n.Offset }

// Pos returns the byte offset of this unary operation's operator.
func (n *Unary) Pos() int { return n.Offset }

// Pos returns the byte offset of this binary operation's operator.
func (n *Binary) Pos() int { return n.Offset }

// Pos returns the byte offset of this comparison chain's first operator.
func (n *Compare) Pos() int { return n.Offset }

// Pos returns the byte offset of this logical operation's operator.
func (n *Logical) Pos() int { return n.Offset }

// Pos returns the byte offset of this conditional expression's "if".
func (n *Cond) Pos() int { return n.Offset }

// Pos returns the byte offset of this list literal's opening bracket.
func (n *ListLit) Pos() int { return n.Offset }

// Pos returns the byte offset of this subscript's opening bracket.
func (n *Index) Pos() int { return n.Offset }

// Pos returns the byte offset of this slice's opening bracket.
func (n *Slice) Pos() int { return n.Offset }

// Pos returns the byte offset of this comprehension's opening bracket.
func (n *ListComp) Pos() int { return n.Offset }

// Pos returns the byte offset of this property access's dot.
func (n *Access) Pos() int { return n.Offset }

// Pos returns the byte offset of this call's opening parenthesis.
func (n *Call) Pos() int { return n.Offset }

func (*IntLit) node()    {}
func (*FloatLit) node()  {}
func (*StringLit) node() {}
func (*BoolLit) node()   {}
func (*NullLit) node()   {}
func (*Name) node()      {}
func (*Unary) node()     {}
func (*Binary) node()    {}
func (*Compare) node()   {}
func (*Logical) node()   {}
func (*Cond) node()      {}
func (*ListLit) node()   {}
func (*Index) node()     {}
func (*Slice) node()     {}
func (*ListComp) node()  {}
func (*Access) node()    {}
func (*Call) node()      {}

// loopScope is the chain of comprehension loop variables bound at a node, one
// link per enclosing ListComp, innermost first.
//
// It is a persistent linked list rather than a slice because the walk below is
// a DFS over an explicit stack: several pending frames hold scopes that share a
// tail, and a linked list lets a frame keep its own scope without copying.
// A nil *loopScope is the empty scope, so the zero walkCtx needs no
// construction.
type loopScope struct {
	name   string
	parent *loopScope
}

// binds reports whether name is one of the loop variables in scope.
func (s *loopScope) binds(name string) bool {
	for ; s != nil; s = s.parent {
		if s.name == name {
			return true
		}
	}
	return false
}

// walkCtx is what a node's position in the tree says about it, as opposed to
// what the node itself says. Both facts here are invisible from the node alone
// and are exactly what Expression.Names needs to answer the spec's
// accessed_symbols question.
type walkCtx struct {
	// scope are the comprehension loop variables bound at this node. A
	// comprehension's element expression and filter are inside its own loop
	// variable's scope; its iterable is not, because the iterable is evaluated
	// before the variable exists — which is why "[x for x in x]" references an
	// external x.
	scope *loopScope
	// callee is set on the node in a Call's callee position, whose trailing
	// segment names the function or method rather than a symbol.
	callee bool
}

// initialWalkStack is the walk stack's starting capacity: deep enough that a
// typical template expression never reallocates, small enough to be free.
const initialWalkStack = 16

// walkFrame pairs a node with the context it was reached in.
type walkFrame struct {
	n   Node
	ctx walkCtx
}

// walk calls fn for n and every node beneath it, parents before children and
// siblings left to right, passing each node the walkCtx its position gives it.
//
// It is iterative, with an explicit stack, because a recursive walk is
// unbounded: the parser and the evaluator both carry depth bounds (limits.go's
// maxParseDepth and maxEvalDepth) because exhausting the Go stack is a
// runtime.throw that recover() cannot catch, and a recursive walk over
// 10,000,000 operators kills the process with "fatal error: stack overflow".
// The template checker walks every expression in a template.
//
// A depth bound would be wrong here. The parser and the evaluator bound their
// recursion because they need to reject hostile source, and both already
// return errors. Walking a tree that has already parsed cannot fail on
// anything: every node came from the bounded parser, Names returns []string
// with no error channel, and a bound would therefore have to either truncate
// the name set or panic. An explicit stack removes the failure mode.
//
// The stack is LIFO, so children are pushed in reverse to keep left-to-right
// order. Nothing depends on that order (Names sorts its result).
func walk(n Node, fn func(Node, walkCtx)) {
	walkUntil(n, func(n Node, ctx walkCtx) bool {
		fn(n, ctx)
		return false
	})
}

// walkUntil is walk with early termination: it stops the moment fn returns
// true, and reports whether that happened. walk is the never-true case of it,
// expressed that way so the two cannot drift on visit order or on the walkCtx a
// position carries -- there is one traversal in this package, not two.
//
// It exists for a membership question, which is what the template checker
// asks of an expression ("does this call a host-only function?").
// Answering it by collecting Expression.CalledFunctions()'s whole sorted,
// de-duplicated set walks every node regardless, allocates a map and a slice,
// and sorts -- once per expression, on the submission path. See CallsAny.
func walkUntil(n Node, fn func(Node, walkCtx) bool) bool {
	if n == nil {
		return false
	}
	// Capacity up front rather than growing from one: the stack is filled by
	// append, and starting at a single frame makes even a small tree pay three
	// reallocations to reach a depth almost no expression exceeds.
	stack := make([]walkFrame, 1, initialWalkStack)
	stack[0] = walkFrame{n: n}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if fn(cur.n, cur.ctx) {
			return true
		}
		stack = pushChildren(stack, cur)
	}
	return false
}

// pushChildren appends f's child frames to a walk stack in reverse source
// order, so that popping them yields the leftmost child first. A nil child — an
// absent slice component, which section 1.3.8 distinguishes from an explicit
// zero — is skipped rather than pushed, since the caller's fn must never be
// handed one.
//
// Each node kind names its own children, and the two whose children do not all
// share the parent's context — ListComp and Call — say why inline. A child is
// never itself a callee unless its parent is a Call, so the flag is dropped
// here and re-set only on a Call's callee.
//
// It appends straight onto the stack: building a per-node slice of child
// frames and reversing it would cost one heap allocation for every node
// visited, on a walk the checker runs over every expression in a template.
func pushChildren(stack []walkFrame, f walkFrame) []walkFrame {
	here := walkCtx{scope: f.ctx.scope}
	switch v := f.n.(type) {
	case *Unary:
		return pushRev(stack, here, v.X)
	case *Binary:
		return pushRev(stack, here, v.L, v.R)
	case *Logical:
		return pushRev(stack, here, v.L, v.R)
	case *Cond:
		return pushRev(stack, here, v.Then, v.If, v.Else)
	case *Compare:
		return pushRev(stack, here, v.Operands...)
	case *ListLit:
		return pushRev(stack, here, v.Elems...)
	case *Index:
		return pushRev(stack, here, v.X, v.Idx)
	case *Slice:
		return pushRev(stack, here, v.X, v.Start, v.Stop, v.Step)
	case *ListComp:
		// The loop variable is bound in the element expression and in the
		// filter, and not in the iterable, which section 1.3.7 evaluates before
		// the variable exists. Pushed last-child-first: Cond, Iter, Elem.
		inner := walkCtx{scope: &loopScope{name: v.Var, parent: f.ctx.scope}}
		stack = pushRev(stack, inner, v.Cond)
		stack = pushRev(stack, here, v.Iter)
		return pushRev(stack, inner, v.Elem)
	case *Access:
		return pushRev(stack, here, v.X)
	case *Call:
		// The callee's trailing segment is a function or method name rather
		// than part of a symbol (section 1.3.3); the arguments are ordinary
		// sub-expressions. Pushed last-child-first: the arguments, then the
		// callee.
		stack = pushRev(stack, here, v.Args...)
		return pushRev(stack, walkCtx{scope: f.ctx.scope, callee: true}, v.Callee)
	}
	return stack
}

// pushRev appends nodes to a walk stack in reverse order, each in ctx, skipping
// nils.
func pushRev(stack []walkFrame, ctx walkCtx, nodes ...Node) []walkFrame {
	for _, n := range slices.Backward(nodes) {
		if n != nil {
			stack = append(stack, walkFrame{n: n, ctx: ctx})
		}
	}
	return stack
}
