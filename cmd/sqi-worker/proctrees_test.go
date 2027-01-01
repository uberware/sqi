// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestLockDataDir_SecondHolderRefused(t *testing.T) {
	dir := t.TempDir()
	first, err := lockDataDir(dir)
	if err != nil {
		t.Fatalf("first lockDataDir: %v", err)
	}
	if _, err := lockDataDir(dir); err == nil {
		t.Fatal("second lockDataDir on a held data dir = nil, want an error")
	} else if want := "another sqi-worker is already running with data_dir " + dir; err.Error() != want {
		t.Errorf("second lockDataDir error = %q, want %q", err, want)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	third, err := lockDataDir(dir)
	if err != nil {
		t.Fatalf("lockDataDir after Release: %v", err)
	}
	third.Release() //nolint:errcheck // end of test
}

func TestClaimDataDir_HoldsTheLockUntilReleased(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.DiscardHandler)
	claimed, err := claimDataDir(t.Context(), dir, logger)
	if err != nil {
		t.Fatalf("claimDataDir: %v", err)
	}
	if claimed.trees == nil || claimed.sessions == nil {
		t.Fatalf("claimDataDir = %+v, want both ledgers", claimed)
	}
	for _, name := range []string{"proctrees", "opensessions"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || !fi.IsDir() {
			t.Errorf("%s dir: %v, %v; want a directory", name, fi, err)
		}
	}
	if _, err := claimDataDir(t.Context(), dir, logger); err == nil {
		t.Fatal("second claimDataDir while the first holds the lock = nil, want an error")
	}
	claimed.release()
	again, err := claimDataDir(t.Context(), dir, logger)
	if err != nil {
		t.Fatalf("claimDataDir after release: %v", err)
	}
	again.release()
}

func TestClaimDataDir_UncreatableLedgerFailsAndReleasesTheLock(t *testing.T) {
	for _, name := range []string{"proctrees", "opensessions"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			logger := slog.New(slog.DiscardHandler)
			if _, err := claimDataDir(t.Context(), dir, logger); err == nil {
				t.Fatalf("claimDataDir with %s a regular file = nil, want an error", name)
			}
			l, err := lockDataDir(dir)
			if err != nil {
				t.Fatalf("lock still held after a failed claim: %v", err)
			}
			l.Release() //nolint:errcheck // end of test
		})
	}
}
