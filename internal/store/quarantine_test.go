// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

func TestAutoDisableWorker(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			w1, w2, w3 := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID}), registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID}), registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})

			ok, err := st.AutoDisableWorker(ctx, w1, farm.ID, "why", 1, quarantineSince, exclusionNow)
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
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "why", 1, quarantineSince, exclusionNow); err != nil || ok {
				t.Errorf("second AutoDisableWorker = (%v, %v), want false at the cap", ok, err)
			}
			if got, err := st.GetWorker(ctx, w2); err != nil || got.Disabled {
				t.Errorf("a worker refused by the cap was disabled (err %v)", err)
			}
			// A raised cap admits it; an already-disabled worker is a no-op.
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "again", 2, quarantineSince, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker with cap 2 = (%v, %v), want true", ok, err)
			}
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "third", 5, quarantineSince, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker of a disabled worker = (%v, %v), want false", ok, err)
			}
			if got, err := st.GetWorker(ctx, w2); err != nil || got.DisabledReason != "again" {
				t.Errorf("reason = %q (err %v), want it kept as \"again\"", got.DisabledReason, err)
			}
			// Operator disables do not count toward the cap.
			if _, err := st.SetWorkerDisabled(ctx, w3, true, "operator"); err != nil {
				t.Fatal(err)
			}
			w4 := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
			if ok, err := st.AutoDisableWorker(ctx, w4, farm.ID, "x", 3, quarantineSince, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker = (%v, %v), want true: only the 2 auto-disabled count", ok, err)
			}
			if _, err := st.AutoDisableWorker(ctx, "nope", farm.ID, "x", 9, quarantineSince, exclusionNow); !errors.Is(err, store.ErrNotFound) {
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
			id := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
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
			id := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
			if ok, err := st.AutoDisableWorker(ctx, id, farm.ID, "auto reason", 1, quarantineSince, exclusionNow); err != nil || !ok {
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
			other := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
			if ok, err := st.AutoDisableWorker(ctx, other, farm.ID, "x", 1, quarantineSince, exclusionNow); err != nil || ok {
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
			id := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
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

// claimAlert calls ClaimFarmFailureAlert at now with a one-minute refresh.
func claimAlert(t *testing.T, st store.Store, farmID string, now time.Time) bool {
	t.Helper()
	claimed, err := st.ClaimFarmFailureAlert(t.Context(), farmID, now, now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("ClaimFarmFailureAlert at %v: %v", now, err)
	}
	return claimed
}

// TestClaimFarmFailureAlert_OncePerRefresh: the reason may be rewritten once
// per refresh; a trip inside it is not claimed but moves an alert's time to
// the trip, and never earlier.
func TestClaimFarmFailureAlert_OncePerRefresh(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			if !claimAlert(t, st, farm.ID, exclusionNow) {
				t.Fatal("first claim = false, want true")
			}
			if got, err := st.GetFarm(ctx, farm.ID); err != nil || got.FailureAlertReasonAt == nil ||
				!got.FailureAlertReasonAt.Equal(exclusionNow) || got.FailureAlertAt != nil {
				t.Fatalf("after the claim: reason at %v, alert at %v (err %v), want reason at %v and no alert",
					got.FailureAlertReasonAt, got.FailureAlertAt, err, exclusionNow)
			}
			if err := st.SetFarmFailureAlert(ctx, farm.ID, "first", exclusionNow); err != nil {
				t.Fatal(err)
			}

			later := exclusionNow.Add(30 * time.Second)
			if claimAlert(t, st, farm.ID, later) {
				t.Fatal("claim 30s after the first = true, want false")
			}
			got, err := st.GetFarm(ctx, farm.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.FailureAlertReason != "first" || got.FailureAlertAt == nil || !got.FailureAlertAt.Equal(later) {
				t.Errorf("alert = %q at %v, want %q at %v", got.FailureAlertReason, got.FailureAlertAt, "first", later)
			}
			if got.FailureAlertReasonAt == nil || !got.FailureAlertReasonAt.Equal(exclusionNow) {
				t.Errorf("reason at %v, want %v: an unclaimed trip leaves it", got.FailureAlertReasonAt, exclusionNow)
			}

			// A trip stamped before the alert's time does not move it back.
			if claimAlert(t, st, farm.ID, exclusionNow.Add(20*time.Second)) {
				t.Fatal("claim 20s after the first = true, want false")
			}
			if got, err := st.GetFarm(ctx, farm.ID); err != nil || got.FailureAlertAt == nil || !got.FailureAlertAt.Equal(later) {
				t.Errorf("alert at %v (err %v), want it kept at %v", got.FailureAlertAt, err, later)
			}

			if !claimAlert(t, st, farm.ID, exclusionNow.Add(61*time.Second)) {
				t.Fatal("claim 61s after the first = false, want true")
			}
			if got, err := st.GetFarm(ctx, farm.ID); err != nil || got.FailureAlertReasonAt == nil ||
				!got.FailureAlertReasonAt.Equal(exclusionNow.Add(61*time.Second)) {
				t.Errorf("reason at %v (err %v), want the second claim's time", got.FailureAlertReasonAt, err)
			}

			if claimed, err := st.ClaimFarmFailureAlert(ctx, "nope", exclusionNow, exclusionNow); err != nil || claimed {
				t.Errorf("ClaimFarmFailureAlert(unknown) = (%v, %v), want (false, nil)", claimed, err)
			}
		})
	}
}

// TestClaimFarmFailureAlert_NoAlertNoStamp: an unclaimed trip on a farm whose
// alert was never written does not raise one.
func TestClaimFarmFailureAlert_NoAlertNoStamp(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			if !claimAlert(t, st, farm.ID, exclusionNow) {
				t.Fatal("first claim = false, want true")
			}
			if claimAlert(t, st, farm.ID, exclusionNow.Add(30*time.Second)) {
				t.Fatal("claim 30s after the first = true, want false")
			}
			got, err := st.GetFarm(t.Context(), farm.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.FailureAlertAt != nil || got.FailureAlertReason != "" {
				t.Errorf("alert = %q at %v, want none", got.FailureAlertReason, got.FailureAlertAt)
			}
		})
	}
}

// TestClearFarmFailureAlert_ClearsClaim: clearing the alert clears the claim,
// so the next trip writes the reason at once.
func TestClearFarmFailureAlert_ClearsClaim(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			if !claimAlert(t, st, farm.ID, exclusionNow) {
				t.Fatal("first claim = false, want true")
			}
			if err := st.SetFarmFailureAlert(ctx, farm.ID, "first", exclusionNow); err != nil {
				t.Fatal(err)
			}
			cleared := exclusionNow.Add(time.Second)
			if ok, err := st.ClearFarmFailureAlert(ctx, farm.ID, cleared); err != nil || !ok {
				t.Fatalf("clear = (%v, %v), want true", ok, err)
			}
			if got, err := st.GetFarm(ctx, farm.ID); err != nil || got.FailureAlertReasonAt != nil {
				t.Errorf("reason at %v after the clear (err %v), want nil", got.FailureAlertReasonAt, err)
			}
			if !claimAlert(t, st, farm.ID, cleared) {
				t.Error("claim right after the clear = false, want true")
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
		"FinishRetirement": func(t *testing.T, st store.Store, farmID, workerID string) {
			makeEphemeral(t, st, farmID, workerID)
			injectPower(t, st, workerID, store.PowerRetiring, time.Now().UTC())
			if _, deleted, ok, err := st.FinishRetirement(t.Context(), workerID, time.Now().UTC()); err != nil || !ok || !deleted {
				t.Fatalf("FinishRetirement = (deleted %v, ok %v, %v), want the ephemeral worker deleted", deleted, ok, err)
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

// quarantineSince is the start of the window the quarantine tests count
// auto-disables in: every disable at exclusionNow is inside it.
var quarantineSince = exclusionNow.Add(-30 * time.Minute)

// TestAutoDisableWorker_ChargesJobFarmOnly: an auto-disable is charged to the
// job's farm alone. A worker with no farm disabled through farm A's job takes
// a slot of A's cap and none of B's, so it cannot push B over its cap.
func TestAutoDisableWorker_ChargesJobFarmOnly(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			farmB := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			b1 := registerQuarantineWorker(t, st, store.Worker{FarmID: farmB.ID})
			b2 := registerQuarantineWorker(t, st, store.Worker{FarmID: farmB.ID})
			u1 := registerQuarantineWorker(t, st, store.Worker{})
			u2 := registerQuarantineWorker(t, st, store.Worker{})

			// Farm B is at its cap of 1.
			if ok, err := st.AutoDisableWorker(ctx, b1, farmB.ID, "x", 1, quarantineSince, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(b1) = (%v, %v), want true", ok, err)
			}
			// Farm A disables a worker with no farm: B's disable is not A's.
			if ok, err := st.AutoDisableWorker(ctx, u1, farmA.ID, "x", 1, quarantineSince, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(u1, farm A) = (%v, %v), want true: farm B's disable holds no slot of A's", ok, err)
			}
			if got := mustGetWorker(t, st, u1); got.DisabledFarmID != farmA.ID {
				t.Errorf("u1 DisabledFarmID = %q, want %q", got.DisabledFarmID, farmA.ID)
			}
			if got := mustGetWorker(t, st, b1); got.DisabledFarmID != farmB.ID {
				t.Errorf("b1 DisabledFarmID = %q, want %q", got.DisabledFarmID, farmB.ID)
			}
			// Farm B still holds exactly one: refused at 1, admitted at 2.
			if ok, err := st.AutoDisableWorker(ctx, b2, farmB.ID, "x", 1, quarantineSince, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker(b2, cap 1) = (%v, %v), want false: b1 holds farm B's cap", ok, err)
			}
			if ok, err := st.AutoDisableWorker(ctx, b2, farmB.ID, "x", 2, quarantineSince, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker(b2, cap 2) = (%v, %v), want true: u1 is charged to farm A, not B", ok, err)
			}
			// Farm A is at its cap of 1.
			if ok, err := st.AutoDisableWorker(ctx, u2, farmA.ID, "x", 1, quarantineSince, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker(u2, farm A) = (%v, %v), want false: u1 holds farm A's cap", ok, err)
			}
		})
	}
}

// TestAutoDisableWorker_WindowedHeld: only auto-disables at or after since
// hold a slot. One older stays disabled but frees its slot.
func TestAutoDisableWorker_WindowedHeld(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			w1, w2 := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID}), registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
			t0 := exclusionNow
			if ok, err := st.AutoDisableWorker(ctx, w1, farm.ID, "x", 1, t0.Add(-time.Hour), t0); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(w1) = (%v, %v), want true", ok, err)
			}
			later := t0.Add(time.Hour)
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "x", 1, t0, later); err != nil || ok {
				t.Errorf("AutoDisableWorker(w2, since t0) = (%v, %v), want false: w1's disable at t0 is inside the window", ok, err)
			}
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "x", 1, t0.Add(time.Second), later); err != nil || !ok {
				t.Errorf("AutoDisableWorker(w2, since t0+1s) = (%v, %v), want true: w1's disable has left the window", ok, err)
			}
			if !mustGetWorker(t, st, w1).Disabled {
				t.Error("w1 was enabled: a disable that leaves the window stays")
			}
		})
	}
}

// TestAutoDisableWorker_EmptyFarmCharge: a job with no farm charges its
// disable to "", the no-farm group's cap, and no named farm's.
func TestAutoDisableWorker_EmptyFarmCharge(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			u1 := registerQuarantineWorker(t, st, store.Worker{})
			u2 := registerQuarantineWorker(t, st, store.Worker{})
			a1 := registerQuarantineWorker(t, st, store.Worker{FarmID: farmA.ID})
			if ok, err := st.AutoDisableWorker(ctx, u1, "", "x", 1, quarantineSince, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(u1, no farm) = (%v, %v), want true", ok, err)
			}
			if got := mustGetWorker(t, st, u1); !got.DisabledAuto || got.DisabledFarmID != "" {
				t.Errorf("u1 = auto %v DisabledFarmID %q, want an auto-disable charged to \"\"", got.DisabledAuto, got.DisabledFarmID)
			}
			if ok, err := st.AutoDisableWorker(ctx, u2, "", "x", 1, quarantineSince, exclusionNow); err != nil || ok {
				t.Errorf("AutoDisableWorker(u2, no farm) = (%v, %v), want false: u1 holds the no-farm cap", ok, err)
			}
			if ok, err := st.AutoDisableWorker(ctx, a1, farmA.ID, "x", 1, quarantineSince, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker(a1, farm A) = (%v, %v), want true: u1 is not charged to farm A", ok, err)
			}
		})
	}
}

// TestSetWorkerDisabled_EnableClearsCharge: enabling a worker clears the farm
// its auto-disable was charged to, so the slot is free again.
func TestSetWorkerDisabled_EnableClearsCharge(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			w1, w2 := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID}), registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
			if ok, err := st.AutoDisableWorker(ctx, w1, farm.ID, "x", 1, quarantineSince, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker(w1) = (%v, %v), want true", ok, err)
			}
			got, err := st.SetWorkerDisabled(ctx, w1, false, "")
			if err != nil {
				t.Fatal(err)
			}
			for label, w := range map[string]store.Worker{"returned": got, "stored": mustGetWorker(t, st, w1)} {
				if w.Disabled || w.DisabledAuto || w.DisabledFarmID != "" {
					t.Errorf("%s worker after enable = disabled %v auto %v DisabledFarmID %q, want all cleared",
						label, w.Disabled, w.DisabledAuto, w.DisabledFarmID)
				}
			}
			if ok, err := st.AutoDisableWorker(ctx, w2, farm.ID, "x", 1, quarantineSince, exclusionNow); err != nil || !ok {
				t.Errorf("AutoDisableWorker(w2) = (%v, %v), want true: enabling w1 freed the slot", ok, err)
			}
		})
	}
}

// TestSetWorkerDisabled_EnableClearsAvoidance: enabling a worker clears the
// avoidance every task holds against it, across jobs, so its steps are listed
// for it again at once; a task avoiding another worker keeps its avoidance.
func TestSetWorkerDisabled_EnableClearsAvoidance(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			q := mustCreateQueue(t, st, store.Queue{FarmID: farm.ID, Name: uuid.NewString()}).ID
			w, other := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID}), registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID})
			now := time.Now().UTC()
			until := now.Add(10 * time.Minute)
			stepA, tasksA := seedStepTasks(t, st, farm.ID, q, []int{0})
			stepB, tasksB := seedStepTasks(t, st, farm.ID, q, []int{0})
			_, tasksC := seedStepTasks(t, st, farm.ID, q, []int{0})
			storetest.Avoid(t, st, tasksA[0], w, until)
			storetest.Avoid(t, st, tasksB[0], w, until)
			storetest.Avoid(t, st, tasksC[0], other, until)
			if got := readyStepsFor(t, st, farm.ID, w, now, 10); len(got) != 1 {
				t.Fatalf("steps listed for %s before the enable = %v, want only the one avoiding %s", w, stepIDsOf(got), other)
			}

			if _, err := st.SetWorkerDisabled(ctx, w, true, "operator"); err != nil {
				t.Fatal(err)
			}
			if _, err := st.SetWorkerDisabled(ctx, w, false, ""); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{tasksA[0], tasksB[0]} {
				if task := mustTask(t, st, id); task.AvoidWorkerID != "" || task.AvoidWorkerUntil != nil {
					t.Errorf("task %s avoidance after the enable = (%q, %v), want none", id, task.AvoidWorkerID, task.AvoidWorkerUntil)
				}
			}
			if task := mustTask(t, st, tasksC[0]); task.AvoidWorkerID != other || task.AvoidWorkerUntil == nil {
				t.Errorf("task avoiding %s = (%q, %v), want kept", other, task.AvoidWorkerID, task.AvoidWorkerUntil)
			}
			got := stepIDsOf(readyStepsFor(t, st, farm.ID, w, now, 10))
			if !slices.Contains(got, stepA) || !slices.Contains(got, stepB) {
				t.Errorf("steps listed for %s after the enable = %v, want %s and %s among them", w, got, stepA, stepB)
			}
		})
	}
}

// TestCountQuarantineEligibleWorkers: the workers a farm's cap is a share of
// are the online ones that can run its jobs (its own and those with no farm),
// enabled or auto-disabled.
func TestCountQuarantineEligibleWorkers(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			farmB := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			for _, w := range []store.Worker{
				{FarmID: farmA.ID}, // counted
				{},                 // counted: no farm
				{FarmID: farmA.ID, Status: store.WorkerStatusOffline},
				{FarmID: farmB.ID},
			} {
				registerQuarantineWorker(t, st, w)
			}
			auto := registerQuarantineWorker(t, st, store.Worker{FarmID: farmA.ID})
			if ok, err := st.AutoDisableWorker(ctx, auto, farmA.ID, "x", 9, quarantineSince, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker = (%v, %v)", ok, err)
			}
			operator := registerQuarantineWorker(t, st, store.Worker{FarmID: farmA.ID})
			if _, err := st.SetWorkerDisabled(ctx, operator, true, "operator"); err != nil {
				t.Fatal(err)
			}
			n, err := st.CountQuarantineEligibleWorkers(ctx, farmA.ID)
			if err != nil || n != 3 {
				t.Errorf("CountQuarantineEligibleWorkers = (%d, %v), want 3", n, err)
			}
			if n, err := st.CountQuarantineEligibleWorkers(ctx, farmB.ID); err != nil || n != 2 {
				t.Errorf("CountQuarantineEligibleWorkers(farm B) = (%d, %v), want 2: its own and the unaffiliated one", n, err)
			}
		})
	}
}

// TestListQuarantineCandidates: one query names the enabled online workers of
// the farm's population that ListWorkerExclusionsSince, worker by worker,
// puts at or over the threshold.
func TestListQuarantineCandidates(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			farmA := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			farmB := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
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
				reg("c-queue", store.Worker{FarmID: farmA.ID, QueueIDs: []string{"qa"}}),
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
			if ok, err := st.AutoDisableWorker(ctx, "c-auto", farmA.ID, "x", 9, quarantineSince, exclusionNow); err != nil || !ok {
				t.Fatalf("AutoDisableWorker = (%v, %v)", ok, err)
			}

			got, err := st.ListQuarantineCandidates(ctx, farmA.ID, since, 2)
			if err != nil {
				t.Fatal(err)
			}
			gotIDs := project(got, func(w store.Worker) string { return w.ID })
			slices.Sort(gotIDs)
			if want := []string{"c-farm", "c-none", "c-otherqueue", "c-queue"}; !slices.Equal(gotIDs, want) {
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
				if w.InFarm(farmA.ID) && w.Status == store.WorkerStatusOnline && !w.Disabled && len(rows) >= 2 {
					loop = append(loop, id)
				}
			}
			slices.Sort(loop)
			if !slices.Equal(gotIDs, loop) {
				t.Errorf("ListQuarantineCandidates = %v, the per-worker count gives %v", gotIDs, loop)
			}
			if got, err := st.ListQuarantineCandidates(ctx, farmA.ID, since, 3); err != nil || len(got) != 0 {
				t.Errorf("ListQuarantineCandidates(min 3) = (%d, %v), want none", len(got), err)
			}
		})
	}
}

// TestCountQuarantineEligibleWorkers_IgnoresQueues: quarantine disables a
// worker for every queue, so the farm-wide cap counts every online worker of
// the farm whatever queues it serves.
func TestCountQuarantineEligibleWorkers_IgnoresQueues(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			for _, queues := range [][]string{nil, {"qa"}, {"qb"}, {"qa", "qc"}} {
				registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID, QueueIDs: queues})
			}
			if n, err := st.CountQuarantineEligibleWorkers(t.Context(), farm.ID); err != nil || n != 4 {
				t.Errorf("CountQuarantineEligibleWorkers = (%d, %v), want 4: every queue's workers count", n, err)
			}
		})
	}
}

// TestListQuarantineCandidates_FarmWide: a candidate is listed whatever
// queues it serves, as the farm-wide count includes it.
func TestListQuarantineCandidates_FarmWide(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm := mustCreateFarm(t, st, "q-"+uuid.NewString()[:8])
			id := registerQuarantineWorker(t, st, store.Worker{FarmID: farm.ID, QueueIDs: []string{"another-queue"}})
			j1, _ := seedExclusionJob(t, st, 1)
			j2, _ := seedExclusionJob(t, st, 1)
			for _, job := range []string{j1, j2} {
				recordFailure(t, st, job, id, false, exclusionPolicy, exclusionNow)
				recordFailure(t, st, job, id, false, exclusionPolicy, exclusionNow)
			}
			got, err := st.ListQuarantineCandidates(t.Context(), farm.ID, quarantineSince, 2)
			if err != nil {
				t.Fatal(err)
			}
			if ids := project(got, func(w store.Worker) string { return w.ID }); !slices.Equal(ids, []string{id}) {
				t.Errorf("ListQuarantineCandidates = %v, want [%s]: a worker of another queue is a candidate", ids, id)
			}
		})
	}
}
