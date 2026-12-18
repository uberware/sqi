-- SPDX-License-Identifier: AGPL-3.0-or-later

-- +goose Up
-- Job labels.
--
-- labels holds the admin-curated labels. A name is unique ignoring ASCII case
-- and keeps the case it was typed in; color is a palette key.
--
-- job_labels links a job to each label it carries. Deleting the job or the
-- label removes the link. job_labels_label_id serves the jobs-by-label filter
-- and the per-label job count.
--
-- product_labels holds each product's default labels, keyed by the product's
-- name in lower case. It has no foreign key to products: built-in products
-- have no row, and the defaults outlive a product that is deleted.
CREATE TABLE labels (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE COLLATE NOCASE,
    color       TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);
CREATE TABLE job_labels (
    job_id   TEXT NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    label_id TEXT NOT NULL REFERENCES labels (id) ON DELETE CASCADE,
    PRIMARY KEY (job_id, label_id)
);
CREATE INDEX job_labels_label_id ON job_labels (label_id, job_id);
CREATE TABLE product_labels (
    product_key TEXT NOT NULL,
    label_id    TEXT NOT NULL REFERENCES labels (id) ON DELETE CASCADE,
    PRIMARY KEY (product_key, label_id)
);

-- +goose Down
DROP TABLE product_labels;
DROP TABLE job_labels;
DROP TABLE labels;
