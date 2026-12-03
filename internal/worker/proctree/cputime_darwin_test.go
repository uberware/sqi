// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"math"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// TestGroupRusage_SumsSkipsAndFails: members that exit or that the worker may
// not read are skipped, any other error is returned, and a group with no
// readable member is an error rather than a reading of zero.
func TestGroupRusage_SumsSkipsAndFails(t *testing.T) {
	read := func(pid int) (uint64, error) {
		switch pid {
		case 1, 2:
			return 10, nil
		case 3:
			return 0, syscall.ESRCH // exited since the listing
		case 4:
			return 0, syscall.EPERM // another account's process
		case 5:
			return 0, syscall.EIO
		}
		return 0, syscall.EPERM
	}
	tests := []struct {
		name    string
		pids    []int
		want    uint64
		wantErr string
		wantIs  error
	}{
		{"sums the readable members", []int{1, 2, 3, 4}, 20, "", nil},
		{"another error fails", []int{1, 5}, 0, "process 5", syscall.EIO},
		{"every member exited or denied", []int{3, 4}, 0, "no process of the group", nil},
		{"nothing listed", nil, 0, "no process of the group", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := groupRusage(100, tt.pids, read)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("groupRusage = %d, %v; want an error containing %q", got, err, tt.wantErr)
				}
				if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
					t.Fatalf("groupRusage error = %v, want it to wrap %v", err, tt.wantIs)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("groupRusage = %d, %v; want %d", got, err, tt.want)
			}
		})
	}
}

// TestTicksToDuration pins the Mach tick conversion, including a count whose
// product with a second would overflow 64 bits.
func TestTicksToDuration(t *testing.T) {
	tests := []struct {
		name        string
		ticks, freq uint64
		want        time.Duration
	}{
		{"Intel, 1 GHz", 1_500_000_000, 1_000_000_000, 1500 * time.Millisecond},
		{"Apple silicon, 24 MHz", 24_000_000, 24_000_000, time.Second},
		{"product past 64 bits", 180_000_000_000_000_000, 24_000_000, 7_500_000_000_000_000_000},
		{"remainder", 24_000_001, 24_000_000, time.Second + 41},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ticksToDuration(tt.ticks, tt.freq); got != tt.want {
				t.Fatalf("ticksToDuration(%d, %d) = %d, want %d", tt.ticks, tt.freq, got, tt.want)
			}
		})
	}
}

// TestProcPidRusage_Errors: the worker's own process is readable, and an
// exited process answers ESRCH, which the group sum skips.
func TestProcPidRusage_Errors(t *testing.T) {
	if _, err := procPidRusage(os.Getpid()); err != nil {
		t.Fatalf("procPidRusage(self): %v", err)
	}
	if _, err := procPidRusage(math.MaxInt32); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("procPidRusage(no such process) error = %v, want ESRCH", err)
	}
}

// TestRusageInfoV2Layout: struct rusage_info_v2 is a 16-byte UUID and
// eighteen 64-bit fields, with the times at the offsets <sys/resource.h> gives.
func TestRusageInfoV2Layout(t *testing.T) {
	var ri rusageInfoV2Struct
	if got := unsafe.Sizeof(ri); got != 160 {
		t.Fatalf("sizeof(rusage_info_v2) = %d, want 160", got)
	}
	offsets := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"ri_user_time", unsafe.Offsetof(ri.UserTime), 16},
		{"ri_system_time", unsafe.Offsetof(ri.SystemTime), 24},
		{"ri_child_user_time", unsafe.Offsetof(ri.ChildUserTime), 96},
		{"ri_child_system_time", unsafe.Offsetof(ri.ChildSystemTime), 104},
	}
	for _, o := range offsets {
		if o.got != o.want {
			t.Errorf("offset of %s = %d, want %d", o.name, o.got, o.want)
		}
	}
}
