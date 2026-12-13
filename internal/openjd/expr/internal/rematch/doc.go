// SPDX-License-Identifier: AGPL-3.0-or-later

// Package rematch is a trimmed fork of the Go standard library's regexp
// matchers (regexp.go, exec.go, backtrack.go and onepass.go), taken from
// go1.26.7. It parses and compiles through the standard library's
// regexp/syntax, so the accepted syntax and the match semantics (Perl syntax,
// leftmost-first) are those of regexp.Compile.
//
// The copied files keep upstream's text and its BSD-3-Clause license (see
// LICENSE); apart from the package name, an added SPDX line, a few gofumpt
// formatting changes in onepass.go, deletions and the step counting below,
// they match upstream. Every line sqi added to them is marked "sqi:" (on the
// line, or in a comment heading the block), so diffing them against
// $GOROOT/src/regexp shows removed code and the marked additions.
//
// Removed: the byte-slice and io.RuneReader entry points (the types behind
// them are kept as internal plumbing), CompilePOSIX and Longest, Expand and
// ReplaceAll with template expansion, ReplaceAllFunc, the Match helpers,
// MarshalText and UnmarshalText, SubexpNames and SubexpIndex, LiteralPrefix
// and QuoteMeta. What is left is Compile, NumSubexp, String,
// FindStringSubmatchIndex, FindAllStringIndex, FindAllStringSubmatch, Split
// and ReplaceAllLiteralString. Added: FindAllStringSubmatchCount, which
// builds only the first matches and counts the rest (allMatches gained a
// reusable result slice for it), so re_findall can refuse a result too large
// to return without building it; FindAllStringSubmatch's body is replaced by
// a call to it that keeps every match.
//
// The fork exists so that matching can be counted and stopped: the standard
// library cannot be interrupted or metered. Every match method takes a *Work
// (work.go, sqi's own) and returns an error. The engines count steps into it,
// at least one per instruction they execute, and call its check function
// every CheckInterval steps and once as each method returns; a check that
// returns an error stops the search at once, as if nothing matched, and the
// method returns that error. Where the steps are counted:
//
//   - NFA (machine.match): per input position, the instructions step ran,
//     the instructions its adds queued for the next position, and one.
//   - Backtracker (tryBacktrack, backtrack): one per instruction, one per
//     start position, and one per 64 words of visited bits it clears, since
//     a search clears them all however little it matches. The check is made
//     as a job is popped and at each Alt, not at every instruction.
//   - One-pass (doOnePass): one per instruction, checked per rune.
//   - doExecute: searchSetupSteps (16) per search, for starting one, so an
//     iterating caller's restarts count at about what they cost.
//   - Capture slices, in every engine: capSteps(ncap), one step per 32 ints,
//     each time a whole slice is filled or copied (a search's result slice as
//     it starts and as it returns, the backtracker's second slice, each NFA
//     thread given a copy, each match recorded). Uncounted, a pattern with
//     thousands of groups and thousands of threads a position ran at 300-480
//     ns a step; a pattern with at most 14 groups pays nothing.
//
// Two upstream behaviors were changed, neither visible in results.
// tryBacktrack takes and returns its step count and check distance so they
// stay in registers across start positions. machine.init no longer reslices
// every pooled thread's capture slice; alloc does it for the thread it takes.
// The machine pool is shared by every regexp of a size class, so a regexp
// with many live threads made each later search on another walk them all
// (measured at about 400 ns per counted step).
//
// Speed against the standard library (go1.26.7, Apple M2 Max,
// FindAllStringIndex with one Work per benchmark, 10 interleaved runs,
// benchstat; BenchmarkMatch_Stdlib and BenchmarkMatch_Rematch in work_test.go):
//
//	pattern        subject   stdlib     rematch    change
//	\w+            1 KB      20.49µs    21.96µs    +7.2%  (backtracker)
//	\w+            100 KB    3.786ms    3.803ms    +0.5%  (NFA)
//	(\d+)-(\d+)    1 KB      17.08µs    18.20µs    +6.5%  (backtracker)
//	(\d+)-(\d+)    100 KB    2.176ms    2.218ms    +1.9%  (NFA)
//	[a-z]{30}X     1 KB      15.08µs    15.87µs    +5.3%  (backtracker)
//	[a-z]{30}X     100 KB    6.647ms    6.708ms    +0.9%  (NFA)
//	^[^#]*$        1 KB      12.20µs    13.12µs    +7.6%  (one-pass)
//	^[^#]*$        100 KB    1.203ms    1.294ms    +7.6%  (one-pass)
//	geomean                                        +4.6%
//
// Before the check distances were coarsened as described above, the
// backtracker rows were 8-13% slower than the standard library and the
// one-pass rows 9%. Without counting, the fork ran at the standard library's
// speed. The charges per search and per capture slice are constant adds
// (capSteps is zero for these patterns), so they do not move these numbers.
// Time per counted step, NFA over 1 MB: [a-z]{30}X 3.5 ns; patterns that
// match at every byte (x*, the empty pattern, \b, a) 2.6-2.9 ns through
// ReplaceAllLiteralString and 3.8-4.3 ns through FindAllStringIndex and Split,
// which allocate a result per match (9-19 ns before searchSetupSteps was
// charged); \w+ over short words ("ab cd ") 3.6-4.6 ns at 11.3 steps a byte.
// Capture-heavy patterns (100 to 8,300 groups) run at 4.1-7.8 ns a step, the
// slowest being thousands of empty groups walked at every position. A wide
// alternation (5,000 branches) runs at 9-11 ns a step with or without groups.
//
// The byte-slice and io.RuneReader plumbing named above was left in place
// rather than trimmed, to keep the diff against upstream small.
//
// To re-sync with a newer Go release, diff the four files against the new
// $GOROOT/src/regexp, take the upstream changes, re-apply the deletions above
// and the "sqi:" changes, and run this package's tests (TestWork_* and
// TestRematch_EachEngineIsExercised) and TestRematch_MatchesStdlib in the
// parent package. Re-run the benchmarks and update the table above.
package rematch
