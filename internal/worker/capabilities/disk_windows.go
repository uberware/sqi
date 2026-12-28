// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package capabilities

import (
	"errors"

	"golang.org/x/sys/windows"
)

// volumeBytes returns the total size of the volume holding the directory path.
func volumeBytes(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var total uint64
	if err := windows.GetDiskFreeSpaceEx(p, nil, &total, nil); err != nil {
		// Go counts an unreachable server as fs.ErrNotExist, which the caller
		// takes for a directory not created yet.
		if errors.Is(err, windows.ERROR_BAD_NETPATH) {
			return 0, errors.New(err.Error())
		}
		return 0, err
	}
	return total, nil
}
