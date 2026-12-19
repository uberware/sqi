// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestDispatchHasOneGatedPath is the completeness guard behind exprCapsBlock.
// The EXPR cap gate lives in judgeRow, which protects exactly one path to a
// worker: leaseBatch -> leaseWalk.walk -> walkRows -> drainRow -> leaseTask ->
// buildAssignMsg (drainRow also reaches leaseTask through revisitDeferred, for
// the tasks of the same row it set aside), where walkRows drains only a row
// judgeRow passed, and
// leaseBatch is reached through selectLeaseBatch or selectLeaseBatchVerdict. A
// second dispatch path would hand out EXPR assignments without consulting a
// worker's advertised caps, and every test in exprcaps_test.go would still
// pass because they all drive the first path.
//
// It asserts two things and fails on an empty result:
//
//  1. buildAssignMsg, the only production function that builds a
//     protocol.AssignMsg, is called from exactly three production functions; and
//  2. the one that delivers it is leaseTask, reached only through drainRow
//     (directly, or through revisitDeferred, which only drainRow calls) from
//     leaseWalk.walkRows, which also calls judgeRow and is itself called only by
//     leaseWalk.walk, called only by leaseBatch, which selectLeaseBatch and
//     selectLeaseBatchVerdict call.
//
// A new dispatch path must pass the same gate, and this test is then extended
// to name it.
func TestDispatchHasOneGatedPath(t *testing.T) {
	callers := productionCallersOf(t, "buildAssignMsg")
	if len(callers) == 0 {
		t.Fatal("found no production caller of buildAssignMsg: this guard has stopped " +
			"guarding anything (renamed function? changed package layout?)")
	}
	// BuildAssignPayload is seam.go's export of the same two production steps,
	// which lets the preset test harness (internal/presettest) call the
	// production path. storageRootBlock is the unschedulable sweep's check of a
	// worker's storage roots: it builds the message and discards it. Neither is
	// a second dispatch path; leaseTask is the only production entry.
	want := []string{"BuildAssignPayload", "leaseTask", "storageRootBlock"}
	if !slices.Equal(slices.Sorted(slices.Values(callers)), want) {
		t.Fatalf("buildAssignMsg is called from %v; want exactly %v.\n"+
			"leaseTask is the production dispatch path, BuildAssignPayload (seam.go) is its\n"+
			"test harness export, and storageRootBlock only reads the result. Every path that hands an assignment to a worker must first pass the EXPR "+
			"capability gate in judgeRow (leasewalk.go), or a worker whose advertised "+
			"EXPR caps are below this server's is given work it cannot run", callers, want)
	}

	if drains := productionCallersOf(t, "leaseTask"); !slices.Equal(slices.Sorted(slices.Values(drains)),
		[]string{"drainRow", "revisitDeferred"}) {
		t.Fatalf("leaseTask is called from %v; want exactly [drainRow revisitDeferred]: drainRow "+
			"drains only rows the gate passed, and revisitDeferred only the tasks drainRow set "+
			"aside, so the gate cannot be bypassed", drains)
	}
	if revisits := productionCallersOf(t, "revisitDeferred"); len(revisits) != 1 || revisits[0] != "drainRow" {
		t.Fatalf("revisitDeferred is called from %v; want exactly [drainRow], so it leases "+
			"only tasks of a row the gate passed", revisits)
	}
	if walks := productionCallersOf(t, "drainRow"); len(walks) != 1 || walks[0] != "walkRows" {
		t.Fatalf("drainRow is called from %v; want exactly [walkRows], which "+
			"drains a row only after judgeRow passed it", walks)
	}
	if gates := productionCallersOf(t, "judgeRow"); len(gates) != 1 || gates[0] != "walkRows" {
		t.Fatalf("judgeRow is called from %v; want exactly [walkRows], the same "+
			"function that drains the rows it passes, so the gate cannot be bypassed", gates)
	}
	if runs := productionCallersOf(t, "walkRows"); len(runs) != 1 || runs[0] != "walk" {
		t.Fatalf("leaseWalk.walkRows is called from %v; want exactly [walk]", runs)
	}
	if runs := productionCallersOf(t, "walk"); len(runs) != 1 || runs[0] != "leaseBatch" {
		t.Fatalf("leaseWalk.walk is called from %v; want exactly [leaseBatch]", runs)
	}
	if runs := productionCallersOf(t, "leaseBatch"); !slices.Equal(slices.Sorted(slices.Values(runs)),
		[]string{"selectLeaseBatch", "selectLeaseBatchVerdict"}) {
		t.Fatalf("leaseBatch is called from %v; want exactly [selectLeaseBatch selectLeaseBatchVerdict]", runs)
	}

	// The unschedulable sweep must consult the same gates, or a task no worker
	// may be given sits ready with nothing said about it. Both cross-binary gates,
	// the EXPR caps (exprcaps.go) and the worker-enforced extensions (extcaps.go),
	// are reached only through workerCompatBlock, so the bound and the explanation
	// consult the same set.
	for _, gate := range []string{"exprCapsBlock", "workerExtensionBlock"} {
		if blocked := productionCallersOf(t, gate); len(blocked) != 1 || blocked[0] != "workerCompatBlock" {
			t.Fatalf("%s is called from %v; want exactly [workerCompatBlock], which runs every "+
				"cross-binary gate for both of its callers", gate, blocked)
		}
	}
	// couldRun (couldrun.go) is the third caller: a load-independent capability
	// check for capacity demand. It hands nothing to a worker, so it is not a
	// dispatch path, but it must agree with the lease path on what a worker's
	// binary can run, so it reaches the gates through the same function. The
	// sweep tests its workers in firstEligibleWorker, which only
	// evaluateSchedulabilityWith calls.
	if blocked := productionCallersOf(t, "workerCompatBlock"); !slices.Equal(slices.Sorted(slices.Values(blocked)),
		[]string{"couldRun", "firstEligibleWorker", "judgeRow"}) {
		t.Fatalf("workerCompatBlock is called from %v; want exactly [couldRun "+
			"firstEligibleWorker judgeRow]: judgeRow is the bound, firstEligibleWorker "+
			"is what the operator sees, couldRun is the capacity-demand capability check", blocked)
	}
	if sweep := productionCallersOf(t, "firstEligibleWorker"); !slices.Equal(sweep, []string{"evaluateSchedulabilityWith"}) {
		t.Fatalf("firstEligibleWorker is called from %v; want exactly [evaluateSchedulabilityWith]", sweep)
	}

	// openjd.WorkerExprShortfall is the single implementation of the
	// comparisons (the REST API calls it too, to show the verdict on the
	// worker), reached in this package through workerExprShortfall.
	// newLeaseWalk computes it once per walk, firstEligibleWorker computes it
	// per worker, warnOnExprCapShortfall computes it for a diagnostic warning
	// only, and couldRun passes the result to workerCompatBlock. All four go
	// through this accessor.
	if short := productionCallersOf(t, "workerExprShortfall"); len(short) != 4 ||
		!slices.Contains(short, "newLeaseWalk") || !slices.Contains(short, "firstEligibleWorker") ||
		!slices.Contains(short, "warnOnExprCapShortfall") || !slices.Contains(short, "couldRun") {
		t.Fatalf("workerExprShortfall is called from %v; want exactly [newLeaseWalk "+
			"firstEligibleWorker warnOnExprCapShortfall couldRun] -- a call site that computes its own "+
			"comparison instead is a second implementation that can drift", short)
	}
	if raw := productionCallersOf(t, "WorkerExprShortfall"); len(raw) != 1 ||
		!slices.Contains(raw, "workerExprShortfall") {
		t.Fatalf("openjd.WorkerExprShortfall is called from %v; want exactly [workerExprShortfall] -- "+
			"every caller reaches the comparison through that accessor", raw)
	}
}

// productionCallersOf returns the names of the non-test functions in this
// package that call name, sorted by first appearance and de-duplicated.
func productionCallersOf(t *testing.T, name string) []string {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	var callers []string
	seen := map[string]bool{}
	for _, e := range entries {
		// Skip "._" files: macOS AppleDouble sidecars sit beside the sources on
		// some volumes and are not Go.
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") ||
			strings.HasSuffix(e.Name(), "_test.go") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if calleeName(call.Fun) == name && !seen[fn.Name.Name] {
					seen[fn.Name.Name] = true
					callers = append(callers, fn.Name.Name)
				}
				return true
			})
		}
	}
	return callers
}

// calleeName returns the function name a call expression targets, for both
// plain calls (f()) and method/selector calls (s.f()).
func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}
