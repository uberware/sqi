-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up

-- A job's note: free text an artist writes at submission or later, to keep
-- track of a batch of renders. Empty means no note. Written by job submission
-- and by SetJobNote only; UpdateJob leaves it alone.
ALTER TABLE jobs ADD COLUMN note TEXT NOT NULL DEFAULT '';

-- +goose Down

ALTER TABLE jobs DROP COLUMN note;
