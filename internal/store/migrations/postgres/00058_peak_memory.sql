-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- Peak memory.
--
-- task_attempts.peak_memory_bytes is the attempt's peak memory as its worker
-- measured it, NULL when none was reported.
--
-- jobs.peak_memory_bytes is the highest peak of any of the job's attempts, and
-- jobs.peak_memory_task_id the task whose attempt reached it first; NULL and
-- empty until an attempt reports one.
ALTER TABLE task_attempts ADD COLUMN peak_memory_bytes BIGINT;
ALTER TABLE jobs ADD COLUMN peak_memory_bytes BIGINT;
ALTER TABLE jobs ADD COLUMN peak_memory_task_id TEXT COLLATE "C" NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE jobs DROP COLUMN peak_memory_task_id;
ALTER TABLE jobs DROP COLUMN peak_memory_bytes;
ALTER TABLE task_attempts DROP COLUMN peak_memory_bytes;
