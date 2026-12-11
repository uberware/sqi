// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"log/slog"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// announceJob pushes a job event built from the job's committed row. The
// store stamps updated_at as at least one nanosecond past the previous stamp,
// so it can be later than the time a caller passed to the write; an event
// carrying the caller's time could then read as older than one already sent,
// and a subscriber keeps an event only when its UpdatedAt is later than the
// last it saw. A job that is gone, or a row that cannot be read, sends
// nothing: the failure is logged and the write it follows has committed.
// change is [ws.JobEvent.Change], empty for a status change.
func (s *Scheduler) announceJob(ctx context.Context, jobID, change string) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.logger.WarnContext(ctx, "scheduler: get job for notify failed",
				slog.String("job_id", jobID), slog.Any("error", err))
		}
		return
	}
	s.notifier.NotifyJob(JobEventFor(job, change))
}

// JobEventFor builds the job event for job's committed row. change is
// [ws.JobEvent.Change], empty for a status change.
func JobEventFor(job store.Job, change string) ws.JobEvent {
	return ws.JobEvent{
		JobID:     job.ID,
		Name:      job.Name,
		Owner:     job.Owner,
		QueueID:   job.QueueID,
		Status:    string(job.Status),
		UpdatedAt: job.UpdatedAt,
		Change:    change,
	}
}
