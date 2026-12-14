// SPDX-License-Identifier: AGPL-3.0-or-later

package rematch

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

var errStop = errors.New("stop")

// quadratic is the pattern whose iterated matching costs the square of the
// subject: every one-byte match first scans to the end of the subject.
const quadratic = `a(?:a*X)?`

// stopAfter returns a check that refuses once more than limit steps are used.
func stopAfter(limit int64) func(int64) error {
	return func(steps int64) error {
		if steps > limit {
			return errStop
		}
		return nil
	}
}

// call runs one public match method on re and reports its result and error.
type call struct {
	name string
	run  func(re *Regexp, w *Work, s string) (any, error)
}

var calls = []call{
	{"FindStringSubmatchIndex", func(re *Regexp, w *Work, s string) (any, error) {
		return re.FindStringSubmatchIndex(w, s)
	}},
	{"FindAllStringIndex", func(re *Regexp, w *Work, s string) (any, error) {
		return re.FindAllStringIndex(w, s, -1)
	}},
	{"FindAllStringSubmatch", func(re *Regexp, w *Work, s string) (any, error) {
		return re.FindAllStringSubmatch(w, s, -1)
	}},
	{"Split", func(re *Regexp, w *Work, s string) (any, error) {
		return re.Split(w, s, -1)
	}},
	{"ReplaceAllLiteralString", func(re *Regexp, w *Work, s string) (any, error) {
		return re.ReplaceAllLiteralString(w, s, "-")
	}},
}

// stdlibCall runs the standard library's counterpart of the named method.
func stdlibCall(name string, re *regexp.Regexp, s string) any {
	switch name {
	case "FindStringSubmatchIndex":
		return re.FindStringSubmatchIndex(s)
	case "FindAllStringIndex":
		return re.FindAllStringIndex(s, -1)
	case "FindAllStringSubmatch":
		return re.FindAllStringSubmatch(s, -1)
	case "Split":
		return re.Split(s, -1)
	case "ReplaceAllLiteralString":
		return re.ReplaceAllLiteralString(s, "-")
	}
	panic("unknown call " + name)
}

func mustCompile(t testing.TB, pattern string) *Regexp {
	t.Helper()
	re, err := Compile(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return re
}

// stepsOf runs one call on a fresh Work with no check and returns its steps.
func stepsOf(t *testing.T, re *Regexp, c call, s string) int64 {
	t.Helper()
	w := NewWork(nil)
	if _, err := c.run(re, w, s); err != nil {
		t.Fatalf("%s: %v", c.name, err)
	}
	return w.Steps()
}

func TestWork_CountsAreDeterministic(t *testing.T) {
	tests := []struct {
		pattern string
		subject string
	}{
		{`^a+b$`, strings.Repeat("a", 500) + "b"},                      // one-pass
		{`(a|ab)(c|bcd)`, strings.Repeat("ab", 200) + "bcd"},           // backtracker
		{`(a|ab)(c|bcd)`, strings.Repeat("a", 40000) + "bcd"},          // NFA, long input
		{`(?:ab|a){300}`, strings.Repeat("a", 400)},                    // NFA, large program
		{quadratic, strings.Repeat("a", 500)},                          // restarts
		{`\w+`, "the quick brown fox 123-456 jumps over the lazy dog"}, // ordinary
	}
	for _, tc := range tests {
		re := mustCompile(t, tc.pattern)
		for _, c := range calls {
			t.Run(fmt.Sprintf("%s/%.20s/%d", c.name, tc.pattern, len(tc.subject)), func(t *testing.T) {
				first := stepsOf(t, re, c, tc.subject)
				second := stepsOf(t, re, c, tc.subject)
				if first != second {
					t.Fatalf("steps differ between runs: %d then %d", first, second)
				}
				if first <= 0 {
					t.Fatalf("steps = %d, want > 0", first)
				}
			})
		}
	}
}

func TestWork_FindAllSumsRestarts(t *testing.T) {
	re := mustCompile(t, quadratic)
	subject := strings.Repeat("a", 2000)
	one := stepsOf(t, re, calls[0], subject[len(subject)-2:])
	all := stepsOf(t, re, calls[1], subject)
	t.Logf("one match on 2 bytes: %d steps; FindAll on 2,000 bytes: %d steps", one, all)
	if all < 1000*one {
		t.Fatalf("FindAll steps %d < 1000 × %d: the restarts are not counted", all, one)
	}
}

// TestWork_CountsTheBacktrackerReset pins that a backtracker search counts
// clearing its visited bits, len(prog) × (len(subject)+1) of them, which it
// does whatever the match costs. Without it, a FindAll that restarts after
// every byte of a long subject costs about 100 ns per counted step instead of
// the few ns per step everything else costs.
func TestWork_CountsTheBacktrackerReset(t *testing.T) {
	re := mustCompile(t, `a`)
	short, long := "a", "a"+strings.Repeat("b", 80000)
	if got := engineFor(re, long); got != engineBacktrack {
		t.Fatalf("engine = %s, want backtrack", got)
	}
	words := (len(re.prog.Inst)*(len(long)+1) + visitedBits - 1) / visitedBits
	want := int64(words / visitedWordsPerStep)
	diff := stepsOf(t, re, calls[0], long) - stepsOf(t, re, calls[0], short)
	if diff != want {
		t.Fatalf("a match at 0 on %d bytes took %d more steps than on 1 byte, want %d (one per %d visited words)",
			len(long), diff, want, visitedWordsPerStep)
	}
}

// TestWork_NFASearchCostIsIndependentOfThePool pins that an NFA search costs
// the same however many threads the pooled machine holds. Machines are shared
// by every regexp of a size class, so if init resliced every pooled thread, a
// regexp with many live threads would make each later search on another walk
// them all: about 400 ns per counted step instead of a few. The test puts a machine holding 50,000 spare threads
// in the pool, as such a regexp would leave it. (If sync.Pool hands back a
// different machine, the test passes without proving anything; it does not
// fail spuriously.)
func TestWork_NFASearchCostIsIndependentOfThePool(t *testing.T) {
	re := mustCompile(t, `a|[a-z]{1000}Z`)
	subject := strings.Repeat("a ", 10000)
	if got := engineFor(re, subject); got != engineNFA {
		t.Fatalf("engine = %s, want nfa", got)
	}
	timed := func() time.Duration {
		t.Helper()
		start := time.Now()
		if _, err := re.FindAllStringIndex(NewWork(nil), subject, -1); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	fresh := timed()
	m := re.get()
	for range 50000 {
		m.pool = append(m.pool, &thread{cap: make([]int, re.matchcap)})
	}
	re.put(m)
	after := timed()
	t.Logf("with an empty pool %v, with 50,000 pooled threads %v", fresh, after)
	// Walking the threads on every search would be hundreds of times slower;
	// allow noise, not that.
	if after > 5*fresh+50*time.Millisecond {
		t.Fatalf("search took %v with a full pool, %v with an empty one", after, fresh)
	}
}

// TestWork_ChargesSearchSetup pins the fixed charge per search. A pattern
// that matches at every byte starts one search per byte, and the setup of each
// (pooled machine, queues, captures) costs more than the few steps the match
// itself counts; uncharged, such calls run at 9-19 ns per step against the
// 3.5 of ordinary matching.
func TestWork_ChargesSearchSetup(t *testing.T) {
	subject := strings.Repeat("a", 100000)
	for _, pattern := range []string{`x*`, ``} {
		re := mustCompile(t, pattern)
		if got := engineFor(re, subject); got != engineNFA {
			t.Fatalf("%q: engine = %s, want nfa", pattern, got)
		}
		for _, c := range []call{calls[1], calls[4]} {
			t.Run(fmt.Sprintf("%q/%s", pattern, c.name), func(t *testing.T) {
				steps := stepsOf(t, re, c, subject)
				if again := stepsOf(t, re, c, subject); again != steps {
					t.Fatalf("steps differ between runs: %d then %d", steps, again)
				}
				// One search per byte and one at the end.
				if want := int64(len(subject)+1) * searchSetupSteps; steps < want {
					t.Fatalf("Steps() = %d, want at least %d (%d per search)", steps, want, searchSetupSteps)
				}
			})
		}
	}
}

func TestWork_StepsAccumulateAcrossCalls(t *testing.T) {
	re := mustCompile(t, `(\d+)-(\d+)`)
	a, b := "12-34 and 56-78", strings.Repeat("9-1 ", 50)
	want := stepsOf(t, re, calls[1], a) + stepsOf(t, re, calls[4], b)

	w := NewWork(nil)
	if _, err := re.FindAllStringIndex(w, a, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := re.ReplaceAllLiteralString(w, b, "-"); err != nil {
		t.Fatal(err)
	}
	if got := w.Steps(); got != want {
		t.Fatalf("Steps() = %d, want the sum of the separate calls, %d", got, want)
	}
}

func TestWork_AbortStopsTheScan(t *testing.T) {
	const limit = 1_000_000
	tests := []struct {
		call    call
		pattern string
		subject string
		engine  engine
	}{
		// 30,000 bytes is short enough for quadratic's program to backtrack,
		// 40,000 is not.
		{calls[1], quadratic, strings.Repeat("a", 30000), engineBacktrack},
		{calls[2], quadratic, strings.Repeat("a", 30000), engineBacktrack},
		{calls[3], quadratic, strings.Repeat("a", 30000), engineBacktrack},
		{calls[4], quadratic, strings.Repeat("a", 30000), engineBacktrack},
		{calls[1], quadratic, strings.Repeat("a", 40000), engineNFA},
		{calls[4], quadratic, strings.Repeat("a", 40000), engineNFA},
		// One match through a program too large to backtrack: about 10⁸ steps.
		{calls[0], `[a-z]{1000}X`, strings.Repeat("a", 100000), engineNFA},
	}
	for _, tc := range tests {
		t.Run(tc.call.name+"/"+string(tc.engine), func(t *testing.T) {
			re := mustCompile(t, tc.pattern)
			if got := engineFor(re, tc.subject); got != tc.engine {
				t.Fatalf("engine = %s, want %s", got, tc.engine)
			}
			w := NewWork(stopAfter(limit))
			start := time.Now()
			got, err := tc.call.run(re, w, tc.subject)
			elapsed := time.Since(start)
			if !errors.Is(err, errStop) {
				t.Fatalf("err = %v, want errStop", err)
			}
			if !reflect.ValueOf(got).IsZero() {
				t.Fatalf("result = %v, want the zero value with an error", got)
			}
			if w.Steps() <= limit || w.Steps() >= limit+2*CheckInterval {
				t.Fatalf("Steps() = %d, want just past %d (within %d)", w.Steps(), limit, 2*CheckInterval)
			}
			if !errors.Is(w.Err(), errStop) {
				t.Fatalf("Err() = %v, want errStop", w.Err())
			}
			// The standard library takes seconds here; a stopped scan takes
			// milliseconds. Under -race the step count above is the check.
			if !raceEnabled && elapsed > time.Second {
				t.Fatalf("took %v; the scan did not stop", elapsed)
			}
		})
	}
}

func TestWork_ErrIsSticky(t *testing.T) {
	w := NewWork(stopAfter(10_000))
	if _, err := mustCompile(t, quadratic).FindAllStringIndex(w, strings.Repeat("a", 5000), -1); !errors.Is(err, errStop) {
		t.Fatalf("first call: err = %v, want errStop", err)
	}
	steps := w.Steps()
	trivial := mustCompile(t, `a`)
	for _, c := range calls {
		got, err := c.run(trivial, w, "a")
		if !errors.Is(err, errStop) {
			t.Errorf("%s after an abort: err = %v, want errStop", c.name, err)
		}
		if !reflect.ValueOf(got).IsZero() {
			t.Errorf("%s after an abort: result = %v, want the zero value", c.name, got)
		}
	}
	if w.Steps() != steps {
		t.Fatalf("Steps() moved from %d to %d after the abort", steps, w.Steps())
	}
}

func TestWork_AbortLeavesRegexpReusable(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		long    string // aborted part way through
		short   string // then matched to completion
		want    engine
	}{
		{"onepass", `^(a+)(b)$`, strings.Repeat("a", 20000) + "b", "aaab", engineOnePass},
		{"backtrack", `(a|ab)(c|bcd)`, strings.Repeat("ab", 2000) + "bcd", "xabcd abc", engineBacktrack},
		{"nfa", `(a|ab)(c|bcd)`, strings.Repeat("a", 40000) + "bcd", strings.Repeat("a", 40000) + "abcd", engineNFA},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			re := mustCompile(t, tc.pattern)
			if got := engineFor(re, tc.long); got != tc.want {
				t.Fatalf("engine = %s, want %s", got, tc.want)
			}
			full := stepsOf(t, re, calls[0], tc.long)
			w := NewWork(stopAfter(100))
			if _, err := re.FindStringSubmatchIndex(w, tc.long); !errors.Is(err, errStop) {
				t.Fatalf("err = %v, want errStop", err)
			}
			if w.Steps() >= full {
				t.Fatalf("aborted call used %d steps, a full one %d: it did not stop early", w.Steps(), full)
			}
			std := regexp.MustCompile(tc.pattern)
			for _, c := range calls {
				got, err := c.run(re, NewWork(nil), tc.short)
				if err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				if want := stdlibCall(c.name, std, tc.short); !reflect.DeepEqual(got, want) {
					t.Errorf("%s after an abort = %v, stdlib %v", c.name, got, want)
				}
			}
		})
	}
}

func TestWork_CheckCalledAtEndOfShortCall(t *testing.T) {
	re := mustCompile(t, `(\d+)-(\d+)`)
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			var seen []int64
			w := NewWork(func(steps int64) error {
				seen = append(seen, steps)
				return nil
			})
			if _, err := c.run(re, w, "12-34"); err != nil {
				t.Fatal(err)
			}
			if w.Steps() >= CheckInterval {
				t.Fatalf("Steps() = %d; the call is meant to be short", w.Steps())
			}
			if len(seen) != 1 || seen[0] != w.Steps() {
				t.Fatalf("check called with %v, want once with %d", seen, w.Steps())
			}
		})
	}
}

func TestWork_CheckSeesTheAllowanceRunOut(t *testing.T) {
	// The end-of-call check catches a short call that ends past the
	// allowance, before any mid-call check would have run.
	re := mustCompile(t, `(\d+)-(\d+)`)
	w := NewWork(stopAfter(0))
	if _, err := re.FindStringSubmatchIndex(w, "12-34"); !errors.Is(err, errStop) {
		t.Fatalf("err = %v, want errStop", err)
	}
}

func TestWork_NilCheckNeverAborts(t *testing.T) {
	re := mustCompile(t, quadratic)
	std := regexp.MustCompile(quadratic)
	subject := strings.Repeat("a", 1000)
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			w := NewWork(nil)
			got, err := c.run(re, w, subject)
			if err != nil || w.Err() != nil {
				t.Fatalf("err = %v, Err() = %v, want nil", err, w.Err())
			}
			if want := stdlibCall(c.name, std, subject); !reflect.DeepEqual(got, want) {
				t.Fatalf("result differs from stdlib")
			}
			if c.name != "FindStringSubmatchIndex" && w.Steps() < 100*CheckInterval {
				t.Fatalf("Steps() = %d; expected a long call", w.Steps())
			}
		})
	}
}

func TestWork_NilWorkPanics(t *testing.T) {
	re := mustCompile(t, `a`)
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic with a nil *Work")
				}
			}()
			c.run(re, nil, "a") //nolint:errcheck // expected to panic
		})
	}
}

// benchSubject is size bytes of words, numbers, number ranges and one
// 30-letter run followed by X per line.
func benchSubject(size int) string {
	const line = "the quick brown fox 123-456 jumps over 7 lazy dogs abcdefghijklmnopqrstuvwxyzabcdX\n"
	return strings.Repeat(line, size/len(line)+1)[:size]
}

var benchCases = []struct {
	pattern string
	size    int
}{
	{`\w+`, 1 << 10},
	{`\w+`, 100 << 10},
	{`(\d+)-(\d+)`, 1 << 10},
	{`(\d+)-(\d+)`, 100 << 10},
	{`[a-z]{30}X`, 1 << 10},
	{`[a-z]{30}X`, 100 << 10},
	// One-pass: anchored, one match over the whole subject.
	{`^[^#]*$`, 1 << 10},
	{`^[^#]*$`, 100 << 10},
}

func benchName(pattern string, size int) string {
	return fmt.Sprintf("%s/%dKB", pattern, size>>10)
}

func BenchmarkMatch_Stdlib(b *testing.B) {
	for _, bc := range benchCases {
		re := regexp.MustCompile(bc.pattern)
		s := benchSubject(bc.size)
		b.Run(benchName(bc.pattern, bc.size), func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			for b.Loop() {
				re.FindAllStringIndex(s, -1)
			}
		})
	}
}

func BenchmarkMatch_Rematch(b *testing.B) {
	for _, bc := range benchCases {
		re := mustCompile(b, bc.pattern)
		s := benchSubject(bc.size)
		b.Run(benchName(bc.pattern, bc.size), func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			w := NewWork(nil) // one per evaluation, as the caller holds it
			for b.Loop() {
				if _, err := re.FindAllStringIndex(w, s, -1); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
