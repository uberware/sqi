-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- The farm and queue stall timeout; see the SQLite migration of the same number.
ALTER TABLE farms  ADD COLUMN stall_timeout_seconds BIGINT;
ALTER TABLE queues ADD COLUMN stall_timeout_seconds BIGINT;

-- +goose Down
ALTER TABLE queues DROP COLUMN stall_timeout_seconds;
ALTER TABLE farms  DROP COLUMN stall_timeout_seconds;
