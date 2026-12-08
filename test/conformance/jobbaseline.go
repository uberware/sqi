// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// LoadReasonedBaseline reads a baseline whose every entry carries a reason:
// one fixture path per line, then '#' and the reason. A line that is only a
// comment, or blank, is ignored. An entry with no reason, or listed twice, is
// an error: a bare path records that something fails without saying what.
// A missing file yields an empty baseline.
func LoadReasonedBaseline(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open baseline: %w", err)
	}
	defer func() { _ = f.Close() }()

	out := map[string]string{}
	scanner := bufio.NewScanner(f)
	for n := 1; scanner.Scan(); n++ {
		entry, reason, _ := strings.Cut(scanner.Text(), "#")
		entry, reason = strings.TrimSpace(entry), strings.TrimSpace(reason)
		if entry == "" {
			continue
		}
		if reason == "" {
			return nil, fmt.Errorf("%s line %d: %s has no reason", path, n, entry)
		}
		if _, dup := out[entry]; dup {
			return nil, fmt.Errorf("%s line %d: duplicate entry %s", path, n, entry)
		}
		out[entry] = reason
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read baseline: %w", err)
	}
	return out, nil
}

// BaselineSet is the set of paths baseline lists, the form [DiffBaseline] and
// [Rollup] take.
func BaselineSet(baseline map[string]string) map[string]struct{} {
	set := make(map[string]struct{}, len(baseline))
	for path := range baseline {
		set[path] = struct{}{}
	}
	return set
}

// DiffJobBaseline is [DiffBaseline] for job fixtures. A baselined fixture in
// runOnSkipped was not run on this OS, so it is neither stale nor orphaned: a
// Windows-only failure stays listed on a Linux run. Any other not-applicable
// fixture in the baseline is still orphaned, since it can never run.
func DiffJobBaseline(results []Result, baseline map[string]string, runOnSkipped map[string]bool) (regressions, stale, orphaned []string) {
	set := BaselineSet(baseline)
	for path := range runOnSkipped {
		delete(set, path)
	}
	return DiffBaseline(results, set)
}
