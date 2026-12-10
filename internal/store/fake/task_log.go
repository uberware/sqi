// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"cmp"
	"context"
	"slices"

	"github.com/uberware/sqi/internal/store"
)

// CreateTaskLog implements [store.TaskLogStore]. It does not enforce the
// attempt_id foreign key that the SQL backends do — a log row is
// appended even when AttemptID names no existing task_attempts row. Tests
// that exercise a log-ingest error path tied to a missing/deleted attempt
// need a real SQL store, or a wrapper around this one, to observe it.
func (s *Store) CreateTaskLog(ctx context.Context, log store.TaskLog) (store.TaskLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.TaskLog{}, err
	}

	for _, l := range s.taskLogs {
		if l.AttemptID == log.AttemptID && l.SeqNum == log.SeqNum {
			return store.TaskLog{}, store.ErrConflict
		}
	}
	s.taskLogs = append(s.taskLogs, log)
	return log, nil
}

// ListTaskLogs implements [store.TaskLogStore].
// Returns chunks for attemptID with NATSSeq > afterNATSSeq, sorted by NATSSeq ascending.
func (s *Store) ListTaskLogs(_ context.Context, attemptID string, afterNATSSeq int64, limit int) ([]store.TaskLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if limit <= 0 {
		limit = store.DefaultLimit
	}

	var matching []store.TaskLog
	for _, l := range s.taskLogs {
		if l.AttemptID == attemptID && l.NATSSeq > afterNATSSeq {
			matching = append(matching, l)
		}
	}

	slices.SortStableFunc(matching, func(a, b store.TaskLog) int {
		if a.NATSSeq < b.NATSSeq {
			return -1
		}
		if a.NATSSeq > b.NATSSeq {
			return 1
		}
		return 0
	})

	if len(matching) > limit {
		matching = matching[:limit]
	}
	return matching, nil
}

// ListTaskLogsTail implements [store.TaskLogStore].
// Returns the n chunks of attemptID with the highest NATSSeq, ascending.
func (s *Store) ListTaskLogsTail(_ context.Context, attemptID string, n int) ([]store.TaskLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var matching []store.TaskLog
	for _, l := range s.taskLogs {
		if l.AttemptID == attemptID {
			matching = append(matching, l)
		}
	}
	slices.SortStableFunc(matching, func(a, b store.TaskLog) int {
		return cmp.Compare(a.NATSSeq, b.NATSSeq)
	})
	if n <= 0 {
		return nil, nil
	}
	if len(matching) > n {
		matching = matching[len(matching)-n:]
	}
	return matching, nil
}
