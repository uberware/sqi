// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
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

func faultManager(root string) *Manager {
	return NewManager(root, false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
}

// TestCreate_SetupFaults checks that failures setting up this host's session
// directories, or starting an environment's onEnter command, reach Create's
// caller marked as the worker's, and that an onEnter exit status does not.
func TestCreate_SetupFaults(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rows launch POSIX commands")
	}
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	withEnter := func(a *protocol.Action) *protocol.AssignMsg {
		return &protocol.AssignMsg{
			JobID: "j", TaskID: "t", AttemptID: "a",
			Environments: []protocol.AssignEnvironment{{Name: "env", OnEnter: a}},
		}
	}
	tests := []struct {
		name      string
		root      string
		msg       *protocol.AssignMsg
		wantFault bool
	}{
		{"session root under a file", filepath.Join(blocker, "sessions"), withEnter(nil), true},
		{"onEnter command cannot start", t.TempDir(), withEnter(&protocol.Action{Command: "/no/such/binary"}), true},
		{"onEnter exits non-zero", t.TempDir(), withEnter(&protocol.Action{Command: "sh", Args: []string{"-c", "exit 1"}}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := faultManager(tt.root).Create(context.Background(), tt.msg)
			if err == nil {
				t.Fatal("Create succeeded, want an error")
			}
			if got := fault.IsWorker(err); got != tt.wantFault {
				t.Errorf("IsWorker = %v, want %v (err: %v)", got, tt.wantFault, err)
			}
		})
	}
}
