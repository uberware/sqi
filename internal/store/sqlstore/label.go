// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
)

const (
	sqlInsertLabel = `
INSERT INTO labels (id, name, color, description, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
RETURNING id, name, color, description, created_at, updated_at`

	sqlGetLabel = `
SELECT id, name, color, description, created_at, updated_at
FROM labels WHERE id = ?`

	// sqlListLabels orders by lower(name), which folds ASCII only on both
	// backends, as labels.name's NOCASE does on SQLite; label names are ASCII.
	sqlListLabels = `
SELECT id, name, color, description, created_at, updated_at
FROM labels ORDER BY lower(name), id`

	sqlUpdateLabel = `
UPDATE labels SET name = ?, color = ?, description = ?, updated_at = ?
WHERE id = ?
RETURNING id, name, color, description, created_at, updated_at`

	sqlDeleteLabel = `DELETE FROM labels WHERE id = ?`

	// sqlLabelUsage counts each label's job links and product links in one
	// statement, so both counts come from one snapshot. A label with neither
	// has no row.
	sqlLabelUsage = `
SELECT label_id, COUNT(*), 0 FROM job_labels GROUP BY label_id
UNION ALL
SELECT label_id, 0, COUNT(*) FROM product_labels GROUP BY label_id`

	// sqlListProductLabels is completed with one placeholder per product key
	// and sqlListProductLabelsTail.
	sqlListProductLabels = `
SELECT pl.product_key, l.id, l.name, l.color, l.description, l.created_at, l.updated_at
FROM product_labels pl JOIN labels l ON l.id = pl.label_id
WHERE pl.product_key IN (`
	sqlListProductLabelsTail = `) ORDER BY pl.product_key, lower(l.name), l.id`

	sqlDeleteProductLabels = `DELETE FROM product_labels WHERE product_key = ?`
	sqlInsertProductLabel  = `INSERT INTO product_labels (product_key, label_id) VALUES (?, ?) ON CONFLICT DO NOTHING`

	// sqlProductLabelNames reads the names of a product's default labels.
	sqlProductLabelNames = `
SELECT l.name FROM product_labels pl JOIN labels l ON l.id = pl.label_id
WHERE pl.product_key = ? ORDER BY lower(l.name), l.id`

	sqlDeleteJobLabels = `DELETE FROM job_labels WHERE job_id = ?`
	sqlInsertJobLabel  = `INSERT INTO job_labels (job_id, label_id) VALUES (?, ?)`

	// sqlListJobLabels is completed with one placeholder per job ID and
	// sqlListJobLabelsTail.
	sqlListJobLabels = `
SELECT jl.job_id, l.id, l.name, l.color, l.description, l.created_at, l.updated_at
FROM job_labels jl JOIN labels l ON l.id = jl.label_id
WHERE jl.job_id IN (`
	sqlListJobLabelsTail = `) ORDER BY jl.job_id, lower(l.name), l.id`

	// sqlJobHasLabel is one ListJobs label filter, completed with
	// Dialect.CIEqual("l.name") and ")", or for an any match with those
	// conditions ORed in parentheses and ")".
	sqlJobHasLabel = ` AND EXISTS (SELECT 1 FROM job_labels jl JOIN labels l ON l.id = jl.label_id WHERE jl.job_id = jobs.id AND `

	// sqlResolveLabels is completed with Dialect.CIEqual("name") once per
	// name, joined by " OR ", then sqlResolveLabelsOrder and, to lock the rows,
	// Dialect.ForShare.
	sqlResolveLabels = `
SELECT id, name, color, description, created_at, updated_at
FROM labels WHERE `
	sqlResolveLabelsOrder = ` ORDER BY lower(name), id`
)

func scanLabel(row scanner) (store.Label, error) { return scanLabelAfter(row) }

// scanLabelAfter scans a row holding the columns lead points to and then a
// label's id, name, color, description, created_at and updated_at.
func scanLabelAfter(row scanner, lead ...any) (store.Label, error) {
	var l store.Label
	var createdAt, updatedAt string
	if err := row.Scan(append(lead, &l.ID, &l.Name, &l.Color, &l.Description, &createdAt, &updatedAt)...); err != nil {
		return store.Label{}, err
	}
	l.CreatedAt = mustTime(createdAt)
	l.UpdatedAt = mustTime(updatedAt)
	return l, nil
}

// queryKeyedLabels runs query, whose rows are a key and then a label's
// columns, and appends each row's label to out[key].
func (s *Store) queryKeyedLabels(ctx context.Context, out map[string][]store.Label, query string, args []any) error {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		l, err := scanLabelAfter(rows, &key)
		if err != nil {
			return mapErr(err)
		}
		out[key] = append(out[key], l)
	}
	return mapErr(rows.Err())
}

// CreateLabel implements [store.LabelStore].
func (s *Store) CreateLabel(ctx context.Context, l store.Label) (store.Label, error) {
	if l.ID == "" {
		l.ID = uuid.NewString()
	}
	now := TimeText(time.Now().UTC())
	out, err := writeRow(ctx, s, "create label", scanLabel, s.stmtInsertLabel,
		l.ID, l.Name, l.Color, l.Description, now, now)
	return out, mapErr(err)
}

// GetLabel implements [store.LabelStore].
func (s *Store) GetLabel(ctx context.Context, id string) (store.Label, error) {
	out, err := scanLabel(s.stmtGetLabel.QueryRowContext(ctx, id))
	return out, mapErr(err)
}

// ListLabels implements [store.LabelStore].
func (s *Store) ListLabels(ctx context.Context) ([]store.Label, error) {
	rows, err := s.stmtListLabels.QueryContext(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []store.Label
	for rows.Next() {
		l, err := scanLabel(rows)
		if err != nil {
			return nil, mapErr(err)
		}
		out = append(out, l)
	}
	return out, mapErr(rows.Err())
}

// UpdateLabel implements [store.LabelStore].
func (s *Store) UpdateLabel(ctx context.Context, l store.Label) (store.Label, error) {
	now := TimeText(time.Now().UTC())
	out, err := writeRow(ctx, s, "update label", scanLabel, s.stmtUpdateLabel,
		l.Name, l.Color, l.Description, now, l.ID)
	return out, mapErr(err)
}

// DeleteLabel implements [store.LabelStore]. The foreign keys remove the
// label's job and product links with it.
func (s *Store) DeleteLabel(ctx context.Context, id string) error {
	res, err := s.execStmt(ctx, "delete label", s.stmtDeleteLabel, id)
	if err != nil {
		return mapErr(err)
	}
	return checkRowsAffected(res)
}

// LabelUsage implements [store.LabelStore].
func (s *Store) LabelUsage(ctx context.Context) (map[string]store.LabelUsage, error) {
	rows, err := s.stmtLabelUsage.QueryContext(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := map[string]store.LabelUsage{}
	for rows.Next() {
		var id string
		var jobs, products int
		if err := rows.Scan(&id, &jobs, &products); err != nil {
			return nil, mapErr(err)
		}
		u := out[id]
		u.Jobs += jobs
		u.Products += products
		out[id] = u
	}
	return out, mapErr(rows.Err())
}

// ListProductLabels implements [store.LabelStore].
func (s *Store) ListProductLabels(ctx context.Context, productNames []string) (map[string][]store.Label, error) {
	out := map[string][]store.Label{}
	keys := make([]any, 0, len(productNames))
	seen := make(map[string]bool, len(productNames))
	for _, n := range productNames {
		k := store.ProductLabelKey(n)
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	// qmarks holds only "?" marks; every key is bound.
	if err := s.queryKeyedLabels(ctx, out, sqlListProductLabels+qmarks(len(keys))+sqlListProductLabelsTail, keys); err != nil {
		return nil, err
	}
	return out, nil
}

// SetProductLabels implements [store.LabelStore]. A product's defaults have no
// row of their own to anchor on (a built-in product is not stored), so it first
// locks the product's key ([Dialect.LockKey]): replaces of one product's
// defaults run one at a time, each DELETE sees the rows the one before it
// committed, and the result is the later set rather than the union of both.
// The labels named are then locked shared by [resolveLabelNamesTx], before the
// product's rows are written.
func (s *Store) SetProductLabels(ctx context.Context, productName string, names []string) ([]store.Label, error) {
	names, err := store.LimitLabelNames(names)
	if err != nil {
		return nil, err
	}
	key := store.ProductLabelKey(productName)
	return inTxValue(ctx, s, "set product labels", func(tx *dbTx) ([]store.Label, txOutcome, error) {
		if err := tx.lockKey(ctx, "product-labels:"+key); err != nil {
			return nil, txRollback, err
		}
		labels, unknown, err := resolveLabelNamesTx(ctx, tx, names, true)
		if err != nil {
			return nil, txRollback, err
		}
		if len(unknown) > 0 {
			return nil, txRollback, &store.UnknownLabelsError{Names: unknown}
		}
		if _, err := tx.ExecContext(ctx, sqlDeleteProductLabels, key); err != nil {
			return nil, txRollback, mapErr(err)
		}
		for _, l := range labels {
			if _, err := tx.ExecContext(ctx, sqlInsertProductLabel, key, l.ID); err != nil {
				return nil, txRollback, mapErr(err)
			}
		}
		return labels, txCommit, nil
	})
}

// resolveLabelNamesTx looks up names in tx, ignoring ASCII case, and returns
// the labels found (empty but not nil when none is), ordered by name ignoring
// case and then ID, and the names that match no label, each once ignoring
// case, in request order. A name that is not a valid label name
// ([store.ValidLabelName]) matches none without a query; callers bound how
// many names they pass.
//
// With lock set, on PostgreSQL the labels found are locked FOR SHARE until tx
// ends, so a label delete waits for tx and tx never links a label a delete has
// removed. Labels are not an anchor: a transaction holding a label row lock (a
// label update or delete, or this lookup) never then waits for a worker, job,
// queue, farm, usage pool or user row; a label delete cascades only into
// job_labels and product_labels. So a caller may hold any anchors when it
// locks labels here, and may take no anchor afterwards.
func resolveLabelNamesTx(ctx context.Context, tx *dbTx, names []string, lock bool) ([]store.Label, []string, error) {
	names = store.DedupeLabelNames(names)
	conds := make([]string, 0, len(names))
	args := make([]any, 0, len(names))
	for _, n := range names {
		if store.ValidLabelName(n) {
			conds = append(conds, tx.d.CIEqual("name"))
			args = append(args, n)
		}
	}
	found := []store.Label{}
	if len(conds) > 0 {
		q := sqlResolveLabels + strings.Join(conds, " OR ") + sqlResolveLabelsOrder
		if lock {
			q += tx.d.ForShare()
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, nil, mapErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanLabel(rows)
			if err != nil {
				return nil, nil, mapErr(err)
			}
			found = append(found, l)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, mapErr(err)
		}
	}
	matched := make(map[string]bool, len(found))
	for _, l := range found {
		matched[store.ASCIIToLower(l.Name)] = true
	}
	var unknown []string
	for _, n := range names {
		if !matched[store.ASCIIToLower(n)] {
			unknown = append(unknown, n)
		}
	}
	return found, unknown, nil
}

// submissionLabelsTx resolves, in tx, the labels a submitted job carries: the
// labels requested and the default labels of product (none for ""), each once
// ignoring case. More than [store.MaxLabelsPerJob] names is
// [store.ErrTooManyLabels], and a requested name that matches no label is an
// [store.UnknownLabelsError]. A default whose label was renamed or deleted
// since the defaults were read is left off: the submitter did not name it.
//
// The defaults are read without the product's key lock, which only orders
// replaces of one product's defaults against each other. With lock set the
// labels are locked as [resolveLabelNamesTx] locks them, so the caller must
// take no anchor afterwards.
func submissionLabelsTx(ctx context.Context, tx *dbTx, requested []string, product string, lock bool) ([]store.Label, error) {
	requested, err := store.LimitLabelNames(requested)
	if err != nil {
		return nil, err
	}
	names := requested
	if product != "" {
		defaults, err := queryIDs(ctx, &tx.dbConn, sqlProductLabelNames, store.ProductLabelKey(product))
		if err != nil {
			return nil, err
		}
		if names, err = store.LimitLabelNames(append(slices.Clone(requested), defaults...)); err != nil {
			return nil, err
		}
	}
	found, unknown, err := resolveLabelNamesTx(ctx, tx, names, lock)
	if err != nil {
		return nil, err
	}
	asked := make(map[string]bool, len(requested))
	for _, n := range requested {
		asked[store.ASCIIToLower(n)] = true
	}
	var refused []string
	for _, n := range unknown {
		if asked[store.ASCIIToLower(n)] {
			refused = append(refused, n)
		}
	}
	if len(refused) > 0 {
		return nil, &store.UnknownLabelsError{Names: refused}
	}
	return found, nil
}

// linkJobLabelsTx links job jobID to each of labels in tx.
func linkJobLabelsTx(ctx context.Context, tx *dbTx, jobID string, labels []store.Label) error {
	for _, l := range labels {
		if _, err := tx.ExecContext(ctx, sqlInsertJobLabel, jobID, l.ID); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

// SetJobLabels implements [store.LabelStore]. It locks the job's anchor first,
// then the labels named ([resolveLabelNamesTx]), so labels are locked after
// the only anchor it takes. Like a job's note, its labels annotate the job:
// updated_at is left as it is.
func (s *Store) SetJobLabels(ctx context.Context, jobID string, names []string) (store.Job, error) {
	names, err := store.LimitLabelNames(names)
	if err != nil {
		return store.Job{}, err
	}
	return inTxValue(ctx, s, "set job labels", func(tx *dbTx) (store.Job, txOutcome, error) {
		if err := tx.lockAnchors(ctx, jobAnchor(jobID)); err != nil {
			return store.Job{}, txRollback, err
		}
		job, err := scanJob(tx.QueryRowContext(ctx, sqlGetJob, jobID))
		if err != nil {
			return store.Job{}, txRollback, mapErr(err)
		}
		labels, unknown, err := resolveLabelNamesTx(ctx, tx, names, true)
		if err != nil {
			return store.Job{}, txRollback, err
		}
		if len(unknown) > 0 {
			return store.Job{}, txRollback, &store.UnknownLabelsError{Names: unknown}
		}
		if _, err := tx.ExecContext(ctx, sqlDeleteJobLabels, jobID); err != nil {
			return store.Job{}, txRollback, mapErr(err)
		}
		if err := linkJobLabelsTx(ctx, tx, jobID, labels); err != nil {
			return store.Job{}, txRollback, err
		}
		job.Labels = labels
		return job, txCommit, nil
	})
}

// ListJobLabels implements [store.LabelStore].
func (s *Store) ListJobLabels(ctx context.Context, jobIDs []string) (map[string][]store.Label, error) {
	out := map[string][]store.Label{}
	if err := s.queryJobLabels(ctx, out, jobIDs); err != nil {
		return nil, err
	}
	return out, nil
}

// queryJobLabels appends the labels each of jobIDs carries to out[jobID]
// with one query, run only when there are IDs.
func (s *Store) queryJobLabels(ctx context.Context, out map[string][]store.Label, jobIDs []string) error {
	if len(jobIDs) == 0 {
		return nil
	}
	// qmarks holds only "?" marks; every ID is bound.
	return s.queryKeyedLabels(ctx, out, sqlListJobLabels+qmarks(len(jobIDs))+sqlListJobLabelsTail, stringArgs(jobIDs))
}

// fillJobLabels sets the Labels of each of jobs from one query, to an empty
// slice for a job that carries none.
func (s *Store) fillJobLabels(ctx context.Context, jobs []store.Job) error {
	ids := make([]string, len(jobs))
	byJob := make(map[string][]store.Label, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
		byJob[j.ID] = []store.Label{}
	}
	if err := s.queryJobLabels(ctx, byJob, ids); err != nil {
		return err
	}
	for i := range jobs {
		jobs[i].Labels = byJob[jobs[i].ID]
	}
	return nil
}
