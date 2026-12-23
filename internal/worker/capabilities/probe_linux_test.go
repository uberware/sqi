// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux

package capabilities

import (
	"os"
	"path/filepath"
	"testing"
)

// nvidiaInformation follows the fields NVIDIA's open kernel module prints
// (kernel-open/nvidia/nv-procfs.c). None of them is a memory size.
const nvidiaInformation = `Model: 		 NVIDIA GeForce RTX 2070
IRQ:   		 139
GPU UUID: 	 GPU-00000000-0000-0000-0000-000000000000
Video BIOS: 	 90.06.18.00.21
Bus Type: 	 PCIe
DMA Size: 	 47 bits
DMA Mask: 	 0x7fffffffffff
Bus Location: 	 0000:01:00.0
Device Minor: 	 0
GPU Firmware: 	 N/A
GPU Excluded:	 No
`

func TestNvidiaProcGPU(t *testing.T) {
	t.Run("driver not loaded", func(t *testing.T) {
		if got := nvidiaProcGPU(filepath.Join(t.TempDir(), "gpus")); got != (GPUInfo{}) {
			t.Errorf("nvidiaProcGPU() = %+v, want no GPU", got)
		}
	})

	t.Run("two GPUs", func(t *testing.T) {
		dir := t.TempDir()
		for _, bus := range []string{"0000:01:00.0", "0000:02:00.0"} {
			if err := os.MkdirAll(filepath.Join(dir, bus), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, bus, "information"), []byte(nvidiaInformation), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want := GPUInfo{Vendor: "NVIDIA", Model: "NVIDIA GeForce RTX 2070", Count: 2}
		if got := nvidiaProcGPU(dir); got != want {
			t.Errorf("nvidiaProcGPU() = %+v, want %+v", got, want)
		}
	})
}
