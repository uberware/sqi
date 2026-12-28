// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux && !darwin

package memwatch

import (
	"errors"

	"github.com/uberware/sqi/internal/worker/proctree"
)

// osSource lists nothing: on Windows every tree is a job object read
// directly, and elsewhere [New] returns no sampler.
type osSource struct{}

func newOSSource() source { return osSource{} }

var errNoTable = errors.New("memwatch: no process table on this platform")

func (osSource) list() ([]proctree.Proc, error) { return nil, errNoTable }

func (osSource) current(proctree.Proc) bool { return true }

func (osSource) forget(int) {}

func (osSource) memory(int) (cur, peak uint64, err error) { return 0, 0, errNoTable }

func (osSource) token(int) (token string, ok bool, err error) { return "", false, errNoTable }
