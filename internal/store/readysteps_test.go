// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// seedStepTasks submits a running job holding one ready step whose tasks have
// the given reservations (0 = undeclared), and returns the step ID and the
// task IDs in creation order.
func seedStepTasks(t *testing.T, st store.Store, farmID, queueID string, cores []int) (stepID string, taskIDs []string) {
	t.Helper()
	stepID = uuid.NewString()
	seed := storetest.NewJob(uuid.NewString(), farmID, queueID).As(store.JobStatusRunning).Step(stepID, store.StepStatusReady)
	for _, c := range cores {
		task := store.Task{ID: uuid.NewString(), StepID: stepID, Status: store.TaskStatusReady}
		if c > 0 {
			task.RequiredCores = new(c)
		}
		seed.TaskRow(task)
		taskIDs = append(taskIDs, task.ID)
	}
	seed.Submit(t, st)
	return stepID, taskIDs
}

func stepIDsOf(rows []store.ReadyStep) []string {
	return project(rows, func(r store.ReadyStep) string { return r.Step.ID })
}

// countSteps returns the number of steps rows holds; a step's rows are
// adjacent.
func countSteps(rows []store.ReadyStep) int {
	n := 0
	for i, r := range rows {
		if i == 0 || rows[i-1].Step.ID != r.Step.ID {
			n++
		}
	}
	return n
}

// readySteps pages ListReadySteps to the end, limit steps a page, as the lease
// walk does, and returns every row.
func readySteps(t *testing.T, st store.Store, farmID string, queueIDs []string, now time.Time, limit int) []store.ReadyStep {
	t.Helper()
	var (
		out   []store.ReadyStep
		after store.ReadyStepCursor
	)
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("paging did not terminate")
		}
		page, err := st.ListReadySteps(t.Context(), farmID, queueIDs, "", now, after, limit)
		if err != nil {
			t.Fatalf("ListReadySteps: %v", err)
		}
		if n := countSteps(page); n > limit {
			t.Fatalf("page holds %d steps, limit %d", n, limit)
		}
		if len(out) > 0 && len(page) > 0 && out[len(out)-1].Step.ID == page[0].Step.ID {
			t.Fatalf("step %s split across pages", page[0].Step.ID)
		}
		out = append(out, page...)
		if countSteps(page) < limit {
			return out
		}
		after = page[len(page)-1].Cursor()
	}
}

// demandOf reads ListReadyStepDemand for farmID.
func demandOf(t *testing.T, st store.Store, farmID string, now time.Time) []store.StepDemand {
	t.Helper()
	rows, err := st.ListReadyStepDemand(t.Context(), farmID, now)
	if err != nil {
		t.Fatalf("ListReadyStepDemand: %v", err)
	}
	return rows
}

func TestListReadySteps_Order(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "order-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID

			// Every ID is chosen so that its order contradicts the wanted one,
			// so the ID tiebreakers cannot stand in for a dropped sort key.
			// Job 3 (priority 0) is submitted first, so priority has to
			// override creation order. Job 1 (priority 10, two steps) precedes
			// job 2 (priority 10) by submission time, with the greater ID.
			// Job 1's step 0 has a greater ID than its step 1. A pause between
			// submissions keeps the jobs' creation times apart on a coarse
			// clock.
			const (
				job3, job1, job2 = "00000000-0000-4000-8000-000000000003", "ffffffff-0000-4000-8000-000000000001", "88888888-0000-4000-8000-000000000002"
				step0, step1     = "ffffffff-0000-4000-8000-0000000000a0", "11111111-0000-4000-8000-0000000000a1"
				mid, low         = "22222222-0000-4000-8000-0000000000b0", "00000000-0000-4000-8000-0000000000c0"
			)
			submit := func(jobID string, priority int, steps ...string) {
				job := storetest.NewJob(jobID, farm.ID, q).As(store.JobStatusRunning)
				job.Sub.Job.Priority = priority
				for _, id := range steps {
					job.Step(id, store.StepStatusReady).Task(uuid.NewString(), id, store.TaskStatusReady)
				}
				job.Submit(t, st)
				time.Sleep(20 * time.Millisecond)
			}
			submit(job3, 0, low)
			submit(job1, 10, step0, step1)
			submit(job2, 10, mid)

			now := time.Now().UTC()
			want := []string{step0, step1, mid, low}
			// Every page size reads the same order: one page, a page per step,
			// and pages that end inside a job and between jobs.
			for _, limit := range []int{100, 1, 2, 3} {
				if ids := stepIDsOf(readySteps(t, st, farm.ID, nil, now, limit)); !slices.Equal(ids, want) {
					t.Fatalf("limit %d: step order = %v, want %v", limit, ids, want)
				}
			}
			if ids := project(demandOf(t, st, farm.ID, now), func(d store.StepDemand) string { return d.Step.ID }); !slices.Equal(ids, want) {
				t.Fatalf("demand step order = %v, want %v", ids, want)
			}
		})
	}
}

func TestListReadySteps_Pages(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "pages-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			mixed, _ := seedStepTasks(t, st, farm.ID, q, []int{0, 2, 4})
			time.Sleep(20 * time.Millisecond)
			plain, _ := seedStepTasks(t, st, farm.ID, q, []int{1})
			now := time.Now().UTC()

			// A limit counts steps, not rows: the mixed step's three rows are
			// one step's, so a page of one holds them all.
			page, err := st.ListReadySteps(t.Context(), farm.ID, nil, "", now, store.ReadyStepCursor{}, 1)
			if err != nil {
				t.Fatalf("ListReadySteps: %v", err)
			}
			if ids := stepIDsOf(page); !slices.Equal(ids, []string{mixed, mixed, mixed}) {
				t.Fatalf("first page = %v, want the mixed step's three rows", ids)
			}
			next, err := st.ListReadySteps(t.Context(), farm.ID, nil, "", now, page[len(page)-1].Cursor(), 1)
			if err != nil {
				t.Fatalf("ListReadySteps: %v", err)
			}
			if ids := stepIDsOf(next); !slices.Equal(ids, []string{plain}) {
				t.Fatalf("second page = %v, want %s", ids, plain)
			}
			last, err := st.ListReadySteps(t.Context(), farm.ID, nil, "", now, next[0].Cursor(), 1)
			if err != nil || len(last) != 0 {
				t.Fatalf("after the last step = %v, %v; want none", stepIDsOf(last), err)
			}
			if none, err := st.ListReadySteps(t.Context(), farm.ID, nil, "", now, store.ReadyStepCursor{}, 0); err != nil || len(none) != 0 {
				t.Fatalf("limit 0 = %v, %v; want none", stepIDsOf(none), err)
			}
		})
	}
}

func TestListReadySteps_GroupsByReservation(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "group-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			stepID, _ := seedStepTasks(t, st, farm.ID, q, []int{0, 2, 0, 2, 2})
			now := time.Now().UTC()

			rows := readySteps(t, st, farm.ID, nil, now, 10)
			if ids := stepIDsOf(rows); !slices.Equal(ids, []string{stepID, stepID}) {
				t.Fatalf("rows for steps %v, want two for %s", ids, stepID)
			}
			if cores := project(rows, func(r store.ReadyStep) int { return r.RequiredCores }); !slices.Equal(cores, []int{0, 2}) {
				t.Fatalf("reservations = %v, want [0 2] (ascending)", cores)
			}

			type row struct{ Cores, Ready int }
			got := project(demandOf(t, st, farm.ID, now), func(d store.StepDemand) row { return row{d.RequiredCores, d.Ready} })
			if want := []row{{0, 2}, {2, 3}}; !slices.Equal(got, want) {
				t.Fatalf("demand = %+v, want %+v (required_cores ascending)", got, want)
			}
		})
	}
}

// TestListReadySteps_ReservationsFollowBackoff pins that a step's reservations
// are those of its leasable tasks: one whose every task is backing off is not
// listed, whether the others share a reservation or not, and a step whose ready
// tasks share one reservation lists it whatever their backoff.
func TestListReadySteps_ReservationsFollowBackoff(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "backoff-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			now := time.Now().UTC()
			future := now.Add(time.Hour)

			// seedTask is one task's reservation (0 = undeclared) and whether
			// it is backing off.
			type seedTask struct {
				cores   int
				backoff bool
			}
			cases := []struct {
				name  string
				tasks []seedTask
				want  []int
			}{
				{"the backing-off reservation is dropped", []seedTask{{2, false}, {4, true}}, []int{2}},
				{"the backing-off undeclared tasks are dropped", []seedTask{{0, true}, {2, false}}, []int{2}},
				{"a shared reservation with some tasks backing off", []seedTask{{2, true}, {2, false}}, []int{2}},
				{"undeclared beside declared", []seedTask{{0, false}, {3, false}}, []int{0, 3}},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					stepID := uuid.NewString()
					seed := storetest.NewJob(uuid.NewString(), farm.ID, q).As(store.JobStatusRunning).Step(stepID, store.StepStatusReady)
					for _, task := range tc.tasks {
						row := store.Task{ID: uuid.NewString(), StepID: stepID, Status: store.TaskStatusReady}
						if task.cores > 0 {
							row.RequiredCores = new(task.cores)
						}
						if task.backoff {
							row.RetryAfter = &future
						}
						seed.TaskRow(row)
					}
					seed.Submit(t, st)

					var cores []int
					for _, r := range readySteps(t, st, farm.ID, nil, now, 100) {
						if r.Step.ID == stepID {
							cores = append(cores, r.RequiredCores)
						}
					}
					if !slices.Equal(cores, tc.want) {
						t.Fatalf("reservations = %v, want %v", cores, tc.want)
					}
				})
			}
		})
	}
}

func TestListReadySteps_Eligibility(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farmA := mustCreateFarm(t, st, "elig-a")
			farmB := mustCreateFarm(t, st, "elig-b")
			qa := mustCreateQueue(t, st, store.Queue{FarmID: farmA.ID, Name: uuid.NewString()}).ID
			qb := mustCreateQueue(t, st, store.Queue{FarmID: farmB.ID, Name: uuid.NewString()}).ID
			paused := mustCreateQueue(t, st, store.Queue{FarmID: farmA.ID, Name: uuid.NewString(), Paused: true}).ID

			now := time.Now().UTC()
			future := now.Add(time.Hour)

			stepA, _ := seedStepTasks(t, st, farmA.ID, qa, []int{0})
			stepB, _ := seedStepTasks(t, st, farmB.ID, qb, []int{0})

			// Excluded: every task backing off, a paused queue, a paused job
			// and a terminal job.
			backoff := uuid.NewString()
			bo := storetest.NewJob(uuid.NewString(), farmA.ID, qa).As(store.JobStatusRunning).Step(backoff, store.StepStatusReady)
			bo.TaskRow(store.Task{ID: uuid.NewString(), StepID: backoff, Status: store.TaskStatusReady, RetryAfter: &future})
			bo.Submit(t, st)
			seedStepTasks(t, st, farmA.ID, paused, []int{0})
			for _, js := range []store.JobStatus{store.JobStatusPaused, store.JobStatusCompleted} {
				sid := uuid.NewString()
				storetest.NewJob(uuid.NewString(), farmA.ID, qa).As(js).Task(uuid.NewString(), sid, store.TaskStatusReady).Submit(t, st)
			}

			cases := []struct {
				name   string
				farmID string
				queues []string
				want   []string
			}{
				{"a farm sees its own work only", farmA.ID, nil, []string{stepA}},
				{"the other farm", farmB.ID, nil, []string{stepB}},
				{"no farm sees every farm", "", nil, []string{stepA, stepB}},
				{"a queue list narrows", "", []string{qb}, []string{stepB}},
				{"a queue list of another farm in this farm", farmA.ID, []string{qb}, nil},
				{"the paused queue is excluded even when listed", farmA.ID, []string{paused}, nil},
				{"an unknown queue matches nothing", farmA.ID, []string{uuid.NewString()}, nil},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ids := stepIDsOf(readySteps(t, st, tc.farmID, tc.queues, now, 100))
					slices.Sort(ids)
					want := slices.Clone(tc.want)
					slices.Sort(want)
					if !slices.Equal(ids, want) {
						t.Fatalf("steps = %v, want %v", ids, want)
					}
				})
			}

			demand := project(demandOf(t, st, farmA.ID, now), func(d store.StepDemand) string { return d.Step.ID })
			if !slices.Equal(demand, []string{stepA}) {
				t.Fatalf("demand steps = %v, want [%s]", demand, stepA)
			}
		})
	}
}

func TestListReadyStepDemand_MatchesCountByQueue(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "count-farm")
			q1 := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			q2 := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			seedStepTasks(t, st, farm.ID, q1, []int{0, 0, 4})
			seedStepTasks(t, st, farm.ID, q1, []int{1})
			seedStepTasks(t, st, farm.ID, q2, []int{0, 2})

			now := time.Now().UTC()
			sum := map[string]int{}
			for _, r := range demandOf(t, st, farm.ID, now) {
				sum[r.QueueID] += r.Ready
			}
			byQueue, err := st.CountReadyTasksByQueue(t.Context(), farm.ID, now)
			if err != nil {
				t.Fatalf("CountReadyTasksByQueue: %v", err)
			}
			want := store.ReadyByQueue(byQueue)
			if len(sum) != len(want) || sum[q1] != want[q1] || sum[q2] != want[q2] || want[q1] != 4 || want[q2] != 2 {
				t.Fatalf("summed Ready = %v, CountReadyTasksByQueue = %v", sum, want)
			}
		})
	}
}

func TestListReadySteps_CarriesJobAndStep(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "carry-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID

			stepID := uuid.NewString()
			seed := storetest.NewJob(uuid.NewString(), farm.ID, q).As(store.JobStatusRunning)
			seed.Sub.Job.Priority = 70
			seed.Sub.Job.DeclaredExtensions, seed.Sub.Job.ExtensionsRecorded = []string{"EXPR"}, true
			seed.StepRow(store.Step{
				ID: stepID, StepOrder: 3, Status: store.StepStatusReady, ComputeLocation: "onprem",
				DependsOn:        []string{"upstream"},
				HostRequirements: &store.StepHostRequirements{UsagePools: []string{"license"}},
			})
			seed.Task(uuid.NewString(), stepID, store.TaskStatusReady)
			job := seed.Submit(t, st).Job
			now := time.Now().UTC()

			got := readySteps(t, st, farm.ID, nil, now, 10)
			demand := demandOf(t, st, farm.ID, now)
			if len(got) != 1 || len(demand) != 1 {
				t.Fatalf("ListReadySteps = %d rows, ListReadyStepDemand = %d; want one each", len(got), len(demand))
			}
			for name, r := range map[string]store.ReadyStep{"ListReadySteps": got[0], "ListReadyStepDemand": demand[0].ReadyStep} {
				if r.Step.JobID != job.ID || r.FarmID != farm.ID || r.QueueID != q {
					t.Errorf("%s: job ids = %s/%s/%s, want %s/%s/%s", name, r.Step.JobID, r.FarmID, r.QueueID, job.ID, farm.ID, q)
				}
				if r.JobPriority != 70 || !r.JobCreatedAt.Equal(job.CreatedAt) {
					t.Errorf("%s: job order keys = %d/%v, want 70/%v", name, r.JobPriority, r.JobCreatedAt, job.CreatedAt)
				}
				if !r.ExtensionsRecorded || !slices.Equal(r.DeclaredExtensions, []string{"EXPR"}) {
					t.Errorf("%s: extensions = %v recorded=%v, want [EXPR] true", name, r.DeclaredExtensions, r.ExtensionsRecorded)
				}
				if r.Step.ID != stepID || r.Step.JobID != job.ID || r.Step.StepOrder != 3 || r.Step.ComputeLocation != "onprem" ||
					r.Step.Status != store.StepStatusReady || !slices.Equal(r.Step.DependsOn, []string{"upstream"}) {
					t.Errorf("%s: step = %+v", name, r.Step)
				}
				if hr := r.Step.HostRequirements; hr == nil || !slices.Equal(hr.UsagePools, []string{"license"}) {
					t.Errorf("%s: host requirements = %+v, want usage pool license", name, hr)
				}
				if r.Step.CreatedAt.IsZero() {
					t.Errorf("%s: step CreatedAt not decoded", name)
				}
			}
		})
	}
}

func TestListReadySteps_UnrecordedExtensions(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "unrec-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			seedStepTasks(t, st, farm.ID, q, []int{0})
			got := readySteps(t, st, farm.ID, nil, time.Now().UTC(), 10)
			if len(got) != 1 {
				t.Fatalf("ListReadySteps = %+v; want one row", got)
			}
			if got[0].ExtensionsRecorded || len(got[0].DeclaredExtensions) != 0 {
				t.Fatalf("extensions = %v recorded=%v, want unrecorded", got[0].DeclaredExtensions, got[0].ExtensionsRecorded)
			}
		})
	}
}

func TestListReadyTasksInStep_Pages(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "page-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			// Interleave reservations so a page must skip the other ones.
			stepID, ids := seedStepTasks(t, st, farm.ID, q, []int{2, 0, 2, 4, 2, 2, 0, 2})
			var at2 []string
			for i, c := range []int{2, 0, 2, 4, 2, 2, 0, 2} {
				if c == 2 {
					at2 = append(at2, ids[i])
				}
			}

			now := time.Now().UTC()
			var got []string
			var cursor store.TaskCursor
			for pages := 0; ; pages++ {
				if pages > 10 {
					t.Fatal("paging did not terminate")
				}
				page, err := st.ListReadyTasksInStep(t.Context(), stepID, 2, "", now, cursor, 2)
				if err != nil {
					t.Fatalf("ListReadyTasksInStep: %v", err)
				}
				if len(page) == 0 {
					break
				}
				for _, task := range page {
					if task.RequiredCores == nil || *task.RequiredCores != 2 || task.StepID != stepID {
						t.Fatalf("page holds a task outside the reservation: %+v", task)
					}
					got = append(got, task.ID)
				}
				last := page[len(page)-1]
				cursor = store.TaskCursor{CreatedAt: last.CreatedAt, ID: last.ID}
			}
			if !slices.Equal(got, at2) {
				t.Fatalf("paged %v, want %v", got, at2)
			}

			undeclared, err := st.ListReadyTasksInStep(t.Context(), stepID, 0, "", now, store.TaskCursor{}, 100)
			if err != nil {
				t.Fatalf("ListReadyTasksInStep(0): %v", err)
			}
			if gotIDs, want := project(undeclared, func(x store.Task) string { return x.ID }), []string{ids[1], ids[6]}; !slices.Equal(gotIDs, want) {
				t.Fatalf("requiredCores 0 = %v, want %v", gotIDs, want)
			}
		})
	}
}

func TestListReadyTasksInStep_Eligibility(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "pageelig-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			now := time.Now().UTC()
			future := now.Add(time.Hour)

			stepID := uuid.NewString()
			seed := storetest.NewJob(uuid.NewString(), farm.ID, q).As(store.JobStatusRunning).Step(stepID, store.StepStatusReady)
			ready, backoff := uuid.NewString(), uuid.NewString()
			seed.TaskRow(store.Task{ID: backoff, StepID: stepID, Status: store.TaskStatusReady, RetryAfter: &future})
			seed.Task(ready, stepID, store.TaskStatusReady)
			seed.Submit(t, st)

			got, err := st.ListReadyTasksInStep(t.Context(), stepID, 0, "", now, store.TaskCursor{}, 10)
			if err != nil {
				t.Fatalf("ListReadyTasksInStep: %v", err)
			}
			if ids := project(got, func(x store.Task) string { return x.ID }); !slices.Equal(ids, []string{ready}) {
				t.Fatalf("tasks = %v, want only %s (the other is backing off)", ids, ready)
			}

			pausedStep := uuid.NewString()
			pj := storetest.NewJob(uuid.NewString(), farm.ID, q).As(store.JobStatusPaused)
			pj.Task(uuid.NewString(), pausedStep, store.TaskStatusReady)
			pj.Submit(t, st)
			got, err = st.ListReadyTasksInStep(t.Context(), pausedStep, 0, "", now, store.TaskCursor{}, 10)
			if err != nil || len(got) != 0 {
				t.Fatalf("paused job: tasks = %v, err = %v; want none", got, err)
			}
		})
	}
}

// avoidTask leases taskID to workerID, fails the attempt and requeues the
// task, backed off until a minute before now and avoiding workerID until
// until: a task workerID failed, as a worker-fault retry leaves it.
func avoidTask(t *testing.T, st store.Store, taskID, workerID string, now, until time.Time) {
	t.Helper()
	a := storetest.Lease(t, st, store.LeaseRequest{TaskID: taskID, WorkerID: workerID})
	if _, _, first, err := st.RecordTaskFailure(t.Context(), a.ID, taskID, nil, "", "boom", now); err != nil || !first {
		t.Fatalf("RecordTaskFailure %s = (first %v, %v), want the first close", taskID, first, err)
	}
	if ok, err := st.RequeueTaskForRetry(t.Context(), taskID, a.ID, now.Add(-time.Minute), until, now); err != nil || !ok {
		t.Fatalf("RequeueTaskForRetry %s = (%v, %v), want requeued", taskID, ok, err)
	}
}

// readyStepsFor reads the first page of limit steps for workerID.
func readyStepsFor(t *testing.T, st store.Store, farmID, workerID string, now time.Time, limit int) []store.ReadyStep {
	t.Helper()
	page, err := st.ListReadySteps(t.Context(), farmID, nil, workerID, now, store.ReadyStepCursor{}, limit)
	if err != nil {
		t.Fatalf("ListReadySteps(%q): %v", workerID, err)
	}
	return page
}

// TestListReadySteps_WorkerExclusion: a job that excludes a worker is not
// listed for it, however many steps it holds, so the walk reaches the work
// behind it on its first page.
func TestListReadySteps_WorkerExclusion(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "excl-walk-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			hi := storetest.NewJob(uuid.NewString(), farm.ID, q).As(store.JobStatusRunning)
			hi.Sub.Job.Priority = 100
			for range 70 {
				id := uuid.NewString()
				hi.Step(id, store.StepStatusReady).Task(uuid.NewString(), id, store.TaskStatusReady)
			}
			hi.Submit(t, st)
			lo := storetest.NewJob(uuid.NewString(), farm.ID, q).As(store.JobStatusRunning)
			lo.Sub.Job.Priority = 0
			loStep := uuid.NewString()
			lo.Step(loStep, store.StepStatusReady).Task(uuid.NewString(), loStep, store.TaskStatusReady)
			lo.Submit(t, st)

			now := time.Now().UTC()
			for range 2 {
				recordFailure(t, st, hi.Sub.Job.ID, "w1", false, exclusionPolicy, now)
			}

			if got := stepIDsOf(readyStepsFor(t, st, farm.ID, "w1", now, 64)); !slices.Equal(got, []string{loStep}) {
				t.Fatalf("w1's first page = %d steps (%v), want only the low-priority step %s", len(got), got, loStep)
			}
			w2 := readyStepsFor(t, st, farm.ID, "w2", now, 64)
			if len(w2) != 64 || slices.ContainsFunc(w2, func(r store.ReadyStep) bool { return r.Step.JobID != hi.Sub.Job.ID }) {
				t.Fatalf("w2's first page = %d rows, want 64 steps of the excluding job", len(w2))
			}
			if unfiltered := stepIDsOf(readyStepsFor(t, st, farm.ID, "", now, 64)); !slices.Equal(unfiltered, stepIDsOf(w2)) {
				t.Fatalf(`"" first page differs from w2's`)
			}
			// Once the exclusion ends the job is listed for w1 again.
			if got := readyStepsFor(t, st, farm.ID, "w1", now.Add(11*time.Minute), 64); len(got) != 64 || got[0].Step.JobID != hi.Sub.Job.ID {
				t.Fatalf("w1's first page after the exclusion = %d rows, want 64 steps of the job", len(got))
			}
		})
	}
}

// TestListReadySteps_AvoidedStepNotListed: a step whose only ready tasks avoid
// a worker is not listed for it while the avoidance lasts, and a step with
// several reservations lists for it only those it still has a task at.
func TestListReadySteps_AvoidedStepNotListed(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "avoid-walk-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			now := time.Now().UTC()
			until := now.Add(time.Hour)
			avoided, avoidedTasks := seedStepTasks(t, st, farm.ID, q, []int{0})
			avoidTask(t, st, avoidedTasks[0], "w1", now, until)
			time.Sleep(20 * time.Millisecond)
			mixed, mixedTasks := seedStepTasks(t, st, farm.ID, q, []int{2, 4})
			avoidTask(t, st, mixedTasks[0], "w1", now, until)

			type row struct {
				step  string
				cores int
			}
			rowsOf := func(rs []store.ReadyStep) []row {
				return project(rs, func(r store.ReadyStep) row { return row{r.Step.ID, r.RequiredCores} })
			}
			all := []row{{avoided, 0}, {mixed, 2}, {mixed, 4}}
			for _, tc := range []struct {
				worker string
				at     time.Time
				want   []row
			}{
				{"w1", now, []row{{mixed, 4}}},
				{"w2", now, all},
				{"", now, all},
				{"w1", until.Add(time.Second), all},
			} {
				if got := rowsOf(readyStepsFor(t, st, farm.ID, tc.worker, tc.at, 10)); !slices.Equal(got, tc.want) {
					t.Errorf("ListReadySteps(%q, %v) = %v, want %v", tc.worker, tc.at, got, tc.want)
				}
			}
		})
	}
}

// TestListReadyTasksInStep_AvoidWorker: the tasks a worker avoids are passed
// over before the limit, so a page for it holds the task it may take however
// many avoided ones come first.
func TestListReadyTasksInStep_AvoidWorker(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "avoid-page-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			stepID, ids := seedStepTasks(t, st, farm.ID, q, make([]int, 61))
			now := time.Now().UTC()
			for _, id := range ids[:60] {
				avoidTask(t, st, id, "w1", now, now.Add(time.Hour))
			}
			for _, tc := range []struct{ worker, want string }{{"w1", ids[60]}, {"w2", ids[0]}, {"", ids[0]}} {
				got, err := st.ListReadyTasksInStep(t.Context(), stepID, 0, tc.worker, now, store.TaskCursor{}, 1)
				if err != nil {
					t.Fatalf("ListReadyTasksInStep(%q): %v", tc.worker, err)
				}
				if ids := project(got, func(x store.Task) string { return x.ID }); !slices.Equal(ids, []string{tc.want}) {
					t.Errorf("ListReadyTasksInStep(%q, limit 1) = %v, want %s", tc.worker, ids, tc.want)
				}
			}
		})
	}
}

func TestRequeueTaskForRetry_SetsAvoidance(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "avoid-requeue-farm")
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			_, ids := seedStepTasks(t, st, farm.ID, q, []int{0})
			now := time.Now().UTC()
			until := now.Add(time.Hour)
			avoidTask(t, st, ids[0], "w1", now, until)
			got := mustTask(t, st, ids[0])
			if got.AvoidWorkerID != "w1" || got.AvoidWorkerUntil == nil || !got.AvoidWorkerUntil.Equal(until) {
				t.Fatalf("avoidance = (%q, %v), want (w1, %v)", got.AvoidWorkerID, got.AvoidWorkerUntil, until)
			}

			// A requeue with no avoidance clears the older one.
			storetest.FailAndRequeue(t, st, store.LeaseRequest{TaskID: ids[0], WorkerID: "w2"}, now.Add(-time.Minute))
			got = mustTask(t, st, ids[0])
			if got.AvoidWorkerID != "" || got.AvoidWorkerUntil != nil {
				t.Fatalf("avoidance after a plain requeue = (%q, %v), want none", got.AvoidWorkerID, got.AvoidWorkerUntil)
			}
		})
	}
}
