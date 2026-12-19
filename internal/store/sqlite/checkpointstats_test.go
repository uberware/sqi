// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store/sqlstore"
)

// TestCheckpoint_RecordsEachResult pins what [Store.CheckpointStats] reports
// after each periodic checkpoint: a checkpoint that moves every WAL page is
// complete and ends a streak, one a reader's older snapshot holds back is
// partial and extends it, and the last checkpoint's page counts are kept.
func TestCheckpoint_RecordsEachResult(t *testing.T) {
	ctx := context.Background()
	st := openFilePoolStore(t)

	if got := st.CheckpointStats(); got != (CheckpointStats{}) {
		t.Fatalf("stats before any checkpoint = %+v, want zero", got)
	}

	insertFarms(t, ctx, st, "a", 50, 0)
	checkpointOK(t, ctx, st)
	got := st.CheckpointStats()
	if got.Complete != 1 || got.Partial != 0 || got.PartialStreak != 0 {
		t.Fatalf("after a quiescent checkpoint: %+v, want 1 complete, no partial, streak 0", got)
	}
	if got.LastPages <= 0 || got.LastRemainingPages != 0 {
		t.Fatalf("after a quiescent checkpoint: %+v, want pages > 0 and none remaining", got)
	}

	// A reader whose snapshot predates the next writes keeps the checkpoint
	// from moving them: each checkpoint while it is open is partial.
	reader := holdReadSnapshot(t, ctx, st)
	for i, prefix := range []string{"b", "c"} {
		insertFarms(t, ctx, st, prefix, 50, 0)
		checkpointOK(t, ctx, st)
		got = st.CheckpointStats()
		if got.Partial != int64(i+1) || got.PartialStreak != int64(i+1) {
			t.Fatalf("checkpoint %d with a reader on an older snapshot: %+v, want partial %d and streak %d",
				i+1, got, i+1, i+1)
		}
		if got.LastRemainingPages <= 0 || got.LastRemainingPages > got.LastPages {
			t.Fatalf("checkpoint %d with a reader on an older snapshot: %+v, want 0 < remaining <= pages", i+1, got)
		}
	}

	if err := reader.Rollback(); err != nil {
		t.Fatalf("end read tx: %v", err)
	}
	checkpointOK(t, ctx, st)
	got = st.CheckpointStats()
	if got.Complete != 2 || got.Partial != 2 || got.PartialStreak != 0 || got.LastRemainingPages != 0 {
		t.Fatalf("after the reader closed: %+v, want 2 complete, 2 partial, streak 0, none remaining", got)
	}
}

// TestCheckpoint_FailureIsCountedAndKeepsTheStreak pins that a checkpoint that
// errors is counted as failed and leaves the partial streak alone: it moved
// nothing, but it says nothing about readers either.
func TestCheckpoint_FailureIsCountedAndKeepsTheStreak(t *testing.T) {
	ctx := context.Background()
	st := openFilePoolStore(t)

	insertFarms(t, ctx, st, "a", 1, 0)
	reader := holdReadSnapshot(t, ctx, st)
	insertFarms(t, ctx, st, "b", 50, 0)
	checkpointOK(t, ctx, st)
	defer reader.Rollback() //nolint:errcheck // test cleanup

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := st.Checkpoint(canceled); err == nil {
		t.Fatal("Checkpoint with a canceled context succeeded")
	}
	got := st.CheckpointStats()
	if got.Failed != 1 || got.Partial != 1 || got.PartialStreak != 1 {
		t.Fatalf("after a failed checkpoint: %+v, want 1 failed, 1 partial, streak 1", got)
	}
}

// TestRecordCheckpoint_BusyIsCountedAndKeepsTheStreak pins that a checkpoint
// SQLite answers busy (another connection, such as an operator's sqlite3 shell
// or a replication tool, held the checkpoint lock) is counted as busy and
// leaves the streak and page counts alone. SQLite reports -1 pages for it, the
// same as for a database not in WAL mode, which records nothing.
func TestRecordCheckpoint_BusyIsCountedAndKeepsTheStreak(t *testing.T) {
	st := &Store{}
	st.recordCheckpoint(false, 400, 100, nil)
	st.recordCheckpoint(true, -1, -1, nil)
	want := CheckpointStats{Partial: 1, Busy: 1, LastPages: 400, LastRemainingPages: 300, PartialStreak: 1}
	if got := st.CheckpointStats(); got != want {
		t.Fatalf("after a partial then a busy checkpoint: %+v, want %+v", got, want)
	}

	st.recordCheckpoint(false, -1, -1, nil)
	if got := st.CheckpointStats(); got != want {
		t.Fatalf("after a checkpoint of a database not in WAL mode: %+v, want %+v", got, want)
	}
}

// insertFarms writes n farm rows whose ids start with prefix, putting frames
// in the WAL. Each name is the id followed by pad bytes, to size the rows.
func insertFarms(t *testing.T, ctx context.Context, st *Store, prefix string, n, pad int) {
	t.Helper()
	now := sqlstore.TimeText(time.Now().UTC())
	padding := strings.Repeat("x", pad)
	for i := range n {
		id := prefix + "-" + strconv.Itoa(i)
		if _, err := st.db.ExecContext(
			ctx,
			`INSERT INTO farms (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)`, id, id+padding, now, now,
		); err != nil {
			t.Fatalf("insert farm %s: %v", id, err)
		}
	}
}

// holdReadSnapshot opens a read transaction on the read pool and reads once,
// so it holds a WAL snapshot until the caller ends it.
func holdReadSnapshot(t *testing.T, ctx context.Context, st *Store) *sql.Tx {
	t.Helper()
	tx, err := st.rdb.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM farms").Scan(&n); err != nil {
		t.Fatalf("read: %v", err)
	}
	return tx
}

func checkpointOK(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	if _, _, err := st.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
}
