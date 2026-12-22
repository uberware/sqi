// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"slices"
	"strings"

	"github.com/uberware/sqi/internal/store"
)

// GetTaskAttempt returns the attempt with the given ID, or [store.ErrNotFound].
func (s *Store) GetTaskAttempt(_ context.Context, id string) (store.TaskAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	attempt, ok := s.taskAttempts[id]
	if !ok {
		return store.TaskAttempt{}, store.ErrNotFound
	}
	return attempt, nil
}

// LatestTaskAttempt returns the attempt with the highest AttemptNumber for
// the given task, or [store.ErrNotFound] if no attempts exist.
func (s *Store) LatestTaskAttempt(_ context.Context, taskID string) (store.TaskAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	found, exists := s.latestAttemptLocked(taskID)
	if !exists {
		return store.TaskAttempt{}, store.ErrNotFound
	}
	return found, nil
}

// latestAttemptLocked returns taskID's attempt with the highest AttemptNumber,
// and false when the task has none. Caller holds s.mu.
func (s *Store) latestAttemptLocked(taskID string) (store.TaskAttempt, bool) {
	var found store.TaskAttempt
	var exists bool
	for _, a := range s.taskAttempts {
		if a.TaskID != taskID {
			continue
		}
		if !exists || a.AttemptNumber > found.AttemptNumber {
			found = a
			exists = true
		}
	}
	return found, exists
}

// isLatestAttemptLocked reports whether attemptID is one of taskID's attempts
// with the highest AttemptNumber, as sqlstore's sqlIsLatestAttempt does: the
// numbers are compared, not the IDs, so two attempts sharing the highest number
// are both latest there and here. An attempt that does not exist, or that
// belongs to another task, is not. Caller holds s.mu.
func (s *Store) isLatestAttemptLocked(taskID, attemptID string) bool {
	a, ok := s.taskAttempts[attemptID]
	if !ok || a.TaskID != taskID {
		return false
	}
	latest, _ := s.latestAttemptLocked(taskID) // exists: a is one of the task's attempts
	return a.AttemptNumber == latest.AttemptNumber
}

// ListTaskAttempts returns all attempts for the given task, ordered by
// AttemptNumber ascending.
func (s *Store) ListTaskAttempts(_ context.Context, taskID string) ([]store.TaskAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	attempts := make([]store.TaskAttempt, 0)
	for _, attempt := range s.taskAttempts {
		if attempt.TaskID == taskID {
			attempts = append(attempts, attempt)
		}
	}

	slices.SortStableFunc(attempts, func(a, b store.TaskAttempt) int {
		if a.AttemptNumber < b.AttemptNumber {
			return -1
		}
		if a.AttemptNumber > b.AttemptNumber {
			return 1
		}
		return 0
	})

	return attempts, nil
}

// ListOpenAttempts implements [store.TaskAttemptStore].
func (s *Store) ListOpenAttempts(_ context.Context) ([]store.OpenAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []store.OpenAttempt
	for _, a := range s.taskAttempts {
		t, ok := s.tasks[a.TaskID]
		if !ok || !s.liveAttemptLocked(a.ID, t) {
			continue
		}
		out = append(out, store.OpenAttempt{AttemptID: a.ID, TaskID: a.TaskID, WorkerID: a.WorkerID, CreatedAt: a.CreatedAt})
	}
	slices.SortFunc(out, func(x, y store.OpenAttempt) int {
		if c := x.CreatedAt.Compare(y.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(x.AttemptID, y.AttemptID)
	})
	return out, nil
}

// LatestAttemptProgress implements [store.TaskAttemptStore].
func (s *Store) LatestAttemptProgress(_ context.Context, taskIDs []string) (map[string]store.TaskProgress, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]store.TaskProgress, len(taskIDs))
	for _, id := range taskIDs {
		t, ok := s.tasks[id]
		if !ok || t.Status == store.TaskStatusPending || t.Status == store.TaskStatusReady {
			continue
		}
		a, ok := s.latestAttemptLocked(id)
		if !ok || (a.ProgressAt == nil && a.StatusText == "" && a.PeakMemoryBytes == nil) {
			continue
		}
		out[id] = store.TaskProgress{
			Progress: ptrCopy(a.Progress), StatusText: a.StatusText, ProgressAt: ptrCopy(a.ProgressAt),
			PeakMemoryBytes: ptrCopy(a.PeakMemoryBytes),
		}
	}
	return out, nil
}

// ptrCopy returns a pointer to a copy of *p, nil when p is nil, so a returned
// snapshot does not alias the stored row.
func ptrCopy[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// RunningProgressByJob implements [store.TaskAttemptStore].
func (s *Store) RunningProgressByJob(_ context.Context, jobID string) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var sum int64
	for _, t := range s.tasks {
		if t.JobID != jobID || t.Status != store.TaskStatusRunning {
			continue
		}
		if a, ok := s.latestAttemptLocked(t.ID); ok && a.Progress != nil {
			sum += int64(*a.Progress)
		}
	}
	return float64(sum) / 100.0, nil
}

// RunningProgressByJobSteps implements [store.TaskAttemptStore].
func (s *Store) RunningProgressByJobSteps(_ context.Context, jobID string) (map[string]float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sums := map[string]int64{}
	for _, t := range s.tasks {
		if t.JobID != jobID || t.Status != store.TaskStatusRunning {
			continue
		}
		a, ok := s.latestAttemptLocked(t.ID)
		if !ok {
			continue
		}
		sums[t.StepID] += 0
		if a.Progress != nil {
			sums[t.StepID] += int64(*a.Progress)
		}
	}
	out := make(map[string]float64, len(sums))
	for id, sum := range sums {
		out[id] = float64(sum) / 100.0
	}
	return out, nil
}

// RunningProgressByJobs implements [store.TaskAttemptStore].
func (s *Store) RunningProgressByJobs(_ context.Context, jobIDs []string) (map[string]float64, error) {
	out := make(map[string]float64, len(jobIDs))
	if len(jobIDs) == 0 {
		return out, nil
	}
	want := make(map[string]struct{}, len(jobIDs))
	for _, id := range jobIDs {
		want[id] = struct{}{}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	sums := map[string]int64{}
	for _, t := range s.tasks {
		if _, ok := want[t.JobID]; !ok || t.Status != store.TaskStatusRunning {
			continue
		}
		a, ok := s.latestAttemptLocked(t.ID)
		if !ok {
			continue
		}
		// A running task without a snapshot still marks the job present.
		if _, ok := sums[t.JobID]; !ok {
			sums[t.JobID] = 0
		}
		if a.Progress != nil {
			sums[t.JobID] += int64(*a.Progress)
		}
	}
	for id, sum := range sums {
		out[id] = float64(sum) / 100.0
	}
	return out, nil
}
