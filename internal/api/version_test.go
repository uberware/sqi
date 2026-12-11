// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/uberware/sqi/internal/version"
)

func TestGetVersion(t *testing.T) {
	t.Parallel()

	info := version.Info{
		Version:         "v1.2.3",
		Commit:          "abc1234",
		BuildDate:       "2026-06-22T00:00:00Z",
		GoVersion:       "go1.26.3",
		ProtocolVersion: "12",
	}
	h := newVersionHandler(info)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/version", nil)
	rec := httptest.NewRecorder()

	h.getVersion(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	want := map[string]string{
		"version": "v1.2.3", "commit": "abc1234", "build_date": "2026-06-22T00:00:00Z",
		"go_version": "go1.26.3", "protocol_version": "12",
	}
	if !maps.Equal(got, want) {
		t.Errorf("response = %v, want %v", got, want)
	}
}
