// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/store/sqlstore"
)

// TestReadyStepsQuery_WalksLeaseOrder pins the cost of the lease walk's step
// page on SQLite (migration 00051): the leasable jobs are read in the lease's
// order through jobs_lease_order, each job's steps by an equality search
// (sorted job by job), and each step's reservation bounds and ready-task test
// are index searches, so the LIMIT ends the read at the page instead of after
// every ready task of the farm is grouped and sorted. A queue filter must not
// move the read onto jobs_queue_id, which would read every job of the queues,
// terminal ones included, and sort them.
func TestReadyStepsQuery_WalksLeaseOrder(t *testing.T) {
	db := openTestStoreWB(t).ReadDB()
	for _, queues := range []int{0, 2} {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("queues=%d after=%v", queues, after), func(t *testing.T) {
				args := []any{"farm", "farm", "now"}
				for range queues {
					args = append(args, "queue")
				}
				if after {
					args = append(args, 50, 50, "c", "c", "j", 50, "c", "j", 1, 1, "s")
				}
				args = append(args, 64)
				plan := queryPlan(t, db, sqlstore.ReadyStepsQuery(queues, after), args...)
				shown := strings.Join(plan, "\n  ")
				for _, want := range []string{"USING INDEX jobs_lease_order", "SEARCH s USING INDEX steps_job_id (job_id=?)", "tasks_ready_step"} {
					if !slices.ContainsFunc(plan, func(row string) bool { return strings.Contains(row, want) }) {
						t.Errorf("plan has no %q\nplan:\n  %s", want, shown)
					}
				}
				for _, row := range plan {
					if strings.HasPrefix(row, "SCAN ") && !strings.Contains(row, "jobs_lease_order") ||
						strings.Contains(row, "jobs_queue_id") || row == "USE TEMP B-TREE FOR ORDER BY" {
						t.Errorf("plan row %q reads or sorts more than the page\nplan:\n  %s", row, shown)
					}
				}
			})
		}
	}
}

// TestReadyTasksInStepQuery_UsesReadyStepIndex pins that a page of one step's
// ready tasks at one reservation, undeclared or declared, is read in page order
// from tasks_ready_step, so the LIMIT stops it with no sort.
func TestReadyTasksInStepQuery_UsesReadyStepIndex(t *testing.T) {
	db := openTestStoreWB(t).ReadDB()
	for _, declared := range []bool{false, true} {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("declared=%v after=%v", declared, after), func(t *testing.T) {
				args := []any{"", "", "now", "step"}
				if declared {
					args = append(args, 2)
				}
				if after {
					args = append(args, "c", "c", "id")
				}
				args = append(args, 10)
				plan := queryPlan(t, db, sqlstore.ReadyTasksInStepQuery(declared, after), args...)
				shown := strings.Join(plan, "\n  ")
				if want := "SEARCH t USING INDEX tasks_ready_step (step_id=? AND required_cores=?"; !slices.ContainsFunc(plan, func(row string) bool {
					return strings.HasPrefix(row, want)
				}) {
					t.Errorf("plan has no %q\nplan:\n  %s", want, shown)
				}
				for _, row := range plan {
					if strings.HasPrefix(row, "USE TEMP B-TREE") || strings.HasPrefix(row, "SCAN ") {
						t.Errorf("plan row %q sorts or scans\nplan:\n  %s", row, shown)
					}
				}
			})
		}
	}
}
