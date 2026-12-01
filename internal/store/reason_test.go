// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/uberware/sqi/internal/store"
)

func TestTruncateReason(t *testing.T) {
	short := "scratch disk full"
	exact := strings.Repeat("a", store.MaxReasonBytes)
	tests := []struct {
		name, in string
	}{
		{"short", short},
		{"exactly the bound", exact},
		{"ascii over the bound", strings.Repeat("a", store.MaxReasonBytes+500)},
		{"multi-byte over the bound", strings.Repeat("€", store.MaxReasonBytes)},
		{"multi-byte straddling the bound", strings.Repeat("a", store.MaxReasonBytes-4) + strings.Repeat("€", 10)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := store.TruncateReason(tt.in)
			if len(tt.in) <= store.MaxReasonBytes {
				if got != tt.in {
					t.Fatalf("TruncateReason changed a reason within the bound: %q", got)
				}
				return
			}
			if len(got) > store.MaxReasonBytes {
				t.Fatalf("len = %d, want at most %d", len(got), store.MaxReasonBytes)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("result is not valid UTF-8: %q", got[len(got)-8:])
			}
			if !strings.HasSuffix(got, "…") {
				t.Fatalf("result does not mark the cut: %q", got[len(got)-8:])
			}
			if !strings.HasPrefix(tt.in, strings.TrimSuffix(got, "…")) {
				t.Fatal("result is not a prefix of the input")
			}
		})
	}
}
