// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix && !linux

package capabilities

import "golang.org/x/sys/unix"

// volumeBytes returns the total size of the filesystem holding path.
func volumeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Blocks) * uint64(st.Bsize), nil //nolint:unconvert // the field types differ between platforms
}
