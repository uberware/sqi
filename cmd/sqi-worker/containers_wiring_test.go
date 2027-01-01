// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	mgr, _, _, err := newSessionManager(cfg, &claimedDataDir{}, watch, slog.New(slog.DiscardHandler))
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

// TestKilledWorker_ContainersAreStoppedByTheNext runs a worker's session
// manager up to an open session, drops the data-dir lock as a kill does, and
// claims the data directory again, against a stand-in Docker daemon.
func TestKilledWorker_ContainersAreStoppedByTheNext(t *testing.T) {
	id := strings.Repeat("a", 64)
	var mu sync.Mutex
	var cidFile string
	var killed []string
	// A socket path has a short limit, which t.TempDir can exceed.
	sockDir, err := os.MkdirTemp("/tmp", "sqi") //nolint:usetesting // see above
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sock, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(sockDir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"State":{"Status":"running"},"HostConfig":{"ContainerIDFile":%q}}`, cidFile)
			return
		}
		killed = append(killed, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})}
	go srv.Serve(sock) //nolint:errcheck // ends with Close
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "unix://"+sock.Addr().String())

	logger := slog.New(slog.DiscardHandler)
	cfg := workerconfig.WorkerConfig{}
	cfg.Worker.DataDir, cfg.Worker.SessionDir = t.TempDir(), t.TempDir()
	first, err := claimDataDir(t.Context(), cfg.Worker.DataDir, logger)
	if err != nil {
		t.Fatal(err)
	}
	mgr, _, _, err := newSessionManager(cfg, first, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	s, err := mgr.Create(t.Context(), &protocol.AssignMsg{JobID: "job-1"})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	cidFile = filepath.Join(s.WorkDir, "sqi-container.cid")
	mu.Unlock()
	if err := os.WriteFile(cidFile, []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}
	first.release()

	second, err := claimDataDir(t.Context(), cfg.Worker.DataDir, logger)
	if err != nil {
		t.Fatal(err)
	}
	second.release()
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"/containers/" + id + "/kill"}; !slices.Equal(killed, want) {
		t.Errorf("killed %q, want %q", killed, want)
	}
}
