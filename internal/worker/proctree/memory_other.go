// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux && !darwin && !windows

package proctree

// MemorySupported reports whether this platform can read a tree's memory.
const MemorySupported = false
