// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gpualloc hands a worker's GPUs out to the tasks that reserve them, so
// that two one-GPU tasks on a two-GPU worker do not both start on the first
// card. A task is told its cards through its vendor's device-selection
// environment variable.
package gpualloc

import (
	"cmp"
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

	mu       sync.Mutex
	inUse    []int // tasks holding each of devices
	stopping []int // of those, not counted in inUse: tasks being stopped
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
	return &Allocator{variable: variable, devices: devices, inUse: make([]int, len(devices)), stopping: make([]int, len(devices))}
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

// Hold is the GPUs one task was given. Its methods may be called more than
// once, and on a nil Hold.
type Hold struct {
	a       *Allocator
	devices []int
	count   []int // the allocator's tally the hold is in; nil once released
}

// Stopping marks the task as being stopped. Its GPUs are given out before those
// of a running task, but after idle ones: until its processes are gone they
// may still hold the cards' memory.
func (h *Hold) Stopping() { h.move(false) }

// Release gives the GPUs back.
func (h *Hold) Release() { h.move(true) }

func (h *Hold) move(release bool) {
	if h == nil {
		return
	}
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	if h.count == nil {
		return
	}
	for _, d := range h.devices {
		h.count[d]--
	}
	if release {
		h.count = nil
		return
	}
	h.count = h.a.stopping
	for _, d := range h.devices {
		h.count[d]++
	}
}

// Take gives a task n GPUs: the ones fewest running tasks hold, then the ones
// fewest stopping tasks hold, the earliest first among equals. It returns the
// environment that limits the task to them, and the hold on them.
//
// It never refuses: a worker may advertise more GPUs than it has devices, and
// sharing a card is better than failing the task. The environment is nil, and
// nothing is held, on a nil Allocator or when n is not positive.
func (a *Allocator) Take(n int) (env map[string]string, hold *Hold) {
	if a == nil || n <= 0 {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	order := make([]int, len(a.devices))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(x, y int) int {
		return cmp.Or(a.inUse[x]-a.inUse[y], a.stopping[x]-a.stopping[y])
	})
	order = order[:min(n, len(order))]
	names := make([]string, len(order))
	for i, d := range order {
		a.inUse[d]++
		names[i] = a.devices[d]
	}
	return map[string]string{a.variable: strings.Join(names, ",")}, &Hold{a: a, devices: order, count: a.inUse}
}
