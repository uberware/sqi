// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux && !darwin && !windows

package memwatch

import "github.com/uberware/sqi/internal/worker/proctree"

// Add does nothing here: [New] returns no sampler on this platform.
func (m *Meter) Add(*proctree.Tree) {}
