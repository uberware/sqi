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

			got, err := st.ListReadySteps(t.Context(), farm.ID, nil, time.Now().UTC())
			if err != nil {
				t.Fatalf("ListReadySteps: %v", err)
			}
			want := []string{step0, step1, mid, low}
			if ids := stepIDsOf(got); !slices.Equal(ids, want) {
				t.Fatalf("step order = %v, want %v", ids, want)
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

			got, err := st.ListReadySteps(t.Context(), farm.ID, nil, time.Now().UTC())
			if err != nil {
				t.Fatalf("ListReadySteps: %v", err)
			}
			type row struct{ Cores, Ready int }
			rows := project(got, func(r store.ReadyStep) row {
				if r.Step.ID != stepID {
					t.Fatalf("row for step %s, want %s", r.Step.ID, stepID)
				}
				return row{r.RequiredCores, r.Ready}
			})
			want := []row{{0, 2}, {2, 3}}
			if !slices.Equal(rows, want) {
				t.Fatalf("rows = %+v, want %+v (required_cores ascending)", rows, want)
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
					got, err := st.ListReadySteps(t.Context(), tc.farmID, tc.queues, now)
					if err != nil {
						t.Fatalf("ListReadySteps: %v", err)
					}
					ids := stepIDsOf(got)
					slices.Sort(ids)
					want := slices.Clone(tc.want)
					slices.Sort(want)
					if !slices.Equal(ids, want) {
						t.Fatalf("steps = %v, want %v", ids, want)
					}
				})
			}
		})
	}
}

func TestListReadySteps_MatchesCountByQueue(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "count-farm")
			q1 := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			q2 := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			seedStepTasks(t, st, farm.ID, q1, []int{0, 0, 4})
			seedStepTasks(t, st, farm.ID, q1, []int{1})
			seedStepTasks(t, st, farm.ID, q2, []int{0, 2})

			now := time.Now().UTC()
			rows, err := st.ListReadySteps(t.Context(), farm.ID, nil, now)
			if err != nil {
				t.Fatalf("ListReadySteps: %v", err)
			}
			sum := map[string]int{}
			for _, r := range rows {
				sum[r.QueueID] += r.Ready
			}
			want, err := st.CountReadyTasksByQueue(t.Context(), farm.ID, now)
			if err != nil {
				t.Fatalf("CountReadyTasksByQueue: %v", err)
			}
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
			seed.Sub.Job.DeclaredExtensions, seed.Sub.Job.ExtensionsRecorded = []string{"EXPR"}, true
			seed.StepRow(store.Step{
				ID: stepID, StepOrder: 3, Status: store.StepStatusReady, ComputeLocation: "onprem",
				DependsOn:        []string{"upstream"},
				HostRequirements: &store.StepHostRequirements{UsagePools: []string{"license"}},
			})
			seed.Task(uuid.NewString(), stepID, store.TaskStatusReady)
			seed.Submit(t, st)

			got, err := st.ListReadySteps(t.Context(), farm.ID, nil, time.Now().UTC())
			if err != nil || len(got) != 1 {
				t.Fatalf("ListReadySteps = %+v, %v; want one row", got, err)
			}
			r := got[0]
			if r.Step.JobID != seed.Sub.Job.ID || r.FarmID != farm.ID || r.QueueID != q {
				t.Errorf("job ids = %s/%s/%s, want %s/%s/%s", r.Step.JobID, r.FarmID, r.QueueID, seed.Sub.Job.ID, farm.ID, q)
			}
			if !r.ExtensionsRecorded || !slices.Equal(r.DeclaredExtensions, []string{"EXPR"}) {
				t.Errorf("extensions = %v recorded=%v, want [EXPR] true", r.DeclaredExtensions, r.ExtensionsRecorded)
			}
			if r.Step.ID != stepID || r.Step.JobID != seed.Sub.Job.ID || r.Step.StepOrder != 3 || r.Step.ComputeLocation != "onprem" ||
				r.Step.Status != store.StepStatusReady || !slices.Equal(r.Step.DependsOn, []string{"upstream"}) {
				t.Errorf("step = %+v", r.Step)
			}
			if hr := r.Step.HostRequirements; hr == nil || !slices.Equal(hr.UsagePools, []string{"license"}) {
				t.Errorf("host requirements = %+v, want usage pool license", hr)
			}
			if r.Step.CreatedAt.IsZero() {
				t.Error("step CreatedAt not decoded")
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
			got, err := st.ListReadySteps(t.Context(), farm.ID, nil, time.Now().UTC())
			if err != nil || len(got) != 1 {
				t.Fatalf("ListReadySteps = %+v, %v; want one row", got, err)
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
				page, err := st.ListReadyTasksInStep(t.Context(), stepID, 2, now, cursor, 2)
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

			undeclared, err := st.ListReadyTasksInStep(t.Context(), stepID, 0, now, store.TaskCursor{}, 100)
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

			got, err := st.ListReadyTasksInStep(t.Context(), stepID, 0, now, store.TaskCursor{}, 10)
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
			got, err = st.ListReadyTasksInStep(t.Context(), pausedStep, 0, now, store.TaskCursor{}, 10)
			if err != nil || len(got) != 0 {
				t.Fatalf("paused job: tasks = %v, err = %v; want none", got, err)
			}
		})
	}
}
