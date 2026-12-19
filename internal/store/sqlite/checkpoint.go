// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"log/slog"
	"time"
)

// CheckpointStats is what the store's periodic WAL checkpoints have done since
// it opened.
//
// A checkpoint is complete when it moved every page then in the WAL back into
// the database, and partial when a reader's older snapshot held some back.
// One partial checkpoint is harmless: the next one moves the rest. A run of
// them means readers keep the checkpointer from catching up, and the WAL
// holds pages that are not yet in the database.
//
// The WAL file's size says none of this: SQLite reuses the file from its
// start after a complete checkpoint and never makes it smaller, so its size
// is the largest the WAL has been.
type CheckpointStats struct {
	// Complete, Partial, Failed and Busy count the checkpoints of each
	// result. A failed checkpoint returned an error and moved nothing. A busy
	// one did not run, because another connection (an operator's sqlite3
	// shell, a replication tool) was checkpointing the database.
	Complete int64
	Partial  int64
	Failed   int64
	Busy     int64
	// LastPages is the number of pages in the WAL at the last checkpoint that
	// ran, and LastRemainingPages the number it could not move.
	LastPages          int64
	LastRemainingPages int64
	// PartialStreak counts the partial checkpoints since the last complete
	// one. A failed or busy checkpoint leaves it unchanged.
	PartialStreak int64
}

// Checkpoint runs a WAL checkpoint in PASSIVE mode, copying whatever committed
// WAL frames it can back into the main database file without ever waiting. It
// returns the number of WAL log pages and the number successfully
// checkpointed, and is the mode the periodic checkpointer uses.
//
// The periodic checkpoint must not be TRUNCATE. Reads run on their own
// connection pool (see the Concurrency section of the package doc), so a
// reader holding a WAL snapshot blocks a truncating checkpoint, which invokes
// SQLite's busy handler and waits out the whole busy_timeout (5s) on the write
// connection before giving up, still without truncating. That stalls job
// submission, lease grants and every task-status write for five seconds on
// each tick, the write stall the separate read pool exists to remove.
//
// PASSIVE never invokes the busy handler: it transfers what it can and returns.
// A reader means fewer frames move this tick and the next one takes them.
// Pinned by TestCheckpoint_DoesNotBlockOnAReader.
//
// The checkpoint runs on the write pool, which is still a single connection,
// so two checkpoints can never overlap.
//
// Each call's result is recorded for [Store.CheckpointStats].
func (s *Store) Checkpoint(ctx context.Context) (walPages, checkpointed int, err error) {
	busy, walPages, checkpointed, err := s.checkpoint(ctx, "PASSIVE")
	s.recordCheckpoint(busy, walPages, checkpointed, err)
	return walPages, checkpointed, err
}

// CheckpointStats returns what the PASSIVE checkpoints [Store.Checkpoint] ran
// have done since the store opened. The shutdown TRUNCATE is not counted.
func (s *Store) CheckpointStats() CheckpointStats {
	s.checkpointsMu.Lock()
	defer s.checkpointsMu.Unlock()
	return s.checkpoints
}

// recordCheckpoint adds one checkpoint's result to the stats. A busy
// checkpoint did not run and reports -1 pages; it is counted and changes
// nothing else. A database not in WAL mode (an in-memory one) also reports -1
// pages, without busy, and records nothing.
func (s *Store) recordCheckpoint(busy bool, walPages, checkpointed int, err error) {
	s.checkpointsMu.Lock()
	defer s.checkpointsMu.Unlock()
	c := &s.checkpoints
	switch {
	case err != nil:
		c.Failed++
		return
	case busy && walPages < 0:
		c.Busy++
		return
	case walPages < 0:
		return
	case checkpointed < walPages:
		c.Partial++
		c.PartialStreak++
	default:
		c.Complete++
		c.PartialStreak = 0
	}
	c.LastPages = int64(walPages)
	c.LastRemainingPages = int64(walPages - checkpointed)
}

// CheckpointTruncate runs a WAL checkpoint in TRUNCATE mode, which additionally
// truncates the WAL to zero bytes once every frame is transferred.
//
// It is for shutdown, where a WAL left at zero is worth waiting for and there
// is no next tick to finish the job. It can block for up to busy_timeout if a
// reader still holds a snapshot, which is acceptable once on the way down. Do
// not call it on a timer; see [Store.Checkpoint].
func (s *Store) CheckpointTruncate(ctx context.Context) (walPages, checkpointed int, err error) {
	_, walPages, checkpointed, err = s.checkpoint(ctx, "TRUNCATE")
	return walPages, checkpointed, err
}

// checkpoint issues PRAGMA wal_checkpoint in the given mode. The busy flag is
// returned, not made an error: a checkpoint that could not move every frame,
// or could not run because another connection was checkpointing, is not a
// failure.
func (s *Store) checkpoint(ctx context.Context, mode string) (busy bool, walPages, checkpointed int, err error) {
	// mode is a package-internal literal, never caller-supplied.
	row := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")")
	var b, wal, done int
	if err := row.Scan(&b, &wal, &done); err != nil {
		return false, 0, 0, err
	}
	return b != 0, wal, done, nil
}

// StartCheckpointer launches a background goroutine that calls [Checkpoint]
// every interval. The goroutine exits when ctx is canceled, running one final
// checkpoint before returning so the WAL is fully flushed before the store
// is closed.
//
// The returned channel closes after the final checkpoint; the server waits on
// it before closing the store.
//
// Errors are logged but do not stop the loop; transient checkpoint failures
// are not fatal. The caller does not need to wrap this in a goroutine; it
// manages its own.
func (s *Store) StartCheckpointer(ctx context.Context, interval time.Duration, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	//nolint:gosec // G118: the goroutine uses ctx for normal ticks; context.Background is intentional for the shutdown checkpoint so it isn't rejected by the already-canceled ctx.
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		checkpoint := func(ctx context.Context, truncate bool) {
			run := s.Checkpoint
			if truncate {
				run = s.CheckpointTruncate
			}
			wal, done, err := run(ctx)
			if err != nil {
				logger.ErrorContext(ctx, "store: wal checkpoint failed", slog.Any("error", err))
				return
			}
			if wal > 0 {
				logger.InfoContext(
					ctx, "store: wal checkpoint",
					slog.Int("wal_pages", wal),
					slog.Int("checkpointed", done),
				)
			}
		}

		for {
			select {
			case <-ctx.Done():
				// Shutdown: truncate, so the WAL is left at zero. There is no
				// next tick to finish the job, and waiting once here is fine.
				checkpoint(context.Background(), true)
				return
			case <-ticker.C:
				// Periodic: PASSIVE only. See [Store.Checkpoint].
				checkpoint(ctx, false)
			}
		}
	}()
	return done
}
