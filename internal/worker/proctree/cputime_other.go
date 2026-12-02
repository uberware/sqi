// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux && !darwin && !windows

package proctree

import (
	"errors"
	"time"
)

// CPUTimeSupported reports whether [Tree.CPUTime] can read a tree's CPU time
// on this platform.
const CPUTimeSupported = false

// CPUTime is unsupported here: there is no reader of a process group's CPU
// time on this platform.
func (*Tree) CPUTime() (time.Duration, error) { return 0, errors.ErrUnsupported }
