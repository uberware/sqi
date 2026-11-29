-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- A job's note; see the SQLite migration of the same number.
ALTER TABLE jobs ADD COLUMN note TEXT COLLATE "C" NOT NULL DEFAULT '';

-- +goose Down

ALTER TABLE jobs DROP COLUMN note;
