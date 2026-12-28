// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

import (
	"io/fs"
	"path/filepath"
	"syscall"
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

// A directory that cannot be read, such as a stale mount, must not be reported
// as the disk its parent is on.
func TestScratchGB_UnreadableVolumeIsNotItsParents(t *testing.T) {
	var asked []string
	size := func(errAt error) func(string) (uint64, error) {
		return func(p string) (uint64, error) {
			asked = append(asked, p)
			if filepath.Base(p) == "sessions" {
				return 0, errAt
			}
			return 100 << 30, nil
		}
	}
	dir := filepath.Join(t.TempDir(), "sessions")
	if got := scratchGB(dir, size(syscall.EIO)); got != 0 || len(asked) != 1 {
		t.Errorf("unreadable volume = %d after asking for %q, want 0 and one question", got, asked)
	}
	if got := scratchGB(dir, size(fs.ErrNotExist)); got != 100 {
		t.Errorf("missing directory = %d, want its parent's 100", got)
	}
}
