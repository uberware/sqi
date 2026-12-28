// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The two adapters below hold the values SetupAPI, the driver registry keys and
// DXCore returned on a Windows 11 laptop with an RTX 2070 and an integrated
// Intel GPU.
var (
	laptopIntel = displayAdapter{
		hardwareID: `PCI\VEN_8086&DEV_9BC4&SUBSYS_12B81462&REV_05`,
		model:      "Intel(R) UHD Graphics",
		service:    "igfx",
		bus:        0,
		working:    true,
		memory:     1 << 30,
	}
	laptopNVIDIA = displayAdapter{
		hardwareID: `PCI\VEN_10DE&DEV_1F14&SUBSYS_12B81462&REV_A1`,
		model:      "NVIDIA GeForce RTX 2070",
		service:    "nvlddmkm",
		bus:        1,
		working:    true,
		memory:     8589934592,
	}
	laptopIntegrated = map[pciID]bool{
		{vendor: 0x8086, device: 0x9BC4}: true,
		{vendor: 0x10DE, device: 0x1F14}: false,
	}
)

func TestDiscreteGPU(t *testing.T) {
	rtx2070 := GPUInfo{Vendor: "NVIDIA", Model: "NVIDIA GeForce RTX 2070", VRAMMb: 8192, Count: 1}

	with := func(a displayAdapter, change func(*displayAdapter)) displayAdapter {
		change(&a)
		return a
	}
	amd := displayAdapter{
		hardwareID: `PCI\VEN_1002&DEV_73BF&SUBSYS_0E3A1002&REV_C3`,
		model:      "AMD Radeon RX 6800 XT", service: "amdkmdag", bus: 3, working: true, memory: 16 << 30,
	}
	arc := displayAdapter{
		hardwareID: `PCI\VEN_8086&DEV_56A0&SUBSYS_10208086&REV_08`,
		model:      "Intel(R) Arc(TM) A770 Graphics", service: "igfxnd", bus: 3, working: true, memory: 16 << 30,
	}

	tests := []struct {
		name       string
		adapters   []displayAdapter
		integrated map[pciID]bool
		want       GPUInfo
	}{
		{"laptop: the integrated GPU does not count", []displayAdapter{laptopIntel, laptopNVIDIA}, laptopIntegrated, rtx2070},
		{"laptop without DXCore: Intel on bus 0 is integrated", []displayAdapter{laptopIntel, laptopNVIDIA}, nil, rtx2070},
		{"laptop where DXCore could not classify the Intel GPU", []displayAdapter{laptopIntel, laptopNVIDIA}, map[pciID]bool{{vendor: 0x10DE, device: 0x1F14}: false}, rtx2070},
		{"DXCore says an Intel GPU on bus 0 is discrete", []displayAdapter{with(arc, func(a *displayAdapter) { a.bus = 0 })}, map[pciID]bool{{vendor: 0x8086, device: 0x56A0}: false}, GPUInfo{Vendor: "Intel", Model: arc.model, VRAMMb: 16384, Count: 1}},
		{"passed-through card on bus 0 without DXCore", []displayAdapter{with(laptopNVIDIA, func(a *displayAdapter) { a.bus = 0 })}, nil, rtx2070},
		{"integrated only", []displayAdapter{laptopIntel}, laptopIntegrated, GPUInfo{}},
		{"no adapters", nil, laptopIntegrated, GPUInfo{}},
		{"AMD card", []displayAdapter{amd}, laptopIntegrated, GPUInfo{Vendor: "AMD", Model: amd.model, VRAMMb: 16384, Count: 1}},
		{"Intel Arc card beside an integrated Intel GPU", []displayAdapter{laptopIntel, arc}, laptopIntegrated, GPUInfo{Vendor: "Intel", Model: arc.model, VRAMMb: 16384, Count: 1}},
		{"two identical cards", []displayAdapter{laptopNVIDIA, laptopNVIDIA}, laptopIntegrated, GPUInfo{Vendor: "NVIDIA", Model: laptopNVIDIA.model, VRAMMb: 8192, Count: 2}},
		{"unknown memory still counts", []displayAdapter{with(laptopNVIDIA, func(a *displayAdapter) { a.memory = 0 })}, laptopIntegrated, GPUInfo{Vendor: "NVIDIA", Model: laptopNVIDIA.model, Count: 1}},
		{"disabled card", []displayAdapter{with(laptopNVIDIA, func(a *displayAdapter) { a.working = false })}, laptopIntegrated, GPUInfo{}},
		{"card on the fallback display driver", []displayAdapter{with(laptopNVIDIA, func(a *displayAdapter) { a.service = "BasicDisplay" })}, laptopIntegrated, GPUInfo{}},
		{"mixed cards describe the one with the least memory", []displayAdapter{amd, laptopNVIDIA}, laptopIntegrated, GPUInfo{Vendor: "NVIDIA", Model: laptopNVIDIA.model, VRAMMb: 8192, Count: 2, Mixed: true}},
		{"virtual adapter", []displayAdapter{{hardwareID: `ROOT\BasicRender`, model: "Microsoft Basic Render Driver", working: true}}, laptopIntegrated, GPUInfo{}},
		{"other PCI vendor", []displayAdapter{{hardwareID: `PCI\VEN_1414&DEV_5353`, model: "Microsoft Hyper-V Video", working: true}}, laptopIntegrated, GPUInfo{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := discreteGPU(tt.adapters, tt.integrated); got != tt.want {
				t.Errorf("discreteGPU() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestAdapterMemory(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
		want uint64
	}{
		{"RTX 2070 qwMemorySize", []byte{0, 0, 0, 0, 2, 0, 0, 0}, 8589934592},
		{"UHD Graphics MemorySize", []byte{0, 0, 0, 64}, 1 << 30},
		{"absent", nil, 0},
		{"unexpected length", []byte{1, 2, 3}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := adapterMemory(tt.raw); got != tt.want {
				t.Errorf("adapterMemory(%v) = %d, want %d", tt.raw, got, tt.want)
			}
		})
	}
}

func TestAppleGPU(t *testing.T) {
	tests := []struct {
		name    string
		silicon bool
		virtual bool
		chip    string
		ramMb   int
		want    GPUInfo
	}{
		{"M2 Max with 32 GB", true, false, "Apple M2 Max", 32768, GPUInfo{Vendor: "Apple", Model: "Apple M2 Max", VRAMMb: 24576, Count: 1}},
		{"unknown RAM still counts", true, false, "Apple M2 Max", 0, GPUInfo{Vendor: "Apple", Model: "Apple M2 Max", Count: 1}},
		{"virtual machine", true, true, "Apple M1 (Virtual)", 7168, GPUInfo{}},
		{"Intel Mac", false, false, "Intel(R) Core(TM) i7-9750H CPU @ 2.60GHz", 16384, GPUInfo{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := appleGPU(tt.silicon, tt.virtual, tt.chip, tt.ramMb); got != tt.want {
				t.Errorf("appleGPU() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseNvidiaSMIMemory(t *testing.T) {
	tests := []struct {
		name, out string
		want      int
	}{
		{"one GPU, captured from an RTX 2070", "8192\n", 8192},
		{"Windows line endings", "8192\r\n", 8192},
		{"several GPUs give the smallest", "24576\n8192\n", 8192},
		{"one GPU without a figure", "24576\n[N/A]\n", 0},
		{"an error message", "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver.\n", 0},
		{"no output", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseNvidiaSMIMemory(tt.out); got != tt.want {
				t.Errorf("parseNvidiaSMIMemory(%q) = %d, want %d", tt.out, got, tt.want)
			}
		})
	}
}

// fakeNvidiaSMI writes an executable shell script standing in for nvidia-smi.
func fakeNvidiaSMI(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in tool is a shell script")
	}
	path := filepath.Join(t.TempDir(), "nvidia-smi")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNvidiaSMIMemory(t *testing.T) {
	t.Run("reads the tool's figure", func(t *testing.T) {
		tool := fakeNvidiaSMI(t, `[ "$*" = "--query-gpu=memory.total --format=csv,noheader,nounits" ] && echo 8192`)
		if got := nvidiaSMIMemory(tool, time.Minute); got != 8192 {
			t.Errorf("nvidiaSMIMemory() = %d, want 8192", got)
		}
	})
	t.Run("missing tool", func(t *testing.T) {
		if got := nvidiaSMIMemory(filepath.Join(t.TempDir(), "nvidia-smi"), time.Minute); got != 0 {
			t.Errorf("nvidiaSMIMemory() = %d, want 0", got)
		}
	})
	t.Run("failing tool", func(t *testing.T) {
		if got := nvidiaSMIMemory(fakeNvidiaSMI(t, "echo 8192; exit 9"), time.Minute); got != 0 {
			t.Errorf("nvidiaSMIMemory() = %d, want 0", got)
		}
	})
	t.Run("hanging tool", func(t *testing.T) {
		tool := fakeNvidiaSMI(t, "sleep 30")
		start := time.Now()
		if got := nvidiaSMIMemory(tool, 100*time.Millisecond); got != 0 {
			t.Errorf("nvidiaSMIMemory() = %d, want 0", got)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("a hanging tool held detection for %v", took)
		}
	})
}

func TestWithin(t *testing.T) {
	if got := within("test", time.Minute, func() int { return 7 }); got != 7 {
		t.Errorf("within() = %d, want the probe's 7", got)
	}
	release := make(chan struct{})
	defer close(release)
	if got := within("test", time.Millisecond, func() int { <-release; return 7 }); got != 0 {
		t.Errorf("within() = %d for a hung probe, want 0", got)
	}
	if got := within("test", time.Minute, func() int { panic("malformed driver data") }); got != 0 {
		t.Errorf("within() = %d for a panicking probe, want 0", got)
	}
}

func TestOverrideGPU(t *testing.T) {
	detected := GPUInfo{Vendor: "NVIDIA", Model: "NVIDIA GeForce RTX 2070", VRAMMb: 8192, Count: 1}
	tests := []struct {
		name string
		gpu  GPUInfo
		cfg  GPUConfig
		want GPUInfo
	}{
		{"unset keeps detection", detected, GPUConfig{}, detected},
		{"count 0 hides the GPU", detected, GPUConfig{Count: new(0), MemoryMb: new(4096)}, GPUInfo{}},
		{"count alone keeps the detected card", detected, GPUConfig{Count: new(2)}, GPUInfo{Vendor: "NVIDIA", Model: detected.Model, VRAMMb: 8192, Count: 2}},
		{"memory alone keeps the detected count", detected, GPUConfig{MemoryMb: new(6144)}, GPUInfo{Vendor: "NVIDIA", Model: detected.Model, VRAMMb: 6144, Count: 1}},
		{"declares an undetected GPU", GPUInfo{}, GPUConfig{Count: new(1), MemoryMb: new(16384)}, GPUInfo{VRAMMb: 16384, Count: 1}},
		{"memory without a GPU has no effect", GPUInfo{}, GPUConfig{MemoryMb: new(16384)}, GPUInfo{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.apply(tt.gpu); got != tt.want {
				t.Errorf("apply() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// countingProbe counts how often the GPU is probed.
type countingProbe struct {
	fakeProbe

	gpuProbes int
}

func (p *countingProbe) GPUInfo() GPUInfo {
	p.gpuProbes++
	return p.fakeProbe.GPUInfo()
}

func TestConfiguredProbe(t *testing.T) {
	inner := &countingProbe{}
	inner.os = "linux"
	inner.gpuInfo = GPUInfo{Vendor: "NVIDIA", VRAMMb: 8192, Count: 1}

	caps := Detect(configuredProbe{Probe: inner, gpu: GPUConfig{MemoryMb: new(4096)}})
	if want := (GPUInfo{Vendor: "NVIDIA", VRAMMb: 4096, Count: 1}); caps.GPU != want || caps.OS != "linux" {
		t.Errorf("caps = %+v, want the probe's values with GPU %+v", caps, want)
	}

	inner.gpuProbes = 0
	if caps := Detect(configuredProbe{Probe: inner, gpu: GPUConfig{Count: new(0)}}); caps.GPU != (GPUInfo{}) {
		t.Errorf("GPU = %+v with count 0, want none", caps.GPU)
	}
	if inner.gpuProbes != 0 {
		t.Error("probed a GPU the configuration hides: a hung driver would still delay startup")
	}
}

func TestBuildWorkerCapabilities_GPUOverride(t *testing.T) {
	caps, err := BuildWorkerCapabilities(CapabilitiesConfig{GPU: GPUConfig{Count: new(3), MemoryMb: new(1234)}}, nil, fakeEnv{goos: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if caps.GPU.Count != 3 || caps.GPU.VRAMMb != 1234 {
		t.Errorf("GPU = %+v, want the configured count 3 and memory 1234", caps.GPU)
	}
}

func TestDetectConfigured_KeepsWhatWasDetected(t *testing.T) {
	detected := GPUInfo{Vendor: "NVIDIA", VRAMMb: 8192, Count: 2}
	for name, tt := range map[string]struct {
		cfg  GPUConfig
		want GPUInfo
	}{
		"unset":        {GPUConfig{}, detected},
		"more claimed": {GPUConfig{Count: new(6)}, detected},
		"hidden":       {GPUConfig{Count: new(0)}, GPUInfo{}},
	} {
		t.Run(name, func(t *testing.T) {
			inner := &countingProbe{}
			inner.gpuInfo = detected
			if got := detectConfigured(inner, tt.cfg).DetectedGPU; got != tt.want {
				t.Errorf("DetectedGPU = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestNvidiaSMIMemory_LogsAnUnreadableFigure(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	if got := nvidiaSMIMemory(fakeNvidiaSMI(t, "echo 24576; echo '[N/A]'"), time.Minute); got != 0 {
		t.Errorf("nvidiaSMIMemory() = %d, want 0", got)
	}
	if out := logged.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "[N/A]") {
		t.Errorf("log = %q, want a warning showing what nvidia-smi printed", out)
	}
}
