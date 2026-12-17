// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// workerGaugeRefreshEvery is the least time between two refreshes of the
// WorkersTotal gauge. A refresh counts the workers table once per status,
// which scans it whole, so it costs more as the fleet grows.
const workerGaugeRefreshEvery = time.Second

// markWorkerGaugeStale records that the WorkersTotal gauge may be out of date,
// after any event that can change a worker's status. It never blocks:
// [Scheduler.runWorkerGaugeRefresh] reads the store, so a handler on the worker
// consumer, which applies one message at a time, never waits for the count.
func (s *Scheduler) markWorkerGaugeStale() {
	select {
	case s.workerGaugeStale <- struct{}{}:
	default: // a refresh is already due
	}
}

// runWorkerGaugeRefresh refreshes the WorkersTotal gauge after each mark,
// at most once every workerGaugeEvery, until ctx is canceled. Marks made while
// it waits are merged into the next refresh, and a mark made during a
// refresh is kept for the one after it.
func (s *Scheduler) runWorkerGaugeRefresh(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.workerGaugeStale:
		}
		s.refreshWorkerGauge(ctx)
		t := time.NewTimer(s.workerGaugeEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// refreshWorkerGauge reads current worker counts from the store and sets the
// WorkersTotal Prometheus gauge accordingly. Only
// [Scheduler.runWorkerGaugeRefresh] calls it; anything else marks the gauge
// stale instead.
func (s *Scheduler) refreshWorkerGauge(ctx context.Context) {
	for _, status := range []store.WorkerStatus{
		store.WorkerStatusOnline,
		store.WorkerStatusOffline,
		store.WorkerStatusDisabled,
	} {
		opts := store.ListWorkersOptions{
			Status:     status,
			Pagination: store.Pagination{Limit: 1, Offset: 0},
		}
		opts.Pagination.Validate() //nolint:errcheck // Validate only clamps values; it never returns a non-nil error

		// Total from a one-row page gives the count without fetching all rows.
		page, err := s.store.ListWorkers(ctx, opts)
		if err != nil {
			s.logger.WarnContext(
				ctx, "scheduler: refresh worker gauge failed",
				slog.String("status", string(status)),
				slog.Any("error", err),
			)
			continue
		}
		s.metrics.WorkersTotal.WithLabelValues(string(status)).Set(float64(page.Total))
	}
}
