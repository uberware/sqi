// SPDX-License-Identifier: AGPL-3.0-or-later

package backend_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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
// SQLite store. With no reader, SQLite's automatic checkpoint completes once
// the WAL holds 1,000 pages (about 4 MiB), and the next commit restarts the
// WAL from its start: with a limit, that commit trims the file back to it;
// without one, the file keeps its size. Each write here adds about 8 pages, so
// 1,000 of them pass that point several times.
func TestOpen_SQLiteWALSizeLimit(t *testing.T) {
	const (
		limit  = 64 << 10
		cycle  = 4_000_000 // a WAL this large has reached the automatic checkpoint
		writes = 1000
	)
	for _, tc := range []struct {
		name     string
		limit    int64
		wantTrim bool
	}{
		{name: "no limit", limit: 0, wantTrim: false},
		{name: "limit", limit: limit, wantTrim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "test.db")
			st, err := backend.Open(ctx, backend.Options{SQLitePath: path, AutoMigrate: true, SQLiteWALSizeLimit: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			pad := strings.Repeat("x", 3000) // most of a page per farm
			var peak, last int64
			trimmed := false
			for i := range writes {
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
				trimmed = trimmed || (peak >= cycle && last <= limit)
				peak = max(peak, last)
			}
			switch {
			case peak < cycle:
				t.Fatalf("WAL peaked at %d bytes after %d writes, short of the automatic checkpoint", peak, writes)
			case tc.wantTrim && !trimmed:
				t.Errorf("WAL peaked at %d bytes and is %d; never trimmed to the %d-byte limit", peak, last, limit)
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
