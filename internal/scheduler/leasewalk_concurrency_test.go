// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// TestLeaseWalk_ConcurrentWorkersOnOneStep pins that workers walking the same
// step at once all come back with work while the step has enough of it, and
// spend one lease transaction per task. Every walk pages the same first tasks;
// it passes over the ones the others are leasing ([leaseMarks]) rather than
// racing for them, and comes back at the end of the step to those another
// walk's lease did not take.
//
// Each round registers fresh workers, so every one starts with all its cores
// free, and starts their lease requests together. The step has more one-core
// tasks than the round's capacity until the last round, which leases the rest.
func TestLeaseWalk_ConcurrentWorkersOnOneStep(t *testing.T) {
	const (
		workers        = 8
		coresPerWorker = 4
		tasks          = 200
		capacity       = workers * coresPerWorker
		rounds         = tasks/capacity + 1 // the last round leases what is left
	)
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			seedWalkFarm(t, st, nil)
			one := 1
			cores := make([]*int, tasks)
			for i := range cores {
				cores[i] = &one
			}
			submitReadyWith(t, st, "q1", cores, nil, nil)
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.leaseMarkWaitBudget = 10 * time.Second

			ready := tasks
			for round := range rounds {
				pool := registerRoundWorkers(t, st, round, workers, coresPerWorker)
				got := leaseConcurrently(t, s, pool)

				leased, empty := 0, 0
				for i, n := range got {
					leased += n
					if n == 0 {
						empty++
					}
					if n > coresPerWorker {
						t.Errorf("round %d: worker %s leased %d tasks on %d cores", round, pool[i].ID, n, coresPerWorker)
					}
				}
				if want := min(capacity, ready); leased != want {
					t.Errorf("round %d: leased %d tasks with %d ready, want %d", round, leased, ready, want)
				}
				if ready >= capacity && empty > 0 {
					t.Errorf("round %d: %d of %d workers got an empty reply with %d tasks ready", round, empty, workers, ready)
				}
				ready -= leased
			}
			assertLeaseOutcomes(t, s, map[string]float64{"leased": tasks})
		})
	}
}

// registerRoundWorkers registers n online workers in farm f1, each with the
// given number of cores, named for round so every round's workers are new.
func registerRoundWorkers(t *testing.T, st store.Store, round, n, cores int) []store.Worker {
	t.Helper()
	now := time.Now().UTC()
	out := make([]store.Worker, 0, n)
	for i := range n {
		id := fmt.Sprintf("w-r%d-%d", round, i)
		w, _, err := st.RegisterWorker(t.Context(), store.Worker{
			ID: id, FarmID: "f1", Hostname: id, Status: store.WorkerStatusOnline,
			CPUCount: cores, OS: "linux", LastHeartbeatAt: &now, Tags: map[string]string{},
		})
		if err != nil {
			t.Fatalf("RegisterWorker %s: %v", id, err)
		}
		out = append(out, w)
	}
	return out
}

// leaseConcurrently starts one lease selection per worker together and returns
// how many tasks each was leased, in the order of workers.
func leaseConcurrently(t *testing.T, s *Scheduler, workers []store.Worker) []int {
	t.Helper()
	got := make([]int, len(workers))
	errs := make([]error, len(workers))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, w := range workers {
		wg.Go(func() {
			<-start
			batch, _, err := s.selectLeaseBatchVerdict(t.Context(), w)
			got[i], errs[i] = len(batch), err
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("worker %s: selectLeaseBatchVerdict: %v", workers[i].ID, err)
		}
	}
	return got
}
