// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin

package capabilities

import (
	"runtime"
	"strings"
	"testing"
)

func TestDarwinGPU_AppleSilicon(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("needs an Apple Silicon Mac")
	}
	if sysctlFlag("kern.hv_vmm_present") {
		if got := newDefaultProbe().GPUInfo(); got != (GPUInfo{}) {
			t.Errorf("GPUInfo() = %+v in a virtual machine, want no GPU", got)
		}
		return
	}
	p := newDefaultProbe()
	got := p.GPUInfo()
	if got.Vendor != "Apple" || got.Count != 1 || !strings.HasPrefix(got.Model, "Apple M") {
		t.Errorf("GPUInfo() = %+v, want one Apple GPU named after the chip", got)
	}
	if got.VRAMMb <= 0 || got.VRAMMb >= p.RAMMb() {
		t.Errorf("GPU memory = %d MiB, want a part of the %d MiB of RAM", got.VRAMMb, p.RAMMb())
	}
}
