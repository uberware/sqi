-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- The size, in GiB, of the volume holding a worker's session directories, which
-- amount.worker.disk.scratch is matched against. 0 when the worker reports none.
ALTER TABLE workers ADD COLUMN scratch_gb INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE workers DROP COLUMN scratch_gb;
