// SPDX-License-Identifier: AGPL-3.0-or-later

package gpualloc_test

import (
	"sync"
	"testing"

	"github.com/uberware/sqi/internal/worker/envutil"
	"github.com/uberware/sqi/internal/worker/gpualloc"
)

func noEnv(string) (string, bool) { return "", false }

// take returns the value Take(n) sets and the function that gives it back.
func take(t *testing.T, a *gpualloc.Allocator, variable string, n int) (string, func()) {
	t.Helper()
	env, hold := a.Take(n)
	if len(env) != 1 {
		t.Fatalf("Take(%d) env = %v, want one variable %s", n, env, variable)
	}
	v, ok := env[variable]
	if !ok {
		t.Fatalf("Take(%d) env = %v, want %s", n, env, variable)
	}
	return v, hold.Release
}

func TestAllocator_Variable(t *testing.T) {
	for vendor, variable := range map[string]string{
		"NVIDIA": "CUDA_VISIBLE_DEVICES",
		"AMD":    "HIP_VISIBLE_DEVICES",
		"Intel":  "ZE_AFFINITY_MASK",
	} {
		t.Run(vendor, func(t *testing.T) {
			a := gpualloc.New(vendor, 2, false, noEnv)
			if got, _ := take(t, a, variable, 1); got != "0" {
				t.Errorf("first take = %q, want 0", got)
			}
			if got, _ := take(t, a, variable, 1); got != "1" {
				t.Errorf("second take = %q, want 1", got)
			}
		})
	}
}

func TestAllocator_NothingToSet(t *testing.T) {
	empty := func(string) (string, bool) { return "", true }
	hidden := func(string) (string, bool) { return "-1", true }
	for name, a := range map[string]*gpualloc.Allocator{
		"apple":            gpualloc.New("Apple", 1, false, noEnv),
		"unknown vendor":   gpualloc.New("", 1, false, noEnv),
		"mixed vendors":    gpualloc.New("NVIDIA", 2, true, noEnv),
		"nothing detected": gpualloc.New("NVIDIA", 0, false, noEnv),
		"variable empty":   gpualloc.New("NVIDIA", 2, false, empty),
		"variable hides":   gpualloc.New("NVIDIA", 2, false, hidden),
		"nil allocator":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			env, hold := a.Take(1)
			if len(env) != 0 {
				t.Errorf("env = %v, want none", env)
			}
			hold.Stopping()
			hold.Release()
		})
	}
}

func TestAllocator_NoGPUsAsked(t *testing.T) {
	a := gpualloc.New("NVIDIA", 2, false, noEnv)
	for _, n := range []int{0, -1} {
		if env, _ := a.Take(n); len(env) != 0 {
			t.Errorf("Take(%d) env = %v, want none", n, env)
		}
	}
}

func TestAllocator_ExistingListIsTheLimit(t *testing.T) {
	list := func(name string) (string, bool) {
		if name != "CUDA_VISIBLE_DEVICES" {
			t.Errorf("looked up %q", name)
		}
		return " GPU-aaa , 3,,-1,5", true
	}
	a := gpualloc.New("NVIDIA", 8, false, list)
	if got, _ := take(t, a, "CUDA_VISIBLE_DEVICES", 1); got != "GPU-aaa" {
		t.Errorf("first = %q, want GPU-aaa", got)
	}
	if got, _ := take(t, a, "CUDA_VISIBLE_DEVICES", 1); got != "3" {
		t.Errorf("second = %q, want 3", got)
	}
}

func TestAllocator_LeastUsedAndRelease(t *testing.T) {
	a := gpualloc.New("NVIDIA", 3, false, noEnv)
	two, releaseTwo := take(t, a, "CUDA_VISIBLE_DEVICES", 2)
	if two != "0,1" {
		t.Fatalf("take 2 = %q, want 0,1", two)
	}
	if got, _ := take(t, a, "CUDA_VISIBLE_DEVICES", 1); got != "2" {
		t.Fatalf("next = %q, want 2", got)
	}
	// Everything is in use: the least used is shared rather than refused.
	if got, _ := take(t, a, "CUDA_VISIBLE_DEVICES", 1); got != "0" {
		t.Fatalf("all busy = %q, want 0", got)
	}
	releaseTwo()
	releaseTwo() // a second release gives nothing back
	if got, _ := take(t, a, "CUDA_VISIBLE_DEVICES", 2); got != "1,0" && got != "0,1" {
		t.Errorf("after release = %q, want devices 0 and 1", got)
	}
}

func TestAllocator_MoreThanThereAre(t *testing.T) {
	a := gpualloc.New("NVIDIA", 2, false, noEnv)
	if got, _ := take(t, a, "CUDA_VISIBLE_DEVICES", 5); got != "0,1" {
		t.Errorf("take 5 of 2 = %q, want 0,1", got)
	}
}

func TestAllocator_Concurrent(t *testing.T) {
	a := gpualloc.New("NVIDIA", 8, false, noEnv)
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			env, _ := a.Take(1)
			mu.Lock()
			defer mu.Unlock()
			seen[env["CUDA_VISIBLE_DEVICES"]]++
		})
	}
	wg.Wait()
	if len(seen) != 8 {
		t.Errorf("8 concurrent takes of 8 devices used %v", seen)
	}
}

func TestVisible(t *testing.T) {
	env := func(name, value string) func(string) (string, bool) {
		return func(n string) (string, bool) { return value, n == name }
	}
	for _, tc := range []struct {
		name, vendor string
		env          func(string) (string, bool)
		variable     string
		count        int
		limited      bool
	}{
		{"unset", "NVIDIA", noEnv, "", 0, false},
		{"all hidden", "NVIDIA", env("CUDA_VISIBLE_DEVICES", "-1"), "CUDA_VISIBLE_DEVICES", 0, true},
		{"one of several", "AMD", env("HIP_VISIBLE_DEVICES", "1"), "HIP_VISIBLE_DEVICES", 1, true},
		{"another vendor's variable", "Intel", env("CUDA_VISIBLE_DEVICES", "-1"), "", 0, false},
		{"no variable", "Apple", env("CUDA_VISIBLE_DEVICES", "-1"), "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			variable, count, limited := gpualloc.Visible(tc.vendor, tc.env)
			if variable != tc.variable || count != tc.count || limited != tc.limited {
				t.Errorf("Visible = %q, %d, %v; want %q, %d, %v", variable, count, limited, tc.variable, tc.count, tc.limited)
			}
		})
	}
}

// A task given no GPU inherits the worker's own device list, under run-as-user
// too: otherwise it would see the cards the operator kept from the worker.
func TestVariables_SurviveEnvironmentFiltering(t *testing.T) {
	for vendor, variable := range map[string]string{
		"NVIDIA": "CUDA_VISIBLE_DEVICES",
		"AMD":    "HIP_VISIBLE_DEVICES",
		"Intel":  "ZE_AFFINITY_MASK",
	} {
		t.Run(vendor, func(t *testing.T) {
			t.Setenv(variable, "1")
			env, ok := envutil.BaseEnv(envutil.Policy{Enabled: true})[variable]
			if !ok || env != "1" {
				t.Errorf("%s = %q, %v in a filtered environment, want 1", variable, env, ok)
			}
		})
	}
}
