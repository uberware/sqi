// SPDX-License-Identifier: AGPL-3.0-or-later

package containers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// Ledger is the directory where a worker records the working directory of every
// session it has open, so that the next worker to start on the same data
// directory can stop the containers a killed worker left running (see
// [Client.Sweep]). Only sessions of that data directory are in it, so another
// worker's are never touched, even under a shared session root. A nil *Ledger
// is valid and records nothing.
type Ledger struct{ dir string }

// OpenLedger creates dir (owner-only) if needed and returns the ledger in it.
func OpenLedger(dir string) (*Ledger, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("containers: create ledger %s: %w", dir, err)
	}
	return &Ledger{dir: dir}, nil
}

// Recorder returns a function that notes that the session working in workDir, an
// absolute path, is open and returns one that forgets it. It must be called
// before the session starts a process. A record that cannot be written is
// logged: the session runs, and its containers are left running if the worker is
// killed.
func (l *Ledger) Recorder(logger *slog.Logger) func(workDir string) (forget func()) {
	return func(workDir string) func() {
		if l == nil {
			return func() {}
		}
		path := filepath.Join(l.dir, filepath.Base(workDir))
		if err := os.WriteFile(path, []byte(workDir), 0o600); err != nil {
			logger.WarnContext(context.Background(), "containers: cannot record a session; its containers will not be stopped if this worker is killed",
				slog.String("dir", workDir), slog.Any("error", err))
		}
		return func() { removeRecord(logger, path) }
	}
}

func removeRecord(logger *slog.Logger, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.WarnContext(context.Background(), "containers: cannot delete a session's record",
			slog.String("file", path), slog.Any("error", err))
	}
}

// Sweep stops the containers named in the working directories of the sessions l
// records, which a killed worker left open. Call it while holding the data
// directory's lock, before this worker records a session of its own and after
// the previous worker's processes are gone, so that none of them starts another
// container.
//
// It never fails: what it cannot do is logged. A record is deleted once its
// containers are dealt with, and kept for the next start when its directory
// could not be read or the daemon could not be asked about a container. With no
// container to stop it asks the daemon nothing; otherwise it returns within
// StopTimeout of finding the daemon.
func (c *Client) Sweep(ctx context.Context, l *Ledger) {
	ents, err := os.ReadDir(l.dir)
	if err != nil {
		c.logger.ErrorContext(ctx, "containers: cannot read the records of the previous worker's sessions; their containers may still be running",
			slog.Any("error", err))
		return
	}
	var all []target
	records := map[string]bool{} // those to delete
	for _, e := range ents {
		record := filepath.Join(l.dir, e.Name())
		workDir, err := recordedDir(record)
		if err != nil {
			c.logger.WarnContext(ctx, "containers: cannot read a session the previous worker had open; its containers may still be running",
				slog.String("record", record), slog.Any("error", err))
			continue
		}
		records[record] = true
		if workDir != "" {
			all = append(all, targets(workDir, readIDs(workDir, c.stoppableIDFiles(workDir)), record)...)
		}
	}
	if len(all) > 0 {
		for _, t := range c.stopAll(ctx, all) {
			delete(records, t.record)
		}
	}
	for record := range records {
		removeRecord(c.logger, record)
	}
}

// recordedDir returns the working directory a record names, or "" when there is
// nothing to look for in it: the directory is gone, or the write was cut short,
// which comes before the session's first process.
func recordedDir(record string) (string, error) {
	b, err := os.ReadFile(record)
	if err != nil {
		return "", err
	}
	workDir := string(b)
	if !filepath.IsAbs(workDir) {
		return "", nil
	}
	d, err := os.Open(workDir) //nolint:gosec // the path is from this worker's own 0700 data directory
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return workDir, d.Close()
}
