// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin

package proctree

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

// Lister lists this machine's processes ([NewLister]).
type Lister struct {
	list func() ([]Proc, error)
}

// List lists every process this worker can see, with its parent, group and
// start time. A process that exits during the listing is left out.
func (l *Lister) List() ([]Proc, error) { return l.list() }

// ProcToken returns the tree token in process pid's environment. readable is
// false for a zombie, when the worker may not read the environment (another
// account's process, unless the worker is root on macOS or holds
// CAP_SYS_PTRACE on Linux), or when the kernel withholds it (macOS 27, for
// Apple's own binaries).
func ProcToken(pid int) (token string, readable bool, err error) {
	info, err := inspectProc(pid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return "", false, fmt.Errorf("process %d: %w", pid, ErrGone)
		}
		return "", false, err
	}
	if info.zombie || info.envUnreadable || info.envHidden {
		return "", false, nil
	}
	return info.token, true, nil
}
