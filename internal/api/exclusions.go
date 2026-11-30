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

// excludedJobs lists the jobs that have excluded workerID, for the worker
// detail. A row that never reached an exclusion (failures below the limit) is
// left out, as is a finished job's and, for an owner-scoped caller, a job it
// does not own. A
// failed read degrades to an empty list, as the detail's other extras do.
func (h *workerHandler) excludedJobs(ctx context.Context, workerID string) []excludedJobResponse {
	out := []excludedJobResponse{}
	rows, err := h.store.ListWorkerJobExclusions(ctx, "", workerID)
	if err != nil {
		h.logger.WarnContext(ctx, "workers: list exclusions failed",
			slog.String("worker_id", workerID), slog.Any("error", err))
		return out
	}
	owner, scoped := scopeFilter(ctx)
	for _, row := range rows {
		if row.ExcludedUntil == nil || row.FirstExcludedAt == nil {
			continue
		}
		job, err := h.store.GetJob(ctx, row.JobID)
		if err != nil || job.Status.IsTerminal() || (scoped && !ownerMatches(job.Owner, owner)) {
			continue // a finished job's row outlives its run but excludes nothing
		}
		out = append(out, excludedJobResponse{
			JobID:           job.ID,
			JobName:         job.Name,
			Failures:        row.Failures,
			ExcludedUntil:   *row.ExcludedUntil,
			FirstExcludedAt: *row.FirstExcludedAt,
		})
	}
	return out
}

// excludedWorkers lists the workers jobID has excluded, for the job detail.
// A failed read degrades to an empty list.
func (h *jobHandler) excludedWorkers(ctx context.Context, jobID string) []excludedWorkerResponse {
	out := []excludedWorkerResponse{}
	rows, err := h.store.ListWorkerJobExclusions(ctx, jobID, "")
	if err != nil {
		h.logger.WarnContext(ctx, "jobs: list exclusions failed",
			slog.String("job_id", jobID), slog.Any("error", err))
		return out
	}
	for _, row := range rows {
		if row.ExcludedUntil == nil {
			continue
		}
		name := ""
		if wk, err := h.store.GetWorker(ctx, row.WorkerID); err == nil {
			name = wk.Name
			if name == "" {
				name = wk.Hostname
			}
		}
		out = append(out, excludedWorkerResponse{
			WorkerID:      row.WorkerID,
			WorkerName:    name,
			Failures:      row.Failures,
			ExcludedUntil: *row.ExcludedUntil,
		})
	}
	return out
}
