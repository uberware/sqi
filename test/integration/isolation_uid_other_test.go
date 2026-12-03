// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration && unix && !linux && !darwin

package integration

import "testing"

// realUID skips the test: there is no reader of another process's uid here.
func realUID(t *testing.T, _ int) string {
	t.Helper()
	t.Skip("reading a process's real uid is implemented on Linux and macOS only")
	return ""
}
