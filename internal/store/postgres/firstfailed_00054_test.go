// SPDX-License-Identifier: AGPL-3.0-or-later

package postgres_test

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/migrations"
	"github.com/uberware/sqi/internal/store/postgres"
	"github.com/uberware/sqi/internal/store/sqlstore"
	"github.com/uberware/sqi/internal/store/storetest"
)

// TestMigration00054_BackfillsFirstFailedAt is the PostgreSQL leg of the
// migrations package's test of the same name: a row that predates
// job_worker_exclusions.first_failed_at takes its updated_at.
func TestMigration00054_BackfillsFirstFailedAt(t *testing.T) {
	dsn := storetest.PostgresDSN(t)
	st, err := postgres.Open(t.Context(), dsn, postgres.DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := t.Context()
	if _, err := st.CreateFarm(ctx, store.Farm{ID: "f1", Name: "F1"}); err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	if _, err := st.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: "f1", Name: "Q1"}); err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	storetest.NewJob("j1", "f1", "q1").Submit(t, st)
	first := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	last := first.Add(5 * time.Minute)
	p := store.ExclusionPolicy{Limit: 2, Cooldown: 10 * time.Minute}
	for _, at := range []time.Time{first, last} {
		if _, err := st.RecordWorkerJobFailure(ctx, "j1", "w1", false, p, at); err != nil {
			t.Fatalf("RecordWorkerJobFailure: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := openRaw(t, dsn)
	prov, err := migrations.NewProvider(db, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prov.DownTo(ctx, 53); err != nil {
		t.Fatalf("DownTo(53): %v", err)
	}
	if _, err := prov.Up(ctx); err != nil {
		t.Fatalf("Up: %v", err)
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
