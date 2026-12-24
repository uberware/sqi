// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"maps"
	"testing"
)

func TestOverlayEnv(t *testing.T) {
	over := map[string]string{"CUDA_VISIBLE_DEVICES": "1"}
	for name, tt := range map[string]struct {
		fold bool
		want map[string]string
	}{
		"names are case sensitive": {false, map[string]string{"Cuda_Visible_Devices": "0", "CUDA_VISIBLE_DEVICES": "1"}},
		"names fold case":          {true, map[string]string{"CUDA_VISIBLE_DEVICES": "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"Cuda_Visible_Devices": "0"}
			overlayEnv(env, over, tt.fold)
			if !maps.Equal(env, tt.want) {
				t.Errorf("env = %v, want %v", env, tt.want)
			}
		})
	}
}
