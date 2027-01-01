// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/uberware/sqi/internal/fslock"
	"github.com/uberware/sqi/internal/worker/containers"
	"github.com/uberware/sqi/internal/worker/proctree"
)

// lockDataDir takes the exclusive lock on <dataDir>/worker.lock that this
// worker holds for its whole life. Two workers on one data directory share a
// worker ID, and the startup sweep would kill the other one's running tasks,
// so the second is refused.
func lockDataDir(dataDir string) (*fslock.Lock, error) {
	l, err := fslock.Acquire(filepath.Join(dataDir, "worker.lock"))
	if errors.Is(err, fslock.ErrHeld) {
		return nil, fmt.Errorf("another sqi-worker is already running with data_dir %s", dataDir)
	}
	if err != nil {
		return nil, fmt.Errorf("lock data_dir: %w", err)
	}
	return l, nil
}

// claimedDataDir is a data directory this worker holds the lock on.
type claimedDataDir struct {
	release  func()             // drops the lock
	trees    *proctree.Ledger   // <dataDir>/proctrees
	sessions *containers.Ledger // <dataDir>/opensessions
}

// claimDataDir locks dataDir for this worker's life (lockDataDir), opens the
// ledgers in it, and stops what a previous worker on this data directory left
// running when it was killed: its process trees, and then its sessions'
// containers. It must run before the worker registers, because the
// registration reclaims the tasks those belong to and they would run again
// beside the old ones. On an error the lock is not held.
func claimDataDir(ctx context.Context, dataDir string, logger *slog.Logger) (*claimedDataDir, error) {
	lock, err := lockDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	d := &claimedDataDir{release: func() {
		if err := lock.Release(); err != nil {
			logger.WarnContext(context.Background(), "release data_dir lock", slog.Any("error", err))
		}
	}}
	if err := d.sweep(ctx, dataDir, logger); err != nil {
		d.release()
		return nil, err
	}
	return d, nil
}

// sweep opens the ledgers in dataDir and stops what they record.
func (d *claimedDataDir) sweep(ctx context.Context, dataDir string, logger *slog.Logger) (err error) {
	if d.trees, err = proctree.OpenLedger(filepath.Join(dataDir, "proctrees")); err != nil {
		return err
	}
	if d.sessions, err = containers.OpenLedger(filepath.Join(dataDir, "opensessions")); err != nil {
		return err
	}
	if err := d.trees.Sweep(ctx, logger); err != nil {
		return err
	}
	// After the trees, so that no docker client is left to start a container.
	containers.New(logger).Sweep(ctx, d.sessions)
	return nil
}
