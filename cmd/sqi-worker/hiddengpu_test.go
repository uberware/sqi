// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/worker/capabilities"
)

func TestWarnHiddenGPUs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported int
		visible  string // CUDA_VISIBLE_DEVICES; empty for unset
		want     bool
	}{
		{"not limited", 2, "", false},
		{"all hidden", 2, "-1", true},
		{"one hidden", 2, "1", true},
		{"all visible", 2, "0,1", false},
		{"count set to match", 1, "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			caps := capabilities.Capabilities{
				GPU:         capabilities.GPUInfo{Vendor: "NVIDIA", Count: tc.reported},
				DetectedGPU: capabilities.GPUInfo{Vendor: "NVIDIA", Count: 2},
			}
			lookup := func(name string) (string, bool) {
				return tc.visible, name == "CUDA_VISIBLE_DEVICES" && tc.visible != ""
			}
			warnHiddenGPUs(t.Context(), caps, lookup, slog.New(slog.NewTextHandler(&logged, nil)))
			if got := strings.Contains(logged.String(), "CUDA_VISIBLE_DEVICES"); got != tc.want {
				t.Errorf("warned = %v, want %v: %s", got, tc.want, logged.String())
			}
		})
	}
}
