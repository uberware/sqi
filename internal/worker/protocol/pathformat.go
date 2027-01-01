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
	if hasDrive(p) {
		return "WINDOWS"
	}
	return "POSIX"
}

// FolderRule returns the rule that maps the folder source, and what is below it,
// to dest, labeled by [DetectSourceFormat]. A URI source loses the slashes that
// end it, because in a URI rule they would count ([expr.TrimURIPath]).
func FolderRule(source, dest string, exprJob bool) PathMapRule {
	return PathMapRule{
		SourcePathFormat: DetectSourceFormat(source, exprJob),
		SourcePath:       expr.TrimURIPath(source),
		DestinationPath:  dest,
	}
}

// hasDrive reports whether p starts with a drive: an ASCII letter and a colon.
func hasDrive(p string) bool {
	return len(p) >= 2 && p[1] == ':' &&
		(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z')
}

// AbsoluteRoot returns the storage-location root as an absolute path, and
// whether it is one: a URI, a POSIX path, a UNC path or a path on a drive. A
// drive alone ("P:") means the drive's root, so it gains its separator: to
// Windows "P:" is the drive's current directory, a relative path, and as the
// source of a path-mapping rule it matches no path on the drive.
func AbsoluteRoot(root string) (string, bool) {
	if hasDrive(root) {
		if len(root) == 2 {
			return root + `\`, true
		}
		return root, root[2] == '/' || root[2] == '\\'
	}
	return root, strings.HasPrefix(root, "/") || strings.HasPrefix(root, `\\`) || expr.IsURIPath(root)
}
