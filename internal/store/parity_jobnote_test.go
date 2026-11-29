// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"errors"
	"testing"

	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
)

// seedNotedJob submits a job with no steps carrying note, in status.
func seedNotedJob(t *testing.T, st store.Store, id, note string, status store.JobStatus) store.Job {
	t.Helper()
	farm, queue := seedFarmQueue(t, st)
	seed := storetest.NewJob(id, farm.ID, queue.ID).As(status)
	seed.Sub.Job.Note = note
	return seed.Submit(t, st).Job
}

func TestParity_JobNote_SubmittedAndRead(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			created := seedNotedJob(t, st, "j-note", "line one\nline two", store.JobStatusPending)
			if created.Note != "line one\nline two" {
				t.Fatalf("submitted job note = %q, want it as submitted", created.Note)
			}
			if got := mustJob(t, st, "j-note").Note; got != "line one\nline two" {
				t.Fatalf("GetJob note = %q, want %q", got, "line one\nline two")
			}
		})
	}
}

func TestParity_SetJobNote(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			job := seedNotedJob(t, st, "j-done", "", store.JobStatusCompleted)

			got, err := st.SetJobNote(ctx, job.ID, "approved")
			if err != nil {
				t.Fatalf("SetJobNote: %v", err)
			}
			if got.Note != "approved" || got.Status != store.JobStatusCompleted || !got.UpdatedAt.Equal(job.UpdatedAt) {
				t.Fatalf("SetJobNote = note %q status %s updated %v, want approved, completed, updated %v kept",
					got.Note, got.Status, got.UpdatedAt, job.UpdatedAt)
			}
			if stored := mustJob(t, st, job.ID); stored.Note != "approved" {
				t.Fatalf("GetJob note = %q, want approved", stored.Note)
			}

			cleared, err := st.SetJobNote(ctx, job.ID, "")
			if err != nil || cleared.Note != "" {
				t.Fatalf("SetJobNote clear = %q, %v; want empty, nil", cleared.Note, err)
			}

			if _, err := st.SetJobNote(ctx, "no-such-job", "x"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("unknown job: err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestParity_UpdateJob_KeepsNote(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			job := seedNotedJob(t, st, "j-keep", "", store.JobStatusPending)
			if _, err := st.SetJobNote(ctx, job.ID, "keep me"); err != nil {
				t.Fatalf("SetJobNote: %v", err)
			}

			upd := mustJob(t, st, job.ID)
			upd.Note = "clobber"
			upd.Priority = 80
			got, err := st.UpdateJob(ctx, upd)
			if err != nil {
				t.Fatalf("UpdateJob: %v", err)
			}
			if got.Note != "keep me" || got.Priority != 80 {
				t.Fatalf("UpdateJob = note %q priority %d, want keep me, 80", got.Note, got.Priority)
			}
			if stored := mustJob(t, st, job.ID); stored.Note != "keep me" {
				t.Fatalf("GetJob after UpdateJob note = %q, want keep me", stored.Note)
			}
		})
	}
}

func TestParity_ListJobs_SearchesNote(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			farm, queue := seedFarmQueue(t, st)
			noted := storetest.NewJob("j-noted", farm.ID, queue.ID)
			noted.Sub.Job.Note = "wrong camera"
			noted.Submit(t, st)
			storetest.NewJob("j-plain", farm.ID, queue.ID).Submit(t, st)

			page, err := st.ListJobs(t.Context(), store.ListJobsOptions{Search: "camera", Pagination: store.Pagination{Limit: 10}})
			if err != nil {
				t.Fatalf("ListJobs: %v", err)
			}
			if ids := jobIDs(page.Items); len(ids) != 1 || ids[0] != "j-noted" {
				t.Fatalf("Search camera = %v, want [j-noted]", ids)
			}
		})
	}
}
