// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import (
	"runtime"
	"strings"
	"testing"
)

// TestRegexp_NFAThreadInts pins the bound on the capture ints the NFA's threads
// hold during one search: a thread lives only at an instruction that consumes
// input or matches, at most one per such instruction in each of the two run
// queues, and each holds a capture slice of matchcap ints.
func TestRegexp_NFAThreadInts(t *testing.T) {
	tests := []struct {
		pattern string
		want    int64
	}{
		// Rune1 a and Match: 2 leaves, matchcap 2 (the floor).
		{`a`, 2 * 2 * 2},
		// a, b and Match: 3 leaves; two groups and the whole match: 6 ints.
		{`(a)|(b)`, 2 * 3 * 6},
		// Empty groups hold no thread of their own: Match is the only leaf.
		{`()()`, 2 * 1 * 6},
		// A class is one instruction however many ranges it keeps.
		{`[a-z0-9]`, 2 * 2 * 2},
	}
	for _, tt := range tests {
		t.Run(tt.pattern, func(t *testing.T) {
			re := mustCompile(t, tt.pattern)
			if got := re.NFAThreadInts(); got != tt.want {
				t.Errorf("NFAThreadInts() = %d, want %d", got, tt.want)
			}
		})
	}
}

// totalAlloc reports the bytes f allocates.
func totalAlloc(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestMachine_ThreadsAreSizedToTheRegexpUsingThem pins that a machine's pooled
// threads cost each regexp only its own capture size. Machines are pooled per
// program size class and shared by every regexp in it, so a regexp with
// thousands of groups must not resize the thousands of threads a one-group
// regexp (a many-branch alternation, say) left in the pool, nor leave its own
// capture size on the threads that regexp allocates next. Either way one
// evaluation (or one request after another's) pays threads x groups, which no
// per-pattern bound can see.
func TestMachine_ThreadsAreSizedToTheRegexpUsingThem(t *testing.T) {
	const threads = 2000
	plain := mustCompile(t, strings.Repeat("a", 20_000))
	grouped := mustCompile(t, strings.Repeat("()", 9_000)+"a")
	if plain.mpool != grouped.mpool {
		t.Fatalf("the two regexps use pools %d and %d; the test needs one shared size class", plain.mpool, grouped.mpool)
	}
	const limit = 16 << 20 // upstream allocates threads x 18,002 ints, about 288 MB

	t.Run("a larger capture size does not resize pooled threads", func(t *testing.T) {
		m := new(machine)
		plain.ready(m)
		live := make([]*thread, threads)
		for i := range live {
			live[i] = m.alloc(nil)
		}
		m.pool = append(m.pool, live...)
		if got := totalAlloc(func() { grouped.ready(m) }); got > limit {
			t.Errorf("readying the machine for the many-group regexp allocated %d bytes, want under %d", got, limit)
		}
	})

	t.Run("a smaller capture size does not inherit a larger one", func(t *testing.T) {
		m := new(machine)
		grouped.ready(m)
		m.pool = append(m.pool, m.alloc(nil))
		plain.ready(m)
		got := totalAlloc(func() {
			for range threads {
				m.alloc(nil)
			}
		})
		if got > limit {
			t.Errorf("allocating %d threads for the one-group regexp allocated %d bytes, want under %d", threads, got, limit)
		}
	})
}
