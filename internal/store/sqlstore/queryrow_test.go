// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/sqlstore"
)

// TestQueryRow_AWriteScansAsARow pins that a write's single-row result, which
// is read to the end so SQLite's automatic checkpoint can run, scans as an
// *sql.Row would: the first row, sql.ErrNoRows when there is none, the
// statement's own error classified, and a *sql.RawBytes destination refused.
// A write returning several rows makes every change and scans the first.
func TestQueryRow_AWriteScansAsARow(t *testing.T) {
	s := openTestStoreWB(t).Store
	ctx := t.Context()
	w := s.WritePool()
	const insert = `INSERT INTO farms (id, name, created_at, updated_at) VALUES (?, ?, '', '') RETURNING id`

	var id string
	if err := w.QueryRowContext(ctx, insert, "f1", "one").Scan(&id); err != nil || id != "f1" {
		t.Fatalf("insert returning = %q, %v; want f1, nil", id, err)
	}
	if err := w.QueryRowContext(ctx, insert, "f2", "two").Scan(&id); err != nil {
		t.Fatalf("second insert: %v", err)
	}

	err := w.QueryRowContext(ctx, `UPDATE farms SET name = ? WHERE id = ? RETURNING id`, "x", "nope").Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("update matching nothing = %v; want sql.ErrNoRows", err)
	}

	err = w.QueryRowContext(ctx, insert, "f1", "again").Scan(&id)
	if !errors.Is(sqlstore.MapErr(err), store.ErrConflict) {
		t.Errorf("duplicate insert = %v; want a conflict", err)
	}

	if err := w.QueryRowContext(ctx, `UPDATE farms SET description = 'both' RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("update of two rows returning: %v", err)
	}
	var n int
	if err := s.WriteDB().QueryRowContext(ctx, `SELECT count(*) FROM farms WHERE description = 'both'`).Scan(&n); err != nil || n != 2 {
		t.Errorf("rows the two-row update changed = %d, %v; want 2", n, err)
	}

	var raw sql.RawBytes
	if err := w.QueryRowContext(ctx, `UPDATE farms SET description = 'raw' WHERE id = 'f1' RETURNING id`).Scan(&raw); err == nil {
		t.Error("a *sql.RawBytes destination was accepted; *sql.Row refuses it")
	}
}
