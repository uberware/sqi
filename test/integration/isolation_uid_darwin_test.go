// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

import (
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// realUID returns the real uid of process pid, from kern.proc.pid (macOS has
// no /proc).
func realUID(t *testing.T, pid int) string {
	t.Helper()
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		t.Fatalf("read process %d: %v", pid, err)
	}
	if int(kp.Proc.P_pid) != pid {
		t.Fatalf("process %d: no such process", pid)
	}
	return strconv.FormatUint(uint64(kp.Eproc.Pcred.P_ruid), 10)
}
