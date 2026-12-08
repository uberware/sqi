// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
)

// LoadBaseline reads a baseline file: one known-failing test ID per line.
// Blank lines are ignored, and everything from a '#' to end of line is a
// comment. A missing file yields an empty baseline, not an error.
func LoadBaseline(path string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	err := scanBaseline(path, func(_ int, entry, _ string) error {
		out[entry] = struct{}{}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// scanBaseline calls fn for each entry line of the baseline at path, with
// the line number, the entry and its comment, both trimmed. Blank and
// comment-only lines are skipped, and a missing file has no lines.
func scanBaseline(path string, fn func(n int, entry, comment string) error) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open baseline: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for n := 1; scanner.Scan(); n++ {
		entry, comment, _ := strings.Cut(scanner.Text(), "#")
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if err := fn(n, entry, strings.TrimSpace(comment)); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read baseline: %w", err)
	}
	return nil
}

// DiffBaseline compares results against the baseline in three directions.
//
// regressions are live tests that failed but are not in the baseline. stale
// are live tests that are in the baseline but passed. orphaned are baseline
// entries that match no live result: the fixture is missing from results
// (upstream deleted or renamed it), or it is not StateLive (for example a
// base/env_templates fixture, which Classify marks StateNotApplicable). The
// regression and stale checks look only at live results, so without the
// orphan check such an entry would never be flagged.
//
// Checking all three directions keeps the baseline from becoming a permanent
// ignore-list: an entry for a passing test or for no live test must be
// removed.
//
// Not-applicable results are neither pass nor fail and are skipped for
// regressions and stale. All three slices are sorted for stable output.
func DiffBaseline(results []Result, baseline map[string]struct{}) (regressions, stale, orphaned []string) {
	live := make(map[string]struct{}, len(results))
	for _, r := range results {
		if r.State != StateLive {
			continue
		}
		live[r.ID()] = struct{}{}

		_, listed := baseline[r.ID()]
		switch {
		case !r.Passed && !listed:
			regressions = append(regressions, r.ID())
		case r.Passed && listed:
			stale = append(stale, r.ID())
		}
	}

	for id := range baseline {
		if _, ok := live[id]; !ok {
			orphaned = append(orphaned, id)
		}
	}

	sort.Strings(regressions)
	sort.Strings(stale)
	sort.Strings(orphaned)
	return regressions, stale, orphaned
}
