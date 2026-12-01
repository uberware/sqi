// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/sqlstore"
	"github.com/uberware/sqi/internal/store/storetest"
)

// TestMigration00054_BackfillsFirstFailedAt rewinds past
// job_worker_exclusions.first_failed_at and migrates up: a row that predates
// the column takes its updated_at, the last failure the row recorded, as the
// start of its failure streak.
func TestMigration00054_BackfillsFirstFailedAt(t *testing.T) {
	path, s, _ := openSeedable(t)
	ctx := t.Context()
	if _, err := s.CreateFarm(ctx, store.Farm{ID: "f1", Name: "F1"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := s.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: "f1", Name: "Q1"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	storetest.NewJob("j1", "f1", "q1").Submit(t, s)
	first := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	last := first.Add(5 * time.Minute)
	p := store.ExclusionPolicy{Limit: 2, Cooldown: 10 * time.Minute}
	for _, at := range []time.Time{first, last} {
		if _, err := s.RecordWorkerJobFailure(ctx, "j1", "w1", false, p, at); err != nil {
			t.Fatalf("RecordWorkerJobFailure: %v", err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := rewindTo(t, path, 53)
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("goose.Up: %v", err)
	}
	var got string
	if err := db.QueryRowContext(ctx,
		`SELECT first_failed_at FROM job_worker_exclusions WHERE job_id = 'j1' AND worker_id = 'w1'`).Scan(&got); err != nil {
		t.Fatalf("read first_failed_at: %v", err)
	}
	if want := sqlstore.TimeText(last); got != want {
		t.Errorf("first_failed_at = %q, want updated_at %q", got, want)
	}
}
