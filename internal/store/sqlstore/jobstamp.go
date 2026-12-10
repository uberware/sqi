// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// errJobNotAnchored marks a job stamp asked for in a transaction that does not
// hold the job's row exclusively. It is a programming error: without the lock,
// two writers could read the same previous stamp and store them out of order.
var errJobNotAnchored = errors.New("store: job stamped without its row locked exclusively")

// sqlJobUpdatedAt reads the stamp a job's next write must pass.
const sqlJobUpdatedAt = `SELECT updated_at FROM jobs WHERE id = ?`

// stampJobTx returns the updated_at a write to job jobID binds: now, or the
// row's stored stamp plus a nanosecond when now is not after it. Every write
// to a job's updated_at binds this value, so the column strictly increases
// per job in commit order, even when a caller's now was taken before another
// writer's that commits first. tx must hold the job's anchor exclusively
// ([jobAnchor]), which orders it against every other job writer; otherwise
// stampJobTx returns an error wrapping [errJobNotAnchored]. A job that is gone
// is [store.ErrNotFound].
func stampJobTx(ctx context.Context, tx *dbTx, jobID string, now time.Time) (string, error) {
	if !tx.holds(jobAnchor(jobID)) {
		return "", fmt.Errorf("%w: job %s", errJobNotAnchored, jobID)
	}
	var prevText string
	if err := tx.QueryRowContext(ctx, sqlJobUpdatedAt, jobID).Scan(&prevText); err != nil {
		return "", mapErr(err)
	}
	prev, err := textToTime(prevText)
	if err != nil {
		return "", fmt.Errorf("store: read job %s updated_at: %w", jobID, err)
	}
	now = now.UTC()
	if !now.After(prev) {
		now = prev.Add(time.Nanosecond)
	}
	return TimeText(now), nil
}
