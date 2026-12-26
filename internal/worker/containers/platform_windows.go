// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package containers

import (
	"context"
	"net"
	"os"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// defaultHost is the daemon's address when there is no docker CLI to ask.
const defaultHost = "npipe:////./pipe/docker_engine"

// openNoFollow opens a task's file for reading. A link at path is opened
// itself rather than followed, so it cannot send the worker to another file, or
// to another machine's share or pipe; its Stat is then not a regular file.
func openNoFollow(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func pipeDialer(path string) (dialFunc, error) {
	return func(ctx context.Context) (net.Conn, error) {
		return winio.DialPipeContext(ctx, path)
	}, nil
}

// samePath reports whether two cleaned paths name one file.
func samePath(a, b string) bool { return strings.EqualFold(a, b) }
