// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package session

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/protocol"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
)

// watchRecorder is a [ContainerWatch] that records the directory of every
// watch that was asked to stop its containers, and how many were started.
type watchRecorder struct {
	mu      sync.Mutex
	watched int
	stopped []string
}

func (w *watchRecorder) watch(dir string) func() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.watched++
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.stopped = append(w.stopped, dir)
	}
}

func (w *watchRecorder) counts() (watched int, stopped []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.watched, slices.Clone(w.stopped)
}

// An environment action's containers are stopped when the action is, and only
// then: a service an onEnter starts stays up after it succeeds.
func TestEnvironmentActions_StopTheirContainersOnlyWhenStopped(t *testing.T) {
	ok, slow := shAction("true", 0, nil), shAction("sleep 30", 1, nil)
	stalled := shAction("sleep 30", 0, nil)
	stalled.StallTimeoutSeconds = 1
	for _, tt := range []struct {
		name        string
		env         protocol.AssignEnvironment
		cancel      bool
		wantWatched int
		wantStopped int
	}{
		{name: "succeeded", env: protocol.AssignEnvironment{OnEnter: ok, OnExit: ok}, wantWatched: 2},
		{name: "failed", env: protocol.AssignEnvironment{OnEnter: shAction("exit 3", 0, nil)}, wantWatched: 1},
		{name: "onEnter timed out", env: protocol.AssignEnvironment{OnEnter: slow}, wantWatched: 1, wantStopped: 1},
		{name: "onEnter stalled", env: protocol.AssignEnvironment{OnEnter: stalled}, wantWatched: 1, wantStopped: 1},
		{name: "onEnter canceled", env: protocol.AssignEnvironment{OnEnter: shAction("sleep 30", 0, nil)}, cancel: true, wantWatched: 1, wantStopped: 1},
		{name: "onExit timed out", env: protocol.AssignEnvironment{OnExit: slow}, wantWatched: 1, wantStopped: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &watchRecorder{}
			mgr := NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
				workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger(),
				WithContainers(rec.watch), WithStallSampleInterval(100*time.Millisecond))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
			tt.env.Name = "env"
			s, err := mgr.Create(ctx, &protocol.AssignMsg{JobID: "job-1", Environments: []protocol.AssignEnvironment{tt.env}})
			if err == nil {
				mgr.Cleanup(context.Background(), s, false)
			}
			watched, stopped := rec.counts()
			if watched != tt.wantWatched || len(stopped) != tt.wantStopped {
				t.Errorf("watched %d, stopped %d; want %d, %d (create error %v)",
					watched, len(stopped), tt.wantWatched, tt.wantStopped, err)
			}
		})
	}
}

// A session is recorded before any of its actions runs and forgotten once its
// environments have exited, while its working directory is still there.
func TestManager_RecordsASessionWhileItsActionsCanRun(t *testing.T) {
	for _, tt := range []struct {
		name    string
		onEnter string
		want    []string
	}{
		{"ended", "true", []string{"record", "start", "start", "forget"}},
		{"onEnter failed", "exit 3", []string{"record", "start", "start", "forget"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			var recorded string
			mgr := NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil),
				workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger(),
				WithContainers(func(string) func() {
					events = append(events, "start")
					return func() {}
				}),
				WithSessionRecord(func(workDir string) func() {
					recorded = workDir
					events = append(events, "record")
					return func() {
						if _, err := os.Stat(workDir); err != nil {
							t.Errorf("forgotten after its directory was removed: %v", err)
						}
						events = append(events, "forget")
					}
				}))
			s, err := mgr.Create(context.Background(), &protocol.AssignMsg{JobID: "job-1", Environments: []protocol.AssignEnvironment{{
				Name: "env", OnEnter: shAction(tt.onEnter, 0, nil), OnExit: shAction("true", 0, nil),
			}}})
			if err == nil {
				if recorded != s.WorkDir {
					t.Errorf("recorded %q, want %q", recorded, s.WorkDir)
				}
				mgr.Cleanup(context.Background(), s, false)
			}
			if !slices.Equal(events, tt.want) {
				t.Errorf("events = %q, want %q", events, tt.want)
			}
		})
	}
}
