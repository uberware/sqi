// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
)

// quarantineWorker registers an online worker in farmID and returns its ID.
func quarantineWorker(t *testing.T, st store.Store, farmID string) string {
	t.Helper()
	now := time.Now().UTC()
	w, _, err := st.RegisterWorker(t.Context(), store.Worker{
		ID: "w-" + uuid.NewString()[:8], FarmID: farmID, Hostname: "node",
		Status: store.WorkerStatusOnline, LastHeartbeatAt: &now,
	})
	if err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	return w.ID
}

func TestAutoDisableWorker(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			w1, w2, w3 := quarantineWorker(t, st, farm.ID), quarantineWorker(t, st, farm.ID), quarantineWorker(t, st, farm.ID)

			ok, err := st.AutoDisableWorker(ctx, w1, farm.ID, "why", 1, exclusionNow)
			if err != nil || !ok {
				t.Fatalf("first AutoDisableWorker = (%v, %v), want true", ok, err)
			}
			w, err := st.GetWorker(ctx, w1)
			if err != nil {
				t.Fatal(err)
			}
			if !w.Disabled || !w.DisabledAuto || w.DisabledReason != "why" || w.DisabledAt == nil || !w.DisabledAt.Equal(exclusionNow) {
				t.Errorf("worker = disabled %v auto %v reason %q at %v", w.Disabled, w.DisabledAuto, w.DisabledReason, w.DisabledAt)
			}
			// The cap of 1 holds: a second worker is refused and untouched.
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "why", 1, exclusionNow); err != nil || ok {
				t.Errorf("second AutoDisableWorker = (%v, %v), want false at the cap", ok, err)
			}
			if got, err := st.GetWorker(ctx, w2); err != nil || got.Disabled {
				t.Errorf("a worker refused by the cap was disabled (err %v)", err)
			}
			// A raised cap admits it; an already-disabled worker is a no-op.
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "again", 2, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker with cap 2 = (%v, %v), want true", ok, err)
			}
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "third", 5, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker of a disabled worker = (%v, %v), want false", ok, err)
			}
			if got, err := st.GetWorker(ctx, w2); err != nil || got.DisabledReason != "again" {
				t.Errorf("reason = %q (err %v), want it kept as \"again\"", got.DisabledReason, err)
			}
			// Operator disables do not count toward the cap.
			if _, err := st.SetWorkerDisabled(ctx, w3, true, "operator"); err != nil {
				t.Fatal(err)
			}
			w4 := quarantineWorker(t, st, farm.ID)
			if ok, err := st.AutoDisableWorker(ctx, w4, farm.ID, "x", 3, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker = (%v, %v), want true: only the 2 auto-disabled count", ok, err)
			}
			if _, err := st.AutoDisableWorker(ctx, "nope", farm.ID, "x", 9, exclusionNow); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("AutoDisableWorker(unknown) = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestSetWorkerDisabled_ReasonAndExclusions(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			id := quarantineWorker(t, st, farm.ID)
			job, _ := seedExclusionJob(t, st, 1)
			for range 2 {
				recordFailure(t, st, job, id, false, exclusionPolicy, exclusionNow)
			}

			w, err := st.SetWorkerDisabled(ctx, id, true, "bad RAM")
			if err != nil {
				t.Fatal(err)
			}
			if !w.Disabled || w.DisabledAuto || w.DisabledReason != "bad RAM" || w.DisabledAt == nil {
				t.Errorf("operator disable = disabled %v auto %v reason %q at %v", w.Disabled, w.DisabledAuto, w.DisabledReason, w.DisabledAt)
			}
			if len(exclusionRows(t, st, "", id)) != 1 {
				t.Error("disabling deleted the worker's exclusions")
			}

			w, err = st.SetWorkerDisabled(ctx, id, false, "ignored")
			if err != nil {
				t.Fatal(err)
			}
			if w.Disabled || w.DisabledAuto || w.DisabledReason != "" || w.DisabledAt != nil {
				t.Errorf("enable left disabled %v auto %v reason %q at %v", w.Disabled, w.DisabledAuto, w.DisabledReason, w.DisabledAt)
			}
			if rows := exclusionRows(t, st, "", id); len(rows) != 0 {
				t.Errorf("enable left %d exclusion rows", len(rows))
			}
		})
	}
}

// TestSetWorkerDisabled_KeepsAnAutoDisable: disabling a worker that is
// already disabled changes nothing, so an operator's bulk disable does not
// turn an auto-disable into an operator's one and free a slot of the cap.
func TestSetWorkerDisabled_KeepsAnAutoDisable(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			id := quarantineWorker(t, st, farm.ID)
			if ok, err := st.AutoDisableWorker(ctx, id, farm.ID, "auto reason", 1, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker = (%v, %v)", ok, err)
			}
			got, err := st.SetWorkerDisabled(ctx, id, true, "operator reason")
			if err != nil {
				t.Fatal(err)
			}
			for label, w := range map[string]store.Worker{"returned": got, "stored": mustGetWorker(t, st, id)} {
				if !w.Disabled || !w.DisabledAuto || w.DisabledReason != "auto reason" || w.DisabledAt == nil || !w.DisabledAt.Equal(exclusionNow) {
					t.Errorf("%s worker = disabled %v auto %v reason %q at %v, want the auto-disable kept",
						label, w.Disabled, w.DisabledAuto, w.DisabledReason, w.DisabledAt)
				}
			}
			// The auto-disable still holds the farm's cap of 1.
			other := quarantineWorker(t, st, farm.ID)
			if ok, err := st.AutoDisableWorker(ctx, other, farm.ID, "x", 1, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker(other) = (%v, %v), want false at the cap", ok, err)
			}
			// An operator's disable of an operator-disabled worker keeps its reason too.
			if _, err := st.SetWorkerDisabled(ctx, other, true, "first"); err != nil {
				t.Fatal(err)
			}
			if w, err := st.SetWorkerDisabled(ctx, other, true, "second"); err != nil || w.DisabledReason != "first" || w.DisabledAuto {
				t.Errorf("second operator disable = reason %q auto %v (err %v), want \"first\" kept", w.DisabledReason, w.DisabledAuto, err)
			}
		})
	}
}

func mustGetWorker(t *testing.T, st store.Store, id string) store.Worker {
	t.Helper()
	w, err := st.GetWorker(t.Context(), id)
	if err != nil {
		t.Fatalf("GetWorker(%s): %v", id, err)
	}
	return w
}

func TestDeleteWorkerIfRemovable_DeletesExclusions(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			id := quarantineWorker(t, st, farm.ID)
			job, _ := seedExclusionJob(t, st, 1)
			for range 2 {
				recordFailure(t, st, job, id, false, exclusionPolicy, exclusionNow)
			}
			if err := st.DeleteWorkerIfRemovable(t.Context(), id); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("delete of an online worker = %v, want ErrConflict", err)
			}
			if len(exclusionRows(t, st, "", id)) != 1 {
				t.Fatal("a refused delete removed the exclusions")
			}
			if _, _, err := st.OfflineWorker(t.Context(), id, "", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if err := st.DeleteWorkerIfRemovable(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if rows := exclusionRows(t, st, "", id); len(rows) != 0 {
				t.Errorf("delete left %d exclusion rows", len(rows))
			}
		})
	}
}

func TestFarmFailureAlert(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			if cleared, err := st.ClearFarmFailureAlert(ctx, farm.ID, exclusionNow); err != nil || cleared {
				t.Fatalf("clear with no alert = (%v, %v), want false", cleared, err)
			}
			if err := st.SetFarmFailureAlert(ctx, farm.ID, "first", exclusionNow); err != nil {
				t.Fatal(err)
			}
			if err := st.SetFarmFailureAlert(ctx, farm.ID, "second", exclusionNow.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetFarm(ctx, farm.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.FailureAlertReason != "second" || got.FailureAlertAt == nil || !got.FailureAlertAt.Equal(exclusionNow.Add(time.Minute)) {
				t.Errorf("alert = %q at %v, want the second raise", got.FailureAlertReason, got.FailureAlertAt)
			}
			// Raised at +1m: a cutoff at or before it leaves it alone.
			if cleared, err := st.ClearFarmFailureAlert(ctx, farm.ID, exclusionNow.Add(time.Minute)); err != nil || cleared {
				t.Errorf("clear at the raise instant = (%v, %v), want false", cleared, err)
			}
			if cleared, err := st.ClearFarmFailureAlert(ctx, farm.ID, exclusionNow.Add(2*time.Minute)); err != nil || !cleared {
				t.Errorf("clear after a quiet period = (%v, %v), want true", cleared, err)
			}
			if got, err = st.GetFarm(ctx, farm.ID); err != nil || got.FailureAlertReason != "" || got.FailureAlertAt != nil {
				t.Errorf("alert after clear = %q at %v (err %v)", got.FailureAlertReason, got.FailureAlertAt, err)
			}
			if err := st.SetFarmFailureAlert(ctx, "nope", "x", exclusionNow); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("SetFarmFailureAlert(unknown) = %v, want ErrNotFound", err)
			}
		})
	}
}

// TestWorkerDeletes_DeleteExclusions: every path that deletes a worker also
// deletes its job exclusions, so a worker that registers again under the same
// ID does not get them back.
func TestWorkerDeletes_DeleteExclusions(t *testing.T) {
	paths := map[string]func(t *testing.T, st store.Store, farmID, workerID string){
		"DeleteOfflineWorkersBefore": func(t *testing.T, st store.Store, _, _ string) {
			if got, err := st.DeleteOfflineWorkersBefore(t.Context(), time.Now()); err != nil || len(got) != 1 {
				t.Fatalf("DeleteOfflineWorkersBefore = (%d, %v), want 1 deleted", len(got), err)
			}
		},
		"DeleteEphemeralWorker": func(t *testing.T, st store.Store, farmID, workerID string) {
			makeEphemeral(t, st, farmID, workerID)
			if _, ok, err := st.DeleteEphemeralWorker(t.Context(), workerID, time.Now().UTC()); err != nil || !ok {
				t.Fatalf("DeleteEphemeralWorker = (%v, %v)", ok, err)
			}
		},
		"DeleteVanishedEphemeralWorker": func(t *testing.T, st store.Store, farmID, workerID string) {
			makeEphemeral(t, st, farmID, workerID)
			now := time.Now().UTC()
			if _, ok, err := st.DeleteVanishedEphemeralWorker(t.Context(), workerID, now.Add(-time.Minute), now); err != nil || !ok {
				t.Fatalf("DeleteVanishedEphemeralWorker = (%v, %v)", ok, err)
			}
		},
	}
	for path, del := range paths {
		for name, st := range newStores(t) {
			t.Run(path+"/"+name, func(t *testing.T) {
				farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
				beat := time.Now().Add(-time.Hour).UTC()
				w, _, err := st.RegisterWorker(t.Context(), store.Worker{
					ID: "w-" + uuid.NewString()[:8], FarmID: farm.ID, Hostname: "node",
					Status: store.WorkerStatusOffline, LastHeartbeatAt: &beat,
				})
				if err != nil {
					t.Fatal(err)
				}
				job, _ := seedExclusionJob(t, st, 1)
				for range 2 {
					recordFailure(t, st, job, w.ID, false, exclusionPolicy, exclusionNow)
				}
				if len(exclusionRows(t, st, "", w.ID)) != 1 {
					t.Fatal("no exclusion row seeded")
				}
				del(t, st, farm.ID, w.ID)
				if _, err := st.GetWorker(t.Context(), w.ID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("worker still there: %v", err)
				}
				if rows := exclusionRows(t, st, "", w.ID); len(rows) != 0 {
					t.Errorf("delete left %d exclusion rows", len(rows))
				}
			})
		}
	}
}

// makeEphemeral puts workerID in a new capacity group of farmID as an
// ephemeral member.
func makeEphemeral(t *testing.T, st store.Store, farmID, workerID string) {
	t.Helper()
	g := mustCreateCapacityGroup(t, st, mkCapacityGroup(farmID, uuid.NewString()))
	if _, err := st.SetWorkerCapacityGroup(t.Context(), workerID, g.ID, true); err != nil {
		t.Fatalf("SetWorkerCapacityGroup: %v", err)
	}
}

// registerQuarantineWorker registers w, filling in an ID, a hostname and a
// heartbeat, and returns its ID.
func registerQuarantineWorker(t *testing.T, st store.Store, w store.Worker) string {
	t.Helper()
	now := time.Now().UTC()
	if w.ID == "" {
		w.ID = "w-" + uuid.NewString()[:8]
	}
	w.Hostname, w.LastHeartbeatAt = "node", &now
	if w.Status == "" {
		w.Status = store.WorkerStatusOnline
	}
	if _, _, err := st.RegisterWorker(t.Context(), w); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}
	return w.ID
}

// TestAutoDisableWorker_UnaffiliatedWorkersCount: a worker with no farm runs
// any farm's jobs, so its auto-disable holds a slot of the cap of every farm,
// and an auto-disabled worker of another farm holds none.
func TestAutoDisableWorker_UnaffiliatedWorkersCount(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			farmB := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			u1 := registerQuarantineWorker(t, st, store.Worker{})
			u2 := registerQuarantineWorker(t, st, store.Worker{})
			a1 := registerQuarantineWorker(t, st, store.Worker{FarmID: farmA.ID})
			b1 := registerQuarantineWorker(t, st, store.Worker{FarmID: farmB.ID})

			if ok, err := st.AutoDisableWorker(ctx, u1, farmA.ID, "x", 1, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(u1) = (%v, %v), want true", ok, err)
			}
			for _, id := range []string{a1, u2} {
				if ok, err := st.AutoDisableWorker(ctx, id, farmA.ID, "x", 1, exclusionNow); err != nil || ok {
					t.Errorf("AutoDisableWorker(%s) = (%v, %v), want false: the unaffiliated u1 holds farm A's cap of 1", id, ok, err)
				}
			}
			if ok, err := st.AutoDisableWorker(ctx, b1, farmB.ID, "x", 1, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker(b1) = (%v, %v), want false: u1 holds farm B's cap of 1 too", ok, err)
			}
			if ok, err := st.AutoDisableWorker(ctx, b1, farmB.ID, "x", 2, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(b1, cap 2) = (%v, %v), want true", ok, err)
			}
			// Farm A holds u1 only: b1 is farm B's.
			if ok, err := st.AutoDisableWorker(ctx, a1, farmA.ID, "x", 2, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker(a1, cap 2) = (%v, %v), want true: farm B's b1 does not count in farm A", ok, err)
			}
		})
	}
}

// TestCountQuarantineEligibleWorkers: the workers a farm's cap is a share of
// are the online ones that can run its jobs (its own and those with no farm)
// in the queue, enabled or auto-disabled.
func TestCountQuarantineEligibleWorkers(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			farmB := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			const queue = "qa"
			for _, w := range []store.Worker{
				{FarmID: farmA.ID}, // counted: serves every queue
				{FarmID: farmA.ID, QueueIDs: []string{"qx", queue}}, // counted: lists the queue
				{}, // counted: no farm
				{FarmID: farmA.ID, QueueIDs: []string{"qx"}}, // another queue only
				{FarmID: farmA.ID, Status: store.WorkerStatusOffline},
				{FarmID: farmB.ID},
			} {
				registerQuarantineWorker(t, st, w)
			}
			auto := registerQuarantineWorker(t, st, store.Worker{FarmID: farmA.ID})
			if ok, err := st.AutoDisableWorker(ctx, auto, farmA.ID, "x", 9, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker = (%v, %v)", ok, err)
			}
			operator := registerQuarantineWorker(t, st, store.Worker{FarmID: farmA.ID})
			if _, err := st.SetWorkerDisabled(ctx, operator, true, "operator"); err != nil {
				t.Fatal(err)
			}
			n, err := st.CountQuarantineEligibleWorkers(ctx, farmA.ID, queue)
			if err != nil || n != 4 {
				t.Errorf("CountQuarantineEligibleWorkers = (%d, %v), want 4", n, err)
			}
			if n, err := st.CountQuarantineEligibleWorkers(ctx, farmB.ID, queue); err != nil || n != 2 {
				t.Errorf("CountQuarantineEligibleWorkers(farm B) = (%d, %v), want 2: its own and the unaffiliated one", n, err)
			}
		})
	}
}

// TestListQuarantineCandidates: one query names the enabled online workers of
// the farm's population in the queue that ListWorkerExclusionsSince, worker
// by worker, puts at or over the threshold.
func TestListQuarantineCandidates(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			farmB := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			const queue = "qa"
			since := exclusionNow.Add(-30 * time.Minute)
			j1, _ := seedExclusionJob(t, st, 1)
			j2, _ := seedExclusionJob(t, st, 1)
			blamed, _ := seedExclusionJob(t, st, 1) // two fault workers: not counted
			exclude := func(job, worker string, fault bool, at time.Time) {
				recordFailure(t, st, job, worker, fault, exclusionPolicy, at)
				recordFailure(t, st, job, worker, fault, exclusionPolicy, at)
			}
			reg := func(id string, w store.Worker) string {
				w.ID = id
				return registerQuarantineWorker(t, st, w)
			}
			ids := []string{
				reg("c-farm", store.Worker{FarmID: farmA.ID}),
				reg("c-none", store.Worker{}),
				reg("c-queue", store.Worker{FarmID: farmA.ID, QueueIDs: []string{queue}}),
				reg("c-one", store.Worker{FarmID: farmA.ID}),
				reg("c-operator", store.Worker{FarmID: farmA.ID}),
				reg("c-auto", store.Worker{FarmID: farmA.ID}),
				reg("c-otherfarm", store.Worker{FarmID: farmB.ID}),
				reg("c-blamed", store.Worker{FarmID: farmA.ID}),
				reg("c-old", store.Worker{FarmID: farmA.ID}),
				reg("c-otherqueue", store.Worker{FarmID: farmA.ID, QueueIDs: []string{"qx"}}),
				reg("c-offline", store.Worker{FarmID: farmA.ID, Status: store.WorkerStatusOffline}),
			}
			for _, id := range ids {
				switch id {
				case "c-one":
					exclude(j1, id, false, exclusionNow)
				case "c-blamed":
					exclude(j1, id, false, exclusionNow)
					exclude(blamed, id, true, exclusionNow)
				case "c-old":
					exclude(j1, id, false, since.Add(-time.Minute))
					exclude(j2, id, false, exclusionNow)
				default:
					exclude(j1, id, false, exclusionNow)
					exclude(j2, id, false, since)
				}
			}
			recordFailure(t, st, blamed, "someone-else", true, exclusionPolicy, exclusionNow)
			if _, err := st.SetWorkerDisabled(ctx, "c-operator", true, "operator"); err != nil {
				t.Fatal(err)
			}
			if ok, err := st.AutoDisableWorker(ctx, "c-auto", farmA.ID, "x", 9, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker = (%v, %v)", ok, err)
			}

			got, err := st.ListQuarantineCandidates(ctx, farmA.ID, queue, since, 2)
			if err != nil {
				t.Fatal(err)
			}
			gotIDs := project(got, func(w store.Worker) string { return w.ID })
			slices.Sort(gotIDs)
			if want := []string{"c-farm", "c-none", "c-queue"}; !slices.Equal(gotIDs, want) {
				t.Errorf("ListQuarantineCandidates = %v, want %v", gotIDs, want)
			}
			// The same answer as the worker-by-worker count it replaces.
			var loop []string
			for _, id := range ids {
				w := mustGetWorker(t, st, id)
				rows, err := st.ListWorkerExclusionsSince(ctx, id, since)
				if err != nil {
					t.Fatal(err)
				}
				if w.InFarm(farmA.ID) && w.Status == store.WorkerStatusOnline && !w.Disabled && w.ServesQueue(queue) && len(rows) >= 2 {
					loop = append(loop, id)
				}
			}
			slices.Sort(loop)
			if !slices.Equal(gotIDs, loop) {
				t.Errorf("ListQuarantineCandidates = %v, the per-worker count gives %v", gotIDs, loop)
			}
			if got, err := st.ListQuarantineCandidates(ctx, farmA.ID, queue, since, 3); err != nil || len(got) != 0 {
				t.Errorf("ListQuarantineCandidates(min 3) = (%d, %v), want none", len(got), err)
			}
		})
	}
}
