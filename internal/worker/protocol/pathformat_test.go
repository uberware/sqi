// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol_test

import (
	"testing"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestDetectSourceFormat verifies the URI, WINDOWS and POSIX classification. A
// URI is a scheme of two or more characters followed by "://", the EXPR path
// grammar's rule, so a drive letter followed by two slashes stays a Windows
// path. "URI" is a source_path_format only under the EXPR extension, so a job
// without EXPR gets "POSIX" for a URI source.
func TestDetectSourceFormat(t *testing.T) {
	tests := []struct {
		in      string
		exprJob string // the label for a job that declares EXPR
		baseJob string // the label for a job that does not
	}{
		{"/nfs/projects/shot.ma", "POSIX", "POSIX"},
		{"s3://bucket/assets", "URI", "POSIX"},
		{"s3://bucket", "URI", "POSIX"},
		{"https://cdn.example.com/models", "URI", "POSIX"},
		{"fsx://vol/data", "URI", "POSIX"},
		{"C://scenes", "WINDOWS", "WINDOWS"},
		{"s3:bucket", "POSIX", "POSIX"},
		{"/mnt/s3://odd", "POSIX", "POSIX"},
		{`C:\projects\shot.ma`, "WINDOWS", "WINDOWS"},
		{`c:\lowercase\drive`, "WINDOWS", "WINDOWS"},
		{`\\server\share\file`, "WINDOWS", "WINDOWS"},
		{`relative\path`, "WINDOWS", "WINDOWS"},
		{"C:/mixed/slash", "WINDOWS", "WINDOWS"}, // a drive letter alone means WINDOWS
		{"d:/lower/drive", "WINDOWS", "WINDOWS"},
		{"", "POSIX", "POSIX"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			if got := protocol.DetectSourceFormat(tc.in, true); got != tc.exprJob {
				t.Errorf("DetectSourceFormat(%q, EXPR) = %q; want %q", tc.in, got, tc.exprJob)
			}
			if got := protocol.DetectSourceFormat(tc.in, false); got != tc.baseJob {
				t.Errorf("DetectSourceFormat(%q, no EXPR) = %q; want %q", tc.in, got, tc.baseJob)
			}
		})
	}
}
