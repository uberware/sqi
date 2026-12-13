// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

type headroomCase struct {
	name string
	src  string
	syms MapSymbols
	// bigSubject marks the single large-subject cases, which also get the
	// size-independent steps-per-byte assertions.
	bigSubject bool
}

// realisticSubjectBytes is the largest subject real use hands one expression.
// The allowance saturates at regexStepCeiling from about 1 MB of scanned input,
// so the ratio check alone binds on the ceiling at every larger size; the
// per-byte checks extrapolate each case's steps per scanned byte to this size
// and require a tenfold margin under the ceiling there.
const realisticSubjectBytes = 10_000_000

// minCorpusRegexCases is the number of corpus re_* cases that evaluate and use
// the matcher today (measured: 38 of 66), less a margin.
const minCorpusRegexCases = 34

// knownCorpusRefusals names the refusals the corpus's error cases produce for
// reasons unrelated to matching work. Any other error fails the test.
var knownCorpusRefusals = []string{
	"the regular expression pattern must not be empty",
	"unsupported regular expression feature",
	"invalid regular expression",
	"group references in a replacement string are not supported",
	"a replacement string may not contain a control character",
	"compiles to a program of about",
}

func bigHeadroomCases(label string, size int) []headroomCase {
	path := "/mnt/shows/abc/shot_%04d/render/beauty.exr"
	var sb strings.Builder
	for n := 0; sb.Len() < size; n++ {
		if n > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, path, n%10000)
	}
	words := []string{"render", "beauty", "shot", "frame", "output", "layer", "the", "quick", "brown", "composite", "scene"}
	var wb strings.Builder
	for n := 0; wb.Len() < size; n++ {
		wb.WriteString(words[n%len(words)])
		wb.WriteString(" ")
	}
	return []headroomCase{
		{label + " re_split of paths", `re_split(Param.S, '\s*,\s*')`, MapSymbols{"Param.S": String(sb.String())}, true},
		{label + " re_findall of words", `re_findall(Param.S, '\w+')`, MapSymbols{"Param.S": String(wb.String())}, true},
	}
}

func listHeadroomCases() []headroomCase {
	const src = `[re_match(s, '^(/[\w.-]+)+/shot_(\d{4})/(\w+)_v(\d{3})\.(\d{4})\.(exr|png|jpg)$') for s in Param.L]`
	long := make([]Value, 1000)
	exact := make([]Value, 1000)
	for i := range long {
		p := fmt.Sprintf("/mnt/shows/abc/seq/shot_%04d/render/beauty_v%03d.%04d.exr", i, i%100, i)
		exact[i] = String(p)
		long[i] = String(p + strings.Repeat("x", 200-len(p)))
	}
	return []headroomCase{
		{"1000 x 200-byte paths, ~100-instruction pattern", src, MapSymbols{"Param.L": List(TString, long)}, false},
		{"1000 matching paths, ~100-instruction pattern", src, MapSymbols{"Param.L": List(TString, exact)}, false},
	}
}

func knownCorpusRefusal(err error) bool {
	for _, k := range knownCorpusRefusals {
		if strings.Contains(err.Error(), k) {
			return true
		}
	}
	return false
}

// TestRegexWork_RealUseHasTenfoldHeadroom pins that the regular-expression step
// allowance sits at least ten times above what realistic use spends.
func TestRegexWork_RealUseHasTenfoldHeadroom(t *testing.T) {
	var cases []headroomCase
	corpus, err := os.ReadFile("../../../test/oracle/corpus.txt")
	if err != nil {
		t.Fatalf("reading corpus: %v", err)
	}
	for i, line := range strings.Split(string(corpus), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		_, src, ok := strings.Cut(line, "\t")
		if !ok || !strings.Contains(src, "re_") {
			continue
		}
		cases = append(cases, headroomCase{name: fmt.Sprintf("corpus line %d", i+1), src: src})
	}
	corpusCases := len(cases)
	if corpusCases == 0 {
		t.Fatal("no re_* cases found in the corpus")
	}

	// The 10 MB inputs run only without -race, where they take about 20 s; the
	// 1 MB inputs always run so the assertion executes in race runs too.
	cases = append(cases, bigHeadroomCases("1 MB", 1_000_000)...)
	if !raceEnabled {
		cases = append(cases, bigHeadroomCases("10 MB", 10_000_000)...)
	}
	cases = append(cases, listHeadroomCases()...)

	var worst float64
	var worstName string
	corpusRan := 0
	for i, tc := range cases {
		isCorpus := i < corpusCases
		t.Run(tc.name, func(t *testing.T) {
			e, err := Parse(tc.src)
			if err != nil {
				if isCorpus {
					t.Skipf("parse refused: %v", err)
				}
				t.Fatalf("parse: %v", err)
			}
			ec := newEvalCtx(e.src, tc.syms, []Option{
				WithOperationLimit(10_000_000), WithMemoryLimit(200_000_000),
			})
			if _, err := evalNode(e.root, ec, TAny, 0); err != nil {
				if strings.Contains(err.Error(), "regular-expression matching work") {
					t.Fatalf("refused by the step allowance: %v", err)
				}
				if isCorpus && knownCorpusRefusal(err) {
					t.Skipf("refused for another reason: %v", err)
				}
				t.Fatalf("unexpected evaluation error: %v", err)
			}
			if ec.m.reWork == nil {
				if isCorpus {
					t.Skip("no regex work")
				}
				t.Fatal("no regex work recorded")
			}
			if isCorpus {
				corpusRan++
			}
			steps, allowance := ec.m.reWork.Steps(), regexAllowance(ec.m.reScanned)
			ratio := float64(steps) / float64(allowance)
			t.Logf("steps=%d allowance=%d scanned=%d headroom=%.1fx", steps, allowance, ec.m.reScanned, 1/ratio)
			if ratio > worst {
				worst, worstName = ratio, tc.name
			}
			if steps*10 > allowance {
				t.Errorf("steps %d x10 exceeds allowance %d", steps, allowance)
			}
			if tc.bigSubject {
				t.Logf("steps per byte = %.2f", float64(steps)/float64(ec.m.reScanned))
				// Both products stay near 10^16, far below the int64 limit.
				if steps*10*realisticSubjectBytes > regexStepCeiling*ec.m.reScanned {
					t.Errorf("%d steps over %d bytes extrapolates past a tenth of the ceiling at %d bytes",
						steps, ec.m.reScanned, int64(realisticSubjectBytes))
				}
				if steps*10 > regexStepsPerByte*ec.m.reScanned {
					t.Errorf("%d steps over %d bytes exceeds a tenth of %d steps per byte",
						steps, ec.m.reScanned, regexStepsPerByte)
				}
			}
		})
	}
	if corpusRan < minCorpusRegexCases {
		t.Errorf("only %d of %d corpus cases ran, want at least %d", corpusRan, corpusCases, minCorpusRegexCases)
	}
	t.Logf("corpus cases ran: %d of %d; worst steps/allowance = %.4f (%s), headroom %.1fx",
		corpusRan, corpusCases, worst, worstName, 1/worst)
}
