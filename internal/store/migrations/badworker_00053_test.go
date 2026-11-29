// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// TestMigration00053_AddsBadWorkerColumns rewinds past the bad-worker columns
// and migrates up: rows that predate them read as healthy, enabled, with no
// avoidance and no override, the exclusions table takes a row, and deleting
// the job removes its rows.
func TestMigration00053_AddsBadWorkerColumns(t *testing.T) {
	path, s, _ := openSeedable(t)
	ctx := t.Context()
	farm, err := s.CreateFarm(ctx, store.Farm{ID: "f1", Name: "F1"})
	if err != nil {
		t.Fatalf("CreateFarm: %v", err)
	}
	queue, err := s.CreateQueue(ctx, store.Queue{ID: "q1", FarmID: farm.ID, Name: "Q1"})
	if err != nil {
		t.Fatalf("CreateQueue: %v", err)
	}
	now := time.Now().UTC()
	if _, _, err := s.RegisterWorker(ctx, store.Worker{
		ID: "w1", FarmID: farm.ID, Hostname: "node", Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	storetest.NewJob("j1", farm.ID, queue.ID).Step("s1", store.StepStatusReady).Task("t1", "s1", store.TaskStatusReady).Submit(t, s)
	storetest.NewJob("j2", farm.ID, queue.ID).Submit(t, s) // no steps, so it can be deleted outright
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := rewindTo(t, path, 52)
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("goose.Up: %v", err)
	}
	var healthReason, disabledReason string
	var disabledAuto bool
	var disabledAt sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT health_reason, disabled_reason, disabled_auto, disabled_at FROM workers WHERE id = 'w1'`).
		Scan(&healthReason, &disabledReason, &disabledAuto, &disabledAt); err != nil {
		t.Fatalf("read worker: %v", err)
	}
	if healthReason != "" || disabledReason != "" || disabledAuto || disabledAt.Valid {
		t.Errorf("worker defaults = (%q, %q, %v, %v), want two empty strings, false, NULL", healthReason, disabledReason, disabledAuto, disabledAt)
	}
	var avoidID string
	var avoidUntil sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT avoid_worker_id, avoid_worker_until FROM tasks WHERE id = 't1'`).Scan(&avoidID, &avoidUntil); err != nil {
		t.Fatalf("read task: %v", err)
	}
	if avoidID != "" || avoidUntil.Valid {
		t.Errorf("task defaults = (%q, %v), want empty, NULL", avoidID, avoidUntil)
	}
	var alertReason string
	var alertAt, farmLimit, farmCooldown sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT failure_alert_reason, failure_alert_at, worker_failure_limit, worker_failure_cooldown_seconds FROM farms WHERE id = 'f1'`).
		Scan(&alertReason, &alertAt, &farmLimit, &farmCooldown); err != nil {
		t.Fatalf("read farm: %v", err)
	}
	if alertReason != "" || alertAt.Valid || farmLimit.Valid || farmCooldown.Valid {
		t.Errorf("farm defaults = (%q, %v, %v, %v), want empty and NULLs", alertReason, alertAt, farmLimit, farmCooldown)
	}
	for _, table := range []string{"queues", "jobs"} {
		var limit, cooldown sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT worker_failure_limit, worker_failure_cooldown_seconds FROM `+table+` LIMIT 1`).Scan(&limit, &cooldown); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		if limit.Valid || cooldown.Valid {
			t.Errorf("%s overrides = (%v, %v), want NULL", table, limit, cooldown)
		}
	}

	stamp := now.Format("2006-01-02T15:04:05.000000Z")
	if _, err := db.ExecContext(ctx,
		`INSERT INTO job_worker_exclusions (job_id, worker_id, failures, updated_at) VALUES ('j2', 'gone-worker', 2, ?)`, stamp); err != nil {
		t.Fatalf("insert exclusion (worker_id has no foreign key): %v", err)
	}
	var failures, faults, cooldown int
	if err := db.QueryRowContext(ctx, `SELECT failures, worker_faults, cooldown_seconds FROM job_worker_exclusions WHERE job_id = 'j2'`).
		Scan(&failures, &faults, &cooldown); err != nil {
		t.Fatalf("read exclusion: %v", err)
	}
	if failures != 2 || faults != 0 || cooldown != 0 {
		t.Errorf("exclusion = (%d, %d, %d), want 2, 0, 0", failures, faults, cooldown)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
		t.Fatalf("enable foreign keys: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM jobs WHERE id = 'j2'`); err != nil {
		t.Fatalf("delete job: %v", err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_worker_exclusions`).Scan(&left); err != nil {
		t.Fatalf("count exclusions: %v", err)
	}
	if left != 0 {
		t.Errorf("%d exclusion rows left after the job was deleted, want 0", left)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}
}
