// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

import (
	"path/filepath"
	"testing"
)

func TestScratchGB(t *testing.T) {
	dir := t.TempDir()
	size := ScratchGB(dir, nil)
	if size <= 0 {
		t.Fatalf("ScratchGB(%q) = %d, want the volume's size", dir, size)
	}
	// The session directory is created by the first task, so it may not exist
	// when the worker registers.
	if got := ScratchGB(filepath.Join(dir, "not", "yet", "there"), nil); got != size {
		t.Errorf("missing directory = %d, want its volume's %d", got, size)
	}
	for _, override := range []int{0, 12345} {
		if got := ScratchGB(dir, &override); got != override {
			t.Errorf("override %d: got %d", override, got)
		}
	}
}
