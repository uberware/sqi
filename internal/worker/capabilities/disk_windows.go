// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package capabilities

import "golang.org/x/sys/windows"

// volumeBytes returns the total size of the volume holding the directory path.
func volumeBytes(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var total uint64
	if err := windows.GetDiskFreeSpaceEx(p, nil, &total, nil); err != nil {
		return 0, err
	}
	return total, nil
}
