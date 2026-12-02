// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/uberware/sqi/internal/store"
)

// TestMigration00055_AddsStallTimeout rewinds past the farms and queues
// stall_timeout_seconds columns and migrates up: a farm and a queue that
// predate them read back NULL, which means inherit.
func TestMigration00055_AddsStallTimeout(t *testing.T) {
	path, s, _ := openSeedable(t)
	ctx := t.Context()
	if _, err := s.CreateFarm(ctx, store.Farm{ID: "f1", Name: "F1"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := s.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: "f1", Name: "Q1"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := rewindTo(t, path, 54)
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("goose.Up: %v", err)
	}
	for _, q := range []string{
		`SELECT stall_timeout_seconds FROM farms WHERE id = 'f1'`,
		`SELECT stall_timeout_seconds FROM queues WHERE id = 'q1'`,
	} {
		var got sql.NullInt64
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got.Valid {
			t.Errorf("%s = %d, want NULL", q, got.Int64)
		}
	}
}
