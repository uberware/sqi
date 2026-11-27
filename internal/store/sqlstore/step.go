// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"

	"github.com/uberware/sqi/internal/store"
)

// stepCols lists every column returned by step queries.
// host_requirements is stored as a JSON object (see [store.StepHostRequirements]).
// compute_location is a plain TEXT mirror of the computelocation attribute for
// SQL-level pre-filtering in the scheduler assignment loop.
const stepCols = `
	id, job_id, name, depends_on, step_order, status,
	host_requirements, compute_location, created_at, updated_at`

// stepColsS is stepCols qualified by the alias s, for queries that join steps.
const stepColsS = `
	s.id, s.job_id, s.name, s.depends_on, s.step_order, s.status,
	s.host_requirements, s.compute_location, s.created_at, s.updated_at`

const (
	sqlInsertStep = `
INSERT INTO steps (
	id, job_id, name, depends_on, step_order, status,
	host_requirements, compute_location, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING ` + stepCols

	sqlGetStep = `SELECT ` + stepCols + ` FROM steps WHERE id = ?`

	sqlListSteps = `SELECT ` + stepCols + `
FROM steps WHERE job_id = ?
ORDER BY step_order ASC`
)

// stepRow holds the raw values of one steps row, in stepCols order, so a
// wider query can scan them alongside its own columns and decode them with
// the same code as [scanStep].
type stepRow struct {
	step                                                     store.Step
	dependsOnJSON, hostReqJSON, status, createdAt, updatedAt string
}

// dest lists the scan targets for stepCols.
func (r *stepRow) dest() []any {
	return []any{
		&r.step.ID, &r.step.JobID, &r.step.Name, &r.dependsOnJSON,
		&r.step.StepOrder, &r.status,
		&r.hostReqJSON, &r.step.ComputeLocation,
		&r.createdAt, &r.updatedAt,
	}
}

// decode turns the scanned values into a step.
func (r *stepRow) decode() (store.Step, error) {
	step := r.step
	step.Status = store.StepStatus(r.status)
	step.CreatedAt = mustTime(r.createdAt)
	step.UpdatedAt = mustTime(r.updatedAt)

	deps, err := unmarshalJSON(r.dependsOnJSON, []string{})
	if err != nil {
		return store.Step{}, err
	}
	step.DependsOn = deps

	// host_requirements is stored as JSON; "null" → nil pointer.
	hr, err := unmarshalJSON(r.hostReqJSON, (*store.StepHostRequirements)(nil))
	if err != nil {
		return store.Step{}, err
	}
	step.HostRequirements = hr

	return step, nil
}

func scanStep(row scanner) (store.Step, error) {
	var r stepRow
	if err := row.Scan(r.dest()...); err != nil {
		return store.Step{}, err
	}
	return r.decode()
}

// GetStep implements [store.StepStore].
func (s *Store) GetStep(ctx context.Context, id string) (store.Step, error) {
	row := s.stmtGetStep.QueryRowContext(ctx, id)
	out, err := scanStep(row)
	return out, mapErr(err)
}

// ListSteps implements [store.StepStore].
func (s *Store) ListSteps(ctx context.Context, jobID string) ([]store.Step, error) {
	rows, err := s.stmtListSteps.QueryContext(ctx, jobID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var steps []store.Step
	for rows.Next() {
		step, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	return steps, rows.Err()
}
