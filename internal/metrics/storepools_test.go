// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/metrics"
)

func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestRegisterStorePools_ExposesEachPool(t *testing.T) {
	m := metrics.New()
	if strings.Contains(scrape(t, m), "sqi_store_pool_") {
		t.Fatal("pool families served before RegisterStorePools")
	}
	m.RegisterStorePools(func() []metrics.PoolSample {
		return []metrics.PoolSample{
			{Pool: "write", MaxOpen: 16, Open: 16, InUse: 3, WaitCount: 7, WaitDuration: 1500 * time.Millisecond},
			{Pool: "read", MaxOpen: 4, Open: 4, InUse: 4, WaitCount: 90, WaitDuration: 30 * time.Second},
		}
	})
	m.RegisterStorePools(func() []metrics.PoolSample { return nil }) // a second call changes nothing
	body := scrape(t, m)
	for _, want := range []string{
		`# TYPE sqi_store_pool_max_connections gauge`,
		`# TYPE sqi_store_pool_in_use_connections gauge`,
		`# TYPE sqi_store_pool_wait_total counter`,
		`# TYPE sqi_store_pool_wait_seconds_total counter`,
		`sqi_store_pool_max_connections{pool="write"} 16`,
		`sqi_store_pool_in_use_connections{pool="write"} 3`,
		`sqi_store_pool_wait_total{pool="read"} 90`,
		`sqi_store_pool_wait_seconds_total{pool="write"} 1.5`,
		`sqi_store_pool_wait_seconds_total{pool="read"} 30`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
}
