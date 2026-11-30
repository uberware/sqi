// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"errors"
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
