// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore_test

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// TestListReadySteps_EqualJobCreatedAtPages pins the step cursor's job-ID
// tiebreak: two jobs of one priority created at the same instant, as a coarse
// clock stamps two quick submissions, page in job-ID order with a page of one
// step each, neither repeated nor skipped. Only the SQL stores can be given the
// tie (the fake stamps every row after the one before), so the creation times
// are rewritten in the database.
func TestListReadySteps_EqualJobCreatedAtPages(t *testing.T) {
	stores := map[string]interface {
		store.Store
		WriteDB() *sql.DB
	}{"sqlite": openTestStoreWB(t)}
	if storetest.PostgresEnabled() {
		stores["postgres"] = storetest.Postgres(t)
	}
	for name, st := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := st.CreateFarm(ctx, store.Farm{ID: "tie-farm", Name: "tie-farm"}); err != nil {
				t.Fatalf("CreateFarm: %v", err)
			}
			if _, err := st.CreateQueue(ctx, store.Queue{ID: "tie-queue", FarmID: "tie-farm", Name: "tie-queue"}); err != nil {
				t.Fatalf("CreateQueue: %v", err)
			}
			// The job with the greater ID is submitted first, so creation order
			// cannot stand in for the ID tiebreak.
			const (
				late, early         = "ffffffff-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
				lateStep, earlyStep = "11111111-0000-4000-8000-0000000000a1", "ffffffff-0000-4000-8000-0000000000a2"
			)
			for _, j := range [][2]string{{late, lateStep}, {early, earlyStep}} {
				storetest.NewJob(j[0], "tie-farm", "tie-queue").As(store.JobStatusRunning).
					Step(j[1], store.StepStatusReady).Task(j[1]+"-task", j[1], store.TaskStatusReady).Submit(t, st)
			}
			if _, err := st.WriteDB().ExecContext(ctx, `UPDATE jobs SET created_at = (SELECT MIN(created_at) FROM jobs)`); err != nil {
				t.Fatalf("equalize created_at: %v", err)
			}

			now := time.Now().UTC()
			var (
				got   []string
				after store.ReadyStepCursor
			)
			for range 3 {
				page, err := st.ListReadySteps(ctx, "tie-farm", nil, "", now, after, 1)
				if err != nil {
					t.Fatalf("ListReadySteps: %v", err)
				}
				if len(page) == 0 {
					break
				}
				got = append(got, page[0].Step.ID)
				after = page[len(page)-1].Cursor()
			}
			if want := []string{earlyStep, lateStep}; !slices.Equal(got, want) {
				t.Fatalf("pages of one step = %v, want %v (job-ID order under equal created_at)", got, want)
			}
		})
	}
}
