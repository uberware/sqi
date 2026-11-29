// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// PoolSample is one database connection pool's state at scrape time. It has
// the fields of store.PoolStats, in the same order, so the server converts
// between them directly; this package does not import the store.
type PoolSample struct {
	Pool         string
	MaxOpen      int
	Open         int
	InUse        int
	WaitCount    int64
	WaitDuration time.Duration
}

// RegisterStorePools exposes the sqi_store_pool_* families, read from sample on
// every scrape. A server calls it once at start with the store's pool
// snapshot; further calls do nothing.
func (m *Metrics) RegisterStorePools(sample func() []PoolSample) {
	m.storePoolsOnce.Do(func() { m.reg.MustRegister(newStorePoolCollector(sample)) })
}

// storePoolCollector reports the pools as const metrics, so each scrape reads
// the counters the database/sql pool keeps and nothing is double-counted.
type storePoolCollector struct {
	sample                                  func() []PoolSample
	maxOpen, open, inUse, waits, waitSecond *prometheus.Desc
}

func newStorePoolCollector(sample func() []PoolSample) *storePoolCollector {
	desc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("sqi_store_pool_"+name, help, []string{"pool"}, nil)
	}
	return &storePoolCollector{
		sample:     sample,
		maxOpen:    desc("max_connections", "Size limit of a database connection pool, partitioned by pool (write, read, lease)."),
		open:       desc("open_connections", "Connections now open in a database pool, in use or idle."),
		inUse:      desc("in_use_connections", "Connections now checked out of a database pool."),
		waits:      desc("wait_total", "Times a caller waited for a connection from a database pool. A rate that stays above zero means the pool is too small for the load."),
		waitSecond: desc("wait_seconds_total", "Total time callers spent waiting for a connection from a database pool."),
	}
}

// Describe implements [prometheus.Collector].
func (c *storePoolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.maxOpen
	ch <- c.open
	ch <- c.inUse
	ch <- c.waits
	ch <- c.waitSecond
}

// Collect implements [prometheus.Collector].
func (c *storePoolCollector) Collect(ch chan<- prometheus.Metric) {
	for _, p := range c.sample() {
		ch <- prometheus.MustNewConstMetric(c.maxOpen, prometheus.GaugeValue, float64(p.MaxOpen), p.Pool)
		ch <- prometheus.MustNewConstMetric(c.open, prometheus.GaugeValue, float64(p.Open), p.Pool)
		ch <- prometheus.MustNewConstMetric(c.inUse, prometheus.GaugeValue, float64(p.InUse), p.Pool)
		ch <- prometheus.MustNewConstMetric(c.waits, prometheus.CounterValue, float64(p.WaitCount), p.Pool)
		ch <- prometheus.MustNewConstMetric(c.waitSecond, prometheus.CounterValue, p.WaitDuration.Seconds(), p.Pool)
	}
}
