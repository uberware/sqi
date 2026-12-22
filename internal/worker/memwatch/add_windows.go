// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package memwatch

import "github.com/uberware/sqi/internal/worker/proctree"

// Add starts measuring tree t, a process tree the attempt started, and takes a
// first reading at once. An open meter retains t ([proctree.Tree.Retain]), so
// its job can still be read after the tree is released, for what an
// environment action leaves running; [Meter.Close] closes the job.
func (m *Meter) Add(t *proctree.Tree) {
	if m == nil || t == nil {
		return
	}
	m.addJob(t, t)
}
