// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package executor

import (
	"errors"
	"syscall"
	"time"
)

// processGone reports whether process pid no longer exists within d.
func processGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}
