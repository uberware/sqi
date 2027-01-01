// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import "strings"

// PathMapSourceFormat is the format of a path-mapping rule's SourcePath, the
// OpenJD pathmapping-1.0 "source_path_format" enum (URI is the EXPR extension's
// addition).
type PathMapSourceFormat int

const (
	// PathMapPOSIX matches SourcePath using POSIX path semantics.
	PathMapPOSIX PathMapSourceFormat = iota
	// PathMapWindows matches SourcePath using Windows path semantics
	// (case-insensitive, separator-insensitive — see applyFileRule).
	PathMapWindows
	// PathMapURI matches SourcePath by string prefix on a "/" path-segment
	// boundary, with no path normalization and a case-insensitive scheme and
	// authority — see applyURIRule.
	PathMapURI
)

// PathMapRule is one source→destination path-mapping rule. It mirrors the
// OpenJD pathmapping-1.0 schema but is independent of internal/worker/protocol,
// which this leaf package cannot import; internal/worker/fmtres translates a
// protocol.PathMapRule into this type at the injection boundary.
type PathMapRule struct {
	SourceFormat    PathMapSourceFormat
	SourcePath      string
	DestinationPath string
}

// mapPath applies rules to s and returns the mapped path text and true, or s
// unchanged and false when no rule matches (passthrough).
//
// dst is the flavor a POSIX or WINDOWS rule's destination and transferred
// remainder are rebuilt in (applyFileRule) — the evaluation's pathFormat, which
// is the worker's native flavor in the host context apply_path_mapping runs in.
// It is not a guarantee about this function's whole result: a URI rule
// (applyURIRule) and the no-match passthrough both return raw text, unparsed
// and unnormalized, so "s3://b/x" under a URI rule to "E:\dst" comes back
// containing a forward slash. What makes "the result is a path in dst" true is
// the wrapper, pathMappingFuncs' apply_path_mapping, which re-parses whatever
// this returns with boundedPath(…, ec.pathFormat). Callers wanting a path value
// must do the same rather than assume it.
//
// This is the OpenJD path-mapping algorithm (wiki How-Jobs-Are-Run §Path
// Mapping): of the rules that match, the one whose source has the most names
// ([PathMapRule.names]) is used; a WINDOWS rule over a POSIX one with as many;
// and the last of the rules whose sources name the same location.
func mapPath(s string, rules []PathMapRule, dst PathFormat) (string, bool) {
	mapped, found := "", false
	var best PathMapRule
	bestNames := 0
	for _, r := range rules {
		if r.SourcePath == "" {
			continue
		}
		out, ok := applyRule(s, r, dst)
		if !ok {
			continue
		}
		names := r.names()
		if found && (names < bestNames ||
			names == bestNames && best.SourceFormat == PathMapWindows && r.SourceFormat != PathMapWindows) {
			continue
		}
		mapped, found, best, bestNames = out, true, r, names
	}
	if found {
		return mapped, true
	}
	return s, false
}

// names counts the names of the rule's source as the specification does: each
// component after the start of the path is one, and the start is none for the
// POSIX root, one for a drive or for a URI's scheme and authority, and two for
// a UNC share. A URI's empty segments are names too. A URI is counted as one
// whatever the rule's format, because in a job without EXPR a URI rule is
// labeled POSIX; the slashes that end it are then ignored, as matching it does.
func (r PathMapRule) names() int {
	source := r.SourcePath
	if r.SourceFormat != PathMapURI {
		source = TrimURIPath(source)
	}
	if root, _, ok := splitURI(source); ok {
		return 1 + strings.Count(source[len(root):], "/")
	}
	if r.SourceFormat != PathMapWindows {
		return len(parsePath(r.SourcePath, PathPOSIX).comps)
	}
	p := parsePath(r.SourcePath, PathWindows)
	switch {
	case strings.HasPrefix(p.root, `\\`):
		return len(p.comps) + 2
	case strings.Contains(p.root, ":"):
		return len(p.comps) + 1
	}
	return len(p.comps)
}

// SameSource reports whether the sources of r and o name the same location,
// even if they spell it differently.
func (r PathMapRule) SameSource(o PathMapRule) bool {
	if r.SourcePath == "" || o.SourcePath == "" || r.names() != o.names() {
		return false
	}
	// Each way round: a WINDOWS source matches a share written with forward
	// slashes, which a POSIX one with backslashes does not.
	if _, ok := applyRule(o.SourcePath, r, PathPOSIX); ok {
		return true
	}
	_, ok := applyRule(r.SourcePath, o, PathPOSIX)
	return ok
}

// MapPath applies rules to s with the algorithm apply_path_mapping uses and
// reports whether a rule matched. A match is returned as a path in dst
// (PathNative is the host's flavor), rendered as apply_path_mapping's result
// is; with no match, s is returned byte for byte. internal/worker/fmtres maps
// base-spec PATH parameter values with it.
func MapPath(s string, rules []PathMapRule, dst PathFormat) (string, bool) {
	dst = dst.resolve()
	mapped, ok := mapPath(s, rules, dst)
	if !ok {
		return s, false
	}
	return Path(mapped, dst).String(), true
}

func applyRule(s string, r PathMapRule, dst PathFormat) (string, bool) {
	if r.SourceFormat == PathMapURI {
		return applyURIRule(s, r)
	}
	return applyFileRule(s, r, dst)
}

// applyFileRule matches a POSIX or WINDOWS source against s on component
// boundaries and, on a match, joins s's remainder components onto the
// destination in the dst flavor.
//
// The matching itself is relativeParts (funcspath.go), the same function
// is_relative_to/relative_to use to answer the identical question ("are
// other's parts a full prefix of p's, and what remains?"), rather than a
// second hand-written prefix loop beside it. The only thing this caller
// varies is the comparator: relativeParts takes an eq function, and this
// passes strings.EqualFold for a WINDOWS source (the Windows parser already
// accepts both separators, so separator-insensitivity falls out of
// parsePath itself) and byteEqual otherwise. This differs from the
// byte-exact, case-sensitive path equality (==) that relativeParts' other two
// callers always use: source matching and
// path equality are different operations, and eq is the one place that
// difference is expressed — relativeParts' other rules (the anchorless-other
// guard, the length check, the boundary trimming) are shared unchanged.
func applyFileRule(s string, r PathMapRule, dst PathFormat) (string, bool) {
	srcFlavor := PathPOSIX
	eq := byteEqual
	if r.SourceFormat == PathMapWindows {
		srcFlavor = PathWindows
		eq = strings.EqualFold
	}
	remainder, ok := relativeParts(parsePath(s, srcFlavor), parsePath(r.SourcePath, srcFlavor), eq)
	if !ok {
		return "", false
	}
	if IsURIPath(r.DestinationPath) {
		if len(remainder) == 0 {
			return r.DestinationPath, true
		}
		return JoinURI(r.DestinationPath, strings.Join(remainder, "/")), true
	}
	// parsedPath.parts() already returns a freshly built slice (it appends
	// into a []string literal rather than slicing p.comps directly), so its
	// backing array is not shared with the parsedPath it came from. But
	// relying on that invariant here — appending remainder straight onto the
	// value parts() hands back — would tie this call's safety to an
	// implementation detail of a function it does not control. Building a
	// fresh slice explicitly keeps this call correct regardless of how
	// parts() is implemented.
	dstParts := parsePath(r.DestinationPath, dst).parts()
	resultParts := make([]string, 0, len(dstParts)+len(remainder))
	resultParts = append(resultParts, dstParts...)
	resultParts = append(resultParts, remainder...)
	return pathFromParts(resultParts, dst).String(), true
}

// applyURIRule matches a URI source by string prefix on path boundaries (segment
// boundary at "/"), preserving the exact remaining URI text with no
// normalization (wiki §Path Mapping, "@extension EXPR — URI source paths"). The
// scheme and authority are one unit, compared whole and case-insensitively, so a
// source such as "s3://" or "file://" matches only an empty authority. The path
// compares exactly, empty segments included, so a source that ends in a slash
// matches only itself and paths with a second slash there; whoever makes a rule
// for a folder removes it ([TrimURIPath]). A source that is not a URI matches
// nothing.
func applyURIRule(s string, r PathMapRule) (string, bool) {
	srcRoot, _, srcIsURI := splitURI(r.SourcePath)
	root, _, isURI := splitURI(s)
	if !srcIsURI || !isURI || !strings.EqualFold(root, srcRoot) {
		return "", false
	}
	remainder, ok := strings.CutPrefix(s[len(root):], r.SourcePath[len(srcRoot):])
	if !ok {
		return "", false
	}
	if remainder == "" {
		return r.DestinationPath, true
	}
	if !strings.HasPrefix(remainder, "/") {
		return "", false
	}
	if IsURIPath(r.DestinationPath) {
		return JoinURI(r.DestinationPath, remainder[1:]), true
	}
	return strings.TrimRight(r.DestinationPath, "/") + remainder, true
}

// TrimURIPath returns a URI without the slashes that end its path, keeping
// those of its "://": "s3://b/p/" gives "s3://b/p" and "file:///" gives
// "file://". Any other text is returned unchanged.
func TrimURIPath(text string) string {
	root, _, ok := splitURI(text)
	if !ok {
		return text
	}
	return text[:len(root)+len(strings.TrimRight(text[len(root):], "/"))]
}

// JoinURI joins the relative path rel onto the URI root, whose path may end in
// slashes. A root that is only a scheme ("gs://") leaves the authority to rel,
// except that a file URI's is empty: "file://" and "srv/a" give "file:///srv/a".
func JoinURI(root, rel string) string {
	if scheme, ok := strings.CutSuffix(root, "://"); ok && !strings.EqualFold(scheme, "file") {
		return root + rel
	}
	return TrimURIPath(root) + "/" + rel
}

// pathMappingFuncs is the group holding the single host-context function
// apply_path_mapping, co-located with the engine it wraps and kept separate
// from pathFuncs (see funcs.go's mergeFuncs).
//
// There is no leaf-level host-context gate: the function is always resolvable
// and, with no rules, passes through. Host-context availability (the function is
// valid only in @fmtstring[host] scopes) is enforced by internal/openjd's
// template checker, the only layer with a scope model, which uses
// Expression.CallsAny and Expression.CalledFunctions to spot the call.
//
// Cost: apply_path_mapping walks the rule list and matches/rewrites its
// argument against each source path, which is rule 3's "processes a string or
// path value" applied to that argument — so Cost{ArgBytes: {0}} on its one row,
// charging the input text being mapped, consistent with every other row in this
// package that processes a single string/path argument (funcspath.go's
// ArgBytes-on-input rows).
//
// This charge has no oracle coverage: scripts/expr-oracle.py invokes the
// reference with only `src` and `target_type` (see its own doc), and the
// reference's evaluate_with_metrics takes no host context, so there is no
// channel for session path-mapping rules and apply_path_mapping is not
// resolvable through the oracle's entry point (it raises "Unknown function:
// 'apply_path_mapping'"). The charge is pinned by unit test alone
// (cost_misc_internal_test.go's TestOperationCount_ApplyPathMapping).
var pathMappingFuncs = map[string][]Shape{
	"apply_path_mapping": {
		{Params: []Type{TString}, Ret: TPath, Cost: Cost{ArgBytes: []int{0}}, HostPathFormat: true, FnCtx: func(ec evalCtx, args []Value) (Value, error) {
			mapped, _ := mapPath(args[0].AsStr(), ec.pathMapping, ec.pathFormat)
			return boundedPath(mapped, ec.pathFormat)
		}},
	},
}
