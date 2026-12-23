// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ws"
)

// holdT0 is the time the hold tests start at.
var holdT0 = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// holdRow is the row of a step that states no cores.
func holdRow(step string) rowKey { return rowKey{stepID: step} }

// holdOf is a hold of step's row on worker in farm.
func holdOf(step, worker, farm string) workerHold {
	return workerHold{row: holdRow(step), workerID: worker, jobID: "job-" + step, queueID: "q", farmID: farm}
}

// unmeteredHolds is an empty state with a wait of wait and no gauge.
func unmeteredHolds(wait time.Duration) *workerHolds {
	return newWorkerHolds(wait, func(float64) {})
}

// makeOverdue passes k over at now, first starting its clock one wait before now
// if it has none.
func makeOverdue(h *workerHolds, k rowKey, now time.Time) {
	h.passedOver(k, now.Add(-h.wait))
	h.passedOver(k, now)
}

// mustTake takes c at now, for a row overdue by then ([makeOverdue]), and
// returns the hold it displaced. It fails the test when mayTake and take
// disagree.
func mustTake(t *testing.T, h *workerHolds, c workerHold, now time.Time) *workerHold {
	t.Helper()
	makeOverdue(h, c.row, now)
	if !h.mayTake(c, now) {
		t.Fatalf("mayTake(%s on %s) at %v = false, want true", c.row.stepID, c.workerID, now.Sub(holdT0))
	}
	displaced, ok := h.take(c, now)
	if !ok {
		t.Fatalf("take(%s on %s) at %v refused, want taken", c.row.stepID, c.workerID, now.Sub(holdT0))
	}
	return displaced
}

// mustRefuse checks that mayTake and take both refuse c at now although its row
// is overdue ([makeOverdue]), and that the refusal changes no hold.
func mustRefuse(t *testing.T, h *workerHolds, c workerHold, now time.Time) {
	t.Helper()
	makeOverdue(h, c.row, now)
	before := heldPairs(h)
	if h.mayTake(c, now) {
		t.Errorf("mayTake(%s on %s) at %v = true, want false", c.row.stepID, c.workerID, now.Sub(holdT0))
	}
	if displaced, ok := h.take(c, now); ok || displaced != nil {
		t.Errorf("take(%s on %s) at %v = %v, %v, want refused", c.row.stepID, c.workerID, now.Sub(holdT0), displaced, ok)
	}
	if after := heldPairs(h); !slices.Equal(before, after) {
		t.Errorf("a refused take changed the holds from %v to %v", before, after)
	}
}

// heldPairs is every hold as "step@worker", sorted.
func heldPairs(h *workerHolds) []string {
	var out []string
	for _, x := range h.list() {
		out = append(out, x.row.stepID+"@"+x.workerID)
	}
	slices.Sort(out)
	return out
}

func wantHeld(t *testing.T, h *workerHolds, want ...string) {
	t.Helper()
	if got := heldPairs(h); !slices.Equal(got, want) {
		t.Errorf("holds = %v, want %v", got, want)
	}
}

func TestWorkerHolds_On(t *testing.T) {
	if !unmeteredHolds(time.Nanosecond).on() {
		t.Error("on() with a wait = false, want true")
	}
	h := unmeteredHolds(0)
	if h.on() {
		t.Error("on() with no wait = true, want false")
	}
	if h.passedOver(holdRow("a"), holdT0) || h.waiting(holdRow("a")) {
		t.Error("a pass-over with holds off started a clock")
	}
}

func TestWorkerHolds_Clock(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	k := holdRow("a")
	if h.waiting(k) {
		t.Fatal("waiting before the first pass-over")
	}
	for _, tc := range []struct {
		at   time.Duration
		want bool
	}{
		{0, false},
		{10*time.Minute - time.Second, false},
		{10 * time.Minute, true},
	} {
		if got := h.passedOver(k, holdT0.Add(tc.at)); got != tc.want {
			t.Errorf("passedOver at %v = %v, want %v", tc.at, got, tc.want)
		}
	}
	if !h.waiting(k) {
		t.Error("not waiting after a pass-over")
	}
	if h.passedOver(rowKey{stepID: "a", cores: 4}, holdT0.Add(10*time.Minute)) {
		t.Error("a row of the same step with other cores shares the clock")
	}

	mustTake(t, h, holdOf("a", "w1", "f"), holdT0.Add(10*time.Minute))
	if _, ok := h.end("w1", k); !ok {
		t.Fatal("end: no hold")
	}
	if !h.passedOver(k, holdT0.Add(11*time.Minute)) {
		t.Error("not overdue after its hold ended, want the clock kept")
	}
}

func TestWorkerHolds_TakeNeedsAnOverdueClock(t *testing.T) {
	const wait = 10 * time.Minute
	c := holdOf("a", "w1", "f")
	for _, tc := range []struct {
		name string
		wait time.Duration
		seen bool // the row was passed over at holdT0
		at   time.Duration
		want bool
	}{
		{"no clock", wait, false, wait, false},
		{"not overdue", wait, true, wait - time.Nanosecond, false},
		{"overdue", wait, true, wait, true},
		{"off", 0, true, wait, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unmeteredHolds(tc.wait)
			if tc.seen {
				h.passedOver(c.row, holdT0)
			}
			if got := h.mayTake(c, holdT0.Add(tc.at)); got != tc.want {
				t.Errorf("mayTake = %v, want %v", got, tc.want)
			}
			if _, got := h.take(c, holdT0.Add(tc.at)); got != tc.want {
				t.Errorf("take = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWorkerHolds_OnePerRowAndWorker(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	h.setCaps(map[string]int{"f": 10})
	mustTake(t, h, holdOf("a", "w1", "f"), holdT0)

	mustRefuse(t, h, holdOf("a", "w2", "f"), holdT0)
	mustRefuse(t, h, holdOf("b", "w1", "f"), holdT0)
	mustRefuse(t, h, holdOf("a", "w1", "f"), holdT0)
	// A hold past its limit is given up to others, never renewed or swapped by
	// the worker that has it.
	mustRefuse(t, h, holdOf("a", "w1", "f"), holdT0.Add(2*time.Hour))
	mustRefuse(t, h, holdOf("b", "w1", "f"), holdT0.Add(2*time.Hour))

	// Another row of the same step is another row.
	other := holdOf("a", "w2", "f")
	other.row.cores = 4
	mustTake(t, h, other, holdT0)
}

func TestWorkerHolds_HeldMeetEnd(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	if _, ok := h.held("w1"); ok {
		t.Fatal("held before a take")
	}
	c := holdOf("a", "w1", "f")
	c.need = store.Resources{Cores: 8, MemoryMB: 100}
	c.place = store.ReadyStepCursor{JobPriority: 50, JobID: c.jobID, StepID: "a"}
	mustTake(t, h, c, holdT0)

	want := c
	want.since, want.met = holdT0, holdT0
	if got, ok := h.held("w1"); !ok || got != want {
		t.Errorf("held = %+v, %v, want %+v", got, ok, want)
	}

	want.place.JobPriority, want.met = 90, holdT0.Add(time.Minute)
	want.need.Cores = 16
	if !h.meet("w1", c.row, want.place, want.need, want.met) {
		t.Error("meet of the held row = false, want true")
	}
	if h.meet("w1", holdRow("b"), store.ReadyStepCursor{}, store.Resources{}, holdT0.Add(time.Hour)) {
		t.Error("meet of a row the worker does not hold for = true, want false")
	}
	if h.meet("w2", c.row, want.place, want.need, want.met) {
		t.Error("meet by a worker that holds nothing = true, want false")
	}
	if got, ok := h.held("w1"); !ok || got != want {
		t.Errorf("held after meet = %+v, %v, want %+v", got, ok, want)
	}
	wantHeld(t, h, "a@w1")

	if _, ok := h.end("w1", holdRow("b")); ok {
		t.Error("end for a row the worker does not hold for = true")
	}
	if _, ok := h.end("w2", holdRow("a")); ok {
		t.Error("end for a worker that holds nothing = true")
	}
	if got, ok := h.end("w1", holdRow("a")); !ok || got != want {
		t.Errorf("end = %+v, %v, want %+v", got, ok, want)
	}
	if _, ok := h.end("w1", holdRow("a")); ok {
		t.Error("a second end = true, want false")
	}
	wantHeld(t, h)
	mustTake(t, h, holdOf("a", "w2", "f"), holdT0)
}

func TestWorkerHolds_Drop(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
	h.drop(holdRow("a"))
	if h.waiting(holdRow("a")) {
		t.Error("waiting after drop")
	}
	wantHeld(t, h, "a@w1")
	if h.passedOver(holdRow("a"), holdT0.Add(30*time.Minute)) {
		t.Error("overdue at the first pass-over after a drop, want a new clock")
	}
	// The row still has its hold, so a second worker is refused until the
	// first limit.
	mustRefuse(t, h, holdOf("a", "w2", "f"), holdT0.Add(59*time.Minute))
	if got := mustTake(t, h, holdOf("a", "w2", "f"), holdT0.Add(time.Hour)); got == nil || got.workerID != "w1" {
		t.Errorf("displaced = %+v, want w1's hold", got)
	}
}

func TestWorkerHolds_Cap(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	h.setCaps(map[string]int{"one": 1, "two": 2})

	mustTake(t, h, holdOf("a", "w1", "one"), holdT0)
	mustRefuse(t, h, holdOf("b", "w2", "one"), holdT0)

	mustTake(t, h, holdOf("c", "w3", "two"), holdT0)
	mustTake(t, h, holdOf("d", "w4", "two"), holdT0)
	mustRefuse(t, h, holdOf("e", "w5", "two"), holdT0)

	mustTake(t, h, holdOf("f", "w6", "unlisted"), holdT0)
	mustRefuse(t, h, holdOf("g", "w7", "unlisted"), holdT0)

	// A hold that ends gives its place back.
	h.end("w1", holdRow("a"))
	mustTake(t, h, holdOf("b", "w2", "one"), holdT0)

	// New caps replace the old ones whole: "two" is no longer listed.
	h.setCaps(map[string]int{"one": 2})
	mustTake(t, h, holdOf("a", "w1", "one"), holdT0)
	h.end("w3", holdRow("c"))
	mustRefuse(t, h, holdOf("c", "w3", "two"), holdT0)
}

func TestWorkerHolds_Takeover(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wait  time.Duration
		first time.Duration
	}{
		{"an hour when the wait is shorter", 10 * time.Minute, time.Hour},
		{"the wait when it is longer", 2 * time.Hour, 2 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unmeteredHolds(tc.wait)
			// Room to spare, so only the row's own hold is in question.
			h.setCaps(map[string]int{"f": 10})
			mustTake(t, h, holdOf("a", "w1", "f"), holdT0)

			mustRefuse(t, h, holdOf("a", "w2", "f"), holdT0.Add(tc.first-time.Minute))
			second := holdT0.Add(tc.first)
			got := mustTake(t, h, holdOf("a", "w2", "f"), second)
			if got == nil || got.workerID != "w1" || !got.since.Equal(holdT0) {
				t.Fatalf("displaced = %+v, want w1's hold", got)
			}
			wantHeld(t, h, "a@w2")
			if _, ok := h.held("w1"); ok {
				t.Error("w1 still holds after the takeover")
			}

			mustRefuse(t, h, holdOf("a", "w3", "f"), second.Add(2*tc.first-time.Minute))
			third := second.Add(2 * tc.first)
			if got := mustTake(t, h, holdOf("a", "w3", "f"), third); got == nil || got.workerID != "w2" {
				t.Fatalf("displaced = %+v, want w2's hold", got)
			}

			mustRefuse(t, h, holdOf("a", "w4", "f"), third.Add(4*tc.first-time.Minute))
			mustTake(t, h, holdOf("a", "w4", "f"), third.Add(4*tc.first))
		})
	}
}

func TestWorkerHolds_TakeoverAtCap(t *testing.T) {
	t.Run("another row takes the place", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		h.setCaps(map[string]int{"f": 1})
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		mustRefuse(t, h, holdOf("b", "w2", "f"), holdT0.Add(59*time.Minute))
		at := holdT0.Add(time.Hour)
		if got := mustTake(t, h, holdOf("b", "w2", "f"), at); got == nil || got.row != holdRow("a") {
			t.Fatalf("displaced = %+v, want a's hold", got)
		}
		wantHeld(t, h, "b@w2")

		// b was never taken over, so its limit is the first one; a's doubled.
		at = at.Add(time.Hour)
		if got := mustTake(t, h, holdOf("a", "w1", "f"), at); got == nil || got.row != holdRow("b") {
			t.Fatalf("displaced = %+v, want b's hold", got)
		}
		mustRefuse(t, h, holdOf("c", "w3", "f"), at.Add(119*time.Minute))
		mustTake(t, h, holdOf("c", "w3", "f"), at.Add(120*time.Minute))
	})

	t.Run("the oldest hold past its own limit goes", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		h.setCaps(map[string]int{"f": 3})
		// w1 takes a over, which doubles a's limit to two hours. a@w1 is then
		// f's oldest hold, and still within its limit at 70 minutes.
		mustTake(t, h, holdOf("a", "w0", "f"), holdT0.Add(-time.Hour))
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		mustTake(t, h, holdOf("b", "w2", "f"), holdT0.Add(time.Minute))
		mustTake(t, h, holdOf("c", "w3", "f"), holdT0.Add(2*time.Minute))
		// Older than all of them, but in another farm.
		mustTake(t, h, holdOf("z", "w9", "g"), holdT0.Add(-time.Hour))

		if got := mustTake(t, h, holdOf("d", "w4", "f"), holdT0.Add(70*time.Minute)); got == nil || got.row != holdRow("b") {
			t.Fatalf("displaced = %+v, want b's hold", got)
		}
		wantHeld(t, h, "a@w1", "c@w3", "d@w4", "z@w9")
	})

	t.Run("a takeover of the same row displaces only that row", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		h.setCaps(map[string]int{"f": 2})
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		mustTake(t, h, holdOf("b", "w2", "f"), holdT0.Add(time.Minute))
		if got := mustTake(t, h, holdOf("b", "w3", "f"), holdT0.Add(2*time.Hour)); got == nil || got.workerID != "w2" {
			t.Fatalf("displaced = %+v, want w2's hold", got)
		}
		wantHeld(t, h, "a@w1", "b@w3")
	})

	t.Run("a row whose job changed farm does not pass the new farm's cap", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		mustTake(t, h, holdOf("b", "w2", "g"), holdT0)
		mustRefuse(t, h, holdOf("a", "w3", "g"), holdT0.Add(2*time.Hour))
	})

	t.Run("a lowered cap does not stop takeovers", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		h.setCaps(map[string]int{"f": 2})
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		mustTake(t, h, holdOf("b", "w2", "f"), holdT0)
		h.setCaps(map[string]int{"f": 1})
		mustTake(t, h, holdOf("a", "w3", "f"), holdT0.Add(time.Hour))
		wantHeld(t, h, "a@w3", "b@w2")
	})
}

func TestWorkerHolds_CheckFailed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		worker    string
		wantOther bool // w2 may take while w1 may not
	}{
		{"one worker", "w1", true},
		{"every worker", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unmeteredHolds(10 * time.Minute)
			makeOverdue(h, holdRow("a"), holdT0)
			makeOverdue(h, holdRow("b"), holdT0)
			h.checkFailed(holdRow("a"), tc.worker, holdT0)

			at := holdT0.Add(time.Minute - time.Nanosecond)
			mustRefuse(t, h, holdOf("a", "w1", "f"), at)
			if got := h.mayTake(holdOf("a", "w2", "f"), at); got != tc.wantOther {
				t.Errorf("mayTake on another worker = %v, want %v", got, tc.wantOther)
			}
			if !h.mayTake(holdOf("b", "w1", "f"), at) {
				t.Error("mayTake for another row = false, want true")
			}
			mustTake(t, h, holdOf("a", "w1", "f"), holdT0.Add(time.Minute))
		})
	}

	t.Run("both are remembered", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		makeOverdue(h, holdRow("a"), holdT0)
		h.checkFailed(holdRow("a"), "", holdT0)
		h.checkFailed(holdRow("a"), "w1", holdT0.Add(30*time.Second))
		if h.mayTake(holdOf("a", "w2", "f"), holdT0.Add(time.Minute-time.Nanosecond)) {
			t.Error("a later failure on w1 forgot the one on every worker")
		}
		at := holdT0.Add(time.Minute)
		mustRefuse(t, h, holdOf("a", "w1", "f"), at)
		if !h.mayTake(holdOf("a", "w2", "f"), at) {
			t.Error("w2 is still refused after the farm-wide failure ended")
		}
	})

	t.Run("a row with no clock remembers nothing", func(t *testing.T) {
		h := unmeteredHolds(10 * time.Minute)
		h.checkFailed(holdRow("a"), "", holdT0)
		if h.waiting(holdRow("a")) {
			t.Error("a failed check started a clock")
		}
	})
}

func TestWorkerHolds_Unseen(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	now := holdT0.Add(5 * time.Hour)
	for step, ago := range map[string]time.Duration{
		"fresh": 59 * time.Minute, "hour": 60 * time.Minute, "older": 90 * time.Minute, "oldest": 3 * time.Hour,
	} {
		h.passedOver(holdRow(step), holdT0)
		h.passedOver(holdRow(step), now.Add(-ago))
	}

	unseen := func(at time.Time, limit int) (steps []string) {
		for _, k := range h.unseen(at, limit) {
			steps = append(steps, k.stepID)
		}
		slices.Sort(steps)
		return steps
	}
	assertUnseen := func(at time.Time, limit int, want ...string) {
		t.Helper()
		if got := unseen(at, limit); !slices.Equal(got, want) {
			t.Errorf("unseen at %v, limit %d = %v, want %v", at.Sub(now), limit, got, want)
		}
	}
	assertUnseen(now, 0)
	// Which two come first is not specified, but each comes once.
	first := unseen(now, 2)
	if len(first) != 2 {
		t.Errorf("unseen with limit 2 = %v, want two rows", first)
	}
	both := append(first, unseen(now, 2)...)
	slices.Sort(both)
	if want := []string{"hour", "older", "oldest"}; !slices.Equal(both, want) {
		t.Errorf("two calls of unseen = %v, want %v", both, want)
	}
	assertUnseen(now, 2)
	assertUnseen(now.Add(30*time.Minute), 10, "fresh")
	h.passedOver(holdRow("older"), now.Add(45*time.Minute))
	assertUnseen(now.Add(60*time.Minute-time.Nanosecond), 10)
	h.drop(holdRow("oldest"))
	assertUnseen(now.Add(60*time.Minute), 10, "hour")

	if !h.passedOver(holdRow("hour"), now.Add(time.Hour)) {
		t.Error("a look-up restarted the clock")
	}
}

func TestWorkerHolds_Bounded(t *testing.T) {
	h := unmeteredHolds(10 * time.Minute)
	for i := range 10_000 {
		h.passedOver(holdRow(fmt.Sprintf("s%d", i)), holdT0)
	}
	late := holdT0.Add(time.Hour)
	if h.passedOver(holdRow("new"), late) || h.waiting(holdRow("new")) {
		t.Error("a clock started past the bound")
	}
	if !h.passedOver(holdRow("s0"), late) {
		t.Error("a full table stopped an existing clock")
	}
	h.drop(holdRow("s0"))
	if h.passedOver(holdRow("new"), late) {
		t.Error("overdue at its first pass-over")
	}
	if !h.waiting(holdRow("new")) {
		t.Error("no clock after a place was freed")
	}
}

// TestWorkerHolds_ConcurrentTake has 50 workers take at once. Each also runs
// the calls a walk and the sweep make around a take, so the race detector sees
// every method against every other.
func TestWorkerHolds_ConcurrentTake(t *testing.T) {
	const workers = 50
	for _, tc := range []struct {
		name          string
		cap           int
		step          func(i int) string
		at            time.Time
		seed          bool // a hold of "a" on "old", taken at holdT0
		wantTaken     int
		wantDisplaced int
	}{
		{
			name: "one row", cap: workers, step: func(int) string { return "a" },
			at: holdT0, wantTaken: 1,
		},
		{
			name: "a row each, past the cap", cap: 3, step: func(i int) string { return fmt.Sprintf("s%d", i) },
			at: holdT0, wantTaken: 3,
		},
		{
			name: "one row held past its limit", cap: workers, step: func(int) string { return "a" },
			at: holdT0.Add(time.Hour), seed: true, wantTaken: 1, wantDisplaced: 1,
		},
		{
			name: "a row each, one place held past its limit", cap: 1, step: func(i int) string { return fmt.Sprintf("s%d", i) },
			at: holdT0.Add(time.Hour), seed: true, wantTaken: 1, wantDisplaced: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unmeteredHolds(10 * time.Minute)
			h.setCaps(map[string]int{"f": tc.cap})
			if tc.seed {
				mustTake(t, h, holdOf("a", "old", "f"), holdT0)
			}

			var (
				wg        sync.WaitGroup
				mu        sync.Mutex
				taken     []string
				displaced int
			)
			start := make(chan struct{})
			for i := range workers {
				c := holdOf(tc.step(i), fmt.Sprintf("w%d", i), "f")
				wg.Go(func() {
					<-start
					makeOverdue(h, c.row, tc.at)
					h.mayTake(c, tc.at)
					d, ok := h.take(c, tc.at)
					h.meet(c.workerID, c.row, c.place, c.need, tc.at)
					h.held(c.workerID)
					h.waiting(c.row)
					h.checkFailed(c.row, c.workerID, tc.at)
					h.unseen(tc.at, 10)
					h.setCaps(map[string]int{"f": tc.cap})
					h.list()
					h.end("nobody", c.row)
					h.drop(holdRow("nothing"))

					mu.Lock()
					defer mu.Unlock()
					if ok {
						taken = append(taken, c.row.stepID+"@"+c.workerID)
					}
					if d != nil {
						displaced++
					}
				})
			}
			close(start)
			wg.Wait()

			if len(taken) != tc.wantTaken || displaced != tc.wantDisplaced {
				t.Errorf("taken %d, displaced %d, want %d and %d", len(taken), displaced, tc.wantTaken, tc.wantDisplaced)
			}
			slices.Sort(taken)
			wantHeld(t, h, taken...)
		})
	}
}

// TestWorkerHolds_FullFarm checks that a farm remembered as being at its cap is
// forgotten once something lets it take a hold. In most cases farm f, with a cap
// of 2, refuses row c before the change is made.
func TestWorkerHolds_FullFarm(t *testing.T) {
	const wait = 10 * time.Minute
	c := holdOf("c", "w9", "f")
	for _, tc := range []struct {
		name string
		// change is made after the refusal, and returns when c can take a hold.
		change func(h *workerHolds) time.Time
		want   string // the row that gives up its place, "" for none
	}{
		{"a hold of the farm ends", func(h *workerHolds) time.Time {
			h.end("w1", holdRow("a"))
			return holdT0.Add(30 * time.Minute)
		}, ""},
		{"the cap is raised", func(h *workerHolds) time.Time {
			h.setCaps(map[string]int{"f": 3})
			return holdT0.Add(30 * time.Minute)
		}, ""},
		{"time passes", func(*workerHolds) time.Time { return holdT0.Add(time.Hour) }, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unmeteredHolds(wait)
			h.setCaps(map[string]int{"f": 2, "g": 1})
			mustTake(t, h, holdOf("b", "w2", "f"), holdT0)
			mustTake(t, h, holdOf("a", "w1", "f"), holdT0.Add(time.Minute))
			mustTake(t, h, holdOf("z", "w8", "g"), holdT0)
			mustRefuse(t, h, c, holdT0.Add(29*time.Minute))
			due := tc.change(h)
			if tc.want != "" {
				mustRefuse(t, h, c, due.Add(-time.Nanosecond))
			}
			wantDisplaced(t, mustTake(t, h, c, due), tc.want)
		})
	}

	t.Run("a held row's clock is dropped", func(t *testing.T) {
		h := unmeteredHolds(wait)
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		at := holdT0.Add(time.Hour)
		mustTake(t, h, holdOf("a", "w2", "f"), at) // a's limit is two hours now
		mustRefuse(t, h, c, at.Add(time.Hour))
		h.drop(holdRow("a")) // and one hour again
		wantDisplaced(t, mustTake(t, h, c, at.Add(time.Hour)), "a")
	})

	t.Run("a hold taken later passes its limit first", func(t *testing.T) {
		h := unmeteredHolds(wait)
		h.setCaps(map[string]int{"f": 2})
		mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
		at := holdT0.Add(time.Hour)
		mustTake(t, h, holdOf("a", "w2", "f"), at) // until three hours
		mustRefuse(t, h, holdOf("a", "w3", "f"), at)
		mustTake(t, h, holdOf("b", "w1", "f"), at.Add(time.Minute)) // until two hours and a minute
		mustRefuse(t, h, c, at.Add(time.Hour))
		wantDisplaced(t, mustTake(t, h, c, at.Add(time.Hour+time.Minute)), "b")
		mustRefuse(t, h, holdOf("d", "w4", "f"), at.Add(2*time.Hour-time.Nanosecond))
		wantDisplaced(t, mustTake(t, h, holdOf("d", "w4", "f"), at.Add(2*time.Hour)), "a")
	})
}

// wantDisplaced checks that got is the hold of step's row, or nil when step is
// "".
func wantDisplaced(t *testing.T, got *workerHold, step string) {
	t.Helper()
	switch {
	case step == "" && got != nil:
		t.Errorf("displaced %+v, want nothing", got)
	case step != "" && (got == nil || got.row != holdRow(step)):
		t.Errorf("displaced %+v, want %s's hold", got, step)
	}
}

// admits is [workerHolds.mayTake] decided by looking at every hold, with when
// the hold it would displace was taken, zero for none.
func admits(h *workerHolds, c workerHold, now time.Time) (since time.Time, ok bool) {
	k := h.clocks[c.row]
	if k == nil || now.Sub(k.since) < h.wait || h.byWorker[c.workerID] != nil {
		return time.Time{}, false
	}
	limit := func(row rowKey) time.Duration {
		if k := h.clocks[row]; k != nil {
			return k.limit
		}
		return max(time.Hour, h.wait)
	}
	var own *workerHold
	var past []time.Time // when each hold of the farm past its limit was taken
	n := 0
	for _, x := range h.byWorker {
		isPast := now.Sub(x.since) >= limit(x.row)
		if x.row == c.row {
			if !isPast {
				return time.Time{}, false
			}
			own = x
		}
		if x.farmID == c.farmID {
			n++
			if isPast {
				past = append(past, x.since)
			}
		}
	}
	atCap := n >= h.caps[c.farmID]
	switch {
	case own != nil && (own.farmID == c.farmID || !atCap):
		return own.since, true
	case own == nil && !atCap:
		return time.Time{}, true
	case own != nil || len(past) == 0:
		return time.Time{}, false
	}
	return slices.MinFunc(past, time.Time.Compare), true
}

// TestWorkerHolds_MatchesAPlainScan compares every answer with one found by
// looking at every hold, over random sequences of takes, ends, dropped clocks,
// new caps and time passing. Every row is asked about after each step, so a
// farm at its cap is remembered as such whenever something changes.
func TestWorkerHolds_MatchesAPlainScan(t *testing.T) {
	farms := []string{"f", "g"}
	const rows, workers, steps = 7, 6, 400
	var takes, displaced, refused int
	for seed := range uint64(150) {
		rng := rand.New(rand.NewPCG(seed, 0))
		h := unmeteredHolds(10 * time.Minute)
		newCaps := func() { h.setCaps(map[string]int{"f": 1 + rng.IntN(3), "g": 1 + rng.IntN(3)}) }
		newCaps()
		now := holdT0
		// A row is mostly of one farm, but its job can move to the other.
		candidate := func(row int) workerHold {
			farm := row % len(farms)
			if rng.IntN(10) == 0 {
				farm = 1 - farm
			}
			return holdOf(strconv.Itoa(row), fmt.Sprint("w", rng.IntN(workers)), farms[farm])
		}
		for step := range steps {
			switch op := rng.IntN(10); {
			case op < 4:
				now = now.Add(time.Duration(rng.IntN(40)) * time.Minute)
			case op < 7:
				c := candidate(rng.IntN(rows))
				at := now.Add(-time.Duration(rng.IntN(3)) * time.Minute) // walks begin at different times
				since, want := admits(h, c, at)
				got, ok := h.take(c, at)
				if ok != want || (got == nil) != since.IsZero() || got != nil && !got.since.Equal(since) {
					t.Fatalf("seed %d step %d: take(%s on %s in %s) = %+v, %v, want %v displacing one taken at %v",
						seed, step, c.row.stepID, c.workerID, c.farmID, got, ok, want, since)
				}
				if ok {
					takes++
				}
				if got != nil {
					displaced++
				}
			case op < 8:
				if all := h.list(); len(all) > 0 {
					slices.SortFunc(all, func(a, b workerHold) int { return strings.Compare(a.workerID, b.workerID) })
					x := all[rng.IntN(len(all))]
					h.end(x.workerID, x.row)
				}
			case op < 9:
				h.drop(holdRow(strconv.Itoa(rng.IntN(rows))))
			default:
				newCaps()
			}
			for row := range rows {
				c := candidate(row)
				h.passedOver(c.row, now)
				_, want := admits(h, c, now)
				if got := h.mayTake(c, now); got != want {
					t.Fatalf("seed %d step %d: mayTake(%s on %s in %s) = %v, want %v",
						seed, step, c.row.stepID, c.workerID, c.farmID, got, want)
				}
				if !want {
					refused++
				}
			}
		}
	}
	t.Logf("%d takes, %d of them displacing a hold, and %d refusals", takes, displaced, refused)
	if takes == 0 || displaced == 0 || refused == 0 {
		t.Error("the sequences do not cover takes, takeovers and refusals")
	}
}

// TestWorkerHolds_Gauge checks that the gauge is given the number of holds at
// the start and whenever it changes, however many workers change it at once.
func TestWorkerHolds_Gauge(t *testing.T) {
	gauge := -1.0 // written only under the state's lock
	h := newWorkerHolds(10*time.Minute, func(n float64) { gauge = n })
	want := func(n float64) {
		t.Helper()
		if gauge != n {
			t.Errorf("gauge = %v, want %v", gauge, n)
		}
	}
	want(0)
	h.setCaps(map[string]int{"f": 100})
	mustTake(t, h, holdOf("a", "w1", "f"), holdT0)
	want(1)
	mustTake(t, h, holdOf("a", "w2", "f"), holdT0.Add(time.Hour)) // taken over
	want(1)
	h.end("w1", holdRow("a")) // w1 holds nothing
	want(1)

	var wg sync.WaitGroup
	for i := range 50 {
		c := holdOf(fmt.Sprint("s", i), fmt.Sprint("x", i), "f")
		makeOverdue(h, c.row, holdT0)
		wg.Go(func() {
			h.take(c, holdT0)
			if i%2 == 0 {
				h.end(c.workerID, c.row)
			}
		})
	}
	wg.Wait()
	want(26)
	h.end("w2", holdRow("a"))
	want(25)
}

// TestNew_StartsHoldGaugeAtZero checks that a new leadership term, which builds
// its scheduler on the metrics of the last one, does not start with its holds.
func TestNew_StartsHoldGaugeAtZero(t *testing.T) {
	m := metrics.New()
	m.SchedulerWorkerHolds.Set(3)
	New(DefaultConfig(), newCheckedFake(t), &recordBus{}, m, slog.New(slog.DiscardHandler), ws.NoopNotifier{}, nil)
	if got := testutil.ToFloat64(m.SchedulerWorkerHolds); got != 0 {
		t.Errorf("sqi_scheduler_worker_holds = %v, want 0", got)
	}
}
