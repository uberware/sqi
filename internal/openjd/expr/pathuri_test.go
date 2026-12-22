// SPDX-License-Identifier: AGPL-3.0-or-later

package expr_test

import (
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// TestIsURIPath pins the URI test path values are parsed with: a scheme of an
// ASCII letter and at least one more scheme character, then "://". A one-letter
// scheme is a Windows drive ("C://scenes" is a local path).
func TestIsURIPath(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"s3://bucket/key", true},
		{"s3://bucket", true},
		{"https://host/path", true},
		{"fsx://vol/data", true},
		{"a+b.c-d://x", true},
		{"C://scenes", false},
		{"s3:bucket", false},
		{"3s://bucket", false},
		{"/mnt/s3://x", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := expr.IsURIPath(tc.in); got != tc.want {
			t.Errorf("IsURIPath(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
