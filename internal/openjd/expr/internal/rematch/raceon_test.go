// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build race

package rematch

// raceEnabled is true under the race detector, which slows matching many
// times over, so wall-clock bounds are only asserted without it.
const raceEnabled = true
