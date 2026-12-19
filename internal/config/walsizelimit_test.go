// SPDX-License-Identifier: AGPL-3.0-or-later

package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uberware/sqi/internal/config"
)

func TestDefaultConfig_WALSizeLimitOff(t *testing.T) {
	got := config.DefaultConfig().Store.WALSizeLimit
	if got.Enabled || got.MaxMB != 16 {
		t.Errorf("store.wal_size_limit default = %+v, want disabled with max_mb 16", got)
	}
	if b := config.DefaultConfig().Store.WALSizeLimitBytes(); b != 0 {
		t.Errorf("WALSizeLimitBytes() of the default = %d, want 0 (no limit)", b)
	}
}

func TestLoad_WALSizeLimit(t *testing.T) {
	const fileOn = "store:\n  wal_size_limit:\n    enabled: true\n    max_mb: 32\n"
	tests := []struct {
		name       string
		file       string
		envEnabled string
		envMaxMB   string
		want       config.WALSizeLimitConfig
		wantBytes  int64
	}{
		{name: "unset keeps the default", want: config.WALSizeLimitConfig{MaxMB: 16}},
		{name: "file", file: fileOn, want: config.WALSizeLimitConfig{Enabled: true, MaxMB: 32}, wantBytes: 32 << 20},
		{
			name: "env overrides the file", file: fileOn, envEnabled: "false", envMaxMB: "8",
			want: config.WALSizeLimitConfig{MaxMB: 8},
		},
		{
			name: "env enables the default size", envEnabled: "true",
			want: config.WALSizeLimitConfig{Enabled: true, MaxMB: 16}, wantBytes: 16 << 20,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := ""
			if tt.file != "" {
				path = filepath.Join(t.TempDir(), "cfg.yaml")
				if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("SQI_STORE_WAL_SIZE_LIMIT_ENABLED", tt.envEnabled)
			t.Setenv("SQI_STORE_WAL_SIZE_LIMIT_MAX_MB", tt.envMaxMB)
			cfg, err := config.Load(path, config.FlagOverrides{})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Store.WALSizeLimit; got != tt.want {
				t.Errorf("store.wal_size_limit = %+v, want %+v", got, tt.want)
			}
			if got := cfg.Store.WALSizeLimitBytes(); got != tt.wantBytes {
				t.Errorf("WALSizeLimitBytes() = %d, want %d", got, tt.wantBytes)
			}
		})
	}
}

func TestLoad_WALSizeLimitMalformedEnv(t *testing.T) {
	for _, env := range []string{"SQI_STORE_WAL_SIZE_LIMIT_ENABLED", "SQI_STORE_WAL_SIZE_LIMIT_MAX_MB"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "lots")
			if _, err := config.Load("", config.FlagOverrides{}); err == nil {
				t.Fatalf("Load accepted %s=lots", env)
			}
		})
	}
}

func TestValidate_WALSizeLimitMaxMB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		maxMB   int
		wantErr bool
	}{
		{name: "smallest", enabled: true, maxMB: 1},
		{name: "largest", enabled: true, maxMB: 1 << 20},
		{name: "zero", enabled: true, maxMB: 0, wantErr: true},
		{name: "too large", enabled: true, maxMB: 1<<20 + 1, wantErr: true},
		{name: "checked while disabled too", maxMB: 0, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Store.WALSizeLimit = config.WALSizeLimitConfig{Enabled: tc.enabled, MaxMB: tc.maxMB}
			found := false
			for _, e := range config.Validate(cfg) {
				if e.Field == "store.wal_size_limit.max_mb" {
					found = true
				}
			}
			if found != tc.wantErr {
				t.Errorf("max_mb %d: error = %v, want %v", tc.maxMB, found, tc.wantErr)
			}
		})
	}

	// A PostgreSQL store does not check it.
	cfg := config.DefaultConfig()
	cfg.Store.Driver, cfg.Store.Postgres.DSN = "postgres", "postgres://x/y"
	cfg.Store.WALSizeLimit.MaxMB = 0
	for _, e := range config.Validate(cfg) {
		if e.Field == "store.wal_size_limit.max_mb" {
			t.Fatalf("a postgres store was refused for a SQLite key: %v", e)
		}
	}
}

func TestLoadWithSources_StoreWALSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name, file, env string
		want            bool
	}{
		{name: "neither", file: "http:\n  addr: 127.0.0.1:1\n"},
		{name: "file enabled", file: "store:\n  wal_size_limit:\n    enabled: false\n", want: true},
		{name: "file max_mb", file: "store:\n  wal_size_limit:\n    max_mb: 8\n", want: true},
		{name: "env", env: "true", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SQI_STORE_WAL_SIZE_LIMIT_ENABLED", tc.env)
			t.Setenv("SQI_STORE_WAL_SIZE_LIMIT_MAX_MB", "")
			path := ""
			if tc.file != "" {
				path = filepath.Join(t.TempDir(), "cfg.yaml")
				if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, src, err := config.LoadWithSources(path, config.FlagOverrides{})
			if err != nil {
				t.Fatal(err)
			}
			if src.StoreWALSizeLimit != tc.want {
				t.Errorf("StoreWALSizeLimit = %v, want %v", src.StoreWALSizeLimit, tc.want)
			}
		})
	}
}
