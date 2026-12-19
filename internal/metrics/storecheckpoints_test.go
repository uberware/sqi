// SPDX-License-Identifier: AGPL-3.0-or-later

package metrics_test

import (
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/metrics"
)

func TestRegisterStoreCheckpoints_ExposesTheLastResult(t *testing.T) {
	m := metrics.New()
	if strings.Contains(scrape(t, m), "sqi_store_wal_") {
		t.Fatal("checkpoint families served before RegisterStoreCheckpoints")
	}
	m.RegisterStoreCheckpoints(func() metrics.CheckpointSample {
		return metrics.CheckpointSample{
			Complete: 40, Partial: 9, Failed: 1, Busy: 2,
			LastPages: 1895, LastRemainingPages: 312, PartialStreak: 3,
		}
	})
	m.RegisterStoreCheckpoints(func() metrics.CheckpointSample { return metrics.CheckpointSample{} }) // a second call changes nothing
	body := scrape(t, m)
	for _, want := range []string{
		`# TYPE sqi_store_wal_checkpoints_total counter`,
		`# TYPE sqi_store_wal_checkpoint_pages gauge`,
		`# TYPE sqi_store_wal_checkpoint_remaining_pages gauge`,
		`# TYPE sqi_store_wal_checkpoint_partial_streak gauge`,
		`sqi_store_wal_checkpoints_total{result="complete"} 40`,
		`sqi_store_wal_checkpoints_total{result="partial"} 9`,
		`sqi_store_wal_checkpoints_total{result="failed"} 1`,
		`sqi_store_wal_checkpoints_total{result="busy"} 2`,
		`sqi_store_wal_checkpoint_pages 1895`,
		`sqi_store_wal_checkpoint_remaining_pages 312`,
		`sqi_store_wal_checkpoint_partial_streak 3`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
}
