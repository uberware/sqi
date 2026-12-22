// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol_test

import (
	"testing"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestDetectSourceFormat verifies the POSIX/WINDOWS path-format heuristic used
// for path-mapping rules that are not labeled "URI".
func TestDetectSourceFormat(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/nfs/projects/shot.ma", "POSIX"},
		{"/mnt/nas/assets", "POSIX"},
		{"s3://bucket/assets", "POSIX"},
		{`C:\projects\shot.ma`, "WINDOWS"},
		{`c:\lowercase\drive`, "WINDOWS"},
		{`\\server\share\file`, "WINDOWS"},
		{"C:/mixed/slash", "WINDOWS"}, // drive letter triggers WINDOWS even without backslash
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			if got := protocol.DetectSourceFormat(tc.path); got != tc.want {
				t.Errorf("DetectSourceFormat(%q) = %q; want %q", tc.path, got, tc.want)
			}
		})
	}
}
