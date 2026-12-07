// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// exclusionKey is a job_worker_exclusions primary key.
type exclusionKey struct{ jobID, workerID string }

// RecordWorkerJobFailure implements [store.ExclusionStore]. The store lock
// stands in for the job-row anchor.
func (s *Store) RecordWorkerJobFailure(
	ctx context.Context, jobID, workerID string, workerFault bool, p store.ExclusionPolicy, now time.Time,
) (store.ExclusionUpdate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.ExclusionUpdate{}, err
	}
	if _, ok := s.jobs[jobID]; !ok {
		return store.ExclusionUpdate{}, store.ErrNotFound
	}
	return s.recordWorkerJobFailureLocked(jobID, workerID, workerFault, p, now), nil
}

// recordWorkerJobFailureLocked counts one failure and applies the exclusion
// it earns. The caller holds s.mu and has checked the job exists.
func (s *Store) recordWorkerJobFailureLocked(
	jobID, workerID string, workerFault bool, p store.ExclusionPolicy, now time.Time,
) store.ExclusionUpdate {
	k := exclusionKey{jobID, workerID}
	row, ok := s.exclusions[k]
	if !ok {
		row = store.WorkerJobExclusion{JobID: jobID, WorkerID: workerID, FirstFailedAt: now.UTC()}
	}
	inWindow := ok && workerFault && p.FaultWindow > 0 && row.WorkerFaults > 0 &&
		row.UpdatedAt.After(now.Add(-p.FaultWindow))
	if !inWindow {
		row.Failures++
		row.UpdatedAt = now.UTC()
	}
	if workerFault {
		row.WorkerFaults++
	}
	up, _ := store.NextExclusion(row, p, now.UTC())
	s.exclusions[k] = up.Row
	up.Row = copyExclusion(up.Row)
	return up
}

// copyExclusion returns x with its own time pointers.
func copyExclusion(x store.WorkerJobExclusion) store.WorkerJobExclusion {
	if x.ExcludedUntil != nil {
		t := *x.ExcludedUntil
		x.ExcludedUntil = &t
	}
	if x.FirstExcludedAt != nil {
		t := *x.FirstExcludedAt
		x.FirstExcludedAt = &t
	}
	return x
}

// excludesLocked reports whether jobID excludes workerID after now. The caller
// holds s.mu.
func (s *Store) excludesLocked(jobID, workerID string, now time.Time) bool {
	x, ok := s.exclusions[exclusionKey{jobID, workerID}]
	return ok && x.ExcludedUntil != nil && x.ExcludedUntil.After(now)
}

// avoids reports whether t avoids workerID after now.
func avoids(t store.Task, workerID string, now time.Time) bool {
	return t.AvoidWorkerUntil != nil && t.AvoidWorkerUntil.After(now) && t.AvoidWorkerID == workerID
}

// ExclusionRows returns the exclusion rows of jobID and workerID, either ""
// for every one, ordered by job ID then worker ID, including the rows whose
// failures have not reached an exclusion. A test inspection read; it is not
// part of store.Store.
func (s *Store) ExclusionRows(_ context.Context, jobID, workerID string) ([]store.WorkerJobExclusion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.WorkerJobExclusion
	for k, x := range s.exclusions {
		if (jobID == "" || k.jobID == jobID) && (workerID == "" || k.workerID == workerID) {
			out = append(out, copyExclusion(x))
		}
	}
	slices.SortFunc(out, func(a, b store.WorkerJobExclusion) int {
		return cmp.Or(cmp.Compare(a.JobID, b.JobID), cmp.Compare(a.WorkerID, b.WorkerID))
	})
	return out, nil
}

// namedLocked returns x with the names the SQL stores join to it. The caller
// holds s.mu.
func (s *Store) namedLocked(x store.WorkerJobExclusion) store.NamedExclusion {
	n := store.NamedExclusion{WorkerJobExclusion: copyExclusion(x)}
	if j, ok := s.jobs[x.JobID]; ok {
		n.JobName, n.JobOwner = j.Name, j.Owner
	}
	if w, ok := s.workers[x.WorkerID]; ok {
		n.WorkerName = cmp.Or(w.Name, w.Hostname)
	}
	return n
}

// ListJobExclusions implements [store.ExclusionStore].
func (s *Store) ListJobExclusions(_ context.Context, jobID string) ([]store.NamedExclusion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[jobID]; !ok {
		return nil, nil
	}
	var out []store.NamedExclusion
	for k, x := range s.exclusions {
		if k.jobID == jobID && x.ExcludedUntil != nil {
			out = append(out, s.namedLocked(x))
		}
	}
	slices.SortFunc(out, func(a, b store.NamedExclusion) int { return cmp.Compare(a.WorkerID, b.WorkerID) })
	return out, nil
}

// ListWorkerExclusions implements [store.ExclusionStore].
func (s *Store) ListWorkerExclusions(_ context.Context, workerID string) ([]store.NamedExclusion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.NamedExclusion
	for k, x := range s.exclusions {
		if j, ok := s.jobs[k.jobID]; ok && k.workerID == workerID && x.ExcludedUntil != nil && !j.Status.IsTerminal() {
			out = append(out, s.namedLocked(x))
		}
	}
	slices.SortFunc(out, func(a, b store.NamedExclusion) int { return cmp.Compare(a.JobID, b.JobID) })
	return out, nil
}

// ListWorkerExclusionsSince implements [store.ExclusionStore].
func (s *Store) ListWorkerExclusionsSince(_ context.Context, workerID string, since time.Time) ([]store.NamedExclusion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.NamedExclusion
	for k, x := range s.exclusions {
		if _, ok := s.jobs[k.jobID]; ok && k.workerID == workerID &&
			x.FirstExcludedAt != nil && !x.FirstExcludedAt.Before(since) && s.jobFaultWorkersLocked(k.jobID, "") < 2 {
			out = append(out, s.namedLocked(x))
		}
	}
	slices.SortFunc(out, func(a, b store.NamedExclusion) int {
		return cmp.Or(a.FirstExcludedAt.Compare(*b.FirstExcludedAt), cmp.Compare(a.JobID, b.JobID))
	})
	return out, nil
}

// CountJobFaultWorkers implements [store.ExclusionStore].
func (s *Store) CountJobFaultWorkers(_ context.Context, jobID, excludeWorkerID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobFaultWorkersLocked(jobID, excludeWorkerID), nil
}

func (s *Store) jobFaultWorkersLocked(jobID, excludeWorkerID string) int {
	n := 0
	for k, x := range s.exclusions {
		if k.jobID == jobID && k.workerID != excludeWorkerID && x.WorkerFaults > 0 {
			n++
		}
	}
	return n
}

// ListProbingJobs implements [store.ExclusionStore].
func (s *Store) ListProbingJobs(_ context.Context, workerID string, now time.Time) ([]store.ProbingJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.ProbingJob
	for k, x := range s.exclusions {
		if k.workerID != workerID || x.ExcludedUntil == nil || x.ExcludedUntil.After(now) {
			continue
		}
		if j, ok := s.jobs[k.jobID]; !ok || j.Status.IsTerminal() {
			continue
		}
		p := store.ProbingJob{JobID: k.jobID}
		for _, t := range s.tasks {
			if t.JobID == k.jobID && t.AssignedWorkerID == workerID && inFlightTask(t.Status) {
				p.InFlight = true
				break
			}
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b store.ProbingJob) int { return cmp.Compare(a.JobID, b.JobID) })
	return out, nil
}

// clearExclusionLocked deletes the row of the job of taskID and the worker of
// attemptID, as a success does. The caller holds s.mu.
func (s *Store) clearExclusionLocked(taskID, attemptID string) {
	t, ok := s.tasks[taskID]
	a, aok := s.taskAttempts[attemptID]
	if ok && aok {
		delete(s.exclusions, exclusionKey{t.JobID, a.WorkerID})
	}
}

// deleteWorkerExclusionsLocked drops every exclusion of workerID. The caller
// holds s.mu.
func (s *Store) deleteWorkerExclusionsLocked(workerID string) {
	for k := range s.exclusions {
		if k.workerID == workerID {
			delete(s.exclusions, k)
		}
	}
}
