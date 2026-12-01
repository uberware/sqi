-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- Schema for keeping one bad worker from failing a farm.
--
-- workers.health_reason is what the worker itself reports as wrong, empty when
-- it reports itself healthy. disabled_reason, disabled_auto and disabled_at say
-- why and when a worker was disabled, and whether the server did it
-- (quarantine) rather than an operator.
--
-- tasks.avoid_worker_id and avoid_worker_until hold a retried task away from the
-- worker whose fault failed it, until the instant passes.
--
-- worker_failure_limit and worker_failure_cooldown_seconds on farms, queues and
-- jobs are nullable overrides, NULL meaning inherit, like the retry policy.
-- farms.failure_alert_reason and failure_alert_at record that the farm's
-- workers are failing across the board.
--
-- job_worker_exclusions counts, per job and worker, the failures and the
-- worker-fault failures, and holds the job away from the worker until
-- excluded_until. worker_id has no foreign key, like task_attempts.worker_id.
ALTER TABLE workers ADD COLUMN health_reason    TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN disabled_reason  TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN disabled_auto    BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE workers ADD COLUMN disabled_at      ts;

ALTER TABLE tasks ADD COLUMN avoid_worker_id    TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN avoid_worker_until ts;

ALTER TABLE farms  ADD COLUMN worker_failure_limit            BIGINT;
ALTER TABLE farms  ADD COLUMN worker_failure_cooldown_seconds BIGINT;
ALTER TABLE queues ADD COLUMN worker_failure_limit            BIGINT;
ALTER TABLE queues ADD COLUMN worker_failure_cooldown_seconds BIGINT;
ALTER TABLE jobs   ADD COLUMN worker_failure_limit            BIGINT;
ALTER TABLE jobs   ADD COLUMN worker_failure_cooldown_seconds BIGINT;

ALTER TABLE farms ADD COLUMN failure_alert_reason TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE farms ADD COLUMN failure_alert_at     ts;

CREATE TABLE job_worker_exclusions (
    job_id            TEXT COLLATE "C" NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    worker_id         TEXT COLLATE "C" NOT NULL,
    failures          BIGINT NOT NULL DEFAULT 0,
    worker_faults     BIGINT NOT NULL DEFAULT 0,
    excluded_until    ts,
    cooldown_seconds  BIGINT NOT NULL DEFAULT 0,
    first_excluded_at ts,
    updated_at        ts NOT NULL,
    PRIMARY KEY (job_id, worker_id)
);
CREATE INDEX job_worker_exclusions_worker ON job_worker_exclusions (worker_id, excluded_until);

-- +goose Down
DROP TABLE job_worker_exclusions;
ALTER TABLE farms DROP COLUMN failure_alert_at;
ALTER TABLE farms DROP COLUMN failure_alert_reason;
ALTER TABLE jobs DROP COLUMN worker_failure_cooldown_seconds;
ALTER TABLE jobs DROP COLUMN worker_failure_limit;
ALTER TABLE queues DROP COLUMN worker_failure_cooldown_seconds;
ALTER TABLE queues DROP COLUMN worker_failure_limit;
ALTER TABLE farms DROP COLUMN worker_failure_cooldown_seconds;
ALTER TABLE farms DROP COLUMN worker_failure_limit;
ALTER TABLE tasks DROP COLUMN avoid_worker_until;
ALTER TABLE tasks DROP COLUMN avoid_worker_id;
ALTER TABLE workers DROP COLUMN disabled_at;
ALTER TABLE workers DROP COLUMN disabled_auto;
ALTER TABLE workers DROP COLUMN disabled_reason;
ALTER TABLE workers DROP COLUMN health_reason;
