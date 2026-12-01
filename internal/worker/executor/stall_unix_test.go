// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package executor

import (
	"errors"
	"syscall"
)

// exited reports whether process pid no longer exists.
func exited(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
