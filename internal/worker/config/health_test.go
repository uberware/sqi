// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDefault_Health(t *testing.T) {
	want := HealthConfig{
		CheckInterval: 30 * time.Second,
		CheckTimeout:  5 * time.Second,
		FaultLimit:    3,
		FaultCooldown: 10 * time.Minute,
	}
	got := Default().Health
	if len(got.RequiredPaths) != 0 {
		t.Errorf("default required_paths = %v, want none (off)", got.RequiredPaths)
	}
	got.RequiredPaths = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("default health = %+v, want %+v", got, want)
	}
}

func TestLoad_HealthFromFile(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
	path := writeTempYAML(t, "health:\n"+
		"  required_paths: [/mnt/projects, /mnt/assets]\n"+
		"  check_interval: 1m\n"+
		"  check_timeout: 10s\n"+
		"  fault_limit: 5\n"+
		"  fault_cooldown: 1h\n")
	cfg, err := Load(path, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	h := cfg.Health
	if !slices.Equal(h.RequiredPaths, []string{"/mnt/projects", "/mnt/assets"}) ||
		h.CheckInterval != time.Minute || h.CheckTimeout != 10*time.Second ||
		h.FaultLimit != 5 || h.FaultCooldown != time.Hour {
		t.Fatalf("health from file = %+v", h)
	}
}

func TestLoad_HealthRejectsUnknownKey(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
	path := writeTempYAML(t, "health:\n  requird_paths: [/mnt/projects]\n")
	_, err := Load(path, FlagOverrides{})
	if err == nil || !strings.Contains(err.Error(), "unknown key health.requird_paths") {
		t.Fatalf("Load error = %v, want the misspelled key named", err)
	}
}

func TestLoad_HealthFromEnv(t *testing.T) {
	t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
	path := writeTempYAML(t, "health:\n  required_paths: [/from/file]\n  fault_limit: 7\n")
	t.Setenv("SQI_WORKER_HEALTH_REQUIRED_PATHS", "/mnt/a, /mnt/b")
	t.Setenv("SQI_WORKER_HEALTH_CHECK_INTERVAL", "2m")
	t.Setenv("SQI_WORKER_HEALTH_CHECK_TIMEOUT", "3s")
	t.Setenv("SQI_WORKER_HEALTH_FAULT_LIMIT", "0")
	t.Setenv("SQI_WORKER_HEALTH_FAULT_COOLDOWN", "20m")
	cfg, err := Load(path, FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	h := cfg.Health
	if !slices.Equal(h.RequiredPaths, []string{"/mnt/a", "/mnt/b"}) {
		t.Errorf("required_paths = %v, want the environment's list", h.RequiredPaths)
	}
	if h.CheckInterval != 2*time.Minute || h.CheckTimeout != 3*time.Second ||
		h.FaultLimit != 0 || h.FaultCooldown != 20*time.Minute {
		t.Errorf("health from env = %+v", h)
	}
}

// TestLoad_HealthRelativePathRejected pins that a relative required path,
// which would be checked against the worker's working directory, fails
// validation naming the key, from the file and from the environment alike.
func TestLoad_HealthRelativePathRejected(t *testing.T) {
	check := func(t *testing.T, path, field string) {
		t.Helper()
		cfg, err := Load(path, FlagOverrides{})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		errs := Validate(cfg)
		if len(errs) != 1 || errs[0].Field != field || !strings.Contains(errs[0].Error(), field) {
			t.Fatalf("Validate = %v, want one error naming %s", errs, field)
		}
	}
	t.Run("file", func(t *testing.T) {
		t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
		check(t, writeTempYAML(t, "health:\n  required_paths: [/mnt/a, projects]\n"), "health.required_paths[1]")
	})
	t.Run("environment", func(t *testing.T) {
		t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
		t.Setenv("SQI_WORKER_HEALTH_REQUIRED_PATHS", "projects")
		check(t, "", "health.required_paths[0]")
	})
}

func TestLoad_HealthEnvMalformed(t *testing.T) {
	for _, key := range []string{
		"SQI_WORKER_HEALTH_CHECK_INTERVAL",
		"SQI_WORKER_HEALTH_CHECK_TIMEOUT",
		"SQI_WORKER_HEALTH_FAULT_LIMIT",
		"SQI_WORKER_HEALTH_FAULT_COOLDOWN",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
			t.Setenv(key, "soon")
			_, err := Load("", FlagOverrides{})
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("Load error = %v, want it to name %s", err, key)
			}
		})
	}
}

func TestValidate_Health(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*HealthConfig)
		wantField string // empty: valid
	}{
		{name: "defaults"},
		{name: "interval at the floor", mutate: func(h *HealthConfig) { h.CheckInterval = 5 * time.Second; h.CheckTimeout = 5 * time.Second }},
		{name: "interval at the ceiling", mutate: func(h *HealthConfig) { h.CheckInterval = 10 * time.Minute }},
		{name: "interval below the floor", mutate: func(h *HealthConfig) { h.CheckInterval = 4 * time.Second; h.CheckTimeout = time.Second }, wantField: "health.check_interval"},
		{name: "interval above the ceiling", mutate: func(h *HealthConfig) { h.CheckInterval = 11 * time.Minute }, wantField: "health.check_interval"},
		{name: "timeout at the floor", mutate: func(h *HealthConfig) { h.CheckTimeout = time.Second }},
		{name: "timeout equal to the interval", mutate: func(h *HealthConfig) { h.CheckTimeout = h.CheckInterval }},
		{name: "timeout below the floor", mutate: func(h *HealthConfig) { h.CheckTimeout = 500 * time.Millisecond }, wantField: "health.check_timeout"},
		{name: "timeout above the interval", mutate: func(h *HealthConfig) { h.CheckTimeout = 31 * time.Second }, wantField: "health.check_timeout"},
		{name: "fault limit off", mutate: func(h *HealthConfig) { h.FaultLimit = 0 }},
		{name: "fault limit negative", mutate: func(h *HealthConfig) { h.FaultLimit = -1 }, wantField: "health.fault_limit"},
		{name: "cooldown at the floor", mutate: func(h *HealthConfig) { h.FaultCooldown = time.Minute }},
		{name: "cooldown at the ceiling", mutate: func(h *HealthConfig) { h.FaultCooldown = 24 * time.Hour }},
		{name: "cooldown below the floor", mutate: func(h *HealthConfig) { h.FaultCooldown = 59 * time.Second }, wantField: "health.fault_cooldown"},
		{name: "cooldown above the ceiling", mutate: func(h *HealthConfig) { h.FaultCooldown = 25 * time.Hour }, wantField: "health.fault_cooldown"},
		{name: "paths", mutate: func(h *HealthConfig) { h.RequiredPaths = []string{"/mnt/a", "/mnt/b"} }},
		{name: "blank path", mutate: func(h *HealthConfig) { h.RequiredPaths = []string{"/mnt/a", " "} }, wantField: "health.required_paths[1]"},
		{name: "relative path", mutate: func(h *HealthConfig) { h.RequiredPaths = []string{"/mnt/a", "mnt/b"} }, wantField: "health.required_paths[1]"},
		{name: "dot-relative path", mutate: func(h *HealthConfig) { h.RequiredPaths = []string{"./projects"} }, wantField: "health.required_paths[0]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.NATS.URL = "nats://localhost:4222"
			if tt.mutate != nil {
				tt.mutate(&cfg.Health)
			}
			errs := Validate(cfg)
			if tt.wantField == "" {
				if len(errs) != 0 {
					t.Fatalf("Validate = %v, want none", errs)
				}
				return
			}
			if len(errs) != 1 || errs[0].Field != tt.wantField {
				t.Fatalf("Validate = %v, want exactly one error naming %s", errs, tt.wantField)
			}
		})
	}
}

// TestExampleConfig_HealthBlockMatchesDefaults keeps the commented health
// block in config/sqi-worker.example.yaml decodable and in step with the
// defaults: uncommented, it must load and differ from Default only in the
// example paths it lists.
func TestExampleConfig_HealthBlockMatchesDefaults(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "sqi-worker.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var block []string
	in := false
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "# health:" {
			in = true
		} else if in && !strings.HasPrefix(line, "#") {
			break
		}
		if in {
			block = append(block, strings.TrimPrefix(strings.TrimPrefix(line, "#"), " "))
		}
	}
	if len(block) == 0 {
		t.Fatal("config/sqi-worker.example.yaml has no commented \"# health:\" block")
	}
	t.Setenv("SQI_WORKER_NATS_URL", "nats://localhost:4222")
	cfg, err := Load(writeTempYAML(t, strings.Join(block, "\n")+"\n"), FlagOverrides{})
	if err != nil {
		t.Fatalf("the example's health block, uncommented, must load: %v", err)
	}
	if errs := validateHealth(cfg.Health); len(errs) != 0 {
		t.Fatalf("the example's health block must validate: %v", errs)
	}
	if len(cfg.Health.RequiredPaths) == 0 {
		t.Error("the example's health block should show required_paths")
	}
	got, want := cfg.Health, Default().Health
	got.RequiredPaths, want.RequiredPaths = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the example's health block = %+v, want the shipped defaults %+v", got, want)
	}
}
