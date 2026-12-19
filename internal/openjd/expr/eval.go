// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"time"
)

// Symbols resolves the dotted names an expression references — Param.Frame,
// Task.Param.Chunk, Session.WorkingDirectory and the like.
//
// The package hardcodes no namespaces: the caller decides what is
// in scope, exactly as fmtstring.Scope does for base-spec format strings.
type Symbols interface {
	// Lookup returns the value bound to a fully qualified dotted name, and
	// whether it is bound at all.
	Lookup(name string) (Value, bool)
}

// MapSymbols is a Symbols backed by a map keyed on fully qualified dotted
// names, for example {"Param.Frame": Int(7)}. A nil MapSymbols is a valid
// empty table.
type MapSymbols map[string]Value

// Lookup implements Symbols.
func (m MapSymbols) Lookup(name string) (Value, bool) {
	v, ok := m[name]
	return v, ok
}

// Eval evaluates the parsed expression against syms, coercing the result to
// target. syms may be nil for an expression that references no symbols; pass
// TAny as the target to accept the expression's natural result type.
//
// The target guides implicit coercion (section 1.3.1). It applies here, at the
// boundary, and inside operator dispatch when a shape is matched. It propagates
// into a sub-expression from exactly four node kinds and no others — the
// package doc's forwarding table is the single statement of which, and of why
// each row is what it is; do not restate it here, and consult it rather than
// this comment when the question is whether some position takes a target.
// Section 1.3.1 leaves the question open, and the table's governing rule is
// that a node forwards only when its result is a sub-expression's value:
// propagating a string target into "Param.Count + 1" would concatenate its
// operands into "11" rather than adding them, and section 1.3.2's own example
// of "Count: {{ len(myList) }}" yielding "Count: 5" describes evaluating
// naturally and converting afterward.
func (e *Expression) Eval(syms Symbols, target Type, opts ...Option) (Value, error) {
	ec := newEvalCtx(e.src, syms, opts)
	if ec.limitErr != nil {
		return Value{}, ec.limitErr
	}
	// The target is threaded inward for the node kinds that forward it (see
	// evalNode); the boundary coercion below still applies to the result of the
	// whole expression, whether or not any node consumed the target.
	v, err := evalNode(e.root, ec, target, 0)
	if err != nil {
		return Value{}, err
	}
	return coerceTop(ec, e.src, e.root, v, target)
}

// coerceTop performs the top-level implicit coercion (section 1.2.3) that
// every public entry point (Expression.Eval, Eval, EvalWithMetrics,
// EvalForBalanceCheck) applies to the whole expression's result once
// evaluation finishes, and meters it exactly like any other construct: v is
// what evalNode's own allocation point already added to the live total, so it
// is released once coerce is done consuming it, and the coerced result is
// allocated fresh -- checked against the memory bound at that point, not
// left unchecked.
//
// This exists because section 1.2.3's range_expr -> list[int] conversion
// (coerce.go's coerceByListDestination) can turn a small live range_expr into
// an arbitrarily large list -- and this boundary coercion runs outside
// evalNode, after the single allocation point, so without this it would never
// be checked against WithMemoryLimit at all, only against the fixed and much
// larger maxElements floor (limits.go). See
// TestMemoryLimit_CatchesTopLevelCoercion.
func coerceTop(ec evalCtx, src string, root Node, v Value, target Type) (Value, error) {
	// A range_expr meeting a list[int] target expands, and nothing charges
	// for it: the result's own alloc below would catch it only after the
	// whole list had been built. See reserveRangeExprCoercion (rangeexpr.go).
	if err := reserveRangeExprCoercion(ec, v, target); err != nil {
		return Value{}, wrapAt(src, root.Pos(), err)
	}
	out, err := coerce(v, target)
	if err != nil {
		// The whole expression failed to meet its context's type, so blame the
		// expression's start rather than any operator inside it.
		return Value{}, wrapAt(src, root.Pos(), err)
	}
	ec.m.release(v) // rule 2: v is consumed by the top-level coercion
	if err := ec.m.alloc(out); err != nil {
		return Value{}, err
	}
	return out, nil
}

// Eval parses and evaluates src in one step. Prefer Parse plus Expression.Eval
// when the same expression is evaluated more than once.
func Eval(src string, syms Symbols, target Type, opts ...Option) (Value, error) {
	e, err := Parse(src)
	if err != nil {
		return Value{}, err
	}
	return e.Eval(syms, target, opts...)
}

// PathFormat selects the semantics the path type uses during evaluation.
//
// The specification makes this an evaluator setting rather than a property of
// the host. sqi parses templates server-side, so deriving it from the running
// machine would let one template expand into different tasks depending on
// which OS submitted it.
type PathFormat int

const (
	// PathPOSIX is Python's PurePosixPath. It is the default, which differs
	// from the specification's default of host-native: the spec names POSIX
	// as what template scope wants, "to ensure consistent behavior regardless
	// of the submission machine's OS", and template parsing is that scope.
	PathPOSIX PathFormat = iota
	// PathWindows is Python's PureWindowsPath.
	PathWindows
	// PathNative is the specification's own default: the host's semantics.
	// The worker selects it for host-context evaluation
	// (internal/worker/fmtres).
	PathNative
)

// resolve turns PathNative into a real flavor. Everything downstream sees
// POSIX or Windows and never has to ask again.
func (f PathFormat) resolve() PathFormat {
	if f != PathNative {
		return f
	}
	if runtime.GOOS == "windows" {
		return PathWindows
	}
	return PathPOSIX
}

// Option configures one evaluation.
//
// It is variadic so that a call needing no settings passes none, and so every
// setting, the section 1.3.9 and 1.3.10 limits included, shares one channel.
type Option func(*evalCtx)

// WithPathFormat selects the path semantics for this evaluation.
func WithPathFormat(f PathFormat) Option {
	return func(ec *evalCtx) { ec.pathFormat = f.resolve() }
}

// WithHostPathFormatUnknown evaluates a host-context expression before its
// worker host, and so its path format, is known (Expression Language, "Path
// Format" and "Progressive Expression Evaluation"). Every function that reads
// a string as a filesystem path (path(), apply_path_mapping() and with_number()
// on a string; see Shape.HostPathFormat) returns its result type unresolved,
// because the result depends on the format: C:\a\b is one component with
// POSIX semantics and three with Windows semantics. Type errors are still
// reported.
//
// It is a separate option, not a PathFormat value, because paths that do not
// come from such a call, such as a PATH job parameter, keep the format set by
// WithPathFormat.
func WithHostPathFormatUnknown() Option {
	return func(ec *evalCtx) { ec.hostPathFormatUnknown = true }
}

// WithPathMapping supplies the session's path-mapping rules to apply_path_mapping.
// Absent, apply_path_mapping passes its input through, normalized as a path
// value in the evaluation's flavor — passthrough means "no rule rewrote it",
// not "the text is returned verbatim", so '/a//b/' still comes back as the path
// "/a/b". The worker's host-context evaluation (internal/worker/fmtres)
// supplies the session's rules; no other production caller sets this.
func WithPathMapping(rules []PathMapRule) Option {
	return func(ec *evalCtx) { ec.pathMapping = rules }
}

// WithMemoryLimit bounds the live memory, in bytes, of the values one
// evaluation holds at once (section 1.3.9). It defaults to 100,000,000.
//
// There is no unlimited mode: a non-positive limit is a caller error, reported
// by Eval. A value that reads like "off" must not be off in a package reachable
// from POST /api/v1/jobs. Tests wanting effectively-unbounded evaluation pass a
// large number.
//
// limits.go's fixed bounds sit underneath this one and are not
// configurable, so raising this limit does not raise what a single operation may
// allocate: "'a' * 20000000" still fails on maxStringBytes with errTooLarge, not
// on errMemoryLimit.
func WithMemoryLimit(bytes int64) Option {
	return func(ec *evalCtx) {
		if bytes <= 0 {
			ec.limitErr = fmt.Errorf("memory limit must be positive, got %d", bytes)
			return
		}
		ec.m.memLimit = bytes
	}
}

// WithOperationLimit bounds the number of operations one evaluation may perform
// (section 1.3.10). It defaults to 10,000,000. A non-positive limit is a caller
// error, for the same reason WithMemoryLimit's is.
func WithOperationLimit(ops int64) Option {
	return func(ec *evalCtx) {
		if ops <= 0 {
			ec.limitErr = fmt.Errorf("operation limit must be positive, got %d", ops)
			return
		}
		ec.m.opLimit = ops
	}
}

// ErrDeadlineExceeded reports that an evaluation stopped because its
// wall-clock deadline passed.
//
// It is exported and distinct from every budget error. A budget
// error means the template asked for more than it is allowed and is therefore
// invalid; this means the server gave up, and the same template might well
// succeed on an idle machine. Callers that turn errors into HTTP status codes
// must be able to tell those apart structurally rather than by reading a
// message — see internal/api's submission handler, which maps this to 503 and
// every budget error to 422.
//
// The wrapped message adds how far past the deadline the check landed and
// nothing else ("... exceeded by 1.2s"). It must add information rather than
// restate this sentence: %w concatenates the two, and a 503 body shows the
// result verbatim.
var ErrDeadlineExceeded = errors.New("expr: evaluation deadline exceeded")

// WithDeadline sets an absolute wall-clock deadline for this evaluation.
//
// The zero time, the default, means no deadline and costs nothing: the
// meter short-circuits before reading any clock.
//
// It is absolute rather than a duration, so one deadline can span
// a whole request. An accepted template's expressions are walked twice (phase 1
// in ValidateWithOptions, phase 2 in checkExpressionsAtSubmit) across many
// evaluations, and a per-evaluation duration would let each one spend the full
// allowance.
func WithDeadline(t time.Time) Option {
	return func(ec *evalCtx) { ec.m.deadline = t }
}

// ErrCanceled reports that an evaluation stopped because the context passed
// with WithContext was done. The error also wraps the context's cause
// (context.Canceled, or context.DeadlineExceeded for a context that timed
// out), which is distinct from ErrDeadlineExceeded: that one is the
// evaluation's own wall-clock backstop.
var ErrCanceled = errors.New("expr: evaluation canceled")

// WithContext stops the evaluation once ctx is done, with an error wrapping
// ErrCanceled and the context's cause.
//
// The context is checked where the deadline is (see WithDeadline): on the
// first charge, every deadlineCheckInterval charges or operations after that,
// at every reservation, and from inside a regular-expression match. So a
// cancel lands within a bounded amount of work wherever it arrives, including
// in a match that charges nothing while it runs. A nil context, or one that
// can never be done, costs nothing.
//
// It is how a worker stops phase-3 evaluation when the task is canceled or
// times out: each expression is bounded, but an assignment can hold tens of
// thousands of them.
func WithContext(ctx context.Context) Option {
	return func(ec *evalCtx) {
		if ctx == nil || ctx.Done() == nil {
			return
		}
		ec.m.ctx = ctx
	}
}

// WithClock replaces the clock the deadline check reads. It exists for tests,
// which advance a fake clock rather than sleeping. Production never calls it;
// nil means time.Now.
func WithClock(now func() time.Time) Option {
	return func(ec *evalCtx) { ec.m.now = now }
}

// evalCtx is the state one evaluation threads through every node.
//
// evalCtx flows by value, so a counter stored as a plain field would be
// incremented on a copy and discarded when the callee returned: the counter
// would read near zero however much work an expression did, and every test
// written against it would pass. The operation and memory counters therefore
// live behind the pointer field m, which is what makes them accumulate.
type evalCtx struct {
	src        string
	syms       Symbols
	pathFormat PathFormat
	// hostPathFormatUnknown makes HostPathFormat shapes return unresolved
	// values; see WithHostPathFormatUnknown.
	hostPathFormatUnknown bool
	// pathMapping holds the session's path-mapping rules for apply_path_mapping.
	// Nil (the default) makes apply_path_mapping pass its input through, still
	// re-parsed as a path in pathFormat — see WithPathMapping.
	pathMapping []PathMapRule
	// m carries the section 1.3.9 and 1.3.10 budgets. It is a pointer because
	// evalCtx is copied at every call boundary -- see meter's doc comment.
	// newEvalCtx always sets it, so it is never nil during evaluation.
	m *meter
	// re caches the regular expressions this evaluation compiles, for the same
	// reason and by the same mechanism as m: a pointer, so a hit recorded deep
	// in a comprehension is visible to the next element. newEvalCtx always sets
	// it; a hand-built context that leaves it nil compiles uncached rather than
	// panicking. See reCache.
	re *reCache
	// limitErr records a caller error in the limit options, reported by Eval
	// rather than by panicking inside an Option closure.
	limitErr error
}

func newEvalCtx(src string, syms Symbols, opts []Option) evalCtx {
	if syms == nil {
		syms = MapSymbols(nil)
	}
	ec := evalCtx{src: src, syms: syms, pathFormat: PathPOSIX}
	ec.m = newMeter(defaultMemoryLimit, defaultOperationLimit)
	ec.re = &reCache{m: ec.m}
	for _, o := range opts {
		o(&ec)
	}
	return ec
}

// evalNode dispatches on node type, counting one level of evaluation recursion
// against maxEvalDepth on the way in.
//
// The parser's own depth guard does not cover this. A left-deep tree costs the
// parser no recursion at all — parseBinaryLevel and parseLogicalLevel build one
// in a loop — so "true or true or true or …" and "1 + 1 + 1 + …" parse happily
// at any length and then overflow the Go stack here, in evalBinary's and
// evalLogical's descent into their left operand. Without this guard both die
// with "fatal error: stack overflow" at a few hundred thousand operators,
// which is a runtime.throw that recover() cannot catch, so it has to be turned
// into a value before it happens. See maxEvalDepth.
//
// target is the type the surrounding context expects (section 1.3.1). It is
// forwarded only by the node kinds whose result is a sub-expression's value —
// see the forwarding table in evalCond, evalLogical and evalListLit. Nodes that
// compute a value pass TAny to their operands: propagating a string target into
// "Param.Count + 1" would concatenate its operands into "11" rather than adding
// them.
//
// Two conventions coexist for the depth argument a descent passes to this
// function. evalUnary, evalBinary, evalCompare, evalLogical, evalCond,
// evalListLit, evalIndex and evalSlice pass depth straight through, so each
// AST level costs exactly the one unit counted above. The Access arm below,
// evalCall's receiver and argument descents (call.go), and every descent in
// comp.go instead pass depth+1, so a chain of Access, Call or comprehension
// nodes costs two units per level rather than one — an "Access chain" ~5,000
// deep reaches maxEvalDepth where a subscript chain needs ~10,000. The split
// is not designed; it is harmless because the effect is conservative (it can
// only reject a legal-depth expression earlier, never let one past the point
// where the Go stack would be at risk), and unifying it touches three files'
// worth of recursion accounting for a property nothing depends on. Revisit it
// if the depth limit becomes configurable.
func evalNode(n Node, ec evalCtx, target Type, depth int) (Value, error) {
	if depth >= maxEvalDepth {
		return Value{}, errorAt(ec.src, n.Pos(), "this expression is nested too deeply to evaluate")
	}
	v, err := evalDispatch(n, ec, target, depth+1)
	if err != nil {
		return Value{}, err
	}
	// Section 1.3.9: this is the one place a value enters the live set. Every
	// construct below releases the children it consumed, so the running total
	// is what is live at this moment rather than what has been allocated in
	// total -- see the package's release discipline (meter.go).
	if err := ec.m.alloc(v); err != nil {
		return Value{}, err
	}
	return v, nil
}

// evalDispatch is evalNode's type switch, split out so that the depth check and
// the dispatch each stay under the repo's complexity cap. Call evalNode, never
// this: entering here does not count the frame.
//
// The five leaf literal kinds are peeled off into evalLiteral first to keep
// the switch under cyclop's cap; the literals need none of this function's
// parameters beyond n.
func evalDispatch(n Node, ec evalCtx, target Type, depth int) (Value, error) {
	if v, ok := evalLiteral(n); ok {
		return v, nil
	}
	switch v := n.(type) {
	case *Name:
		return evalName(v, ec)
	case *Unary:
		return evalUnary(v, ec, depth)
	case *Binary:
		return evalBinary(v, ec, depth)
	case *Compare:
		return evalCompare(v, ec, depth)
	case *Logical:
		return evalLogical(v, ec, target, depth)
	case *Cond:
		return evalCond(v, ec, target, depth)
	case *ListLit:
		return evalListLit(v, ec, target, depth)
	case *Index:
		return evalIndex(v, ec, depth)
	case *Slice:
		return evalSlice(v, ec, depth)
	case *ListComp:
		return evalListComp(v, ec, target, depth)
	case *Call:
		return evalCall(v, ec, depth)
	case *Access:
		return evalAccess(v, ec, depth)
	}
	return Value{}, errorAt(ec.src, n.Pos(), "internal error: cannot evaluate %T", n)
}

// evalAccess evaluates a bare property access, "X.Attr" with no call parens --
// e.g. "path('..b').suffixes". Split out of evalDispatch's own switch to keep
// that function under the repo's complexity cap.
//
// Unlike evalCall's own Access handling (call.go), which only ever sees an
// Access as a method call's receiver, this is the property-sugar path (section
// 1.3.3): X is produced by any general expression (Access is emitted only when
// the receiver is not a plain dotted Name, see ast.go), so recv is always
// allocated by evalNode below and must be released once evalProperty is done
// consuming it.
func evalAccess(v *Access, ec evalCtx, depth int) (Value, error) {
	recv, err := evalNode(v.X, ec, TAny, depth+1)
	if err != nil {
		return Value{}, err
	}
	out, err := evalProperty(recv, v.Attr, ec, v.Offset)
	if err != nil {
		return Value{}, err
	}
	ec.m.release(recv) // rule 2: the receiver, consumed by the property access
	return out, nil
}

// evalLiteral evaluates a leaf literal node. ok is false for any other node
// kind, so evalDispatch falls through to its own switch.
func evalLiteral(n Node) (v Value, ok bool) {
	switch lit := n.(type) {
	case *IntLit:
		return Int(lit.Val), true
	case *FloatLit:
		if lit.Text != "" {
			return floatRendered(lit.Val, lit.Text), true
		}
		return Float(lit.Val), true
	case *StringLit:
		return String(lit.Val), true
	case *BoolLit:
		return Bool(lit.Val), true
	case *NullLit:
		return Null(), true
	}
	return Value{}, false
}

// evalName evaluates a dotted name: a symbol, optionally followed by property
// accesses. See resolveName for why the split happens here rather than in the
// parser.
func evalName(n *Name, ec evalCtx) (Value, error) {
	r, ok := resolveName(n, ec.syms)
	if !ok {
		// Name the longest candidate: it is what the author wrote, and a
		// shorter prefix would misreport which part is unknown.
		return Value{}, nowhereAt(ec.src, n.Offset, "unknown symbol %q", n.String())
	}
	return evalProperties(r.Val, r.Rest, ec, n.Offset)
}

func evalUnary(n *Unary, ec evalCtx, depth int) (Value, error) {
	if lit, ok := n.X.(*IntLit); ok && n.Op == OpNeg && lit.Val == math.MinInt64 {
		// -(2**63): the result is the int64 minimum, which lit.Val already
		// holds. The negation is still one operation (section 1.3.10 rule 1).
		if err := ec.m.charge(1); err != nil {
			return Value{}, err
		}
		return Int(lit.Val), nil
	}
	x, err := evalNode(n.X, ec, TAny, depth)
	if err != nil {
		return Value{}, err
	}
	out, err := applyUnary(ec, n.Op, x)
	if err != nil {
		return Value{}, wrapAt(ec.src, n.Offset, err)
	}
	ec.m.release(x) // rule 2: the operand, consumed by applyUnary
	return out, nil
}

func evalBinary(n *Binary, ec evalCtx, depth int) (Value, error) {
	l, err := evalNode(n.L, ec, TAny, depth)
	if err != nil {
		return Value{}, err
	}
	r, err := evalNode(n.R, ec, TAny, depth)
	if err != nil {
		return Value{}, err
	}
	out, err := applyBinary(ec, n.Op, l, r)
	if err != nil {
		// n.Offset is the operator's own position, so the error blames the "+"
		// rather than the start of the expression.
		return Value{}, wrapAt(ec.src, n.Offset, err)
	}
	// rule 2: both operands, consumed by applyBinary. Safe to release the
	// exact values evalNode allocated -- applyBinary/callShape pass a freshly
	// built []Value{l, r} literal down to callShape's coercion loop, so a
	// widening coercion there mutates that temporary slice, never l or r
	// themselves (contrast evalCall, where the slice is the caller's own).
	ec.m.release(l)
	ec.m.release(r)
	return out, nil
}

// evalCompare evaluates a comparison chain (spec section 1.3.6). "1 < 2 < 3"
// means "1 < 2 and 2 < 3" with each intermediate value evaluated exactly once,
// so the loop carries the previous operand's value forward rather than
// re-evaluating its node. A false link stops the chain, leaving the remaining
// operands unevaluated. An unknown link stops it the same way; the spec states
// this rule only for a conditional expression, but a comparison chain
// short-circuits for the same reason and so needs the same treatment.
func evalCompare(n *Compare, ec evalCtx, depth int) (Value, error) {
	left, err := evalNode(n.Operands[0], ec, TAny, depth)
	if err != nil {
		return Value{}, err
	}
	for i, op := range n.Ops {
		right, err := evalNode(n.Operands[i+1], ec, TAny, depth)
		if err != nil {
			return Value{}, err
		}
		out, err := applyBinary(ec, op, left, right)
		if err != nil {
			// n.OpOffsets[i] is this link's own operator, not the chain's
			// first one (n.Offset) — a chain of three or more operators must
			// blame whichever link failed.
			return Value{}, wrapAt(ec.src, n.OpOffsets[i], err)
		}
		// rule 2: left has just been compared and is never touched again --
		// either it stops here for good, or (as "right") it is released below
		// in its own turn once its comparison is done. Released unconditionally
		// so every branch past this point inherits it.
		ec.m.release(left)
		// A link whose operands are not all known yields an unknown bool, so the
		// chain's outcome is unknown too. Stop here: the remaining operands
		// cannot change the answer, and evaluating them would only risk a
		// spurious error from a branch that may never run.
		if out.IsUnresolved() {
			ec.m.release(right) // rule 2: the chain stops here; right is discarded too
			if err := checkSkippedOperands(n.Operands[i+2:], ec, depth); err != nil {
				return Value{}, err
			}
			return Unresolved(TBool), nil
		}
		if out.Type.Code != CodeBool {
			return Value{}, wrapAt(ec.src, n.OpOffsets[i],
				fmt.Errorf("comparison operator %s did not produce a bool: %s", op, out.Type))
		}
		if !out.AsBool() {
			ec.m.release(right) // rule 2: the chain stops here; right is discarded too
			return Bool(false), nil
		}
		left = right
	}
	ec.m.release(left) // rule 2: the final operand, consumed by the chain completing
	return Bool(true), nil
}

// evalLogical implements "and" and "or" (spec section 2.1.6). They are
// short-circuiting and value-returning: they return one of their operands, not
// necessarily a bool. That is why they are not shapes in the operator table.
//
// When the left operand is not yet known, neither is which operand comes back,
// so the result is a placeholder over both types. The spec states this rule only
// for a conditional expression, but and/or short-circuit for the same reason and
// so need the same treatment.
func evalLogical(n *Logical, ec evalCtx, target Type, depth int) (Value, error) {
	left, err := evalNode(n.L, ec, target, depth)
	if err != nil {
		return Value{}, err
	}
	if left.IsUnresolved() {
		right, err := evalNode(n.R, ec, target, depth)
		if err != nil {
			if resolvesNowhere(err) {
				return Value{}, err
			}
			// The left operand is still reachable at runtime, so the expression
			// as a whole can still produce a value: report its type rather than
			// an error from a branch that may never be taken. A name that
			// resolves nowhere is the exception (above): every run that
			// reaches the right operand fails on it.
			ec.m.release(left) // rule 2: consumed to build the placeholder result below, not returned itself
			return Unresolved(left.Type), nil
		}
		ec.m.release(left)  // rule 2: consumed to build the union placeholder result
		ec.m.release(right) // rule 2: same
		return Unresolved(UnionOf(left.Type, right.Type)), nil
	}
	switch {
	case n.Op == OpAnd && !truthy(left):
		// pass-through: left is returned unchanged. evalNode already allocated
		// it when evaluating n.L; release it here so evalNode's own allocation
		// on the way out of this Logical node does not double-count it.
		ec.m.release(left)
		return left, nil
	case n.Op == OpOr && truthy(left):
		ec.m.release(left) // pass-through, same reasoning
		return left, nil
	}
	right, err := evalNode(n.R, ec, target, depth)
	if err != nil {
		return Value{}, err
	}
	ec.m.release(left)  // rule 2: the discarded operand -- short-circuiting did not apply, so left never surfaces
	ec.m.release(right) // pass-through: right IS the returned value; see the case above
	return right, nil
}

// truthy implements section 2.1.6's falsiness rule: only null and false are
// falsy. Unlike Python, 0, 0.0 and "" are all truthy, which is what makes
// "Param.X or 'fallback'" a null-coalescing operator rather than an
// empty-string test.
//
// A placeholder never reaches here: evalLogical handles it before asking.
func truthy(v Value) bool {
	switch v.Type.Code {
	case CodeNull:
		return false
	case CodeBool:
		return v.AsBool()
	}
	return true
}

// evalCond implements "<then> if <cond> else <else>" (spec section 1.3.5). The
// condition is evaluated first and must be a bool — there is no truthiness
// here, unlike and/or — and only the chosen branch is evaluated.
//
// When the condition is not yet known, the evaluator cannot tell which branch
// will run, so both are evaluated and their types combined. See condResult.
func evalCond(n *Cond, ec evalCtx, target Type, depth int) (Value, error) {
	cond, err := evalNode(n.If, ec, TBool, depth)
	if err != nil {
		return Value{}, err
	}
	if cond.IsUnresolved() {
		if !includes(cond.Type, CodeBool) {
			return Value{}, errorAt(ec.src, n.If.Pos(),
				"the condition of a conditional expression must be a bool, found %s", cond.Type)
		}
		out, err := condResult(n, ec, target, depth)
		if err != nil {
			return Value{}, err
		}
		ec.m.release(cond) // rule 2: consumed determining that the outcome is unresolved; condResult's own result is a fresh placeholder, never cond itself
		return out, nil
	}
	if cond.Type.Code != CodeBool {
		return Value{}, errorAt(ec.src, n.If.Pos(),
			"the condition of a conditional expression must be a bool, found %s", cond.Type)
	}
	ec.m.release(cond) // rule 2: the condition, consumed deciding which branch runs
	if cond.AsBool() {
		branch, err := evalNode(n.Then, ec, target, depth)
		if err != nil {
			return Value{}, err
		}
		// pass-through: branch is the returned value. evalNode already
		// allocated it evaluating n.Then; release it here so evalNode's own
		// allocation on the way out of this Cond node does not double-count it.
		ec.m.release(branch)
		return branch, nil
	}
	branch, err := evalNode(n.Else, ec, target, depth)
	if err != nil {
		return Value{}, err
	}
	ec.m.release(branch) // pass-through, same reasoning
	return branch, nil
}

// checkSkippedOperands evaluates the operands of a comparison chain after a
// link whose value is not known, which a run may never reach. Their failures are
// suppressed, as a skipped part's are, except a name that resolves nowhere
// (RFC 0005's "Names that Resolve Nowhere"), which every run reaching it fails
// on.
func checkSkippedOperands(operands []Node, ec evalCtx, depth int) error {
	for _, op := range operands {
		v, err := evalNode(op, ec, TAny, depth)
		if err != nil {
			if resolvesNowhere(err) {
				return err
			}
			continue
		}
		ec.m.release(v) // rule 2: evaluated only to check its names
	}
	return nil
}

// condResult evaluates both branches of a conditional whose condition is not yet
// known, per the spec's "Conditional Expressions with Unknown Conditions" rule.
//
// A branch that fails could never have produced a value at runtime either, so
// its error is suppressed and the other branch's type stands alone. Only when
// both fail is there a real error, and then it names both — a reader cannot
// tell which branch was meant.
func condResult(n *Cond, ec evalCtx, target Type, depth int) (Value, error) {
	thenVal, thenErr := evalNode(n.Then, ec, target, depth)
	elseVal, elseErr := evalNode(n.Else, ec, target, depth)
	// rule 2: whichever branch produced a value was allocated by evalNode
	// above, and every path below discards it in favor of a fresh placeholder
	// (Unresolved(...)) rather than returning it -- never pass-through.
	if thenErr == nil {
		ec.m.release(thenVal)
	}
	if elseErr == nil {
		ec.m.release(elseVal)
	}
	// A branch failure is suppressed unless it names something that does not
	// exist: every run taking that branch fails on it (RFC 0005's "Names that
	// Resolve Nowhere").
	switch {
	case resolvesNowhere(thenErr):
		return Value{}, thenErr
	case resolvesNowhere(elseErr):
		return Value{}, elseErr
	case thenErr == nil && elseErr == nil:
		return Unresolved(UnionOf(thenVal.Type, elseVal.Type)), nil
	case thenErr == nil:
		return Unresolved(thenVal.Type), nil
	case elseErr == nil:
		return Unresolved(elseVal.Type), nil
	}
	return Value{}, errorAt(ec.src, n.Offset,
		"both branches of this conditional expression fail: %v; and %v", thenErr, elseErr)
}
