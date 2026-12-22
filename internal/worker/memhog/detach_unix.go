// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !windows

package memhog

import (
	"os/exec"
	"syscall"
)

// detach starts cmd in a session of its own, as a daemon that calls setsid
// does, so it leaves its parent's process group.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
