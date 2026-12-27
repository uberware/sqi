// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gpualloc hands a worker's GPUs out to the tasks that reserve them, so
// that two one-GPU tasks on a two-GPU worker do not both start on the first
// card. A task is told its cards through its vendor's device-selection
// environment variable.
package gpualloc

import (
	"slices"
	"strconv"
	"strings"
	"sync"
)

// variables names, per GPU vendor, the environment variable that limits a
// process to some of the host's GPUs. A vendor without an entry has none.
var variables = map[string]string{
	"NVIDIA": "CUDA_VISIBLE_DEVICES",
	"AMD":    "HIP_VISIBLE_DEVICES",
	"Intel":  "ZE_AFFINITY_MASK",
}

// Allocator tracks which of a host's GPUs running tasks have been given. It is
// safe for concurrent use. A nil *Allocator gives nothing.
type Allocator struct {
	variable string
	devices  []string

	mu    sync.Mutex
	inUse []int // tasks holding each of devices
}

// New returns an allocator over count detected GPUs of vendor, or nil when
// tasks cannot be told apart: a vendor with no selection variable, a host
// mixing vendors, or no device to give.
//
// lookupEnv reads the worker's own environment. When it already holds the
// vendor's variable, its entries are the devices, so that a task is never
// given a GPU the operator kept from the worker.
func New(vendor string, count int, mixed bool, lookupEnv func(string) (string, bool)) *Allocator {
	variable, ok := variables[vendor]
	if !ok || mixed || count <= 0 {
		return nil
	}
	var devices []string
	if list, set := lookupEnv(variable); set {
		devices = parseDevices(list)
	} else {
		for i := range count {
			devices = append(devices, strconv.Itoa(i))
		}
	}
	if len(devices) == 0 {
		return nil
	}
	return &Allocator{variable: variable, devices: devices, inUse: make([]int, len(devices))}
}

// Visible reports how many of vendor's GPUs the worker's own environment, read
// with lookupEnv, leaves visible, and the variable that says so. limited is
// false when it does not limit them.
func Visible(vendor string, lookupEnv func(string) (string, bool)) (variable string, count int, limited bool) {
	variable, ok := variables[vendor]
	if !ok {
		return "", 0, false
	}
	list, set := lookupEnv(variable)
	if !set {
		return "", 0, false
	}
	return variable, len(parseDevices(list)), true
}

// parseDevices splits a device-selection list. An entry of -1 ends it, as it
// does for CUDA.
func parseDevices(list string) []string {
	var devices []string
	for entry := range strings.SplitSeq(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "-1" {
			break
		}
		if entry != "" {
			devices = append(devices, entry)
		}
	}
	return devices
}

// Take gives a task n GPUs: the ones fewest tasks hold, the earliest first
// among equals. It returns the environment that limits the task to them and the
// function that gives them back, which may be called more than once.
//
// It never refuses: a worker may advertise more GPUs than it has devices, and
// sharing a card is better than failing the task. The environment is nil, and
// nothing is held, on a nil Allocator or when n is not positive.
func (a *Allocator) Take(n int) (env map[string]string, release func()) {
	if a == nil || n <= 0 {
		return nil, func() {}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	order := make([]int, len(a.devices))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(x, y int) int { return a.inUse[x] - a.inUse[y] })
	order = order[:min(n, len(order))]
	names := make([]string, len(order))
	for i, d := range order {
		a.inUse[d]++
		names[i] = a.devices[d]
	}
	return map[string]string{a.variable: strings.Join(names, ",")}, sync.OnceFunc(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, d := range order {
			a.inUse[d]--
		}
	})
}
