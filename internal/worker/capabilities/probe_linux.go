// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux

package capabilities

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// OSVersion reads /etc/os-release and returns the VERSION_ID value (e.g.
// "22.04" for Ubuntu 22.04). Falls back to the VERSION field, then to an
// empty string if the file cannot be read or the fields are absent.
func (*defaultProbe) OSVersion() string {
	return linuxOSVersion()
}

// RAMMb reads /proc/meminfo and returns MemTotal in mebibytes. Returns 0 on
// any read or parse error.
func (*defaultProbe) RAMMb() int {
	return linuxRAMMb()
}

// nvidiaSMITimeout is short enough that a hung nvidia-smi costs only the GPUs'
// memory: the rest is still reported within [gpuProbeTimeout].
const nvidiaSMITimeout = 5 * time.Second

// detectGPU attempts to detect NVIDIA GPUs via the kernel driver's tree at
// /proc/driver/nvidia/gpus/. Returns a zero GPUInfo when no NVIDIA GPUs are
// found, when the driver is not loaded, or when reads fail. The tree does not
// give the GPUs' memory, so that comes from nvidia-smi and is 0 without it.
func detectGPU() GPUInfo {
	gpu := nvidiaProcGPU("/proc/driver/nvidia/gpus")
	if gpu.Count > 0 {
		gpu.VRAMMb = nvidiaSMIMemory("nvidia-smi", nvidiaSMITimeout)
	}
	return gpu
}

// ── helpers ────────────────────────────────────────────────────────────────────

func linuxOSVersion() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return ""
	}
	defer f.Close()

	var versionID, version string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "VERSION_ID":
			versionID = v
		case "VERSION":
			version = v
		}
	}
	if versionID != "" {
		return versionID
	}
	return version
}

func linuxRAMMb() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		// Format: "MemTotal:       16384000 kB"
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return int(kb / 1024)
	}
	return 0
}

// nvidiaProcGPU describes the GPUs in dir, the NVIDIA kernel driver's gpus
// tree, apart from their memory.
func nvidiaProcGPU(dir string) GPUInfo {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return GPUInfo{}
	}

	gpu := GPUInfo{
		Vendor: "NVIDIA",
		Count:  len(entries),
	}

	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name(), "information"))
	if err != nil {
		return gpu
	}
	for line := range strings.Lines(string(data)) {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "Model" {
			gpu.Model = strings.TrimSpace(v)
		}
	}
	return gpu
}
