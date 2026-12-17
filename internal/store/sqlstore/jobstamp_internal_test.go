// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "modernc.org/sqlite" // register the "sqlite" driver

	"github.com/uberware/sqi/internal/store"
)

// stampTestDialect is the least a dialect must do for stampJobTx on a bare
// SQLite database: "?" placeholders, text times, and no row locks. The real
// SQLite dialect lives in a package that imports this one.
type stampTestDialect struct{}

func (stampTestDialect) Rebind(q string) string                                { return q }
func (stampTestDialect) Classify(error) ErrClass                               { return ErrClassOther }
func (stampTestDialect) LockAnchors(context.Context, *sql.Tx, ...Anchor) error { return nil }
func (stampTestDialect) LockKey(context.Context, *sql.Tx, string) error        { return nil }
func (stampTestDialect) BindTime(t time.Time) any                              { return TimeText(t) }
func (stampTestDialect) BindBool(b bool) any                                   { return b }
func (stampTestDialect) CIEqual(col string) string                             { return col + " = ?" }

func (stampTestDialect) CILike(col string) string { return col + " LIKE ?" }

func (stampTestDialect) JSONArrayContains(col string) string { return col + " = ?" }
func (stampTestDialect) ForUpdate() string                   { return "" }
func (stampTestDialect) ForShare() string                    { return "" }
func (stampTestDialect) ClockMicros() string                 { return "0" }
func (stampTestDialect) EpochSeconds(expr string) string     { return expr }

// stampTestTx opens a SQLite database holding job "j" stamped at prev, and
// returns a transaction on it, rolled back when t ends.
func stampTestTx(t *testing.T, prev time.Time) *dbTx {
	t.Helper()
	db, err := sql.Open("sqlite", t.TempDir()+"/stamp.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `CREATE TABLE jobs (id TEXT PRIMARY KEY, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO jobs (id, updated_at) VALUES ('j', ?)`, TimeText(prev)); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() }) //nolint:errcheck // the test only reads; nothing to keep
	return newDBTx(tx, stampTestDialect{})
}

func TestStampJobTx(t *testing.T) {
	prev := time.Date(2026, 12, 10, 12, 0, 0, 123456789, time.UTC)
	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"now before the stored stamp", prev.Add(-time.Second), prev.Add(time.Nanosecond)},
		{"now equal to the stored stamp", prev, prev.Add(time.Nanosecond)},
		{"now after the stored stamp", prev.Add(time.Second), prev.Add(time.Second)},
		{"now in another zone", prev.Add(time.Second).In(time.FixedZone("x", 3600)), prev.Add(time.Second)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := stampTestTx(t, prev)
			if err := tx.lockAnchors(t.Context(), jobAnchor("j")); err != nil {
				t.Fatal(err)
			}
			got, err := stampJobTx(t.Context(), tx, "j", tt.now)
			if err != nil {
				t.Fatalf("stampJobTx: %v", err)
			}
			if want := TimeText(tt.want); got != want {
				t.Fatalf("stampJobTx = %s, want %s", got, want)
			}
		})
	}

	t.Run("without the job's anchor", func(t *testing.T) {
		tx := stampTestTx(t, prev)
		if _, err := stampJobTx(t.Context(), tx, "j", prev); !errors.Is(err, errJobNotAnchored) {
			t.Fatalf("stampJobTx = %v, want errJobNotAnchored", err)
		}
	})
	t.Run("with the job's anchor shared", func(t *testing.T) {
		tx := stampTestTx(t, prev)
		if err := tx.lockAnchors(t.Context(), sharedAnchor(jobAnchor("j"))); err != nil {
			t.Fatal(err)
		}
		if _, err := stampJobTx(t.Context(), tx, "j", prev); !errors.Is(err, errJobNotAnchored) {
			t.Fatalf("stampJobTx = %v, want errJobNotAnchored", err)
		}
	})
	t.Run("with another job's anchor", func(t *testing.T) {
		tx := stampTestTx(t, prev)
		if err := tx.lockAnchors(t.Context(), jobAnchor("k")); err != nil {
			t.Fatal(err)
		}
		if _, err := stampJobTx(t.Context(), tx, "j", prev); !errors.Is(err, errJobNotAnchored) {
			t.Fatalf("stampJobTx = %v, want errJobNotAnchored", err)
		}
	})
	t.Run("a job that is gone", func(t *testing.T) {
		tx := stampTestTx(t, prev)
		if err := tx.lockAnchors(t.Context(), jobAnchor("gone")); err != nil {
			t.Fatal(err)
		}
		if _, err := stampJobTx(t.Context(), tx, "gone", prev); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("stampJobTx = %v, want ErrNotFound", err)
		}
	})
}

// TestDBTxHolds pins what lockAnchors records: each anchor it locked, in the
// mode it locked it, and nothing when the lock order refuses the call.
func TestDBTxHolds(t *testing.T) {
	tx := stampTestTx(t, time.Now())
	ctx := t.Context()
	if tx.holds(jobAnchor("a")) {
		t.Fatal("holds an anchor before any lock")
	}
	if err := tx.lockAnchors(ctx, jobAnchor("a"), sharedAnchor(jobAnchor("b"))); err != nil {
		t.Fatal(err)
	}
	if !tx.holds(jobAnchor("a")) {
		t.Error("does not hold job a, locked exclusively")
	}
	if tx.holds(jobAnchor("b")) {
		t.Error("holds job b exclusively, locked shared")
	}
	if !tx.holds(sharedAnchor(jobAnchor("b"))) {
		t.Error("does not hold job b shared")
	}
	if err := tx.lockAnchors(ctx, workerAnchor("w")); !errors.Is(err, errLockOrder) {
		t.Fatalf("lockAnchors out of order = %v, want errLockOrder", err)
	}
	if tx.holds(workerAnchor("w")) {
		t.Error("holds an anchor the lock order refused")
	}
}
