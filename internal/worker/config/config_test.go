// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/capabilities"
)

// ── Default() ────────────────────────────────────────────────────────────────

func TestDefault_SanityValues(t *testing.T) {
	cfg := Default()

	if cfg.Worker.HeartbeatInterval <= 0 {
		t.Errorf("heartbeat_interval default %v is not positive", cfg.Worker.HeartbeatInterval)
	}
	if cfg.Worker.ShutdownGracePeriod <= 0 {
		t.Errorf("shutdown_grace_period default %v is not positive", cfg.Worker.ShutdownGracePeriod)
	}
	if cfg.Log.Level == "" {
		t.Error("log.level default is empty")
	}
	if cfg.Log.Format == "" {
		t.Error("log.format default is empty")
	}
	if cfg.Metrics.Addr == "" {
		t.Error("metrics.addr default is empty")
	}
	if cfg.Discovery.MDNSTimeout <= 0 {
		t.Errorf("discovery.mdns_timeout default %v is not positive", cfg.Discovery.MDNSTimeout)
	}
	// nats.url should be empty by default — server address must be supplied.
	if cfg.NATS.URL != "" {
		t.Errorf("nats.url default should be empty, got %q", cfg.NATS.URL)
	}
	// worker.session_dir must default to empty: the effective session root is
	// resolved at worker startup (cmd/sqi-worker's effectiveSessionRoot), not
	// baked into this package's Default(), so that resolution depends on the
	// final data_dir and root-ness once every config layer (file, env, flags)
	// has been applied.
	if cfg.Worker.SessionDir != "" {
		t.Errorf("worker.session_dir default should be empty, got %q", cfg.Worker.SessionDir)
	}
}

// ── Load — file layer ─────────────────────────────────────────────────────────

func TestLoad_FileOverridesDefaults(t *testing.T) {
	yaml := `
nats:
  url: "nats://file-host:4222"
  reconnect_wait: "10s"
worker:
  name: "from-file"
log:
  level: "debug"
  format: "text"
`
	f := writeTempYAML(t, yaml)

	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	assertStr(t, "nats.url", cfg.NATS.URL, "nats://file-host:4222")
	assertDuration(t, "nats.reconnect_wait", cfg.NATS.ReconnectWait, 10*time.Second)
	assertStr(t, "worker.name", cfg.Worker.Name, "from-file")
	assertStr(t, "log.level", cfg.Log.Level, "debug")
	assertStr(t, "log.format", cfg.Log.Format, "text")
}

func TestLoad_ExplicitFileNotFound(t *testing.T) {
	_, err := Load("/nonexistent/path/sqi-worker.yaml", FlagOverrides{})
	if err == nil {
		t.Error("expected error for missing explicit config file, got nil")
	}
}

func TestLoad_InvalidYAML(t *testing.T) {
	f := writeTempFile(t, "sqi-worker.yaml", []byte("nats: [invalid yaml}}"))
	_, err := Load(f, FlagOverrides{})
	if err == nil {
		t.Error("expected error for invalid YAML, got nil")
	}
}

// ── Load — env layer ──────────────────────────────────────────────────────────

func TestLoad_EnvOverridesFile(t *testing.T) {
	yaml := `
nats:
  url: "nats://file-host:4222"
worker:
  name: "from-file"
`
	f := writeTempYAML(t, yaml)

	t.Setenv("SQI_WORKER_NATS_URL", "nats://env-host:4222")
	t.Setenv("SQI_WORKER_NAME", "from-env")

	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	assertStr(t, "nats.url", cfg.NATS.URL, "nats://env-host:4222")
	assertStr(t, "worker.name", cfg.Worker.Name, "from-env")
}

func TestLoad_EnvOverridesDefaults(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://env-only:4222")
	t.Setenv("SQI_WORKER_LOG_LEVEL", "warn")
	t.Setenv("SQI_WORKER_LOG_FORMAT", "text")
	t.Setenv("SQI_WORKER_HEARTBEAT_INTERVAL", "5s")
	t.Setenv("SQI_WORKER_SHUTDOWN_GRACE_PERIOD", "60s")
	t.Setenv("SQI_WORKER_METRICS_ADDR", "127.0.0.1:9999")
	t.Setenv("SQI_WORKER_METRICS_ENABLE_PPROF", "true")
	t.Setenv("SQI_WORKER_DISCOVERY_ENABLE_MDNS", "false")
	t.Setenv("SQI_WORKER_DISCOVERY_MDNS_TIMEOUT", "10s")
	t.Setenv("SQI_WORKER_ALLOW_ROOT", "true")
	t.Setenv("SQI_WORKER_SESSION_DIR", "/custom/sessions")

	cfg, err := Load("", FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	assertStr(t, "worker.session_dir", cfg.Worker.SessionDir, "/custom/sessions")
	assertStr(t, "nats.url", cfg.NATS.URL, "nats://env-only:4222")
	assertStr(t, "log.level", cfg.Log.Level, "warn")
	assertStr(t, "log.format", cfg.Log.Format, "text")
	assertDuration(t, "heartbeat_interval", cfg.Worker.HeartbeatInterval, 5*time.Second)
	assertDuration(t, "shutdown_grace_period", cfg.Worker.ShutdownGracePeriod, 60*time.Second)
	assertStr(t, "metrics.addr", cfg.Metrics.Addr, "127.0.0.1:9999")
	if !cfg.Metrics.EnablePprof {
		t.Error("metrics.enable_pprof: expected true from env")
	}
	if cfg.Discovery.EnableMDNS {
		t.Error("discovery.enable_mdns: expected false from env")
	}
	assertDuration(t, "mdns_timeout", cfg.Discovery.MDNSTimeout, 10*time.Second)
	if !cfg.Worker.AllowRoot {
		t.Error("worker.allow_root: expected true from env")
	}
}

func TestLoad_CapabilityTagsEnv(t *testing.T) {
	t.Setenv("SQI_WORKER_CAPABILITY_TAGS", "maya-2025, arnold-7, gpu")
	t.Setenv("SQI_WORKER_NATS_URL", "nats://x:4222") // satisfy validation

	cfg, err := Load("", FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	want := []string{"maya-2025", "arnold-7", "gpu"}
	if len(cfg.Worker.CapabilityTags) != len(want) {
		t.Fatalf("capability_tags: got %v, want %v", cfg.Worker.CapabilityTags, want)
	}
	for i, v := range want {
		if cfg.Worker.CapabilityTags[i] != v {
			t.Errorf("capability_tags[%d]: got %q, want %q", i, cfg.Worker.CapabilityTags[i], v)
		}
	}
}

// ── Load — flag layer ─────────────────────────────────────────────────────────

func TestLoad_FlagOverridesEnvAndFile(t *testing.T) {
	yaml := `
log:
  level: "debug"
  format: "text"
`
	f := writeTempYAML(t, yaml)

	t.Setenv("SQI_WORKER_LOG_LEVEL", "warn")
	t.Setenv("SQI_WORKER_LOG_FORMAT", "text")

	flags := FlagOverrides{
		LogLevel:  "error",
		LogFormat: "json",
	}

	cfg, err := Load(f, flags)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	assertStr(t, "log.level", cfg.Log.Level, "error")
	assertStr(t, "log.format", cfg.Log.Format, "json")
}

func TestLoad_EmptyFlagsDoNotOverride(t *testing.T) {
	yaml := `
log:
  level: "debug"
  format: "text"
`
	f := writeTempYAML(t, yaml)

	cfg, err := Load(f, FlagOverrides{}) // empty flags — file values win
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	assertStr(t, "log.level", cfg.Log.Level, "debug")
	assertStr(t, "log.format", cfg.Log.Format, "text")
}

// ── Load — precedence summary ─────────────────────────────────────────────────
//
// flag > env > file > default
// Verified field: log.level

func TestLoad_Precedence_FlagWinsOverAll(t *testing.T) {
	// default: "info"
	// file:    "debug"
	// env:     "warn"
	// flag:    "error"  ← must win
	f := writeTempYAML(t, "log:\n  level: debug\n")
	t.Setenv("SQI_WORKER_LOG_LEVEL", "warn")

	cfg, err := Load(f, FlagOverrides{LogLevel: "error"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	assertStr(t, "log.level", cfg.Log.Level, "error")
}

func TestLoad_Precedence_EnvWinsOverFileAndDefault(t *testing.T) {
	// file: "debug", env: "warn", no flag → env wins
	f := writeTempYAML(t, "log:\n  level: debug\n")
	t.Setenv("SQI_WORKER_LOG_LEVEL", "warn")

	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	assertStr(t, "log.level", cfg.Log.Level, "warn")
}

func TestLoad_Precedence_FileWinsOverDefault(t *testing.T) {
	// default: "info", file: "debug", no env, no flag → file wins
	f := writeTempYAML(t, "log:\n  level: debug\n")

	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	assertStr(t, "log.level", cfg.Log.Level, "debug")
}

// ── Validate — error paths ────────────────────────────────────────────────────

func TestValidate_ValidConfigNoErrors(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	errs := Validate(cfg)
	if len(errs) != 0 {
		t.Errorf("expected no errors, got %v", errs)
	}
}

func TestValidate_ValidConfigMDNS(t *testing.T) {
	cfg := Default()
	// nats.url empty is OK when mDNS is enabled
	cfg.NATS.URL = ""
	cfg.Discovery.EnableMDNS = true
	errs := Validate(cfg)
	if len(errs) != 0 {
		t.Errorf("expected no errors with mdns enabled, got %v", errs)
	}
}

func TestValidate_MissingNATSURLWhenMDNSDisabled(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = ""
	cfg.Discovery.EnableMDNS = false

	errs := Validate(cfg)
	if !containsField(errs, "nats.url") {
		t.Errorf("expected nats.url error, got %v", errs)
	}
}

func TestValidate_EmptyDataDir(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Worker.DataDir = ""

	errs := Validate(cfg)
	if !containsField(errs, "worker.data_dir") {
		t.Errorf("expected data_dir error, got %v", errs)
	}
}

func TestValidate_ZeroHeartbeatInterval(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Worker.HeartbeatInterval = 0

	errs := Validate(cfg)
	if !containsField(errs, "worker.heartbeat_interval") {
		t.Errorf("expected heartbeat_interval error, got %v", errs)
	}
}

func TestValidate_NegativeShutdownGracePeriod(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Worker.ShutdownGracePeriod = -1

	errs := Validate(cfg)
	if !containsField(errs, "worker.shutdown_grace_period") {
		t.Errorf("expected shutdown_grace_period error, got %v", errs)
	}
}

// TestEnvironmentExitWait pins worker.environment_exit_wait: 10m by default,
// set from SQI_WORKER_ENVIRONMENT_EXIT_WAIT, 0 accepted (no limit) and a
// negative value refused.
func TestEnvironmentExitWait(t *testing.T) {
	if got := Default().Worker.EnvironmentExitWait; got != 10*time.Minute {
		t.Errorf("default = %v; want 10m", got)
	}

	t.Setenv("SQI_WORKER_ENVIRONMENT_EXIT_WAIT", "90s")
	cfg, err := Load("", FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	assertDuration(t, "environment_exit_wait", cfg.Worker.EnvironmentExitWait, 90*time.Second)

	for _, tt := range []struct {
		wait    time.Duration
		wantErr bool
	}{{0, false}, {time.Second, false}, {-time.Second, true}} {
		cfg := Default()
		cfg.NATS.URL = "nats://localhost:4222"
		cfg.Worker.EnvironmentExitWait = tt.wait
		if got := containsField(Validate(cfg), "worker.environment_exit_wait"); got != tt.wantErr {
			t.Errorf("Validate with %v: error = %v; want %v", tt.wait, got, tt.wantErr)
		}
	}
}

func TestValidate_UnrecognizedLogLevel(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Log.Level = "verbose"

	errs := Validate(cfg)
	if !containsField(errs, "log.level") {
		t.Errorf("expected log.level error, got %v", errs)
	}
}

func TestValidate_UnrecognizedLogFormat(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Log.Format = "csv"

	errs := Validate(cfg)
	if !containsField(errs, "log.format") {
		t.Errorf("expected log.format error, got %v", errs)
	}
}

func TestValidate_MultipleErrors(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = ""
	cfg.Discovery.EnableMDNS = false
	cfg.Worker.DataDir = ""
	cfg.Log.Level = "bad"
	cfg.Log.Format = "bad"

	errs := Validate(cfg)
	if len(errs) < 3 {
		t.Errorf("expected at least 3 errors for broken config, got %d: %v", len(errs), errs)
	}
}

// ── Validate — isolation.required / worker.allow_root contradiction ──────────

// TestValidate_IsolationRequiredWithoutAllowRootIsRejected: isolation.required
// demands the worker be able to assume another OS identity, but on POSIX the
// only mechanism (setuid/setgid) requires the worker itself to run as root,
// and worker.allow_root=false makes the worker refuse to start as root.
// Configuring both is a contradiction that would otherwise surface only as a
// root-user refusal that never mentions isolation.
func TestValidate_IsolationRequiredWithoutAllowRootIsRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the contradiction is POSIX-specific: Windows isolation does not require the worker itself to run privileged")
	}
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Isolation.Required = true
	cfg.Worker.AllowRoot = false

	errs := Validate(cfg)
	if !containsField(errs, "isolation.required") {
		t.Errorf("expected isolation.required error for the required+!allow_root contradiction, got %v", errs)
	}
}

func TestValidate_IsolationRequiredWithAllowRootIsFine(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Isolation.Required = true
	cfg.Worker.AllowRoot = true

	errs := Validate(cfg)
	if containsField(errs, "isolation.required") {
		t.Errorf("expected no isolation.required error when allow_root is true, got %v", errs)
	}
}

func TestValidate_IsolationNotRequiredWithoutAllowRootIsFine(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Isolation.Required = false
	cfg.Worker.AllowRoot = false

	errs := Validate(cfg)
	if containsField(errs, "isolation.required") {
		t.Errorf("expected no isolation.required error when isolation is not required, got %v", errs)
	}
}

// ── Validate — env_passthrough glob syntax ────────────────────────────────────

// TestValidate_MalformedEnvPassthroughGlobIsRejected: envutil.allowedName's
// `filepath.Match(...); err == nil && ok` treats a malformed glob (e.g. an
// unterminated character class) as "does not match", without reporting the
// operator's typo. That happens in the hot path (every inherited env var,
// every isolated task), so the config-load-time check is the only place an
// operator sees the mistake.
func TestValidate_MalformedEnvPassthroughGlobIsRejected(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Isolation.EnvPassthrough = []string{"FLEXLM_*", "["}

	errs := Validate(cfg)
	if !containsField(errs, "isolation.env_passthrough[1]") {
		t.Errorf("expected isolation.env_passthrough[1] error for the malformed glob, got %v", errs)
	}
}

func TestValidate_ValidEnvPassthroughGlobsAreFine(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Isolation.EnvPassthrough = []string{"FLEXLM_*", "ADSKFLEX_*", "?_LICENSE"}

	errs := Validate(cfg)
	for _, e := range errs {
		if e.Field == "isolation.env_passthrough[0]" || e.Field == "isolation.env_passthrough[1]" || e.Field == "isolation.env_passthrough[2]" {
			t.Errorf("expected no env_passthrough error for valid globs, got %v", errs)
		}
	}
}

// ── worker.queue_ids validation ──────────────────────────────────────────────

func TestValidate_QueueIDRejectsEachInvalidShape(t *testing.T) {
	tests := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"dot", "queue.one"},
		{"star", "queue*"},
		{"gt", "queue>"},
		{"whitespace", "queue one"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.NATS.URL = "nats://localhost:4222"
			cfg.Worker.QueueIDs = []string{tt.id}

			errs := Validate(cfg)
			if !containsField(errs, "worker.queue_ids[0]") {
				t.Fatalf("expected worker.queue_ids[0] error for %q, got %v", tt.id, errs)
			}
			for _, e := range errs {
				if e.Field != "worker.queue_ids[0]" {
					continue
				}
				if tt.id == "" {
					// tt.id is "" here, so strings.Contains(e.Message, tt.id)
					// would hold against any message and verify nothing; the
					// message must instead say the entry is empty.
					if !strings.Contains(e.Message, "non-empty") {
						t.Errorf("error message %q does not say the entry must be non-empty", e.Message)
					}
					continue
				}
				if !strings.Contains(e.Message, tt.id) {
					t.Errorf("error message %q does not name the offending value %q", e.Message, tt.id)
				}
			}
		})
	}
}

// TestValidate_QueueIDsDuplicate pins that a queue listed twice is reported
// once, at the later index, naming the earlier one.
func TestValidate_QueueIDsDuplicate(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Worker.QueueIDs = []string{"q1", "q2", "q1"}

	var dup []ValidationError
	for _, e := range Validate(cfg) {
		if strings.HasPrefix(e.Field, "worker.queue_ids") {
			dup = append(dup, e)
		}
	}
	if len(dup) != 1 {
		t.Fatalf("queue_ids errors = %v, want exactly one", dup)
	}
	if dup[0].Field != "worker.queue_ids[2]" {
		t.Errorf("Field = %q, want worker.queue_ids[2]", dup[0].Field)
	}
	if !strings.Contains(dup[0].Message, "duplicate of worker.queue_ids[0]") {
		t.Errorf("Message = %q, want it to say duplicate of worker.queue_ids[0]", dup[0].Message)
	}
}

func TestValidate_QueueIDAcceptsUUID(t *testing.T) {
	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.Worker.QueueIDs = []string{"3f2a9c9e-6b1a-4e2f-9c3d-8f1a2b3c4d5e"}

	errs := Validate(cfg)
	if containsField(errs, "worker.queue_ids[0]") {
		t.Errorf("expected no queue_ids error for a valid UUID, got %v", errs)
	}
}

func TestLoad_QueueIDsYAMLAndEnvAgreeOnEmptyEntries(t *testing.T) {
	// A blank entry from a YAML list and a blank entry from a comma-separated
	// env var must produce the same shape: preserved (not silently dropped)
	// so Validate rejects it, naming its position, on both paths.
	t.Run("yaml", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "sqi-worker.yaml")
		yamlContent := "worker:\n  queue_ids: [\"\", \"q1\"]\n"
		if err := os.WriteFile(path, []byte(yamlContent), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		t.Setenv("SQI_WORKER_NATS_URL", "nats://x:4222")

		cfg, err := Load(path, FlagOverrides{})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(cfg.Worker.QueueIDs) != 2 || cfg.Worker.QueueIDs[0] != "" || cfg.Worker.QueueIDs[1] != "q1" {
			t.Fatalf("queue_ids = %v, want [\"\", \"q1\"] (unfiltered, so Validate can reject the empty entry)", cfg.Worker.QueueIDs)
		}
		if !containsField(Validate(cfg), "worker.queue_ids[0]") {
			t.Errorf("expected worker.queue_ids[0] validation error for the blank YAML entry")
		}
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("SQI_WORKER_NATS_URL", "nats://x:4222")
		t.Setenv("SQI_WORKER_QUEUE_IDS", ",q1")

		cfg, err := Load("", FlagOverrides{})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(cfg.Worker.QueueIDs) != 2 || cfg.Worker.QueueIDs[0] != "" || cfg.Worker.QueueIDs[1] != "q1" {
			t.Fatalf("queue_ids = %v, want [\"\", \"q1\"] (unfiltered, so Validate can reject the empty entry)", cfg.Worker.QueueIDs)
		}
		if !containsField(Validate(cfg), "worker.queue_ids[0]") {
			t.Errorf("expected worker.queue_ids[0] validation error for the blank env entry")
		}
	})
}

// ── Diagnostics: defaults and env overrides ──────────────────────────────────

func TestDefault_DiagnosticsEnabledByDefault(t *testing.T) {
	cfg := Default()
	if !cfg.Diagnostics.Enabled {
		t.Error("diagnostics.enabled default should be true")
	}
}

func TestLoad_DiagnosticsEnvOverridesToFalse(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://x:4222") // satisfy validation
	t.Setenv("SQI_DIAGNOSTICS_ENABLED", "false")

	cfg, err := Load("", FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Diagnostics.Enabled {
		t.Error("diagnostics.enabled: expected false from env")
	}
}

// ── Staging: defaults and YAML loading ───────────────────────────────────────

func TestDefault_StagingEmpty(t *testing.T) {
	cfg := Default()
	if cfg.Staging.SyncCommand != "" || cfg.Staging.ScratchDir != "" {
		t.Errorf("Staging defaults non-empty: %+v", cfg.Staging)
	}
}

func TestLoad_StagingFromYAML(t *testing.T) {
	body := "staging:\n  scratch_dir: /scratch\n  sync_command: rsync -a {src} {dest}\n"
	f := writeTempFile(t, "worker.yaml", []byte(body))
	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Staging.ScratchDir != "/scratch" || cfg.Staging.SyncCommand != "rsync -a {src} {dest}" {
		t.Errorf("Staging = %+v", cfg.Staging)
	}
}

func TestDefault_StagingDefaultsTrueByDefault(t *testing.T) {
	cfg := Default()
	if !cfg.Staging.Defaults {
		t.Error("staging.defaults default should be true")
	}
}

func TestLoad_StagingDefaultsEnvOverridesToFalse(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://x:4222") // satisfy validation
	t.Setenv("SQI_STAGING_DEFAULTS", "false")

	cfg, err := Load("", FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Staging.Defaults {
		t.Error("staging.defaults: expected false from env")
	}
}

func TestLoad_StagingDefaultsFromYAML(t *testing.T) {
	body := "staging:\n  defaults: false\n"
	f := writeTempFile(t, "worker.yaml", []byte(body))
	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Staging.Defaults {
		t.Error("staging.defaults: expected false from yaml")
	}
}

// ── Worker ID persistence ─────────────────────────────────────────────────────
// Core tests live in workerid_test.go. These tests exercise the integration
// between Load and the persistence layer.

func TestLoad_WorkerIDNotAffectedByLoad(t *testing.T) {
	// Load should not create the worker.id file — that happens in start.go.
	dir := t.TempDir()
	yaml := "worker:\n  data_dir: '" + dir + "'\n"
	f := writeTempYAML(t, yaml)

	if _, err := Load(f, FlagOverrides{}); err != nil {
		t.Fatalf("Load: %v", err)
	}

	idFile := filepath.Join(dir, workerIDFilename)
	if _, err := os.Stat(idFile); err == nil {
		t.Error("Load must not create worker.id — that is the start command's responsibility")
	}
}

// TestDataDirSetInFile pins DataDirSetInFile: set by the file (even to the
// default's value, or through a merge key), and unset when absent or null in
// it, whatever SQI_WORKER_DATA_DIR holds: a service never sees the installing
// shell's environment.
func TestDataDirSetInFile(t *testing.T) {
	def := Default().Worker.DataDir
	for _, tc := range []struct {
		name, yaml, env string
		want            bool
	}{
		{"absent", "log:\n  level: info\n", "", false},
		{"empty file", "", "", false},
		{"null", "worker:\n  data_dir: ~\n", "", false},
		{"set", "worker:\n  data_dir: 'C:\\ProgramData\\sqi\\worker'\n", "", true},
		{"set to the default", "worker:\n  data_dir: '" + def + "'\n", "", true},
		{"through a merge key", "worker:\n  <<: {data_dir: /srv/sqi}\n", "", true},
		{"environment only", "log:\n  level: info\n", "/srv/sqi", false},
		{"file and environment", "worker:\n  data_dir: /srv/a\n", "/srv/b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SQI_WORKER_DATA_DIR", tc.env)
			set, err := DataDirSetInFile(writeTempYAML(t, tc.yaml))
			if err != nil {
				t.Fatalf("DataDirSetInFile: %v", err)
			}
			if set != tc.want {
				t.Errorf("DataDirSetInFile = %v, want %v", set, tc.want)
			}
		})
	}
}

// ── helpers ───────────────────────────────────────────────────────────────────

func writeTempYAML(t *testing.T, content string) string {
	t.Helper()
	return writeTempFile(t, "sqi-worker.yaml", []byte(content))
}

func writeTempFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return p
}

func containsField(errs []ValidationError, field string) bool {
	for _, e := range errs {
		if e.Field == field {
			return true
		}
	}
	return false
}

func assertStr(t *testing.T, label, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %q, want %q", label, got, want)
	}
}

func assertDuration(t *testing.T, label string, got, want time.Duration) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", label, got, want)
	}
}

// ── capabilities ─────────────────────────────────────────────────────────────

func TestLoad_CapabilitiesDetectorsAndDisableEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sqi-worker.yaml")
	const y = `
capabilities:
  detect:
    - tag: inhouse
      checks:
        - exe: inhouse-tool
  disable: [blender]
`
	if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQI_WORKER_CAPABILITIES_DISABLE", "nuke")

	cfg, err := Load(path, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Capabilities.Detect) != 1 || cfg.Capabilities.Detect[0].Tag != "inhouse" {
		t.Errorf("detectors not parsed: %+v", cfg.Capabilities.Detect)
	}
	// Env-provided disable appends to file-provided disable.
	if got := strings.Join(cfg.Capabilities.Disable, ","); got != "blender,nuke" {
		t.Errorf("disable merge: got %q, want blender,nuke", got)
	}
}

func TestLoad_CapabilitiesGPU(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sqi-worker.yaml")
	if err := os.WriteFile(path, []byte("capabilities:\n  gpu:\n    count: 2\n    memory_mb: 8192\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	load := func(t *testing.T, path string) capabilities.GPUConfig {
		t.Helper()
		cfg, err := Load(path, FlagOverrides{})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg.Capabilities.GPU
	}
	check := func(t *testing.T, name string, got *int, want int) {
		t.Helper()
		if got == nil || *got != want {
			t.Errorf("%s = %v, want %d", name, got, want)
		}
	}

	t.Run("unset", func(t *testing.T) {
		if got := load(t, ""); got.Count != nil || got.MemoryMb != nil {
			t.Errorf("GPU = %+v, want both unset", got)
		}
	})
	t.Run("file", func(t *testing.T) {
		got := load(t, path)
		check(t, "count", got.Count, 2)
		check(t, "memory_mb", got.MemoryMb, 8192)
	})
	t.Run("environment wins over the file", func(t *testing.T) {
		t.Setenv("SQI_WORKER_CAPABILITIES_GPU_COUNT", "0")
		got := load(t, path)
		check(t, "count", got.Count, 0)
		check(t, "memory_mb", got.MemoryMb, 8192)
	})
	t.Run("environment alone", func(t *testing.T) {
		t.Setenv("SQI_WORKER_CAPABILITIES_GPU_MEMORY_MB", "16384")
		got := load(t, "")
		if got.Count != nil {
			t.Errorf("count = %d, want it unset", *got.Count)
		}
		check(t, "memory_mb", got.MemoryMb, 16384)
	})
	t.Run("malformed environment", func(t *testing.T) {
		t.Setenv("SQI_WORKER_CAPABILITIES_GPU_COUNT", "two")
		if _, err := Load("", FlagOverrides{}); err == nil || !strings.Contains(err.Error(), "SQI_WORKER_CAPABILITIES_GPU_COUNT") {
			t.Errorf("Load error = %v, want one naming the variable", err)
		}
	})
}

func TestValidate_RejectsNegativeGPU(t *testing.T) {
	cfg := Default()
	cfg.Capabilities.GPU = capabilities.GPUConfig{Count: new(-1), MemoryMb: new(-1)}
	var got []string
	for _, e := range Validate(cfg) {
		got = append(got, e.Field)
	}
	if want := []string{"capabilities.gpu.count", "capabilities.gpu.memory_mb"}; !slices.Equal(got, want) {
		t.Errorf("Validate fields = %v, want %v", got, want)
	}
}

func TestValidate_RejectsBadDetector(t *testing.T) {
	cfg := Default()
	cfg.Capabilities.Detect = []capabilities.Detector{{Tag: "x"}} // no checks
	if errs := Validate(cfg); len(errs) == 0 {
		t.Errorf("expected validation error for detector with no checks")
	}
}

func TestDefaultCredentialFile(t *testing.T) {
	got := DefaultCredentialFile("/tmp/sqi-worker-data")
	want := filepath.Join("/tmp/sqi-worker-data", "worker.nk")
	if got != want {
		t.Errorf("DefaultCredentialFile = %q, want %q", got, want)
	}
}

func TestLoad_NATSCredentialFileDefaultsUnderDataDir(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://x:4222") // satisfy validation
	t.Setenv("SQI_WORKER_DATA_DIR", "/tmp/sqi-worker-data")

	cfg, err := Load("", FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := filepath.Join("/tmp/sqi-worker-data", "worker.nk")
	if cfg.NATS.CredentialFile != want {
		t.Errorf("NATS.CredentialFile = %q, want %q", cfg.NATS.CredentialFile, want)
	}
}

func TestLoad_NATSCredentialFileExplicitValuePreserved(t *testing.T) {
	body := "nats:\n  credential_file: /etc/sqi/worker.nk\n"
	f := writeTempFile(t, "worker.yaml", []byte(body))
	cfg, err := Load(f, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.NATS.CredentialFile != "/etc/sqi/worker.nk" {
		t.Errorf("NATS.CredentialFile = %q, want /etc/sqi/worker.nk", cfg.NATS.CredentialFile)
	}
}

func TestNATSConfig_UseTLS(t *testing.T) {
	tests := []struct {
		name          string
		cfg           NATSConfig
		advertisedTLS bool
		want          bool
	}{
		{"zero value behaves as auto", NATSConfig{}, false, false},
		{"auto, nothing set", NATSConfig{TLSEnabled: TLSAuto}, false, false},
		{"auto infers from ca file", NATSConfig{TLSEnabled: TLSAuto, TLSCAFile: "/ca.crt"}, false, true},
		{"auto infers from client cert", NATSConfig{TLSEnabled: TLSAuto, TLSCertFile: "/c.crt"}, false, true},
		{"auto infers from insecure_skip_verify", NATSConfig{TLSEnabled: TLSAuto, InsecureSkipVerify: true}, false, true},

		// The discovery signal is an inference input, and only for auto.
		{"auto infers from a TLS-advertising server", NATSConfig{TLSEnabled: TLSAuto}, true, true},
		{"zero value infers from a TLS-advertising server", NATSConfig{}, true, true},

		{"true forces on with nothing configured", NATSConfig{TLSEnabled: TLSOn}, false, true},
		{"true ignores a non-advertising server", NATSConfig{TLSEnabled: TLSOn}, false, true},

		// The state a force-on-only boolean could not express.
		{"false forces off despite a ca file", NATSConfig{TLSEnabled: TLSOff, TLSCAFile: "/ca.crt"}, false, false},
		{"false forces off despite discovery", NATSConfig{TLSEnabled: TLSOff}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.UseTLS(tt.advertisedTLS); got != tt.want {
				t.Errorf("UseTLS(%v) = %v, want %v", tt.advertisedTLS, got, tt.want)
			}
		})
	}
}

func TestValidate_NATSTLSMode(t *testing.T) {
	for _, mode := range []string{"", TLSAuto, TLSOn, TLSOff, "1", "0", "yes", "off"} {
		cfg := Default()
		cfg.NATS.URL = "nats://localhost:4222"
		cfg.NATS.TLSEnabled = mode
		for _, e := range Validate(cfg) {
			if e.Field == "nats.tls_enabled" {
				t.Errorf("mode %q was rejected: %s", mode, e.Message)
			}
		}
	}

	cfg := Default()
	cfg.NATS.URL = "nats://localhost:4222"
	cfg.NATS.TLSEnabled = "maybe"
	var found bool
	for _, e := range Validate(cfg) {
		if e.Field == "nats.tls_enabled" {
			found = true
			if !strings.Contains(e.Message, "auto") {
				t.Errorf("message does not mention the auto mode: %s", e.Message)
			}
		}
	}
	if !found {
		// An unrecognized value would otherwise fall into the auto default and
		// mean something the operator did not write. ("yes" and "1" are
		// recognized; see TestNormalizeTLSMode_AcceptsBoolSynonyms.)
		t.Error("nats.tls_enabled = \"maybe\" was accepted")
	}
}

func TestNormalizeTLSMode_AcceptsBoolSynonyms(t *testing.T) {
	// This key looks like a bool, and SQI_WORKER_NATS_TLS_ENABLED=1 is how
	// people set boolean-looking env vars. YAML and env must agree.
	for _, v := range []string{"1", "yes", "on", "TRUE", " true "} {
		if mode, ok := normalizeTLSMode(v); !ok || mode != TLSOn {
			t.Errorf("normalizeTLSMode(%q) = (%q, %v), want (%q, true)", v, mode, ok, TLSOn)
		}
	}
	for _, v := range []string{"0", "no", "off", "FALSE"} {
		if mode, ok := normalizeTLSMode(v); !ok || mode != TLSOff {
			t.Errorf("normalizeTLSMode(%q) = (%q, %v), want (%q, true)", v, mode, ok, TLSOff)
		}
	}
	for _, v := range []string{"", "auto", "AUTO"} {
		if mode, ok := normalizeTLSMode(v); !ok || mode != TLSAuto {
			t.Errorf("normalizeTLSMode(%q) = (%q, %v), want (%q, true)", v, mode, ok, TLSAuto)
		}
	}
	if _, ok := normalizeTLSMode("maybe"); ok {
		t.Error("normalizeTLSMode accepted \"maybe\"")
	}
}

func TestLoad_CapabilitiesScratch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.yaml")
	if err := os.WriteFile(path, []byte("capabilities:\n  scratch_gb: 500\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(t *testing.T) int {
		t.Helper()
		cfg, err := Load(path, FlagOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Capabilities.ScratchGB == nil {
			t.Fatal("scratch_gb unset")
		}
		return *cfg.Capabilities.ScratchGB
	}
	if got := load(t); got != 500 {
		t.Errorf("file: scratch_gb = %d, want 500", got)
	}
	t.Setenv("SQI_WORKER_CAPABILITIES_SCRATCH_GB", "0")
	if got := load(t); got != 0 {
		t.Errorf("environment: scratch_gb = %d, want 0", got)
	}
}

func TestValidate_RejectsNegativeScratch(t *testing.T) {
	cfg := Default()
	cfg.Capabilities.ScratchGB = new(-1)
	errs := Validate(cfg)
	if len(errs) != 1 || errs[0].Field != "capabilities.scratch_gb" {
		t.Errorf("Validate = %v, want one error on capabilities.scratch_gb", errs)
	}
}
