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
			for _, worker := range []bool{false, true} {
				t.Run(fmt.Sprintf("queues=%d after=%v worker=%v", queues, after, worker), func(t *testing.T) {
					args := []any{"farm", "farm", "now"}
					if worker {
						args = append(args, "now", "w", "w", "now")
					}
					for range queues {
						args = append(args, "queue")
					}
					if after {
						args = append(args, 50, 50, "c", "c", "j", 50, "c", "j", 1, 1, "s")
					}
					args = append(args, 64)
					plan := queryPlan(t, db, sqlstore.ReadyStepsQuery(queues, after, worker), args...)
					shown := strings.Join(plan, "\n  ")
					wants := []string{"USING INDEX jobs_lease_order", "SEARCH s USING INDEX steps_job_id (job_id=?)", "tasks_ready_step"}
					if worker {
						// The exclusion test is one primary-key seek per job.
						wants = append(wants, "SEARCH x USING INDEX sqlite_autoindex_job_worker_exclusions_1 (job_id=? AND worker_id=?)")
					}
					for _, want := range wants {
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
}

// TestWorkerOpenTaskQueries_UseWorkerOpenIndex pins that the reads of one
// worker's assigned and running tasks (the commitment every lease request
// reads, the offline reclaim and its job anchors) search tasks_worker_open
// (migration 00051), not tasks_assigned_worker_id, which holds every task the
// worker has ever run.
func TestWorkerOpenTaskQueries_UseWorkerOpenIndex(t *testing.T) {
	db := openTestStoreWB(t).ReadDB()
	const want = "SEARCH tasks USING INDEX tasks_worker_open (assigned_worker_id=?)"
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"commitment", sqlstore.SQLGetWorkerCommitment, []any{"w"}},
		{"in-flight jobs", sqlstore.SQLWorkerInFlightJobIDs, []any{"w"}},
		{"reclaim", sqlstore.SQLReclaimWorkerTasks, []any{"now", "w"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := queryPlan(t, db, tc.query, tc.args...)
			if !slices.Contains(plan, want) {
				t.Errorf("plan has no %q\nplan:\n  %s", want, strings.Join(plan, "\n  "))
			}
		})
	}
}

// TestWorkerCommitmentQuery_SeeksSteps pins that the commitment read reaches
// each open task's step by its primary key, so a lease request never scans
// steps.
func TestWorkerCommitmentQuery_SeeksSteps(t *testing.T) {
	plan := queryPlan(t, openTestStoreWB(t).ReadDB(), sqlstore.SQLGetWorkerCommitment, "w")
	const want = "SEARCH s USING INDEX sqlite_autoindex_steps_1 (id=?)"
	if !slices.Contains(plan, want) {
		t.Errorf("plan has no %q\nplan:\n  %s", want, strings.Join(plan, "\n  "))
	}
}

// TestReadyTasksInStepQuery_UsesReadyStepIndex pins that a page of one step's
// ready tasks at one reservation, undeclared or declared, is read in page order
// from tasks_ready_step, so the LIMIT stops it with no sort, and that a later
// page starts at its cursor in the index rather than reading past every task
// before it.
func TestReadyTasksInStepQuery_UsesReadyStepIndex(t *testing.T) {
	db := openTestStoreWB(t).ReadDB()
	for _, declared := range []bool{false, true} {
		for _, after := range []bool{false, true} {
			for _, worker := range []bool{false, true} {
				t.Run(fmt.Sprintf("declared=%v after=%v worker=%v", declared, after, worker), func(t *testing.T) {
					args := []any{"", "", "now", "step"}
					if declared {
						args = append(args, 2)
					}
					if worker {
						args = append(args, "now", "w")
					}
					want := "SEARCH t USING INDEX tasks_ready_step (step_id=? AND required_cores=?)"
					if after {
						args = append(args, "c", "id")
						want = "SEARCH t USING INDEX tasks_ready_step (step_id=? AND required_cores=? AND (created_at,id)>(?,?))"
					}
					args = append(args, 10)
					plan := queryPlan(t, db, sqlstore.ReadyTasksInStepQuery(declared, after, worker), args...)
					shown := strings.Join(plan, "\n  ")
					if !slices.Contains(plan, want) {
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
}

// TestListProbingJobsQuery_UsesWorkerIndex pins that a worker's probe-state
// exclusions are read through job_worker_exclusions_worker (migration 00053),
// not by reading every exclusion, and that the in-flight test of each is a
// search of tasks_worker_open.
func TestListProbingJobsQuery_UsesWorkerIndex(t *testing.T) {
	db := openTestStoreWB(t).ReadDB()
	plan := queryPlan(t, db, sqlstore.SQLListProbingJobs, "w")
	shown := strings.Join(plan, "\n  ")
	for _, want := range []string{"USING INDEX job_worker_exclusions_worker (worker_id=?", "tasks_worker_open"} {
		if !slices.ContainsFunc(plan, func(row string) bool { return strings.Contains(row, want) }) {
			t.Errorf("plan has no %q\nplan:\n  %s", want, shown)
		}
	}
	for _, row := range plan {
		if strings.HasPrefix(row, "SCAN ") {
			t.Errorf("plan row %q scans\nplan:\n  %s", row, shown)
		}
	}
}

// TestListExclusionsQueries_UseAnIndex pins that a job's exclusions are read
// through the primary key and a worker's through job_worker_exclusions_worker,
// each without scanning a table.
func TestListExclusionsQueries_UseAnIndex(t *testing.T) {
	db := openTestStoreWB(t).ReadDB()
	for _, tc := range []struct {
		name, query, want string
		args              []any
	}{
		{"by job", sqlstore.SQLListJobExclusions, "sqlite_autoindex_job_worker_exclusions_1 (job_id=?", []any{"j"}},
		{"by worker", sqlstore.SQLListWorkerExclusions, "job_worker_exclusions_worker (worker_id=?", []any{"w"}},
		{"by worker since", sqlstore.SQLListWorkerExclusionsSince, "job_worker_exclusions_worker (worker_id=?", []any{"w", "t"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := queryPlan(t, db, tc.query, tc.args...)
			shown := strings.Join(plan, "\n  ")
			if !slices.ContainsFunc(plan, func(row string) bool { return strings.Contains(row, tc.want) }) {
				t.Errorf("plan has no %q\nplan:\n  %s", tc.want, shown)
			}
			for _, row := range plan {
				if strings.HasPrefix(row, "SCAN ") {
					t.Errorf("plan row %q scans\nplan:\n  %s", row, shown)
				}
			}
		})
	}
}
