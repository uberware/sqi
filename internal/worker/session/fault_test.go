// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"path/filepath"
	"testing"

	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestWriteEmbeddedFiles_Fault checks that failing to write to the worker's
// disk is the worker's fault, and that a name the template got wrong is not.
func TestWriteEmbeddedFiles_Fault(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-dir")

	err := writeEmbeddedFiles(missing, []protocol.EmbeddedFile{{Name: "run", Data: "x"}}, nil)
	if err == nil || !fault.IsWorker(err) {
		t.Errorf("write into a missing directory: err = %v, want a worker fault", err)
	}

	err = writeEmbeddedFiles(t.TempDir(), []protocol.EmbeddedFile{{Name: "../escape", Data: "x"}}, nil)
	if err == nil || fault.IsWorker(err) {
		t.Errorf("invalid file name: err = %v, want a non-worker error", err)
	}

	if err := writeEmbeddedFiles(t.TempDir(), []protocol.EmbeddedFile{{Name: "run", Data: "x"}}, nil); err != nil {
		t.Errorf("valid write: %v", err)
	}
}
