// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"slices"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// CreateFarm inserts a new farm. Returns [store.ErrConflict] if a farm with
// the same name already exists.
func (s *Store) CreateFarm(ctx context.Context, farm store.Farm) (store.Farm, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Farm{}, err
	}

	for _, existing := range s.farms {
		if existing.Name == farm.Name {
			return store.Farm{}, store.ErrConflict
		}
	}

	// The alert columns are not written by a create, as in the SQL stores.
	farm.FailureAlertReason, farm.FailureAlertAt, farm.FailureAlertReasonAt = "", nil, nil
	farm.CreatedAt = s.stampLocked()
	farm.UpdatedAt = farm.CreatedAt
	s.farms[farm.ID] = farm
	return farm, nil
}

// GetFarm returns the farm with the given ID, or [store.ErrNotFound].
func (s *Store) GetFarm(_ context.Context, id string) (store.Farm, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	farm, ok := s.farms[id]
	if !ok {
		return store.Farm{}, store.ErrNotFound
	}
	return farm, nil
}

// ListFarms returns all farms ordered by name.
func (s *Store) ListFarms(_ context.Context) ([]store.Farm, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	farms := make([]store.Farm, 0, len(s.farms))
	for _, farm := range s.farms {
		farms = append(farms, farm)
	}

	slices.SortStableFunc(farms, func(a, b store.Farm) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})

	return farms, nil
}

// UpdateFarm replaces the mutable fields (Name, Description,
// MaxConcurrentTasks) of an existing farm and updates UpdatedAt.
// Returns [store.ErrNotFound] if the farm does not exist, or
// [store.ErrConflict] if the new name is already taken.
func (s *Store) UpdateFarm(ctx context.Context, farm store.Farm) (store.Farm, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Farm{}, err
	}

	existing, ok := s.farms[farm.ID]
	if !ok {
		return store.Farm{}, store.ErrNotFound
	}

	// Check name uniqueness, excluding self.
	if farm.Name != existing.Name {
		for _, f := range s.farms {
			if f.Name == farm.Name {
				return store.Farm{}, store.ErrConflict
			}
		}
	}

	// An update leaves the alert as stored, as in the SQL stores.
	farm.FailureAlertReason, farm.FailureAlertAt = existing.FailureAlertReason, existing.FailureAlertAt
	farm.FailureAlertReasonAt = existing.FailureAlertReasonAt
	farm.CreatedAt = existing.CreatedAt
	farm.UpdatedAt = s.stampLocked()
	s.farms[farm.ID] = farm
	return farm, nil
}

// DeleteFarm removes a farm by ID. Returns [store.ErrNotFound] if it does
// not exist, and [store.ErrConflict] while a queue, job, capacity group or
// worker still names it.
func (s *Store) DeleteFarm(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}

	if _, ok := s.farms[id]; !ok {
		return store.ErrNotFound
	}

	// The SQL stores' foreign keys refuse to delete a farm a queue, job,
	// capacity group or worker still names; so does the fake.
	for _, q := range s.queues {
		if q.FarmID == id {
			return store.ErrConflict
		}
	}
	for _, j := range s.jobs {
		if j.FarmID == id {
			return store.ErrConflict
		}
	}
	for _, g := range s.capacityGroups {
		if g.FarmID == id {
			return store.ErrConflict
		}
	}
	for _, w := range s.workers {
		if w.FarmID == id {
			return store.ErrConflict
		}
	}

	delete(s.farms, id)
	return nil
}

// SetFarmFailureAlert implements [store.FarmStore].
func (s *Store) SetFarmFailureAlert(ctx context.Context, farmID, reason string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}
	farm, ok := s.farms[farmID]
	if !ok {
		return store.ErrNotFound
	}
	at := now.UTC()
	farm.FailureAlertReason, farm.FailureAlertAt = reason, &at
	s.farms[farmID] = farm
	return nil
}

// ClaimFarmFailureAlert implements [store.FarmStore].
func (s *Store) ClaimFarmFailureAlert(ctx context.Context, farmID string, now, refreshBefore time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return false, err
	}
	farm, ok := s.farms[farmID]
	if !ok {
		return false, nil
	}
	at := now.UTC()
	if farm.FailureAlertReasonAt == nil || !farm.FailureAlertReasonAt.After(refreshBefore) {
		farm.FailureAlertReasonAt = &at
		s.farms[farmID] = farm
		return true, nil
	}
	if farm.FailureAlertAt != nil && farm.FailureAlertAt.Before(at) {
		farm.FailureAlertAt = &at
		s.farms[farmID] = farm
	}
	return false, nil
}

// ClearFarmFailureAlert implements [store.FarmStore].
func (s *Store) ClearFarmFailureAlert(ctx context.Context, farmID string, quietSince time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return false, err
	}
	farm, ok := s.farms[farmID]
	if !ok || farm.FailureAlertAt == nil || !farm.FailureAlertAt.Before(quietSince) {
		return false, nil
	}
	farm.FailureAlertReason, farm.FailureAlertAt, farm.FailureAlertReasonAt = "", nil, nil
	s.farms[farmID] = farm
	return true, nil
}
