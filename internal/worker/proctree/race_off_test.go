// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !race

package proctree

// raceEnabled is true under -race; see race_on_test.go.
const raceEnabled = false
