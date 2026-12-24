// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol

import (
	"strings"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// DetectSourceFormat returns the OpenJD pathmapping source-path-format enum for
// path p: "URI" for a path with a URI scheme (e.g. "s3://bucket/prefix" or
// "https://host/path"; the EXPR path grammar's rule, [expr.IsURIPath]) in a
// job that declares EXPR, because "URI" is a source_path_format only under the
// EXPR extension; otherwise "WINDOWS" when p contains a backslash or starts
// with a drive-letter prefix (e.g. "C:"), and "POSIX" if not.
//
// The server's path map and the worker's staging rules both label their sources
// with it. The label reaches path_mapping.json, for OpenJD-aware applications,
// and the worker's path-mapping engine.
func DetectSourceFormat(p string, exprJob bool) string {
	if exprJob && expr.IsURIPath(p) {
		return "URI"
	}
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
