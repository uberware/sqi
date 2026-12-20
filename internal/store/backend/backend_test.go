// SPDX-License-Identifier: AGPL-3.0-or-later

package backend_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/backend"
	"github.com/uberware/sqi/internal/store/storetest"
)

func TestOpen_SQLiteByDefault(t *testing.T) {
	st, err := backend.Open(t.Context(), backend.Options{SQLitePath: t.TempDir() + "/test.db", AutoMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, ok := st.(backend.Checkpointer); !ok {
		t.Error("a SQLite backend does not offer the checkpointer")
	}
	if err := st.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestOpen_SQLiteWALSizeLimit pins that Open hands SQLiteWALSizeLimit to the
// SQLite store. The store's periodic checkpointer runs every few milliseconds
// against a stream of writes and no reader, so its checkpoints complete and
// the next commit restarts the WAL from its start: with a limit, that commit
// trims the file back to it; without one, the file keeps its size.
func TestOpen_SQLiteWALSizeLimit(t *testing.T) {
	const limit = 64 << 10
	for _, tc := range []struct {
		name     string
		limit    int64
		wantTrim bool
	}{
		{name: "no limit", limit: 0, wantTrim: false},
		{name: "limit", limit: limit, wantTrim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			st, err := backend.Open(t.Context(), backend.Options{SQLitePath: path, AutoMigrate: true, SQLiteWALSizeLimit: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			cp, ok := st.(backend.Checkpointer)
			if !ok {
				t.Fatal("a SQLite backend does not offer the checkpointer")
			}
			ctx, stop := context.WithCancel(t.Context())
			done := cp.StartCheckpointer(ctx, 5*time.Millisecond, slog.New(slog.DiscardHandler))
			defer func() { stop(); <-done }() // before Close: the shutdown checkpoint truncates the WAL

			pad := strings.Repeat("x", 3000) // most of a page per farm
			var peak, last int64
			trimmed, cycled := false, false
			deadline := time.Now().Add(20 * time.Second)
			for i := 0; !trimmed && !cycled && time.Now().Before(deadline); i++ {
				id := "farm-" + strconv.Itoa(i)
				if _, err := st.CreateFarm(ctx, store.Farm{ID: id, Name: id + pad}); err != nil {
					t.Fatalf("CreateFarm %d: %v", i, err)
				}
				fi, err := os.Stat(path + "-wal")
				if err != nil {
					t.Fatalf("stat WAL: %v", err)
				}
				last = fi.Size()
				if !tc.wantTrim && last < peak {
					t.Fatalf("WAL shrank from %d to %d bytes with no limit set", peak, last)
				}
				trimmed = peak > 4*limit && last <= limit
				peak = max(peak, last)
				// Three complete checkpoints with writes after each: the WAL
				// has restarted at least twice.
				cycled = !tc.wantTrim && peak > 4*limit && cp.CheckpointStats().Complete >= 3
			}
			switch {
			case tc.wantTrim && !trimmed:
				t.Errorf("WAL peaked at %d bytes and is %d; never trimmed to the %d-byte limit", peak, last, limit)
			case !tc.wantTrim && !cycled:
				t.Errorf("WAL peaked at %d bytes after %d complete checkpoints; want over %d bytes and 3",
					peak, cp.CheckpointStats().Complete, 4*limit)
			}
		})
	}
}

func TestOpen_Postgres(t *testing.T) {
	dsn := storetest.PostgresDSN(t)
	st, err := backend.Open(t.Context(), backend.Options{Driver: "postgres", PostgresDSN: dsn, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, ok := st.(backend.Checkpointer); ok {
		t.Error("a PostgreSQL backend offers a WAL checkpointer")
	}
	if err := st.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestOpen_ErrorReturnsNilBackend pins that every failing Open returns a nil
// Backend interface, not a non-nil interface holding a nil *Store: a caller's
// "if st != nil { st.Close() }" would otherwise call Close on a nil store.
// None of the cases needs a database, so the test runs everywhere.
func TestOpen_ErrorReturnsNilBackend(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts backend.Options
	}{
		{"unknown driver", backend.Options{Driver: "mysql"}},
		{"postgres with an empty DSN", backend.Options{Driver: "postgres"}},
		{"sqlite in a directory that does not exist", backend.Options{
			SQLitePath: filepath.Join(t.TempDir(), "missing", "dir", "test.db"), AutoMigrate: true,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := backend.Open(t.Context(), tc.opts)
			if err == nil {
				_ = st.Close()
				t.Fatalf("Open(%+v) succeeded", tc.opts)
			}
			if st != nil {
				t.Fatalf("Open(%+v) returned a non-nil Backend %#v with error %v", tc.opts, st, err)
			}
		})
	}
}

func TestName(t *testing.T) {
	for in, want := range map[string]string{"": "sqlite", "sqlite": "sqlite", "postgres": "postgres"} {
		if got := backend.Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}
