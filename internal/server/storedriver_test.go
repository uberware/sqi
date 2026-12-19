// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/fsutil/fsutiltest"
	"github.com/uberware/sqi/internal/store/backend"
	"github.com/uberware/sqi/internal/store/storetest"
)

func TestDefaultConfig_StoreIsSQLite(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.StoreDriver != "sqlite" {
		t.Errorf("DefaultConfig().StoreDriver = %q, want sqlite", cfg.StoreDriver)
	}
	if cfg.PostgresMaxConns != 16 {
		t.Errorf("DefaultConfig().PostgresMaxConns = %d, want 16", cfg.PostgresMaxConns)
	}
	if cfg.PostgresReadMaxConns != 16 {
		t.Errorf("DefaultConfig().PostgresReadMaxConns = %d, want 16", cfg.PostgresReadMaxConns)
	}
}

// TestServer_ReadyzNamesTheStoreDriver boots a real server on each store
// driver and reads /readyz. SQLite reports its checker as "sqlite" and no
// "postgres"; PostgreSQL reports "postgres" and no "sqlite". It is also the one
// place the server's own start-up path (backend.Open, the readiness
// registration, the optional checkpointer) is driven on PostgreSQL, rather than
// the store alone.
func TestServer_ReadyzNamesTheStoreDriver(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(t *testing.T, cfg *Config)
		wantCheck string
		wantNot   string
	}{
		{
			name:      "sqlite",
			mutate:    func(*testing.T, *Config) {},
			wantCheck: "sqlite",
			wantNot:   "postgres",
		},
		{
			name: "postgres",
			mutate: func(t *testing.T, cfg *Config) {
				cfg.StoreDriver = "postgres"
				cfg.PostgresDSN = storetest.PostgresDSN(t) // skips without SQI_TEST_POSTGRES_DSN
				cfg.PostgresMaxConns = 4
			},
			wantCheck: "postgres",
			wantNot:   "sqlite",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, base := startTestServer(t, "http", func(cfg *Config) { tc.mutate(t, cfg) })

			resp, err := get(t, &http.Client{Timeout: 5 * time.Second}, base+"/readyz")
			if err != nil {
				t.Fatalf("GET /readyz: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			var body struct {
				Status string                       `json:"status"`
				Checks map[string]map[string]string `json:"checks"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode /readyz: %v", err)
			}
			if resp.StatusCode != http.StatusOK || body.Status != "ok" {
				t.Fatalf("/readyz = %d %q (%v), want 200 ok", resp.StatusCode, body.Status, body.Checks)
			}
			if got := body.Checks[tc.wantCheck]["status"]; got != "ok" {
				t.Errorf("checks[%q] = %q, want ok (checks: %v)", tc.wantCheck, got, body.Checks)
			}
			if _, ok := body.Checks[tc.wantNot]; ok {
				t.Errorf("/readyz reports a %q check on the %s driver (checks: %v)", tc.wantNot, tc.name, body.Checks)
			}

			// The store's connection pools are scraped on either driver.
			mresp, err := get(t, &http.Client{Timeout: 5 * time.Second}, base+"/metrics")
			if err != nil {
				t.Fatalf("GET /metrics: %v", err)
			}
			defer func() { _ = mresp.Body.Close() }()
			mbody, err := io.ReadAll(mresp.Body)
			if err != nil {
				t.Fatalf("read /metrics: %v", err)
			}
			if !strings.Contains(string(mbody), `sqi_store_pool_max_connections{pool="write"}`) {
				t.Errorf("/metrics has no sqi_store_pool_max_connections for the write pool on the %s driver", tc.name)
			}
			// Only SQLite runs WAL checkpoints, so only it serves their families.
			hasCheckpoints := strings.Contains(string(mbody), `sqi_store_wal_checkpoints_total{result="complete"}`)
			if hasCheckpoints != (tc.name == "sqlite") {
				t.Errorf("/metrics serves sqi_store_wal_checkpoints_total = %v on the %s driver", hasCheckpoints, tc.name)
			}
		})
	}
}

// TestServer_OpenStoreResolvesTheSQLitePath verifies the server opens the
// database file a symlinked path names, so a backup or restore given either
// name works on the same file (SQLite on Windows names the -shm after the name
// it is given, so two names would not see each other).
func TestServer_OpenStoreResolvesTheSQLitePath(t *testing.T) {
	target := filepath.Join(t.TempDir(), "sqi.db")
	link := filepath.Join(t.TempDir(), "link.db")
	fsutiltest.SymlinkOrSkip(t, link, target)
	cfg := DefaultConfig()
	cfg.SQLitePath = link
	s := New(cfg, slog.New(slog.DiscardHandler), nil)
	var got string
	s.openBackend = func(_ context.Context, o backend.Options) (backend.Backend, error) {
		got = o.SQLitePath
		return nil, errors.New("stop after the options are captured")
	}
	if err := s.openStore(t.Context()); err == nil {
		t.Fatal("openStore succeeded with a failing backend")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "sqi.db"); got != want {
		t.Errorf("opened %q, want %q", got, want)
	}
}

// TestServer_OpenStorePassesTheWALSizeLimit verifies the configured WAL size
// limit reaches the SQLite backend.
func TestServer_OpenStorePassesTheWALSizeLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SQLitePath = filepath.Join(t.TempDir(), "sqi.db")
	cfg.SQLiteWALSizeLimit = 32 << 20
	s := New(cfg, slog.New(slog.DiscardHandler), nil)
	var got int64
	s.openBackend = func(_ context.Context, o backend.Options) (backend.Backend, error) {
		got = o.SQLiteWALSizeLimit
		return nil, errors.New("stop after the options are captured")
	}
	if err := s.openStore(t.Context()); err == nil {
		t.Fatal("openStore succeeded with a failing backend")
	}
	if got != 32<<20 {
		t.Errorf("backend.Options.SQLiteWALSizeLimit = %d, want %d", got, 32<<20)
	}
}
