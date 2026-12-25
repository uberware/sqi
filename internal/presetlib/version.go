// SPDX-License-Identifier: AGPL-3.0-or-later

package presetlib

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Semver is a parsed X.Y.Z version.
type Semver [3]int

// releaseVersion matches the server versions that name a release or a release
// candidate; the capture is the release's X.Y.Z.
var releaseVersion = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)(?:-rc\.?\d+)?$`)

// ParseSemver parses exactly X.Y.Z, digits only.
func ParseSemver(s string) (Semver, bool) {
	var v Semver
	parts := strings.Split(s, ".")
	if len(parts) != len(v) {
		return Semver{}, false
	}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 31)
		if err != nil {
			return Semver{}, false
		}
		v[i] = int(n)
	}
	return v, true
}

// CompareSemver returns -1, 0 or 1 as a is lower than, equal to or higher than b.
func CompareSemver(a, b Semver) int { return slices.Compare(a[:], b[:]) }

// ServerMeets reports whether a server of the given version may run a preset
// declaring minimum. A server version that does not name a release, such as
// "dev" or a git description of a source build, meets every well-formed
// minimum. A non-empty minimum that is not X.Y.Z is never met.
func ServerMeets(server, minimum string) bool {
	if minimum == "" {
		return true
	}
	lowest, ok := ParseSemver(minimum)
	if !ok {
		return false
	}
	m := releaseVersion.FindStringSubmatch(server)
	if m == nil {
		return true
	}
	have, ok := ParseSemver(m[1])
	return !ok || CompareSemver(have, lowest) >= 0
}

// Selection is the one index entry chosen for a preset name.
type Selection struct {
	Entry IndexEntry
	// Eligible is false when every version of the preset needs a newer server.
	Eligible bool
}

// Select chooses one entry per name for a server of the given version: the
// highest version it meets the minimum of, or, when it meets none, the one with
// the lowest minimum. Selections keep the order of each name's first kept entry.
// Entries with a malformed MinSqiVersion are returned in skipped instead.
func Select(entries []IndexEntry, server string) (selected []Selection, skipped []IndexEntry) {
	at := make(map[string]int, len(entries))
	for _, e := range entries {
		if e.MinSqiVersion != "" {
			if _, ok := ParseSemver(e.MinSqiVersion); !ok {
				skipped = append(skipped, e)
				continue
			}
		}
		next := Selection{Entry: e, Eligible: ServerMeets(server, e.MinSqiVersion)}
		i, seen := at[e.Name]
		switch {
		case !seen:
			at[e.Name] = len(selected)
			selected = append(selected, next)
		case better(next, selected[i]):
			selected[i] = next
		}
	}
	return selected, skipped
}

// better reports whether a should replace b as the choice for their name.
func better(a, b Selection) bool {
	if a.Eligible != b.Eligible {
		return a.Eligible
	}
	if !a.Eligible {
		// Both minimums are well formed: an ineligible entry always has one.
		x, _ := ParseSemver(a.Entry.MinSqiVersion)
		y, _ := ParseSemver(b.Entry.MinSqiVersion)
		if c := CompareSemver(x, y); c != 0 {
			return c < 0
		}
	}
	return CompareVersions(a.Entry.Version, b.Entry.Version) > 0
}

// CompareVersions orders preset versions: a version that is X.Y.Z ranks above
// one that is not, and two that are not are equal.
func CompareVersions(a, b string) int {
	x, xok := ParseSemver(a)
	y, yok := ParseSemver(b)
	return cmp.Or(cmp.Compare(boolRank(xok), boolRank(yok)), CompareSemver(x, y))
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
