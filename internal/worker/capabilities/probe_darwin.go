// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin

package capabilities

import (
	"encoding/binary"
	"syscall"

	"golang.org/x/sys/unix"
)

// OSVersion queries the kern.osproductversion sysctl, which returns the
// human-readable macOS version string, e.g. "14.5". Returns an empty string
// on failure.
func (*defaultProbe) OSVersion() string {
	return darwinOSVersion()
}

// RAMMb queries the hw.memsize sysctl, which returns total physical RAM as a
// uint64 (bytes). Returns 0 on failure.
func (*defaultProbe) RAMMb() int {
	return darwinRAMMb()
}

// detectGPU reports the GPU of an Apple Silicon Mac from sysctl values; see
// [appleGPU]. Intel Macs are not covered: describing their GPUs needs IOKit
// through CGo, or an external process.
func detectGPU() GPUInfo {
	chip, err := syscall.Sysctl("machdep.cpu.brand_string")
	if err != nil {
		chip = ""
	}
	return appleGPU(sysctlFlag("hw.optional.arm64"), sysctlFlag("kern.hv_vmm_present"), chip, darwinRAMMb())
}

// ── helpers ────────────────────────────────────────────────────────────────────

func darwinOSVersion() string {
	s, err := syscall.Sysctl("kern.osproductversion")
	if err != nil {
		return ""
	}
	return s
}

func darwinRAMMb() int {
	// hw.memsize is an 8-byte little-endian uint64 on all Apple silicon and
	// Intel Mac hardware.
	raw, err := unix.SysctlRaw("hw.memsize")
	if err != nil || len(raw) < 8 {
		return 0
	}
	mb := binary.LittleEndian.Uint64(raw) / (1024 * 1024)
	if mb > uint64(^uint(0)>>1) {
		return int(^uint(0) >> 1)
	}
	return int(mb)
}

// sysctlFlag reports whether the integer sysctl name exists and is not zero.
func sysctlFlag(name string) bool {
	v, err := unix.SysctlUint32(name)
	return err == nil && v != 0
}
