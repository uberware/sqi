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
	list    func() ([]Proc, error)
	current func(Proc) bool // nil where every listing is read afresh
	forget  func(pid int)   // nil where every listing is read afresh
}

// List lists every process this worker can see, with its parent, group and
// start time. A process that exits during the listing is left out.
func (l *Lister) List() ([]Proc, error) { return l.list() }

// Current reports false when p, from a listing of l, is the record of an
// exited process whose PID another has since taken, which a listing that reuses
// records can carry.
func (l *Lister) Current(p Proc) bool { return l.current == nil || l.current(p) }

// Forget has the next listing read pid's record afresh. A caller that has just
// started pid calls it: a listing that reuses records may carry the one of
// an earlier process with that PID.
func (l *Lister) Forget(pid int) {
	if l.forget != nil {
		l.forget(pid)
	}
}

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
