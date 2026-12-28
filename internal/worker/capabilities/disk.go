// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"path/filepath"
)

// ScratchGB returns what the worker reports as amount.worker.disk.scratch,
// which OpenJD defines as the static amount of disk installed for scratch use:
// override when set, else the total size in GiB, rounded down, of the volume
// holding dir. dir need not exist yet. It returns 0, and logs a warning, when
// the size cannot be read.
func ScratchGB(dir string, override *int) int {
	if override != nil {
		return *override
	}
	// A hung network volume delays the start instead of preventing it.
	return within("scratch volume", gpuProbeTimeout, func() int { return scratchGB(dir, volumeBytes) })
}

// scratchGB is the size in GiB of the volume holding dir, by volumeBytes. A
// directory not created yet is on its parent's volume. Any other failure is
// not taken for that: the parent of a stale mount is on another disk.
func scratchGB(dir string, volumeBytes func(string) (uint64, error)) int {
	path, err := filepath.Abs(dir)
	if err != nil {
		path = dir
	}
	for {
		total, err := volumeBytes(path)
		if err == nil {
			return int(min(total>>30, math.MaxInt32))
		}
		parent := filepath.Dir(path)
		if parent == path || !errors.Is(err, fs.ErrNotExist) {
			slog.Default().WarnContext(context.Background(), "cannot read the size of the scratch volume",
				slog.String("path", path), slog.Any("error", err))
			return 0
		}
		path = parent
	}
}
