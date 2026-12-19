// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"os"
	"testing"
)

// TestOpen_WALSizeLimit pins [Options.WALSizeLimit]: with a limit, the first
// commit after a complete checkpoint trims the WAL file back to it; without
// one the file keeps the largest size the WAL reached, which is SQLite's
// default.
func TestOpen_WALSizeLimit(t *testing.T) {
	const limit = 64 << 10
	for _, tc := range []struct {
		name     string
		limit    int64
		wantTrim bool
	}{
		{name: "no limit by default", limit: 0, wantTrim: false},
		{name: "limit trims after a reset", limit: limit, wantTrim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := t.TempDir() + "/test.db"
			opts := DefaultOptions()
			opts.WALSizeLimit = tc.limit
			st, err := Open(ctx, path, opts)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { st.Close() })

			wantPragma := tc.limit
			if wantPragma == 0 {
				wantPragma = -1 // SQLite's "no limit"
			}
			// journal_size_limit is per connection: read it on the write one.
			var pragma int64
			if err := st.db.QueryRowContext(ctx, "PRAGMA journal_size_limit").Scan(&pragma); err != nil || pragma != wantPragma {
				t.Fatalf("journal_size_limit = %d, %v; want %d", pragma, err, wantPragma)
			}

			// A reader on an older snapshot keeps every checkpoint partial, so
			// the writes below append to the WAL instead of reusing it.
			reader := holdReadSnapshot(t, ctx, st)
			insertFarms(t, ctx, st, "wide", 1500, 1<<10) // a little over 1 KiB of WAL each
			grown := walSize(t, path)
			if grown < 1<<20 {
				t.Fatalf("WAL grew to %d bytes, want over 1 MiB for the test to mean anything", grown)
			}

			if err := reader.Rollback(); err != nil {
				t.Fatalf("end read tx: %v", err)
			}
			if _, _, err := st.Checkpoint(ctx); err != nil {
				t.Fatalf("Checkpoint: %v", err)
			}
			if s := st.CheckpointStats(); s.LastRemainingPages != 0 {
				t.Fatalf("checkpoint left %d pages behind with no reader", s.LastRemainingPages)
			}
			// The next commit restarts the WAL from its start, which is when
			// SQLite applies the limit.
			insertFarms(t, ctx, st, "after", 1, 0)

			got := walSize(t, path)
			switch {
			case tc.wantTrim && got > limit:
				t.Errorf("WAL is %d bytes after a reset, want at most the %d-byte limit", got, limit)
			case !tc.wantTrim && got < grown:
				t.Errorf("WAL shrank from %d to %d bytes with no limit set", grown, got)
			}
		})
	}
}

func walSize(t *testing.T, dbPath string) int64 {
	t.Helper()
	fi, err := os.Stat(dbPath + "-wal")
	if err != nil {
		t.Fatalf("stat WAL: %v", err)
	}
	return fi.Size()
}
