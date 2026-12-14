// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !race

package expr

// raceEnabled is false without the race detector; see raceon_internal_test.go.
const raceEnabled = false
