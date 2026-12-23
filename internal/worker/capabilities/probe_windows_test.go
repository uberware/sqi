// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package capabilities

import "testing"

// TestWindowsGPU_MatchesEnumeration checks the real device query against the
// adapters it is built from: whatever this host has, the query must not fail,
// and every working adapter from a known vendor must carry a model name.
func TestWindowsGPU_MatchesEnumeration(t *testing.T) {
	adapters, err := displayAdapters()
	if err != nil {
		t.Fatalf("displayAdapters: %v", err)
	}
	integrated := integratedAdapters()
	for _, a := range adapters {
		t.Logf("adapter: %+v", a)
		if _, _, ok := a.pci(); ok && a.working && a.model == "" {
			t.Errorf("adapter %s has no model", a.hardwareID)
		}
	}
	t.Logf("integrated: %v", integrated)
	if procDXCoreCreateAdapterFactory.Find() == nil && integrated == nil {
		t.Error("DXCore is present but was not read")
	}

	got := newDefaultProbe().GPUInfo()
	t.Logf("GPU: %+v", got)
	if want := discreteGPU(adapters, integrated); got != want {
		t.Errorf("GPUInfo() = %+v, want %+v", got, want)
	}
}
