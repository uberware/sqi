// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build race

package expr

// raceEnabled is true under the race detector, which slows matching about
// 25 times and inflates runtime.MemStats, so wall-clock and allocation
// bounds are only asserted without it.
const raceEnabled = true
