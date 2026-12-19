// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"testing"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/worker/fmtres"
)

// TestWorkerExprShortfall_Table exercises the comparison at its boundary.
// Equality passes: the relation is worker >= server, so a worker configured to
// exactly the server's value can run everything the server accepted.
func TestWorkerExprShortfall_Table(t *testing.T) {
	srv := ExprLimits{
		SubmissionOperations:  5_000,
		SubmissionMemoryBytes: 500_000,
		TemplatePositions:     5_000,
		TemplateRetainedBytes: 5_000_000,
	}
	exact := store.WorkerExprLimits{
		OperationLimit:          5_000,
		MemoryLimit:             500_000,
		AssignmentPositions:     5_000,
		AssignmentRetainedBytes: 5_000_000,
		LetRetainedBytes:        5_000_000,
	}
	with := func(f func(*store.WorkerExprLimits)) store.WorkerExprLimits {
		c := exact
		f(&c)
		return c
	}

	tests := []struct {
		name  string
		caps  store.WorkerExprLimits
		short bool
	}{
		{"exactly equal in every dimension is not a shortfall", exact, false},
		{"one operation below", with(func(c *store.WorkerExprLimits) { c.OperationLimit = 4_999 }), true},
		{"one live byte below", with(func(c *store.WorkerExprLimits) { c.MemoryLimit = 499_999 }), true},
		{"one position below", with(func(c *store.WorkerExprLimits) { c.AssignmentPositions = 4_999 }), true},
		{"one retained byte below", with(func(c *store.WorkerExprLimits) { c.AssignmentRetainedBytes = 4_999_999 }), true},
		{"one let-retained byte below", with(func(c *store.WorkerExprLimits) { c.LetRetainedBytes = 4_999_999 }), true},
		{"above in every dimension", store.WorkerExprLimits{
			OperationLimit:          6_000,
			MemoryLimit:             600_000,
			AssignmentPositions:     6_000,
			AssignmentRetainedBytes: 6_000_000,
			LetRetainedBytes:        6_000_000,
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := WorkerExprShortfall(tc.caps, srv)
			if tc.short && got == "" {
				t.Fatal("want a shortfall, got none")
			}
			if !tc.short && got != "" {
				t.Fatalf("want no shortfall, got %q", got)
			}
		})
	}
}

// TestWorkerExprShortfall_TextIsStable pins the refusal text byte for byte: the
// scheduler writes it onto tasks and the API shows it on the worker, so a
// rewording is a visible change in both places.
func TestWorkerExprShortfall_TextIsStable(t *testing.T) {
	got := WorkerExprShortfall(store.WorkerExprLimits{OperationLimit: 5_000},
		ExprLimits{SubmissionOperations: 10_000}.Normalized())
	want := "worker EXPR limits are tighter than this server's: it allows 5000 operations per " +
		"expression evaluation but this server accepts expressions costing up to 10000 " +
		"(expr.operation_limit vs openjd.expr_operation_limit). A job accepted under the " +
		"server's limits would fail on this worker once per task, so it is not offered EXPR work"
	if got != want {
		t.Fatalf("shortfall text\n got: %q\nwant: %q", got, want)
	}
}

// TestWorkerExprCapsOrDefaults_UnadvertisedAreTheWorkerDefaults checks the
// decoding convention for a worker that sends no caps at all, against fmtres
// rather than a literal. A worker that advertises always sends validated
// non-zero values (its config layer rejects 0), so a zero is read as the
// worker defaults; fmtres's TestExprLimits_DefaultsMatchLiteralValues checks
// the defaults' values.
func TestWorkerExprCapsOrDefaults_UnadvertisedAreTheWorkerDefaults(t *testing.T) {
	d := fmtres.DefaultExprLimits()
	got := WorkerExprCapsOrDefaults(store.WorkerExprLimits{})
	want := store.WorkerExprLimits{
		OperationLimit:          d.OperationLimit,
		MemoryLimit:             d.MemoryLimit,
		AssignmentPositions:     d.AssignmentPositions,
		AssignmentRetainedBytes: d.AssignmentRetainedBytes,
		LetRetainedBytes:        d.LetRetainedBytes,
	}
	if got != want {
		t.Fatalf("unadvertised worker caps resolve to %+v, want the worker's own defaults %+v", got, want)
	}
}

// TestWorkerExprCapsOrDefaults_FillsOnlyUnreported checks that a worker
// reporting some caps keeps them and gets the defaults for the rest, a
// negative value counting as unreported.
func TestWorkerExprCapsOrDefaults_FillsOnlyUnreported(t *testing.T) {
	tests := []struct {
		name string
		in   store.WorkerExprLimits
		want store.WorkerExprLimits
	}{
		{
			"one reported",
			store.WorkerExprLimits{OperationLimit: 5_000},
			store.WorkerExprLimits{
				OperationLimit: 5_000, MemoryLimit: 20_000_000, AssignmentPositions: 10_000,
				AssignmentRetainedBytes: 20_000_000, LetRetainedBytes: 10_000_000,
			},
		},
		{
			"negative is unreported",
			store.WorkerExprLimits{OperationLimit: 5_000, MemoryLimit: -1, LetRetainedBytes: 7},
			store.WorkerExprLimits{
				OperationLimit: 5_000, MemoryLimit: 20_000_000, AssignmentPositions: 10_000,
				AssignmentRetainedBytes: 20_000_000, LetRetainedBytes: 7,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkerExprCapsOrDefaults(tc.in); got != tc.want {
				t.Fatalf("WorkerExprCapsOrDefaults(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}
