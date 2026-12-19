// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/config"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/scheduler"
)

// TestServerConfig_CarriesTheCapacityBlock covers the CLI's hop of the
// capacity providers and the wake-on-LAN sender: config.Config ->
// server.Config. internal/server takes them on to the scheduler and the API.
func TestServerConfig_CarriesTheCapacityBlock(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Capacity = config.CapacityConfig{
		Providers: map[string]config.CapacityProviderConfig{
			"aws": {Command: []string{"/opt/aws"}, Env: map[string]string{"K": "v"}, Timeout: time.Minute},
		},
		WakeOnLAN: config.WakeOnLANConfig{Port: 4009, SendTo: []string{"10.0.0.255:9"}},
	}
	got := serverConfig(cfg, scheduler.Config{}).Capacity
	if p, ok := got.Providers["aws"]; !ok || len(got.Providers) != 1 || p.Command[0] != "/opt/aws" ||
		p.Env["K"] != "v" || p.Timeout != time.Minute {
		t.Errorf("Capacity.Providers = %+v, want the configured provider", got.Providers)
	}
	if got.WakeOnLAN.Port != 4009 || len(got.WakeOnLAN.SendTo) != 1 || got.WakeOnLAN.SendTo[0] != "10.0.0.255:9" {
		t.Errorf("Capacity.WakeOnLAN = %+v, want the configured sender", got.WakeOnLAN)
	}
}

// TestServerConfig_CarriesTheExprCostBounds covers the first of the three hops
// that carry an operator's expression cost bounds from the config file to the
// code that enforces them: config.Config -> server.Config, here in the CLI.
//
// Nothing else fails when this hop breaks. Range validation still runs at
// startup and every test of the enforcing code builds its own value directly,
// so a dropped or renamed line in this literal leaves a server that starts
// cleanly, reports the operator's configuration on `sqi-server config print`,
// and enforces none of it. The deadline is the only bound on EXPR evaluation
// wall-clock time.
func TestServerConfig_CarriesTheExprCostBounds(t *testing.T) {
	// Distinct, non-default values: these are same-typed fields
	// crossing a struct boundary, where a transposition compiles and starts.
	cfg := config.DefaultConfig()
	cfg.OpenJD.ExprSubmissionDeadline = 37 * time.Second
	cfg.OpenJD.ExprOperationLimit = 11
	cfg.OpenJD.ExprMemoryLimit = 22
	cfg.OpenJD.ExprTemplatePositions = 33
	cfg.OpenJD.ExprTemplateRetainedBytes = 44

	got := serverConfig(cfg, scheduler.Config{})

	if want := 37 * time.Second; got.OpenJDExprSubmissionDeadline != want {
		t.Errorf("server.Config.OpenJDExprSubmissionDeadline = %s, want the configured %s -- "+
			"openjd.expr_submission_deadline is not reaching the server, so the wall-clock "+
			"backstop is silently absent", got.OpenJDExprSubmissionDeadline, want)
	}
	want := openjd.ExprLimits{
		SubmissionOperations:  11,
		SubmissionMemoryBytes: 22,
		TemplatePositions:     33,
		TemplateRetainedBytes: 44,
	}
	if got.OpenJDExprLimits != want {
		t.Errorf("server.Config.OpenJDExprLimits = %+v, want %+v", got.OpenJDExprLimits, want)
	}
}

// TestServerConfig_DefaultsAreTheConfigDefaults pins the other half: a server
// started with no configuration at all must run with internal/config's own
// defaults, not with a zero value that would mean "no backstop".
func TestServerConfig_DefaultsAreTheConfigDefaults(t *testing.T) {
	got := serverConfig(config.DefaultConfig(), scheduler.Config{})

	if want := config.DefaultOpenJDExprSubmissionDeadline; got.OpenJDExprSubmissionDeadline != want {
		t.Errorf("at defaults OpenJDExprSubmissionDeadline = %s, want %s",
			got.OpenJDExprSubmissionDeadline, want)
	}
	if got.OpenJDExprLimits != openjd.DefaultExprLimits() {
		t.Errorf("at defaults OpenJDExprLimits = %+v, want %+v",
			got.OpenJDExprLimits, openjd.DefaultExprLimits())
	}
	if got.WSMaxSubscriptions != config.DefaultWebSocketMaxSubscriptions {
		t.Errorf("at defaults WSMaxSubscriptions = %d, want %d",
			got.WSMaxSubscriptions, config.DefaultWebSocketMaxSubscriptions)
	}
}

// TestServerConfig_CarriesTheRestOfTheConfig spot-checks the other fields
// serverConfig maps, one or more from each configuration section.
func TestServerConfig_CarriesTheRestOfTheConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.HTTP.Addr = ":9999"
	cfg.NATS.Embedded.Addr = "nats://127.0.0.1:4333"
	cfg.Store.SQLitePath = "/tmp/does-not-need-to-exist.db"
	cfg.Auth.Enabled = true
	cfg.Auth.Session.CookieName = "cookie-under-test"
	cfg.PresetLibrary.URL = "https://presets.example/index.json"
	cfg.OpenJD.EnforceLimits = false
	cfg.Store.Driver = config.StoreDriverPostgres
	cfg.Store.Postgres.DSN = "postgres://u@db.example/sqi"
	cfg.Store.Postgres.MaxConns = 23
	cfg.HTTP.WebSocket.MaxSubscriptions = 5
	cfg.Store.WALSizeLimit = config.WALSizeLimitConfig{Enabled: true, MaxMB: 24}

	got := serverConfig(cfg, scheduler.Config{FarmID: "farm-42"})

	if got.SQLiteWALSizeLimit != 24<<20 {
		t.Errorf("SQLiteWALSizeLimit = %d, want %d", got.SQLiteWALSizeLimit, 24<<20)
	}

	if got.HTTPAddr != ":9999" {
		t.Errorf("HTTPAddr = %q, want %q", got.HTTPAddr, ":9999")
	}
	if got.NATS.Embedded.Addr != "nats://127.0.0.1:4333" {
		t.Errorf("NATS.Embedded.Addr = %q, want the configured address", got.NATS.Embedded.Addr)
	}
	if got.SQLitePath != "/tmp/does-not-need-to-exist.db" {
		t.Errorf("SQLitePath = %q, want the configured path", got.SQLitePath)
	}
	if got.StoreDriver != "postgres" {
		t.Errorf("StoreDriver = %q, want the configured postgres", got.StoreDriver)
	}
	if got.PostgresDSN != "postgres://u@db.example/sqi" {
		t.Errorf("PostgresDSN = %q, want the configured DSN", got.PostgresDSN)
	}
	if got.PostgresMaxConns != 23 {
		t.Errorf("PostgresMaxConns = %d, want the configured 23", got.PostgresMaxConns)
	}
	if !got.AuthEnabled {
		t.Error("AuthEnabled = false, want the configured true")
	}
	if got.AuthCookieName != "cookie-under-test" {
		t.Errorf("AuthCookieName = %q, want the configured name", got.AuthCookieName)
	}
	if got.PresetLibraryURL != "https://presets.example/index.json" {
		t.Errorf("PresetLibraryURL = %q, want the configured URL", got.PresetLibraryURL)
	}
	if got.EnforceOpenJDLimits {
		t.Error("EnforceOpenJDLimits = true, want the configured false")
	}
	if got.Scheduler.FarmID != "farm-42" {
		t.Errorf("Scheduler.FarmID = %q, want the caller's scheduler config", got.Scheduler.FarmID)
	}
	if got.WSMaxSubscriptions != 5 {
		t.Errorf("WSMaxSubscriptions = %d, want the configured 5", got.WSMaxSubscriptions)
	}
	if !got.SeedDefaults {
		t.Error("SeedDefaults = false; this binary always seeds")
	}
}

// TestServerConfig_CarriesTheBrokerAuthSettings covers the first of the three
// hops (config.Config -> server.Config -> api.Deps -> a mounted route) that
// carry the nats.auth.* settings to the REST worker-enrollment surface. The
// other two hops are pinned in internal/server (natsAuthDeps and the
// router-mount tests); this one guards the CLI's own mapping, the same shape
// as TestServerConfig_CarriesTheExprCostBounds above.
//
// Nothing else fails when this hop breaks: config validation still runs,
// "config print" still echoes the operator's values, and the server still
// boots, with POST /api/v1/workers/enroll never mounted and, if it were, join
// tokens minted with a zero TTL (born expired).
func TestServerConfig_CarriesTheBrokerAuthSettings(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.NATS.Auth.Enabled = true
	cfg.NATS.Auth.EnrollmentEndpointEnabled = true
	cfg.NATS.Auth.JoinTokenTTL = 42 * time.Minute
	cfg.NATS.Auth.JoinTokenSingleUse = false

	got := serverConfig(cfg, scheduler.Config{})

	if !got.NATS.Auth.Enabled {
		t.Error("NATSAuthEnabled = false, want the configured true")
	}
	if !got.NATS.Auth.EnrollmentEndpointEnabled {
		t.Error("NATSAuthEnrollmentEndpointEnabled = false, want the configured true")
	}
	if want := 42 * time.Minute; got.NATS.Auth.JoinTokenTTL != want {
		t.Errorf("NATSAuthJoinTokenTTL = %s, want %s", got.NATS.Auth.JoinTokenTTL, want)
	}
	if got.NATS.Auth.JoinTokenSingleUse {
		t.Error("NATSAuthJoinTokenSingleUse = true, want the configured false")
	}
}

// TestServerConfig_BrokerAuthDefaultsAreTheConfigDefaults mirrors
// TestServerConfig_DefaultsAreTheConfigDefaults: a server started with no
// configuration at all must run with internal/config's own defaults (broker
// auth off, but the join-token TTL and single-use settings still sane if it
// is ever turned on), not a zero value that would mean "born expired".
func TestServerConfig_BrokerAuthDefaultsAreTheConfigDefaults(t *testing.T) {
	def := config.DefaultConfig()
	got := serverConfig(def, scheduler.Config{})

	if got.NATS.Auth.Enabled {
		t.Error("at defaults NATSAuthEnabled = true, want false")
	}
	if got.NATS.Auth.EnrollmentEndpointEnabled != def.NATS.Auth.EnrollmentEndpointEnabled {
		t.Errorf("at defaults NATSAuthEnrollmentEndpointEnabled = %v, want %v",
			got.NATS.Auth.EnrollmentEndpointEnabled, def.NATS.Auth.EnrollmentEndpointEnabled)
	}
	if got.NATS.Auth.JoinTokenTTL != def.NATS.Auth.JoinTokenTTL {
		t.Errorf("at defaults NATSAuthJoinTokenTTL = %s, want %s", got.NATS.Auth.JoinTokenTTL, def.NATS.Auth.JoinTokenTTL)
	}
	if got.NATS.Auth.JoinTokenSingleUse != def.NATS.Auth.JoinTokenSingleUse {
		t.Errorf("at defaults NATSAuthJoinTokenSingleUse = %v, want %v",
			got.NATS.Auth.JoinTokenSingleUse, def.NATS.Auth.JoinTokenSingleUse)
	}
}

// TestServe_ConfigErrorReturnedThroughRun pins that config validation runs
// inside winsvc.Run (so a service's early failure reaches the trace) and still
// surfaces to the console caller unchanged.
func TestServe_ConfigErrorReturnedThroughRun(t *testing.T) {
	// An empty explicit config file keeps the test independent of any
	// sqi-server.yaml on the search path; persistentFlags is a package global,
	// so it is restored for the tests that read it directly.
	cfgPath := filepath.Join(t.TempDir(), "sqi-server.yaml")
	if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	orig := persistentFlags.ConfigFile
	persistentFlags.ConfigFile = cfgPath
	t.Cleanup(func() { persistentFlags.ConfigFile = orig })

	t.Setenv("SQI_LOG_FILE", filepath.Join(t.TempDir(), "missing-dir", "s.log"))
	err := serve(context.Background(), config.FlagOverrides{})
	if err == nil || !strings.Contains(err.Error(), "log.file") {
		t.Fatalf("serve = %v, want a configuration error naming log.file", err)
	}
}

// TestIgnoredStoreKeys pins which explicitly set SQLite-only keys are reported
// as ignored. They are reported only on the postgres driver, and only when the
// operator set them: a value that merely equals the default is not a choice
// (config.Sources exists to tell the two apart).
func TestIgnoredStoreKeys(t *testing.T) {
	tests := []struct {
		name   string
		driver string
		src    config.Sources
		want   []string
	}{
		{"sqlite ignores nothing", "sqlite", config.Sources{StoreSQLitePath: true, StoreCheckpointInterval: true}, nil},
		{"empty driver is sqlite", "", config.Sources{StoreSQLitePath: true}, nil},
		{"postgres, nothing set", "postgres", config.Sources{}, nil},
		{"postgres, sqlite_path set", "postgres", config.Sources{StoreSQLitePath: true}, []string{"store.sqlite_path"}},
		{
			"postgres, checkpoint_interval set", "postgres",
			config.Sources{StoreCheckpointInterval: true},
			[]string{"store.checkpoint_interval"},
		},
		{
			"postgres, both set", "postgres",
			config.Sources{StoreSQLitePath: true, StoreCheckpointInterval: true},
			[]string{"store.sqlite_path", "store.checkpoint_interval"},
		},
		{
			"postgres, wal_size_limit set", "postgres",
			config.Sources{StoreWALSizeLimit: true},
			[]string{"store.wal_size_limit"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Store.Driver = tc.driver
			got := ignoredStoreKeys(cfg, tc.src)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("ignoredStoreKeys = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWarnIgnoredStoreKeys drives the logging half: each ignored key is a
// warning that names the key and the driver, and a clean configuration logs
// nothing.
func TestWarnIgnoredStoreKeys(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg := config.DefaultConfig()
	cfg.Store.Driver = config.StoreDriverPostgres
	warnIgnoredStoreKeys(context.Background(), logger, cfg, config.Sources{})
	if buf.Len() != 0 {
		t.Fatalf("a configuration that sets no SQLite key logged: %s", buf.String())
	}

	warnIgnoredStoreKeys(context.Background(), logger, cfg,
		config.Sources{StoreSQLitePath: true, StoreCheckpointInterval: true})
	out := buf.String()
	for _, want := range []string{
		"level=WARN",
		"store.sqlite_path is ignored when store.driver is postgres",
		"store.checkpoint_interval is ignored when store.driver is postgres",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log output lacks %q:\n%s", want, out)
		}
	}
}

// TestServerConfig_RateLimit pins the mapping between http.rate_limit.enabled
// and the server's inverted DisableRateLimit: a flipped sense would leave every
// default server unthrottled.
func TestServerConfig_RateLimit(t *testing.T) {
	tests := []struct {
		name        string
		enabled     bool
		wantDisable bool
	}{
		{name: "enabled keeps the limiter", enabled: true, wantDisable: false},
		{name: "disabled turns the limiter off", enabled: false, wantDisable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.HTTP.RateLimit.Enabled = tt.enabled
			if got := serverConfig(cfg, scheduler.Config{}).DisableRateLimit; got != tt.wantDisable {
				t.Errorf("DisableRateLimit = %v, want %v", got, tt.wantDisable)
			}
		})
	}
}

func TestServerConfig_DefaultsKeepTheRateLimit(t *testing.T) {
	if serverConfig(config.DefaultConfig(), scheduler.Config{}).DisableRateLimit {
		t.Error("DisableRateLimit = true at defaults, want the limiter on")
	}
}

// TestWarnRateLimitOff pins that turning the limiter off is warned about only
// when auth is on, where it guards the login and enrollment routes.
func TestWarnRateLimitOff(t *testing.T) {
	tests := []struct {
		name            string
		auth, rateLimit bool
		wantWarn        bool
	}{
		{"auth on, limiter off", true, false, true},
		{"auth on, limiter on", true, true, false},
		{"auth off, limiter off", false, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			cfg := config.DefaultConfig()
			cfg.Auth.Enabled = tt.auth
			cfg.HTTP.RateLimit.Enabled = tt.rateLimit
			warnRateLimitOff(context.Background(), logger, cfg)
			if got := strings.Contains(buf.String(), "level=WARN"); got != tt.wantWarn {
				t.Errorf("warned = %v, want %v: %q", got, tt.wantWarn, buf.String())
			}
		})
	}
}
