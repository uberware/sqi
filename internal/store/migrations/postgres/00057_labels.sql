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
    id          TEXT COLLATE "C" NOT NULL PRIMARY KEY,
    name        TEXT COLLATE "C" NOT NULL,
    color       TEXT COLLATE "C" NOT NULL,
    description TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at  ts NOT NULL,
    updated_at  ts NOT NULL
);
CREATE UNIQUE INDEX labels_name_lower_unique ON labels (lower(name));
CREATE TABLE job_labels (
    job_id   TEXT COLLATE "C" NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    label_id TEXT COLLATE "C" NOT NULL REFERENCES labels (id) ON DELETE CASCADE,
    PRIMARY KEY (job_id, label_id)
);
CREATE INDEX job_labels_label_id ON job_labels (label_id, job_id);
CREATE TABLE product_labels (
    product_key TEXT COLLATE "C" NOT NULL,
    label_id    TEXT COLLATE "C" NOT NULL REFERENCES labels (id) ON DELETE CASCADE,
    PRIMARY KEY (product_key, label_id)
);

-- +goose Down
DROP TABLE product_labels;
DROP TABLE job_labels;
DROP TABLE labels;
