// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package executor

import (
	"time"

	"golang.org/x/sys/windows"
)

// processGone reports whether process pid has exited, or no longer exists,
// within d.
func processGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if exited(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func exited(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return true
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort close of a handle we are done with
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == windows.WAIT_OBJECT_0
}
