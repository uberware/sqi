// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"time"
)

// Farm is the top-level organizational grouping in sqi. A deployment typically
// has one farm, but large facilities may define multiple to represent distinct
// infrastructure pools, studios, or departments.
type Farm struct {
	ID                 string
	Name               string
	Description        string
	MaxConcurrentTasks int // 0 = unlimited; farm-level policy
	// MaxAttempts, RetryDelaySeconds, and FailureLimit are farm-level retry
	// policy overrides. Nil means "inherit" (server default).
	MaxAttempts       *int
	RetryDelaySeconds *int
	FailureLimit      *int
	// StallTimeoutSeconds is the farm-level stall timeout: how long a task may
	// use under 1% of a core and write no output before the worker treats it
	// as stalled. Nil means "inherit" (server default); 0 means off.
	StallTimeoutSeconds *int
	// WorkerFailureLimit and WorkerFailureCooldownSeconds are the farm-level
	// overrides for excluding a worker from a job after its failures there.
	// Nil means "inherit".
	WorkerFailureLimit           *int
	WorkerFailureCooldownSeconds *int
	// FailureAlertReason is why the farm's workers are failing across the
	// board, empty when they are not; FailureAlertAt is when the alert was
	// last raised or refreshed, nil when there is none.
	FailureAlertReason string
	FailureAlertAt     *time.Time
	// FailureAlertReasonAt is when the reason was last claimed for writing
	// ([FarmStore.ClaimFarmFailureAlert]), nil when it never was or the alert
	// cleared since. Internal: not on the API.
	FailureAlertReasonAt *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// FarmStore is the persistence interface for [Farm] records.
type FarmStore interface {
	// CreateFarm inserts a new farm. The caller must populate all fields;
	// the implementation persists them as-is. Returns [ErrConflict] if a
	// farm with the same name already exists.
	CreateFarm(ctx context.Context, farm Farm) (Farm, error)

	// GetFarm returns the farm with the given ID, or [ErrNotFound].
	GetFarm(ctx context.Context, id string) (Farm, error)

	// ListFarms returns all farms ordered by name.
	ListFarms(ctx context.Context) ([]Farm, error)

	// UpdateFarm replaces the mutable fields (Name, Description,
	// MaxConcurrentTasks) of an existing farm and updates UpdatedAt.
	// Returns [ErrNotFound] if the farm does not exist, or [ErrConflict]
	// if the new name is already taken.
	UpdateFarm(ctx context.Context, farm Farm) (Farm, error)

	// SetFarmFailureAlert records that the farm's workers are failing across
	// the board, replacing any reason and stamping FailureAlertAt with now
	// each time it is raised. Returns [ErrNotFound] if the farm does not exist.
	SetFarmFailureAlert(ctx context.Context, farmID, reason string, now time.Time) error

	// ClaimFarmFailureAlert claims the right to rewrite the farm's alert
	// reason for a trip at now: it stamps FailureAlertReasonAt with now when it
	// is nil or at or before refreshBefore, and reports true. Otherwise the
	// reason was written within the refresh; it moves an alert that is up to
	// now (never earlier) and reports false. The claim is the throttle: it
	// lives in the store, so every server, and a new leader, shares it. An
	// unknown farm reports false.
	ClaimFarmFailureAlert(ctx context.Context, farmID string, now, refreshBefore time.Time) (claimed bool, err error)

	// ClearFarmFailureAlert clears the farm's alert, and the claim on its
	// reason, when it was last raised before quietSince, and reports whether
	// it did. A farm with no alert, or one raised since, is left alone and
	// returns false.
	ClearFarmFailureAlert(ctx context.Context, farmID string, quietSince time.Time) (cleared bool, err error)

	// DeleteFarm removes a farm by ID. Returns [ErrNotFound] if it does not
	// exist, or [ErrConflict] while a queue, job or worker still references
	// the farm.
	DeleteFarm(ctx context.Context, id string) error
}
