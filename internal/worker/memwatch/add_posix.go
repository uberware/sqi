// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin

package memwatch

import "github.com/uberware/sqi/internal/worker/proctree"

// Add starts measuring tree t, a process tree the attempt started, and takes a
// first reading at once.
func (m *Meter) Add(t *proctree.Tree) {
	if m == nil || t == nil {
		return
	}
	m.addGroup(t, t.Leader(), t.Token())
}

// osSource reads this machine's process table through proctree.
type osSource struct{ lister *proctree.Lister }

func newOSSource() source { return osSource{lister: proctree.NewLister()} }

func (s osSource) list() ([]proctree.Proc, error)             { return s.lister.List() }
func (s osSource) current(p proctree.Proc) bool               { return s.lister.Current(p) }
func (s osSource) forget(pid int)                             { s.lister.Forget(pid) }
func (osSource) memory(pid int) (cur, peak uint64, err error) { return proctree.ProcMemory(pid) }
func (osSource) token(pid int) (token string, ok bool, err error) {
	return proctree.ProcToken(pid)
}
