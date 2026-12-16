// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestWithContext_CanceledBeforeEvaluation pins that a context already done
// stops even the smallest evaluation, at its first charge, as an expired
// deadline does: a template is many small evaluations, and each must notice.
func TestWithContext_CanceledBeforeEvaluation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Eval("1 + 1", MapSymbols{}, TAny, WithContext(ctx))
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v does not carry the context's own error", err)
	}
}

// TestWithContext_CauseIsTheContexts pins that a context stopped by its own
// deadline (the task timeout) reports context.DeadlineExceeded, not the
// evaluation deadline: the two mean different things to a caller.
func TestWithContext_CauseIsTheContexts(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer cancel()
	_, err := Eval("1 + 1", MapSymbols{}, TAny, WithContext(ctx))
	if !errors.Is(err, ErrCanceled) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want ErrCanceled wrapping context.DeadlineExceeded", err)
	}
	if errors.Is(err, ErrDeadlineExceeded) {
		t.Errorf("err = %v reads as the evaluation deadline", err)
	}
}

// TestWithContext_NotCanceled pins the other direction: a live context changes
// nothing.
func TestWithContext_NotCanceled(t *testing.T) {
	v, err := Eval("len([x for x in range(5000)])", MapSymbols{}, TAny, WithContext(t.Context()))
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !v.Equal(Int(5000)) {
		t.Errorf("got %v, want 5000", v)
	}
}

// TestWithContext_StopsARunningEvaluation pins that a cancel arriving mid-way
// stops the evaluation, both where the operation meter samples the clock and
// inside a regular-expression match, which charges nothing while it runs.
// Uncanceled, each runs for hundreds of milliseconds or more; the cancel comes
// after 20 ms.
func TestWithContext_StopsARunningEvaluation(t *testing.T) {
	for name, src := range map[string]string{
		// Two million iterations over small ranges: a range is built in one
		// step that a cancel cannot interrupt, so one range of two million
		// elements would measure that construction, not the cancel.
		"comprehension":  "len([x for x in range(2000) if len([y for y in range(1000) if y < 0]) > 0])",
		"regex matching": "re_search('a' * 100000, '[a-z]{1000}X')",
		// Each comparison expands a nested range_expr of 200,000 values and
		// charges about two operations, so the meter's sampling alone would
		// not look at the context for hundreds of comparisons, which take
		// seconds. Small enough that the one comparison in flight when the cancel
		// lands stays short under the race detector on a loaded host.
		"nested range equality": "[range_expr('1-5')] in [[range_expr('1-200000')]] * 20000",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			timer := time.AfterFunc(20*time.Millisecond, cancel)
			defer timer.Stop()
			start := time.Now()
			_, err := Eval(
				src, MapSymbols{}, TAny,
				WithContext(ctx),
				WithOperationLimit(1_000_000_000),
				WithMemoryLimit(1_000_000_000),
			)
			if !errors.Is(err, ErrCanceled) {
				t.Fatalf("err = %v, want ErrCanceled", err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Errorf("evaluation stopped %s after it started, want well under a second", elapsed)
			}
		})
	}
}
