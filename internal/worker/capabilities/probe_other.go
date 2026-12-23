// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux && !darwin && !windows

package capabilities

// OSVersion returns an empty string on platforms without explicit support.
func (*defaultProbe) OSVersion() string { return "" }

// RAMMb returns 0 on platforms without explicit support.
func (*defaultProbe) RAMMb() int { return 0 }

// detectGPU returns a zero GPUInfo on platforms without explicit support.
func detectGPU() GPUInfo { return GPUInfo{} }
