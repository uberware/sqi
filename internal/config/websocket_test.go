// SPDX-License-Identifier: AGPL-3.0-or-later

package config_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/config"
)

// webSocketEnv is the variable that overrides http.websocket.max_subscriptions.
const webSocketEnv = "SQI_HTTP_WEBSOCKET_MAX_SUBSCRIPTIONS"

// clearWebSocketEnv empties the override for the test, so a value exported
// in the developer's shell cannot decide it (an empty variable counts as
// unset). A test that sets its own value calls t.Setenv after this.
func clearWebSocketEnv(t *testing.T) {
	t.Helper()
	t.Setenv(webSocketEnv, "")
}

// loadWebSocketFile writes body as a config file in a fresh directory and
// loads it. Tests that want the override set it after clearWebSocketEnv and
// before calling this.
func loadWebSocketFile(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "sqi-server.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(path, config.FlagOverrides{})
}

func TestWebSocketMaxSubscriptions_Default(t *testing.T) {
	if config.DefaultWebSocketMaxSubscriptions != 64 {
		t.Fatalf("DefaultWebSocketMaxSubscriptions = %d, want 64", config.DefaultWebSocketMaxSubscriptions)
	}
	if got := config.DefaultConfig().HTTP.WebSocket.MaxSubscriptions; got != config.DefaultWebSocketMaxSubscriptions {
		t.Fatalf("default http.websocket.max_subscriptions = %d, want %d", got, config.DefaultWebSocketMaxSubscriptions)
	}
}

func TestWebSocketMaxSubscriptions_FromFile(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"a limit", "http:\n  websocket:\n    max_subscriptions: 7\n", 7},
		{"zero is no cap", "http:\n  websocket:\n    max_subscriptions: 0\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearWebSocketEnv(t)
			cfg, err := loadWebSocketFile(t, tt.body)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got := cfg.HTTP.WebSocket.MaxSubscriptions; got != tt.want {
				t.Fatalf("max_subscriptions = %d, want %d", got, tt.want)
			}
			for _, e := range config.Validate(cfg) {
				if e.Field == "http.websocket.max_subscriptions" {
					t.Fatalf("unexpected validation error: %v", e)
				}
			}
		})
	}
}

func TestWebSocketMaxSubscriptions_EnvOverridesFile(t *testing.T) {
	t.Setenv(webSocketEnv, "9")
	cfg, err := loadWebSocketFile(t, "http:\n  websocket:\n    max_subscriptions: 7\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.HTTP.WebSocket.MaxSubscriptions; got != 9 {
		t.Fatalf("max_subscriptions = %d, want the environment's 9", got)
	}
}

func TestWebSocketMaxSubscriptions_MalformedEnvFails(t *testing.T) {
	t.Setenv(webSocketEnv, "abc")
	_, err := loadWebSocketFile(t, "")
	if err == nil || !strings.Contains(err.Error(), "SQI_HTTP_WEBSOCKET_MAX_SUBSCRIPTIONS") {
		t.Fatalf("load error = %v, want one naming SQI_HTTP_WEBSOCKET_MAX_SUBSCRIPTIONS", err)
	}
}

func TestWebSocketMaxSubscriptions_UnknownKeyFails(t *testing.T) {
	clearWebSocketEnv(t)
	_, err := loadWebSocketFile(t, "http:\n  websocket:\n    max_subscription: 7\n")
	if err == nil || !strings.Contains(err.Error(), "http.websocket.max_subscription") {
		t.Fatalf("load error = %v, want one naming http.websocket.max_subscription", err)
	}
}

func TestValidate_WebSocketMaxSubscriptions(t *testing.T) {
	tests := []struct {
		value   int
		wantErr bool
	}{
		{-1, true},
		{0, false},
		{64, false},
		{100000, false},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.value), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.HTTP.WebSocket.MaxSubscriptions = tt.value
			var got bool
			for _, e := range config.Validate(cfg) {
				if e.Field == "http.websocket.max_subscriptions" {
					got = true
				}
			}
			if got != tt.wantErr {
				t.Errorf("validation error = %v, want %v", got, tt.wantErr)
			}
		})
	}
}

// TestExampleConfig_WebSocketBlockMatchesDefaults keeps the example file's
// http.websocket block equal to the shipped defaults, as the other example
// tests do for their blocks. The override is cleared so an exported value
// cannot stand in for the file's.
func TestExampleConfig_WebSocketBlockMatchesDefaults(t *testing.T) {
	clearWebSocketEnv(t)
	path := filepath.Join("..", "..", "config", "sqi-server.example.yaml")
	cfg, err := config.Load(path, config.FlagOverrides{})
	if err != nil {
		t.Fatalf("the shipped example config must load: %v", err)
	}
	if got, want := cfg.HTTP.WebSocket, config.DefaultConfig().HTTP.WebSocket; got != want {
		t.Fatalf("config/sqi-server.example.yaml's http.websocket block = %+v, want the shipped defaults %+v", got, want)
	}
}
