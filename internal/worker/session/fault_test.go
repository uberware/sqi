// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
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

	err = writeEmbeddedFiles(t.TempDir(), []protocol.EmbeddedFile{{Name: "f", Filename: "../escape", Data: "x"}}, nil)
	if err == nil || fault.IsWorker(err) {
		t.Errorf("invalid file name: err = %v, want a non-worker error", err)
	}

	if err := writeEmbeddedFiles(t.TempDir(), []protocol.EmbeddedFile{{Name: "run", Data: "x"}}, nil); err != nil {
		t.Errorf("valid write: %v", err)
	}
}

// TestCreate_SetupFaults checks that failures setting up this host's session
// directories, or starting an environment's onEnter command, reach Create's
// caller marked as the worker's, and that an onEnter exit status does not. A
// failure the job may have caused (a command or run-as-user account that is
// missing everywhere) is marked ambiguous as well; the rest are not.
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
	runAs := func(m *protocol.AssignMsg, user string) *protocol.AssignMsg {
		m.Isolation = &protocol.IsolationSpec{User: user}
		return m
	}
	account := testAccountName()
	provider := isolation.NewFake(map[string]isolation.FakeAccount{account: {UID: testUID(), GID: testGID()}})
	tests := []struct {
		name          string
		root          string
		msg           *protocol.AssignMsg
		failApply     bool
		wantFault     bool
		wantAmbiguous bool
	}{
		{"session root under a file", filepath.Join(blocker, "sessions"), withEnter(nil), false, true, false},
		{"onEnter command cannot start", t.TempDir(), withEnter(&protocol.Action{Command: "/no/such/binary"}), false, true, true},
		{"run-as-user cannot be resolved", newTraversableSessionDataDir(t), runAs(withEnter(nil), "no-such-account"), false, true, true},
		{"onEnter credential cannot be applied", newTraversableSessionDataDir(t), runAs(withEnter(&protocol.Action{Command: "true"}), account), true, true, true},
		{"onEnter exits non-zero", t.TempDir(), withEnter(&protocol.Action{Command: "sh", Args: []string{"-c", "exit 1"}}), false, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.failApply {
				orig := applyCredential
				applyCredential = func(*exec.Cmd, *isolation.Credential) error { return errors.New("logon failure") }
				t.Cleanup(func() { applyCredential = orig })
			}
			mgr := NewManager(tt.root, false, provider, workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
			_, err := mgr.Create(context.Background(), tt.msg)
			if err == nil {
				t.Fatal("Create succeeded, want an error")
			}
			if got := fault.IsWorker(err); got != tt.wantFault {
				t.Errorf("IsWorker = %v, want %v (err: %v)", got, tt.wantFault, err)
			}
			if got := fault.IsAmbiguous(err); got != tt.wantAmbiguous {
				t.Errorf("IsAmbiguous = %v, want %v (err: %v)", got, tt.wantAmbiguous, err)
			}
		})
	}
}
