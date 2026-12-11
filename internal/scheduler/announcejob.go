// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// announceReadTimeout bounds the read [AnnounceJob] makes after a write.
const announceReadTimeout = 5 * time.Second

// JobReader reads a job by ID.
type JobReader interface {
	GetJob(ctx context.Context, id string) (store.Job, error)
}

// AnnounceJob pushes a job event built from job jobID's committed row, read
// after the write it announces. The store stamps updated_at as at least one
// nanosecond past the previous stamp, so the row's stamp can be later than
// the writer's clock, and a subscriber keeps an event only when its UpdatedAt
// is later than the last it saw. The read does not end with ctx, since the
// write it follows has committed, and is bounded by [announceReadTimeout]. A
// job that is gone sends nothing. A read that fails otherwise is logged and
// reported with [ws.Notifier.NotifyJobMissed], so subscribers re-read the
// job. change is [ws.JobEvent.Change], empty for a status change.
func AnnounceJob(ctx context.Context, jobs JobReader, n ws.Notifier, logger *slog.Logger, jobID, change string) {
	job, ok := readJobToAnnounce(ctx, jobs, n, logger, jobID)
	if ok {
		n.NotifyJob(JobEventFor(job, change))
	}
}

// readJobToAnnounce reads job jobID as [AnnounceJob] does, reporting false
// when there is nothing to announce.
func readJobToAnnounce(
	ctx context.Context, jobs JobReader, n ws.Notifier, logger *slog.Logger, jobID string,
) (store.Job, bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), announceReadTimeout)
	defer cancel()
	job, err := jobs.GetJob(ctx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Job{}, false
	}
	if err != nil {
		logger.WarnContext(ctx, "get job for notify failed",
			slog.String("job_id", jobID), slog.Any("error", err))
		n.NotifyJobMissed(jobID)
		return store.Job{}, false
	}
	return job, true
}

// announceJob is [AnnounceJob] with the scheduler's store, notifier and
// logger.
func (s *Scheduler) announceJob(ctx context.Context, jobID, change string) {
	AnnounceJob(ctx, s.store, s.notifier, s.logger, jobID, change)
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
