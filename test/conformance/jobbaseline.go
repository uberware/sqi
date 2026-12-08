// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

import "fmt"

// LoadReasonedBaseline reads a baseline whose every entry carries a reason:
// one fixture path per line, then '#' and the reason. A line that is only a
// comment, or blank, is ignored. An entry with no reason, or listed twice, is
// an error: a bare path records that something fails without saying what.
// A missing file yields an empty baseline.
func LoadReasonedBaseline(path string) (map[string]string, error) {
	out := map[string]string{}
	err := scanBaseline(path, func(n int, entry, reason string) error {
		if reason == "" {
			return fmt.Errorf("%s line %d: %s has no reason", path, n, entry)
		}
		if _, dup := out[entry]; dup {
			return fmt.Errorf("%s line %d: duplicate entry %s", path, n, entry)
		}
		out[entry] = reason
		return nil
	})
	if err != nil {
		return nil, err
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
func DiffJobBaseline(results []Result, baseline map[string]string, runOnSkipped map[string]struct{}) (regressions, stale, orphaned []string) {
	set := BaselineSet(baseline)
	for path := range runOnSkipped {
		delete(set, path)
	}
	return DiffBaseline(results, set)
}
