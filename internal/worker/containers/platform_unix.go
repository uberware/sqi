// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !windows

package containers

import (
	"errors"
	"os"
	"syscall"
)

// defaultHost is the daemon's address when there is no docker CLI to ask.
const defaultHost = "unix:///var/run/docker.sock"

// openNoFollow opens a task's file for reading without following a link or
// blocking on a pipe.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func pipeDialer(string) (dialFunc, error) {
	return nil, errors.New("named pipes are Windows only")
}

// samePath reports whether two cleaned paths name one file.
func samePath(a, b string) bool { return a == b }
