// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build race

package proctree

// raceEnabled is true under -race, whose shadow memory multiplies what a
// helper process holds, so tests check only lower bounds then.
const raceEnabled = true
