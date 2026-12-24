// SPDX-License-Identifier: AGPL-3.0-or-later

package capabilities

import "golang.org/x/sys/unix"

// volumeBytes returns the total size of the filesystem holding path.
func volumeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	// Linux counts blocks in the fragment size, which some network and FUSE
	// filesystems set apart from the block size.
	size := uint64(st.Frsize) //nolint:gosec // a block size is not negative
	if size == 0 {
		size = uint64(st.Bsize) //nolint:gosec // a block size is not negative
	}
	return st.Blocks * size, nil
}
