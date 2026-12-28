// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

// gpu.go holds the platform-independent half of GPU detection: the rules that
// turn what the platform files read into a [GPUInfo]. Keeping them out of the
// platform files lets every platform test them against captured values.

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// gpuProbeTimeout bounds GPU detection as a whole, so a hung driver delays the
// worker's start instead of preventing it. It leaves room for the shorter limit
// the Linux probe gives nvidia-smi.
const gpuProbeTimeout = 10 * time.Second

// GPUConfig overrides the detected GPU. A nil field keeps the detected value.
type GPUConfig struct {
	// Count is the number of GPUs to report. 0 reports no GPU.
	// Env: SQI_WORKER_CAPABILITIES_GPU_COUNT
	Count *int `yaml:"count"`
	// MemoryMb is the memory of each GPU in mebibytes. It has no effect on a
	// worker that reports no GPU.
	// Env: SQI_WORKER_CAPABILITIES_GPU_MEMORY_MB
	MemoryMb *int `yaml:"memory_mb"`
}

// apply returns gpu with c's overrides in place.
func (c GPUConfig) apply(gpu GPUInfo) GPUInfo {
	if c.Count != nil {
		gpu.Count = *c.Count
	}
	if gpu.Count == 0 {
		return GPUInfo{}
	}
	if c.MemoryMb != nil {
		gpu.VRAMMb = *c.MemoryMb
	}
	return gpu
}

// configuredProbe is a [Probe] with the operator's GPU overrides in place.
type configuredProbe struct {
	Probe

	gpu GPUConfig
	// detected, when set, receives the GPU as it was before the overrides.
	detected *GPUInfo
}

// GPUInfo does not query a GPU the configuration hides, so that hiding one also
// avoids waiting for its driver.
func (p configuredProbe) GPUInfo() GPUInfo {
	if p.gpu.Count != nil && *p.gpu.Count == 0 {
		return GPUInfo{}
	}
	info := p.Probe.GPUInfo()
	if p.detected != nil {
		*p.detected = info
	}
	return p.gpu.apply(info)
}

// detectConfigured is [Detect] with the operator's GPU overrides in place,
// keeping what was detected beside what is advertised.
func detectConfigured(p Probe, cfg GPUConfig) Capabilities {
	var detected GPUInfo
	caps := Detect(configuredProbe{Probe: p, gpu: cfg, detected: &detected})
	caps.DetectedGPU = detected
	return caps
}

// within returns probe's result. It returns the zero value, and logs a warning
// naming what was probed, if probe panics or has not returned after limit. A
// probe that never returns keeps its goroutine.
func within[T any](what string, limit time.Duration, probe func() T) T {
	logger := slog.Default()
	done := make(chan T, 1)
	go func() {
		var v T
		defer func() {
			if r := recover(); r != nil {
				logger.WarnContext(context.Background(), "capability probe failed", slog.String("probe", what), slog.Any("panic", r))
			}
			done <- v
		}()
		v = probe()
	}()
	select {
	case v := <-done:
		return v
	case <-time.After(limit):
		logger.WarnContext(context.Background(), "capability probe timed out", slog.String("probe", what), slog.Duration("limit", limit))
		var zero T
		return zero
	}
}

// ── Windows ───────────────────────────────────────────────────────────────────

// pciID identifies a model of PCI device.
type pciID struct{ vendor, device uint32 }

const pciVendorIntel = 0x8086

// gpuVendors names the PCI vendors whose display adapters count as GPUs.
var gpuVendors = map[uint32]string{
	0x10DE:         "NVIDIA",
	0x1002:         "AMD",
	pciVendorIntel: "Intel",
}

// displayAdapter is a display device as Windows describes it.
type displayAdapter struct {
	hardwareID string // most specific PnP hardware ID
	model      string
	service    string // the driver's service name
	bus        int    // PCI bus number
	working    bool   // Windows reports no problem with the device
	memory     uint64 // dedicated memory in bytes, 0 when unknown
}

// pci returns the adapter's PCI ID and vendor name. ok is false for an adapter
// that is not a PCI device or whose vendor is not in [gpuVendors].
func (a displayAdapter) pci() (id pciID, vendor string, ok bool) {
	if _, err := fmt.Sscanf(strings.ToUpper(a.hardwareID), `PCI\VEN_%04X&DEV_%04X`, &id.vendor, &id.device); err != nil {
		return pciID{}, "", false
	}
	vendor, ok = gpuVendors[id.vendor]
	return id, vendor, ok
}

// discreteGPU summarizes the working discrete GPUs among adapters. Count covers
// all of them; the other fields describe the one with the least memory, so a
// job matched on GPU memory fits whichever GPU it lands on.
//
// integrated says whether an adapter is integrated, for the adapters Windows
// could answer for. Of the others, an Intel adapter on PCI bus 0 is taken as
// integrated. The rule is limited to Intel because a virtual machine can present
// a passed-through card on bus 0.
func discreteGPU(adapters []displayAdapter, integrated map[pciID]bool) GPUInfo {
	var gpu GPUInfo
	for _, a := range adapters {
		id, vendor, ok := a.pci()
		// BasicDisplay is the driver Windows falls back to when the card's own
		// is not installed. It cannot render.
		if !ok || !a.working || strings.EqualFold(a.service, "BasicDisplay") {
			continue
		}
		isIntegrated, known := integrated[id]
		if !known {
			isIntegrated = id.vendor == pciVendorIntel && a.bus == 0
		}
		if isIntegrated {
			continue
		}
		mb := int(min(a.memory/(1024*1024), math.MaxInt32))
		gpu.Mixed = gpu.Mixed || (gpu.Count > 0 && vendor != gpu.Vendor)
		if gpu.Count == 0 || mb < gpu.VRAMMb {
			gpu.Vendor, gpu.Model, gpu.VRAMMb = vendor, a.model, mb
		}
		gpu.Count++
	}
	return gpu
}

// adapterMemory decodes a driver's memory-size registry value. Drivers store it
// as a 4- or 8-byte integer or as binary data of the same length.
func adapterMemory(raw []byte) uint64 {
	switch len(raw) {
	case 4:
		return uint64(binary.LittleEndian.Uint32(raw))
	case 8:
		return binary.LittleEndian.Uint64(raw)
	default:
		return 0
	}
}

// ── macOS ─────────────────────────────────────────────────────────────────────

// appleGPU describes the GPU of an Apple Silicon Mac, which is part of the chip
// and uses the machine's RAM. Its memory is reported as three quarters of the
// RAM: near what Metal recommends as a working set, and short of the memory the
// system and the render's own process need.
//
// An Intel Mac and a virtual machine get the zero GPUInfo.
func appleGPU(silicon, virtual bool, chip string, ramMb int) GPUInfo {
	if !silicon || virtual {
		return GPUInfo{}
	}
	return GPUInfo{Vendor: "Apple", Model: chip, VRAMMb: ramMb * 3 / 4, Count: 1}
}

// ── nvidia-smi ────────────────────────────────────────────────────────────────

// nvidiaSMIMemory asks nvidia-smi, at the path or command name tool, for the
// memory of the host's smallest NVIDIA GPU in mebibytes. It returns 0 when the
// tool is missing, fails, or has not answered within limit.
func nvidiaSMIMemory(tool string, limit time.Duration) int {
	// within covers what the context cannot: a tool stuck in the driver does
	// not exit when it is killed. Its extra second lets the context kill the
	// tool first, so that a short-lived command does not leave it running.
	return within("nvidia-smi", limit+time.Second, func() int {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		cmd := exec.CommandContext(ctx, tool, "--query-gpu=memory.total", "--format=csv,noheader,nounits")
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		if err != nil {
			slog.Default().WarnContext(ctx, "cannot read GPU memory from nvidia-smi", slog.Any("error", err))
			return 0
		}
		mb := parseNvidiaSMIMemory(string(out))
		if mb == 0 {
			slog.Default().WarnContext(ctx, "cannot read GPU memory from nvidia-smi: it did not print a figure for every GPU",
				slog.String("output", string(out[:min(len(out), 200)])))
		}
		return mb
	})
}

// parseNvidiaSMIMemory returns the smallest of the figures in out, which has
// one line per GPU, or 0 if any line is not a figure.
func parseNvidiaSMIMemory(out string) int {
	smallest := 0
	for line := range strings.Lines(out) {
		mb, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			return 0
		}
		if smallest == 0 || mb < smallest {
			smallest = mb
		}
	}
	return smallest
}
