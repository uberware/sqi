// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// TestMigration00057_LabelsTables rewinds past the label tables and migrates
// up: a job_labels row needs an existing job and label, and deleting the job
// removes its rows.
func TestMigration00057_LabelsTables(t *testing.T) {
	path, s, _ := openSeedable(t)
	ctx := t.Context()
	farm, err := s.CreateFarm(ctx, store.Farm{ID: "f1", Name: "F1"})
	if err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	queue, err := s.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: farm.ID, Name: "Q1"})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	storetest.NewJob("j1", farm.ID, queue.ID).Submit(t, s) // no steps, so it can be deleted outright
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := rewindTo(t, path, 56)
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("goose.Up: %v", err)
	}
	// PRAGMA foreign_keys is per connection: keep to one.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
		t.Fatalf("enable foreign keys: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO labels (id, name, color, description, created_at, updated_at)
		 VALUES ('l1', 'maya', 'teal', '', '2026-12-16T00:00:00.000000Z', '2026-12-16T00:00:00.000000Z')`); err != nil {
		t.Fatalf("insert label: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO labels (id, name, color, description, created_at, updated_at)
		 VALUES ('l2', 'MAYA', 'red', '', '2026-12-16T00:00:00.000000Z', '2026-12-16T00:00:00.000000Z')`); err == nil {
		t.Error("a second label named MAYA was accepted; names must be unique ignoring case")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_labels (job_id, label_id) VALUES ('missing-job', 'l1')`); err == nil {
		t.Error("a job_labels row for a missing job was accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_labels (job_id, label_id) VALUES ('j1', 'missing-label')`); err == nil {
		t.Error("a job_labels row for a missing label was accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO job_labels (job_id, label_id) VALUES ('j1', 'l1')`); err != nil {
		t.Fatalf("insert job label: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO product_labels (product_key, label_id) VALUES ('maya-render', 'l1')`); err != nil {
		t.Fatalf("insert product label: %v", err)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM jobs WHERE id = 'j1'`); err != nil {
		t.Fatalf("delete job: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM job_labels`); n != 0 {
		t.Errorf("%d job_labels rows left after the job was deleted, want 0", n)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM labels WHERE id = 'l1'`); err != nil {
		t.Fatalf("delete label: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM product_labels`); n != 0 {
		t.Errorf("%d product_labels rows left after the label was deleted, want 0", n)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}
}

// countRows runs query, a SELECT COUNT(*), on db.
func countRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}
