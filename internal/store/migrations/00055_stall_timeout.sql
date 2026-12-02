-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- How long a task may run using under 1% of a core and writing no output
-- before the worker treats it as stalled. Nullable on farms and queues: NULL
-- means inherit (queue, then farm, then the server default) and 0 means off.
ALTER TABLE farms  ADD COLUMN stall_timeout_seconds INTEGER;
ALTER TABLE queues ADD COLUMN stall_timeout_seconds INTEGER;

-- +goose Down
ALTER TABLE queues DROP COLUMN stall_timeout_seconds;
ALTER TABLE farms  DROP COLUMN stall_timeout_seconds;
