// SPDX-License-Identifier: AGPL-3.0-or-later

package expr_test

import (
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// TestMapPath pins the exported path-mapping entry point: the OpenJD
// algorithm apply_path_mapping uses, with a matched result rendered as a path
// in dst and an unmatched input returned byte for byte.
func TestMapPath(t *testing.T) {
	posix := func(src, dst string) expr.PathMapRule {
		return expr.PathMapRule{SourceFormat: expr.PathMapPOSIX, SourcePath: src, DestinationPath: dst}
	}
	uri := func(src, dst string) expr.PathMapRule {
		return expr.PathMapRule{SourceFormat: expr.PathMapURI, SourcePath: src, DestinationPath: dst}
	}
	tests := []struct {
		name    string
		in      string
		rules   []expr.PathMapRule
		dst     expr.PathFormat
		want    string
		matched bool
	}{
		{"whole components match", "/original/path", []expr.PathMapRule{posix("/original", "/mapped")}, expr.PathPOSIX, "/mapped/path", true},
		{"source equal to the input", "/original", []expr.PathMapRule{posix("/original", "/mapped")}, expr.PathPOSIX, "/mapped", true},
		{"a partial component does not match", "/original2/path", []expr.PathMapRule{posix("/original", "/mapped")}, expr.PathPOSIX, "/original2/path", false},
		{"the source with the most names wins", "/a/b/c", []expr.PathMapRule{posix("/a", "/x"), posix("/a/b", "/y")}, expr.PathPOSIX, "/y/c", true},
		{"no rules", "/a//b/", nil, expr.PathPOSIX, "/a//b/", false},
		{"unmatched text is not normalized", "/a//b/", []expr.PathMapRule{posix("/z", "/y")}, expr.PathPOSIX, "/a//b/", false},
		{"uri source on a segment boundary", "s3://my-bucket/assets/x.exr", []expr.PathMapRule{uri("s3://my-bucket/assets", "/mnt/assets")}, expr.PathPOSIX, "/mnt/assets/x.exr", true},
		{"uri source is not a substring match", "s3://my-bucket/assets2/x.exr", []expr.PathMapRule{uri("s3://my-bucket/assets", "/mnt/assets")}, expr.PathPOSIX, "s3://my-bucket/assets2/x.exr", false},
		{"windows destination", "/projects/shot/a.exr", []expr.PathMapRule{posix("/projects", `Z:\renders`)}, expr.PathWindows, `Z:\renders\shot\a.exr`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, matched := expr.MapPath(tc.in, tc.rules, tc.dst)
			if got != tc.want || matched != tc.matched {
				t.Errorf("MapPath(%q) = (%q, %v), want (%q, %v)", tc.in, got, matched, tc.want, tc.matched)
			}
		})
	}
}
