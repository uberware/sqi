// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package memhog

import "os/exec"

// detach does nothing on Windows: a child stays in its parent's job object
// whatever its flags, which is the case the tests exercise there.
func detach(*exec.Cmd) {}
