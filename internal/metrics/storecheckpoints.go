// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

// CheckpointSample is what the SQLite store's periodic WAL checkpoints have
// done, at scrape time. It has the fields of sqlite.CheckpointStats, in the
// same order, so the server converts between them directly; this package does
// not import the store.
type CheckpointSample struct {
	Complete           int64
	Partial            int64
	Failed             int64
	Busy               int64
	LastPages          int64
	LastRemainingPages int64
	PartialStreak      int64
}

// RegisterStoreCheckpoints exposes the sqi_store_wal_checkpoint* families,
// read from sample on every scrape. A server on SQLite calls it once at start;
// further calls do nothing.
func (m *Metrics) RegisterStoreCheckpoints(sample func() CheckpointSample) {
	m.storeCheckpointsOnce.Do(func() { m.reg.MustRegister(newStoreCheckpointCollector(sample)) })
}

// storeCheckpointCollector reports the checkpoint stats as const metrics, read
// from the store on each scrape.
type storeCheckpointCollector struct {
	sample                                func() CheckpointSample
	checkpoints, pages, remaining, streak *prometheus.Desc
}

func newStoreCheckpointCollector(sample func() CheckpointSample) *storeCheckpointCollector {
	return &storeCheckpointCollector{
		sample: sample,
		checkpoints: prometheus.NewDesc("sqi_store_wal_checkpoints_total",
			"Periodic SQLite WAL checkpoints, partitioned by result: complete (moved every page in the WAL into the database), "+
				"partial (a reader's older snapshot held some back; the next checkpoint takes them), failed, "+
				"or busy (another connection, such as a sqlite3 shell or a replication tool, was checkpointing).",
			[]string{"result"}, nil),
		pages: prometheus.NewDesc("sqi_store_wal_checkpoint_pages",
			"Pages in the SQLite WAL at the last periodic checkpoint.", nil, nil),
		remaining: prometheus.NewDesc("sqi_store_wal_checkpoint_remaining_pages",
			"Pages the last periodic SQLite WAL checkpoint could not move into the database.", nil, nil),
		streak: prometheus.NewDesc("sqi_store_wal_checkpoint_partial_streak",
			"Partial SQLite WAL checkpoints since the last complete one. A value that keeps rising means readers "+
				"hold snapshots long enough that checkpoints never catch up. The WAL file's size does not show this: "+
				"while the server runs, SQLite never shrinks the file unless store.wal_size_limit is enabled.",
			nil, nil),
	}
}

// Describe implements [prometheus.Collector].
func (c *storeCheckpointCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.checkpoints
	ch <- c.pages
	ch <- c.remaining
	ch <- c.streak
}

// Collect implements [prometheus.Collector].
func (c *storeCheckpointCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.sample()
	ch <- prometheus.MustNewConstMetric(c.checkpoints, prometheus.CounterValue, float64(s.Complete), "complete")
	ch <- prometheus.MustNewConstMetric(c.checkpoints, prometheus.CounterValue, float64(s.Partial), "partial")
	ch <- prometheus.MustNewConstMetric(c.checkpoints, prometheus.CounterValue, float64(s.Failed), "failed")
	ch <- prometheus.MustNewConstMetric(c.checkpoints, prometheus.CounterValue, float64(s.Busy), "busy")
	ch <- prometheus.MustNewConstMetric(c.pages, prometheus.GaugeValue, float64(s.LastPages))
	ch <- prometheus.MustNewConstMetric(c.remaining, prometheus.GaugeValue, float64(s.LastRemainingPages))
	ch <- prometheus.MustNewConstMetric(c.streak, prometheus.GaugeValue, float64(s.PartialStreak))
}
