// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"log/slog"
	"time"
)

// excludedWorkerResponse is one worker a job has excluded after its repeated
// failures. An entry whose ExcludedUntil has passed is probing.
type excludedWorkerResponse struct {
	WorkerID      string    `json:"worker_id"`
	WorkerName    string    `json:"worker_name"`
	Failures      int       `json:"failures"`
	ExcludedUntil time.Time `json:"excluded_until"`
}

// excludedJobs lists the unfinished jobs that have excluded workerID, for the
// worker detail, leaving out for an owner-scoped caller a job it does not own.
// A failed read degrades to an empty list, as the detail's other extras do.
func (h *workerHandler) excludedJobs(ctx context.Context, workerID string) []excludedJobResponse {
	out := []excludedJobResponse{}
	rows, err := h.store.ListWorkerExclusions(ctx, workerID)
	if err != nil {
		h.logger.WarnContext(ctx, "workers: list exclusions failed",
			slog.String("worker_id", workerID), slog.Any("error", err))
		return out
	}
	owner, scoped := scopeFilter(ctx)
	for _, row := range rows {
		if scoped && !ownerMatches(row.JobOwner, owner) {
			continue
		}
		out = append(out, excludedJobResponse{
			JobID:           row.JobID,
			JobName:         row.JobName,
			Failures:        row.Failures,
			ExcludedUntil:   *row.ExcludedUntil,
			FirstExcludedAt: *row.FirstExcludedAt,
			FirstFailedAt:   row.FirstFailedAt,
		})
	}
	return out
}

// excludedWorkers lists the workers jobID has excluded, for the job detail.
// A failed read degrades to an empty list.
func (h *jobHandler) excludedWorkers(ctx context.Context, jobID string) []excludedWorkerResponse {
	out := []excludedWorkerResponse{}
	rows, err := h.store.ListJobExclusions(ctx, jobID)
	if err != nil {
		h.logger.WarnContext(ctx, "jobs: list exclusions failed",
			slog.String("job_id", jobID), slog.Any("error", err))
		return out
	}
	for _, row := range rows {
		out = append(out, excludedWorkerResponse{
			WorkerID:      row.WorkerID,
			WorkerName:    row.WorkerName,
			Failures:      row.Failures,
			ExcludedUntil: *row.ExcludedUntil,
		})
	}
	return out
}
