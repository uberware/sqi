// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr/internal/rematch"
)

// corpusLine is one case of the oracle corpus: its 1-based line number, its
// target type and its expression.
type corpusLine struct {
	num    int
	target string
	src    string
}

// corpusLines reads the oracle corpus's cases, skipping comments and lines
// with no tab.
func corpusLines(t *testing.T) []corpusLine {
	t.Helper()
	data, err := os.ReadFile("../../../test/oracle/corpus.txt")
	if err != nil {
		t.Fatalf("reading corpus: %v", err)
	}
	var out []corpusLine
	for i, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		target, src, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		out = append(out, corpusLine{num: i + 1, target: target, src: src})
	}
	return out
}

// corpusRegexPatterns returns the pattern argument of every re_* call in the
// oracle corpus whose pattern is a single-quoted literal, raw (r'...') or not.
// A raw literal is taken as written; any other has its \' and \\ unescaped,
// and the rest of its backslashes are kept, as the expression language does.
func corpusRegexPatterns(t *testing.T) []string {
	t.Helper()
	call := regexp.MustCompile(`re_\w+\((?:r?'(?:[^'\\]|\\.)*'|[^,]*),\s*(r?)'((?:[^'\\]|\\.)*)'`)
	var out []string
	calls := 0
	for _, c := range corpusLines(t) {
		calls += strings.Count(c.src, "re_")
		for _, m := range call.FindAllStringSubmatch(c.src, -1) {
			p := m[2]
			if m[1] == "" {
				p = strings.ReplaceAll(p, `\'`, `'`)
				p = strings.ReplaceAll(p, `\\`, `\`)
			}
			out = append(out, p)
		}
	}
	t.Logf("corpus: %d re_* calls, %d literal patterns extracted", calls, len(out))
	if len(out) < 55 {
		t.Fatalf("only %d corpus patterns extracted; the extractor has drifted", len(out))
	}
	return out
}

// randomPatterns is how many generated patterns the differential test adds.
// It is the same under -race: CI runs this package only under the race
// detector, so a smaller sample there would be all the fork is checked against.
const randomPatterns = 300

// minCompared is how many of the differential test's patterns must compile;
// fewer means the generator has drifted.
const minCompared = 250

func differentialPatterns(t *testing.T) []string {
	t.Helper()
	patterns := []string{
		`^`, `$`, `(?m)^a`, `(?m)a$`, `\b`, `\B`, `\ba`, `a*`, ``, `x*`,
		`(a)|b`, `(a)(b)?`, `[^a]`, `.`, `(?s).`, `é+`, `\w+`, `a{2,3}?`,
		// One row per matcher: onepass, backtracker, and the NFA both for a
		// program too large to backtrack and for input too long to.
		`^a+b$`, `^(a+)(b)$`, `(a|ab)(c|bcd)`, `(?:ab|a){300}`,
	}
	patterns = append(patterns, corpusRegexPatterns(t)...)
	r := rand.New(rand.NewPCG(7, 0))
	for range randomPatterns {
		patterns = append(patterns, randomPattern(r, 4))
	}
	return patterns
}

func differentialSubjects() []string {
	r := rand.New(rand.NewPCG(7, 1))
	const alphabet = "aab c\nxyz019_"
	var long strings.Builder
	for range 1000 {
		long.WriteByte(alphabet[r.IntN(len(alphabet))])
	}
	return []string{
		"", "a", "baaac", "aaa", "a b\nc", "\xff\xfea", "éé", "\U0001F600x",
		strings.Repeat("a", 300), long.String(),
	}
}

// matchCalls runs every entry point the regex functions use, each on its own
// Work from newWork, and returns the results in a fixed order with each
// call's steps.
func matchCalls(t *testing.T, re *rematch.Regexp, s string, counts []int, newWork func() *rematch.Work) ([]any, []int64) {
	t.Helper()
	var results []any
	var steps []int64
	run := func(what string, f func(w *rematch.Work) (any, error)) {
		t.Helper()
		w := newWork()
		got, err := f(w)
		if err != nil {
			t.Fatalf("%s(%q, %.40q): error %v from a check that never refuses", what, re, s, err)
		}
		results = append(results, got)
		steps = append(steps, w.Steps())
	}
	run("FindStringSubmatchIndex", func(w *rematch.Work) (any, error) { return re.FindStringSubmatchIndex(w, s) })
	run("ReplaceAllLiteralString", func(w *rematch.Work) (any, error) { return re.ReplaceAllLiteralString(w, s, `$1\x`) })
	for _, n := range counts {
		run("FindAllStringIndex", func(w *rematch.Work) (any, error) { return re.FindAllStringIndex(w, s, n) })
		run("FindAllStringSubmatch", func(w *rematch.Work) (any, error) { return re.FindAllStringSubmatch(w, s, n) })
		run("Split", func(w *rematch.Work) (any, error) { return re.Split(w, s, n) })
	}
	return results, steps
}

// stdlibCalls is matchCalls on the standard library.
func stdlibCalls(re *regexp.Regexp, s string, counts []int) []any {
	results := []any{re.FindStringSubmatchIndex(s), re.ReplaceAllLiteralString(s, `$1\x`)}
	for _, n := range counts {
		results = append(results, re.FindAllStringIndex(s, n), re.FindAllStringSubmatch(s, n), re.Split(s, n))
	}
	return results
}

// onePassChecked is a subject long enough for the one-pass patterns below to
// pass a periodic check.
var onePassChecked = strings.Repeat("a", 2500) + "b"

// checkedSubject reports whether the differential test also matches s with a
// check that never refuses, so the engines take their periodic-check paths:
// the long random subject, for every pattern, and onePassChecked. The other
// subjects are left out to keep the pass short under -race.
func checkedSubject(s, longRandom string) bool {
	return s == longRandom || s == onePassChecked
}

// TestRematch_MatchesStdlib proves the forked matcher answers exactly as the
// standard library does, for every entry point the regex functions use, over
// the patterns and subjects that reach each of its three engines. The
// subjects checkedSubject picks are matched again with a check that never
// refuses, so the engines' periodic checks run, and must give the same
// results and take the same steps as with no check at all.
func TestRematch_MatchesStdlib(t *testing.T) {
	counts := []int{-1, 0, 1, 2, maxElements + 1}
	subjects := differentialSubjects()
	longRandom := subjects[len(subjects)-1]
	noCheck := func() *rematch.Work { return rematch.NewWork(nil) }
	// checks counts the calls to the check that never refuses; each match
	// method makes one as it returns, so any more were periodic.
	checks, checkedCalls := 0, 0
	neverRefuse := func() *rematch.Work {
		return rematch.NewWork(func(int64) error { checks++; return nil })
	}
	compared := 0
	corpus := map[string]bool{}
	for _, p := range corpusRegexPatterns(t) {
		corpus[p] = true
	}
	corpusCompared := 0
	for _, p := range differentialPatterns(t) {
		goPattern := p
		if translated, err := translatePattern(p); err == nil {
			goPattern = translated
		}
		std, stdErr := regexp.Compile(goPattern)
		fork, forkErr := rematch.Compile(goPattern)
		if (stdErr == nil) != (forkErr == nil) {
			t.Fatalf("Compile(%q): stdlib error %v, rematch error %v", goPattern, stdErr, forkErr)
		}
		if stdErr != nil {
			if stdErr.Error() != forkErr.Error() {
				t.Fatalf("Compile(%q) error: stdlib %q, rematch %q", goPattern, stdErr, forkErr)
			}
			continue
		}
		compared++
		if corpus[goPattern] || corpus[p] {
			corpusCompared++
		}
		if std.String() != fork.String() || std.NumSubexp() != fork.NumSubexp() {
			t.Fatalf("%q: String/NumSubexp differ", goPattern)
		}
		subjects := subjects
		switch goPattern {
		case `(a|ab)(c|bcd)`:
			// Longer than the backtracker's input limit for a program this small.
			subjects = append(slices.Clip(subjects), strings.Repeat("a", 40000)+"bcd")
		case `^a+b$`, `^(a+)(b)$`:
			subjects = append(slices.Clip(subjects), onePassChecked)
		}
		for _, s := range subjects {
			want := stdlibCalls(std, s, counts)
			got, steps := matchCalls(t, fork, s, counts, noCheck)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%q, %.40q: results differ from the standard library's", goPattern, s)
			}
			if !checkedSubject(s, longRandom) {
				continue
			}
			// counts[0] is -1, so these are the first calls of the pass above.
			checkedGot, checkedSteps := matchCalls(t, fork, s, counts[:1], neverRefuse)
			checkedCalls += len(checkedSteps)
			if !reflect.DeepEqual(checkedGot, want[:len(checkedGot)]) {
				t.Fatalf("%q, %.40q with a check: results differ from the standard library's", goPattern, s)
			}
			if !slices.Equal(checkedSteps, steps[:len(checkedSteps)]) {
				t.Fatalf("%q, %.40q: steps %v with a check, %v without", goPattern, s, checkedSteps, steps)
			}
			if s == onePassChecked && checkedSteps[0] <= rematch.CheckInterval {
				t.Fatalf("%q: %d steps on the one-pass subject, want more than one check interval", goPattern, checkedSteps[0])
			}
		}
	}
	t.Logf("compared %d patterns, %d of them from the corpus; %d calls with a check made %d checks",
		compared, corpusCompared, checkedCalls, checks)
	if checks <= checkedCalls {
		t.Fatalf("%d checks in %d calls: no periodic check ran", checks, checkedCalls)
	}
	if compared < minCompared {
		t.Fatalf("only %d patterns compiled; the generator has drifted", compared)
	}
}
