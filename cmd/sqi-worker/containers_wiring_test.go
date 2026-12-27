// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package main

import (
	"context"
	"log/slog"
	"testing"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestNewSessionManager_WatchesContainers pins that the session manager is
// given the container watch, without which a stopped task's containers run on.
func TestNewSessionManager_WatchesContainers(t *testing.T) {
	var watched int
	watch := func(string) func() {
		watched++
		return func() {}
	}
	cfg := workerconfig.WorkerConfig{}
	cfg.Worker.DataDir = t.TempDir()
	cfg.Worker.SessionDir = t.TempDir()
	mgr, _, _, err := newSessionManager(cfg, nil, watch, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	s, err := mgr.Create(context.Background(), &protocol.AssignMsg{
		JobID: "job-1",
		Environments: []protocol.AssignEnvironment{
			{Name: "env", OnEnter: &protocol.Action{Command: "sh", Args: []string{"-c", "true"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.Cleanup(context.Background(), s, false)
	if watched != 1 {
		t.Errorf("container watches = %d, want 1", watched)
	}
}
