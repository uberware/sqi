// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol

import "strings"

// DetectSourceFormat returns the OpenJD pathmapping source-path-format enum for
// path p: "WINDOWS" when p contains a backslash or starts with a drive-letter
// prefix (e.g. "C:"), "POSIX" otherwise.
//
// The server's path map (detectPathFormat in internal/scheduler/assign.go)
// falls back to it for any root that is not labeled "URI", and the worker's
// staging package uses it to populate SourcePathFormat on staging-produced
// PathMapRules so that the written path_mapping.json is valid against the
// OpenJD pathmapping-1.0 schema (which requires "POSIX" or "WINDOWS"). It
// lives here because both binaries link this package.
func DetectSourceFormat(p string) string {
	if strings.Contains(p, `\`) {
		return "WINDOWS"
	}
	// Drive-letter prefix: a single ASCII letter followed by a colon, e.g. "C:".
	if len(p) >= 2 && p[1] == ':' {
		c := p[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return "WINDOWS"
		}
	}
	return "POSIX"
}
