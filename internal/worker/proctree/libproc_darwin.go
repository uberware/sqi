// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// proc_pid_rusage is called the way golang.org/x/sys/unix calls every darwin
// libc function, with no cgo: a dynamic import, a trampoline in
// libproc_darwin.s, and the runtime's libc call (syscall.syscall6, the
// function x/sys/unix links to by name).

//go:linkname syscallSyscall6 syscall.syscall6
func syscallSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

var procPidRusageTrampolineAddr uintptr

//go:cgo_import_dynamic libc_proc_pid_rusage proc_pid_rusage "/usr/lib/libSystem.B.dylib"

// rusageInfoV2 is the flavor argument of proc_pid_rusage (RUSAGE_INFO_V2).
const rusageInfoV2 = 2

// rusageInfoV2Struct is struct rusage_info_v2 from <sys/resource.h>. Its
// times are in Mach absolute-time ticks.
type rusageInfoV2Struct struct {
	UUID                [16]uint8
	UserTime            uint64
	SystemTime          uint64
	PkgIdleWkups        uint64
	InterruptWkups      uint64
	Pageins             uint64
	WiredSize           uint64
	ResidentSize        uint64
	PhysFootprint       uint64
	ProcStartAbstime    uint64
	ProcExitAbstime     uint64
	ChildUserTime       uint64
	ChildSystemTime     uint64
	ChildPkgIdleWkups   uint64
	ChildInterruptWkups uint64
	ChildPageins        uint64
	ChildElapsedAbstime uint64
	DiskioBytesread     uint64
	DiskioByteswritten  uint64
}

// procPidRusage returns the user and system time of process pid, plus that of
// the children it has waited for, in Mach ticks. An exited process answers
// ESRCH and another account's process EPERM (unless the worker is root).
// exec resets the children's part, not the process's own.
func procPidRusage(pid int) (uint64, error) {
	var ri rusageInfoV2Struct
	if err := procPidRusageInto(pid, rusageInfoV2, unsafe.Pointer(&ri)); err != nil {
		return 0, err
	}
	return ri.UserTime + ri.SystemTime + ri.ChildUserTime + ri.ChildSystemTime, nil
}

// procPidRusageInto calls proc_pid_rusage for flavor, writing into ri, which
// must point at the flavor's struct.
func procPidRusageInto(pid int, flavor uintptr, ri unsafe.Pointer) error {
	r, _, errno := syscallSyscall6(procPidRusageTrampolineAddr, uintptr(pid), flavor, uintptr(ri), 0, 0, 0)
	if int32(r) != 0 { //nolint:gosec // G115: the C function returns an int
		if errno == 0 {
			return fmt.Errorf("proc_pid_rusage returned %d", int32(r)) //nolint:gosec // G115: as above
		}
		return errno
	}
	return nil
}

// rusageInfoV4 is the flavor argument for struct rusage_info_v4.
const rusageInfoV4 = 4

// rusageInfoV4Struct is struct rusage_info_v4 from <sys/resource.h>: the V2
// fields, then V3's and V4's. Only the footprint fields are read.
type rusageInfoV4Struct struct {
	rusageInfoV2Struct

	CPUTimeQOS               [7]uint64
	BilledSystemTime         uint64
	ServicedSystemTime       uint64
	LogicalWrites            uint64
	LifetimeMaxPhysFootprint uint64
	Instructions             uint64
	Cycles                   uint64
	BilledEnergy             uint64
	ServicedEnergy           uint64
	IntervalMaxPhysFootprint uint64
	RunnableTime             uint64
}

// procPidRusageV4 returns process pid's rusage_info_v4. An exited process
// answers ESRCH and another account's process EPERM (unless the worker is
// root).
func procPidRusageV4(pid int) (rusageInfoV4Struct, error) {
	var ri rusageInfoV4Struct
	err := procPidRusageInto(pid, rusageInfoV4, unsafe.Pointer(&ri))
	return ri, err
}

// tbFrequency returns the Mach timebase frequency, in ticks a second, from
// hw.tbfrequency: 1 GHz on Intel, 24 MHz on Apple silicon. It is read from the
// sysctl rather than mach_timebase_info because under Rosetta
// mach_timebase_info reports Intel's 1/1 while proc_pid_rusage still counts
// the host's ticks, which would make an amd64 worker on Apple silicon read 41
// times too little CPU time and take busy tasks for stalled ones.
var tbFrequency = sync.OnceValues(func() (uint64, error) {
	f, err := unix.SysctlUint64("hw.tbfrequency")
	if err != nil {
		return 0, fmt.Errorf("read hw.tbfrequency: %w", err)
	}
	if f == 0 {
		return 0, errors.New("hw.tbfrequency is zero")
	}
	return f, nil
})
