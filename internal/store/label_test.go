// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/store"
)

func TestValidLabelName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"maya", true},
		{"Maya", true},
		{"9lives", true},
		{"a", true},
		{"shot_010.v2-final", true},
		{strings.Repeat("a", 32), true},
		{"", false},
		{strings.Repeat("a", 33), false},
		{"-maya", false},
		{".maya", false},
		{"_maya", false},
		{"two words", false},
		{"a,b", false},
		{"café", false},
		{"maya\n", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.name), func(t *testing.T) {
			if got := store.ValidLabelName(tt.name); got != tt.want {
				t.Errorf("ValidLabelName(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestValidLabelColor(t *testing.T) {
	want := []string{"red", "orange", "amber", "yellow", "lime", "green", "teal", "cyan", "blue", "indigo", "purple", "pink", "gray"}
	if !slices.Equal(store.LabelColors, want) {
		t.Fatalf("LabelColors = %v, want %v", store.LabelColors, want)
	}
	for _, c := range want {
		if !store.ValidLabelColor(c) {
			t.Errorf("ValidLabelColor(%q) = false, want true", c)
		}
	}
	for _, c := range []string{"", "Red", "grey", "#ff0000", "magenta"} {
		if store.ValidLabelColor(c) {
			t.Errorf("ValidLabelColor(%q) = true, want false", c)
		}
	}
}

func TestProductLabelKey(t *testing.T) {
	if got := store.ProductLabelKey("Studio/Maya-Render"); got != "studio/maya-render" {
		t.Errorf("ProductLabelKey = %q, want %q", got, "studio/maya-render")
	}
}

func TestUnknownLabelsError(t *testing.T) {
	err := error(&store.UnknownLabelsError{Names: []string{"nope", "gone"}})
	if !errors.Is(err, store.ErrUnknownLabel) {
		t.Error("errors.Is(UnknownLabelsError, ErrUnknownLabel) = false, want true")
	}
	if msg := err.Error(); !strings.Contains(msg, "nope") || !strings.Contains(msg, "gone") {
		t.Errorf("Error() = %q, want it to name nope and gone", msg)
	}
	wrapped := fmt.Errorf("set labels: %w", err)
	var ule *store.UnknownLabelsError
	if !errors.As(wrapped, &ule) || !slices.Equal(ule.Names, []string{"nope", "gone"}) {
		t.Errorf("errors.As(wrapped) = %v, want Names [nope gone]", ule)
	}
}

func TestDedupeLabelNames(t *testing.T) {
	got := store.DedupeLabelNames([]string{"MAYA", "lighting", "maya", "Lighting", "nuke"})
	want := []string{"MAYA", "lighting", "nuke"}
	if !slices.Equal(got, want) {
		t.Errorf("DedupeLabelNames = %v, want %v", got, want)
	}
}

func TestLimitAndFilterLabelNames(t *testing.T) {
	distinct := make([]string, store.MaxLabelsPerJob+1)
	for i := range distinct {
		distinct[i] = fmt.Sprintf("l%d", i)
	}
	tests := []struct {
		name       string
		in         []string
		limit      []string // LimitLabelNames result; nil means ErrTooManyLabels
		filter     []string // LabelFilterNames result; nil means ErrTooManyLabels
		filterSame bool     // filter equals limit
	}{
		{name: "none", in: nil, limit: []string{}, filterSame: true},
		{name: "repeats", in: []string{"MAYA", "maya", "nuke"}, limit: []string{"MAYA", "nuke"}, filterSame: true},
		{name: "blanks", in: []string{"", "maya", " ", "\t"}, limit: []string{"", "maya", " ", "\t"}, filter: []string{"maya"}},
		{name: "at the limit", in: distinct[:store.MaxLabelsPerJob], limit: distinct[:store.MaxLabelsPerJob], filterSame: true},
		{name: "over the limit", in: distinct, filterSame: true},
		{name: "over the limit with blanks", in: append([]string{"", " "}, distinct[1:]...), filter: distinct[1:]},
	}
	check := func(t *testing.T, fn string, got []string, err error, want []string) {
		t.Helper()
		if want == nil {
			if !errors.Is(err, store.ErrTooManyLabels) {
				t.Errorf("%s = %v, %v; want ErrTooManyLabels", fn, got, err)
			}
			return
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s = %q, %v; want %q", fn, got, err, want)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := slices.Clone(tt.in)
			got, err := store.LimitLabelNames(in)
			check(t, "LimitLabelNames", got, err, tt.limit)
			want := tt.filter
			if tt.filterSame {
				want = tt.limit
			}
			got, err = store.LabelFilterNames(in)
			check(t, "LabelFilterNames", got, err, want)
			if !slices.Equal(in, tt.in) {
				t.Errorf("input changed to %q, want %q", in, tt.in)
			}
		})
	}
}

// mustCreateLabel creates a label named name with color teal.
func mustCreateLabel(t *testing.T, st store.Store, name string) store.Label {
	t.Helper()
	l, err := st.CreateLabel(context.Background(), store.Label{Name: name, Color: "teal"})
	if err != nil {
		t.Fatalf("CreateLabel(%q): %v", name, err)
	}
	return l
}

// labelNames returns the names of ls, in order.
func labelNames(ls []store.Label) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Name
	}
	return out
}

func TestLabelStore_CRUD(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			created, err := st.CreateLabel(ctx, store.Label{Name: "Maya", Color: "teal", Description: "Maya scenes"})
			if err != nil {
				t.Fatalf("CreateLabel: %v", err)
			}
			if created.ID == "" {
				t.Fatal("CreateLabel returned an empty ID")
			}
			if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
				t.Fatalf("timestamps not set: %+v", created)
			}
			if created.Name != "Maya" || created.Color != "teal" || created.Description != "Maya scenes" {
				t.Fatalf("CreateLabel = %+v", created)
			}

			got, err := st.GetLabel(ctx, created.ID)
			if err != nil {
				t.Fatalf("GetLabel: %v", err)
			}
			if got.ID != created.ID || got.Name != created.Name || got.Color != created.Color ||
				got.Description != created.Description || !got.CreatedAt.Equal(created.CreatedAt) ||
				!got.UpdatedAt.Equal(created.UpdatedAt) {
				t.Fatalf("GetLabel = %+v, want %+v", got, created)
			}

			mustCreateLabel(t, st, "zeta")
			mustCreateLabel(t, st, "alpha")
			list, err := st.ListLabels(ctx)
			if err != nil {
				t.Fatalf("ListLabels: %v", err)
			}
			if names := labelNames(list); !slices.Equal(names, []string{"alpha", "Maya", "zeta"}) {
				t.Fatalf("ListLabels names = %v, want [alpha Maya zeta]", names)
			}

			got.Color = "yellow"
			updated, err := st.UpdateLabel(ctx, got)
			if err != nil {
				t.Fatalf("UpdateLabel: %v", err)
			}
			if updated.Color != "yellow" || updated.Name != "Maya" || updated.ID != created.ID {
				t.Fatalf("UpdateLabel = %+v", updated)
			}
			if !updated.CreatedAt.Equal(created.CreatedAt) {
				t.Errorf("UpdateLabel changed CreatedAt: %v -> %v", created.CreatedAt, updated.CreatedAt)
			}
			if reread, err := st.GetLabel(ctx, created.ID); err != nil || reread.Color != "yellow" {
				t.Fatalf("GetLabel after update = %+v, %v; want color yellow", reread, err)
			}
			if _, err := st.UpdateLabel(ctx, store.Label{ID: "missing", Name: "x", Color: "red"}); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("UpdateLabel(missing) = %v, want ErrNotFound", err)
			}

			if err := st.DeleteLabel(ctx, created.ID); err != nil {
				t.Fatalf("DeleteLabel: %v", err)
			}
			if _, err := st.GetLabel(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetLabel after delete = %v, want ErrNotFound", err)
			}
			if err := st.DeleteLabel(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("second DeleteLabel = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestLabelStore_DuplicateNameCaseInsensitive(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			mustCreateLabel(t, st, "maya")
			if _, err := st.CreateLabel(context.Background(), store.Label{Name: "MAYA", Color: "red"}); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("CreateLabel(MAYA) = %v, want ErrConflict", err)
			}
		})
	}
}

func TestLabelStore_RenameCase(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			maya := mustCreateLabel(t, st, "maya")
			maya.Name = "Maya"
			renamed, err := st.UpdateLabel(ctx, maya)
			if err != nil {
				t.Fatalf("rename maya -> Maya: %v", err)
			}
			if renamed.Name != "Maya" {
				t.Fatalf("renamed name = %q, want Maya", renamed.Name)
			}

			nuke := mustCreateLabel(t, st, "nuke")
			nuke.Name = "MAYA"
			if _, err := st.UpdateLabel(ctx, nuke); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("rename nuke -> MAYA = %v, want ErrConflict", err)
			}
			if got, err := st.GetLabel(ctx, nuke.ID); err != nil || got.Name != "nuke" {
				t.Fatalf("nuke after refused rename = %+v, %v; want name nuke", got, err)
			}
		})
	}
}

func TestLabelStore_ProductDefaults(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			mustCreateLabel(t, st, "lighting")

			set, err := st.SetProductLabels(ctx, "Maya-Render", []string{"MAYA", "lighting", "maya"})
			if err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}
			if names := labelNames(set); !slices.Equal(names, []string{"lighting", "maya"}) {
				t.Fatalf("SetProductLabels names = %v, want [lighting maya]", names)
			}

			byProduct, err := st.ListProductLabels(ctx, []string{"maya-render", "nuke"})
			if err != nil {
				t.Fatalf("ListProductLabels: %v", err)
			}
			if names := labelNames(byProduct["maya-render"]); !slices.Equal(names, []string{"lighting", "maya"}) {
				t.Fatalf("ListProductLabels[maya-render] = %v, want [lighting maya]", names)
			}
			if _, ok := byProduct["nuke"]; ok {
				t.Fatalf("ListProductLabels has key nuke: %v", byProduct)
			}
			if len(byProduct) != 1 {
				t.Fatalf("ListProductLabels = %v, want one key", byProduct)
			}

			_, err = st.SetProductLabels(ctx, "Maya-Render", []string{"nope", "lighting", "gone", "NOPE"})
			var unknown *store.UnknownLabelsError
			if !errors.As(err, &unknown) || !errors.Is(err, store.ErrUnknownLabel) {
				t.Fatalf("SetProductLabels with unknown names = %v, want UnknownLabelsError", err)
			}
			if !slices.Equal(unknown.Names, []string{"nope", "gone"}) {
				t.Fatalf("unknown names = %v, want [nope gone]", unknown.Names)
			}
			assertProductLabels(t, st, "MAYA-RENDER", []string{"lighting", "maya"})

			many := make([]string, 0, store.MaxLabelsPerJob+1)
			for i := range store.MaxLabelsPerJob + 1 {
				n := fmt.Sprintf("bulk-%02d", i)
				mustCreateLabel(t, st, n)
				many = append(many, n)
			}
			if _, err := st.SetProductLabels(ctx, "maya-render", many); !errors.Is(err, store.ErrTooManyLabels) {
				t.Fatalf("SetProductLabels with %d names = %v, want ErrTooManyLabels", len(many), err)
			}
			assertProductLabels(t, st, "maya-render", []string{"lighting", "maya"})
			if _, err := st.SetProductLabels(ctx, "maya-render", many[:store.MaxLabelsPerJob]); err != nil {
				t.Fatalf("SetProductLabels with %d names: %v", store.MaxLabelsPerJob, err)
			}
			assertProductLabels(t, st, "maya-render", many[:store.MaxLabelsPerJob])

			if _, err := st.SetProductLabels(ctx, "maya-render", nil); err != nil {
				t.Fatalf("SetProductLabels(nil): %v", err)
			}
			byProduct, err = st.ListProductLabels(ctx, []string{"maya-render"})
			if err != nil {
				t.Fatalf("ListProductLabels after clear: %v", err)
			}
			if len(byProduct) != 0 {
				t.Fatalf("ListProductLabels after clear = %v, want empty", byProduct)
			}
		})
	}
}

// assertProductLabels fails unless product's default labels are named want, in order.
func assertProductLabels(t *testing.T, st store.Store, product string, want []string) {
	t.Helper()
	byProduct, err := st.ListProductLabels(context.Background(), []string{product})
	if err != nil {
		t.Fatalf("ListProductLabels(%q): %v", product, err)
	}
	key := store.ProductLabelKey(product)
	if names := labelNames(byProduct[key]); !slices.Equal(names, want) {
		t.Fatalf("defaults of %q = %v, want %v", product, names, want)
	}
}

func TestLabelStore_DeleteCascadesProductDefaults(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			maya := mustCreateLabel(t, st, "maya")
			lighting := mustCreateLabel(t, st, "lighting")
			mustCreateLabel(t, st, "unused")
			if _, err := st.SetProductLabels(ctx, "maya-render", []string{"maya", "lighting"}); err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}

			usage, err := st.LabelUsage(ctx)
			if err != nil {
				t.Fatalf("LabelUsage: %v", err)
			}
			want := map[string]store.LabelUsage{
				maya.ID:     {Products: 1},
				lighting.ID: {Products: 1},
			}
			if !maps.Equal(usage, want) {
				t.Fatalf("LabelUsage before delete = %v, want %v", usage, want)
			}

			if err := st.DeleteLabel(ctx, maya.ID); err != nil {
				t.Fatalf("DeleteLabel: %v", err)
			}
			assertProductLabels(t, st, "maya-render", []string{"lighting"})

			usage, err = st.LabelUsage(ctx)
			if err != nil {
				t.Fatalf("LabelUsage after delete: %v", err)
			}
			if _, ok := usage[maya.ID]; ok {
				t.Errorf("LabelUsage after delete reports the deleted label: %v", usage)
			}
			if usage[lighting.ID] != (store.LabelUsage{Products: 1}) {
				t.Errorf("LabelUsage[lighting] = %+v, want Products 1", usage[lighting.ID])
			}
		})
	}
}

// kelvinKaya is "Kaya" spelled with U+212A KELVIN SIGN, which Unicode case
// folding maps to "k" but ASCII folding leaves alone.
const kelvinKaya = "Kaya"

func TestDedupeLabelNames_FoldsASCIIOnly(t *testing.T) {
	got := store.DedupeLabelNames([]string{"kaya", kelvinKaya, "KAYA"})
	want := []string{"kaya", kelvinKaya}
	if !slices.Equal(got, want) {
		t.Errorf("DedupeLabelNames = %q, want %q", got, want)
	}
}

func TestASCIIToLower(t *testing.T) {
	for in, want := range map[string]string{"MaYa-01": "maya-01", kelvinKaya: kelvinKaya, "ΔELTA": "Δelta"} {
		if got := store.ASCIIToLower(in); got != want {
			t.Errorf("ASCIIToLower(%q) = %q, want %q", in, got, want)
		}
	}
}

// submissionAs returns base with its job, steps and tasks given IDs derived
// from id, so one store can hold several copies of submissionFixture.
func submissionAs(base store.JobSubmission, id string) store.JobSubmission {
	sub := base
	sub.Job.ID = id
	sub.Steps = make([]store.Step, len(base.Steps))
	for i, s := range base.Steps {
		s.ID, s.JobID = id+"-"+s.ID, id
		sub.Steps[i] = s
	}
	sub.Tasks = make([]store.Task, len(base.Tasks))
	for i, task := range base.Tasks {
		task.ID, task.JobID, task.StepID = id+"-"+task.ID, id, id+"-"+task.StepID
		sub.Tasks[i] = task
	}
	return sub
}

// submitLabelled submits a copy of base as job id carrying labels, and returns
// the job as stored.
func submitLabelled(t *testing.T, st store.Store, base store.JobSubmission, id string, labels ...string) store.Job {
	t.Helper()
	sub := submissionAs(base, id)
	sub.Labels = labels
	out, err := st.CreateJobSubmission(context.Background(), sub)
	if err != nil {
		t.Fatalf("CreateJobSubmission(%s, %v): %v", id, labels, err)
	}
	return out.Job
}

// assertJobLabels fails unless ListJobLabels reports job id carrying labels
// named want, in order.
func assertJobLabels(t *testing.T, st store.Store, id string, want []string) {
	t.Helper()
	byJob, err := st.ListJobLabels(context.Background(), []string{id})
	if err != nil {
		t.Fatalf("ListJobLabels(%s): %v", id, err)
	}
	if names := labelNames(byJob[id]); !slices.Equal(names, want) {
		t.Fatalf("ListJobLabels(%s) labels = %v, want %v", id, names, want)
	}
}

// assertNoJob fails unless no job is stored: none is listed and id is not found.
func assertNoJob(t *testing.T, st store.Store, id string) {
	t.Helper()
	page, err := st.ListJobs(context.Background(), store.ListJobsOptions{})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if page.Total != 0 {
		t.Fatalf("ListJobs total = %d, want 0: a refused submission wrote a job", page.Total)
	}
	if _, err := st.GetJob(context.Background(), id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetJob(%s) = %v, want ErrNotFound", id, err)
	}
}

func TestLabelStore_SubmissionAppliesDefaultsAndRequested(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			mustCreateLabel(t, st, "lighting")
			mustCreateLabel(t, st, "unused")
			if _, err := st.SetProductLabels(ctx, "maya-render", []string{"maya"}); err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}
			sub := submissionFixture(ctx, t, st)
			sub.Labels = []string{"Lighting"}
			sub.LabelsProduct = "Maya-Render"
			out, err := st.CreateJobSubmission(ctx, sub)
			if err != nil {
				t.Fatalf("CreateJobSubmission: %v", err)
			}
			if names := labelNames(out.Job.Labels); !slices.Equal(names, []string{"lighting", "maya"}) {
				t.Fatalf("returned job labels = %v, want [lighting maya]", names)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{"lighting", "maya"})

			// GetJob is on the scheduler's lease path and leaves labels unread.
			got, err := st.GetJob(ctx, sub.Job.ID)
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			if got.Labels != nil {
				t.Fatalf("GetJob labels = %#v, want nil: GetJob does not read labels", got.Labels)
			}
		})
	}
}

func TestLabelStore_SubmissionDedupesNames(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			if _, err := st.SetProductLabels(ctx, "maya-render", []string{"maya"}); err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}
			sub := submissionFixture(ctx, t, st)
			sub.Labels = []string{"maya", "MAYA"}
			sub.LabelsProduct = "maya-render"
			out, err := st.CreateJobSubmission(ctx, sub)
			if err != nil {
				t.Fatalf("CreateJobSubmission: %v", err)
			}
			if names := labelNames(out.Job.Labels); !slices.Equal(names, []string{"maya"}) {
				t.Fatalf("returned job labels = %v, want [maya]", names)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{"maya"})
		})
	}
}

func TestLabelStore_SubmissionUnknownLabelWritesNothing(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			sub := submissionFixture(ctx, t, st)
			sub.Labels = []string{"maya", "nope"}
			_, err := st.CreateJobSubmission(ctx, sub)
			var unknown *store.UnknownLabelsError
			if !errors.As(err, &unknown) {
				t.Fatalf("CreateJobSubmission = %v, want UnknownLabelsError", err)
			}
			if !slices.Equal(unknown.Names, []string{"nope"}) {
				t.Fatalf("unknown names = %v, want [nope]", unknown.Names)
			}
			assertNoJob(t, st, sub.Job.ID)
			if usage, err := st.LabelUsage(ctx); err != nil || len(usage) != 0 {
				t.Fatalf("LabelUsage = %v, %v; want empty", usage, err)
			}
		})
	}
}

func TestLabelStore_SubmissionOverLimitWritesNothing(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			defaults := make([]string, 0, 10)
			for i := range 10 {
				n := fmt.Sprintf("default-%02d", i)
				mustCreateLabel(t, st, n)
				defaults = append(defaults, n)
			}
			if _, err := st.SetProductLabels(ctx, "maya-render", defaults); err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}
			requested := make([]string, 0, 7)
			for i := range 7 {
				n := fmt.Sprintf("other-%02d", i)
				mustCreateLabel(t, st, n)
				requested = append(requested, n)
			}
			base := submissionFixture(ctx, t, st)

			sub := submissionAs(base, "over")
			sub.Labels, sub.LabelsProduct = requested, "maya-render"
			if _, err := st.CreateJobSubmission(ctx, sub); !errors.Is(err, store.ErrTooManyLabels) {
				t.Fatalf("CreateJobSubmission with 10 defaults and 7 others = %v, want ErrTooManyLabels", err)
			}
			assertNoJob(t, st, "over")

			// A requested name that is also a default counts once: 10 + 6 = 16.
			sub = submissionAs(base, "at-limit")
			sub.Labels, sub.LabelsProduct = append(slices.Clone(requested[:6]), "DEFAULT-03"), "maya-render"
			out, err := st.CreateJobSubmission(ctx, sub)
			if err != nil {
				t.Fatalf("CreateJobSubmission with 16 labels: %v", err)
			}
			if len(out.Job.Labels) != store.MaxLabelsPerJob {
				t.Fatalf("returned job carries %d labels, want %d", len(out.Job.Labels), store.MaxLabelsPerJob)
			}
		})
	}
}

func TestLabelStore_SubmissionWithoutLabels(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			sub := submissionFixture(ctx, t, st)
			out, err := st.CreateJobSubmission(ctx, sub)
			if err != nil {
				t.Fatalf("CreateJobSubmission: %v", err)
			}
			if out.Job.Labels == nil || len(out.Job.Labels) != 0 {
				t.Fatalf("returned job labels = %#v, want empty and non-nil", out.Job.Labels)
			}
			got, err := st.GetJob(ctx, sub.Job.ID)
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			want := sub.Job
			if got.ID != want.ID || got.FarmID != want.FarmID || got.QueueID != want.QueueID ||
				got.Name != want.Name || got.Status != want.Status || got.Priority != want.Priority ||
				got.Project != want.Project || got.Note != want.Note || got.ProductName != want.ProductName {
				t.Fatalf("GetJob = %+v, want the fixture's fields %+v", got, want)
			}
			if got.Labels != nil {
				t.Fatalf("GetJob labels = %#v, want nil: GetJob does not read labels", got.Labels)
			}
			if len(out.Steps) != len(sub.Steps) || len(out.Tasks) != len(sub.Tasks) {
				t.Fatalf("submission wrote %d steps and %d tasks, want %d and %d",
					len(out.Steps), len(out.Tasks), len(sub.Steps), len(sub.Tasks))
			}
			if usage, err := st.LabelUsage(ctx); err != nil || len(usage) != 0 {
				t.Fatalf("LabelUsage = %v, %v; want empty", usage, err)
			}
		})
	}
}

func TestLabelStore_SetJobLabels(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			mustCreateLabel(t, st, "lighting")
			if _, err := st.SetProductLabels(ctx, "maya-render", []string{"maya"}); err != nil {
				t.Fatalf("SetProductLabels: %v", err)
			}
			sub := submissionFixture(ctx, t, st)
			sub.LabelsProduct = "maya-render"
			if _, err := st.CreateJobSubmission(ctx, sub); err != nil {
				t.Fatalf("CreateJobSubmission: %v", err)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{"maya"})

			job, err := st.SetJobLabels(ctx, sub.Job.ID, []string{"LIGHTING", "lighting"})
			if err != nil {
				t.Fatalf("SetJobLabels: %v", err)
			}
			if job.ID != sub.Job.ID || job.Name != sub.Job.Name {
				t.Fatalf("SetJobLabels returned job %+v, want job %s", job, sub.Job.ID)
			}
			if names := labelNames(job.Labels); !slices.Equal(names, []string{"lighting"}) {
				t.Fatalf("SetJobLabels returned labels %v, want [lighting]: the product default is removable", names)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{"lighting"})

			_, err = st.SetJobLabels(ctx, sub.Job.ID, []string{"maya", "nope"})
			var unknown *store.UnknownLabelsError
			if !errors.As(err, &unknown) || !slices.Equal(unknown.Names, []string{"nope"}) {
				t.Fatalf("SetJobLabels with an unknown name = %v, want UnknownLabelsError naming nope", err)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{"lighting"})

			many := make([]string, 0, store.MaxLabelsPerJob+1)
			for i := range store.MaxLabelsPerJob + 1 {
				n := fmt.Sprintf("bulk-%02d", i)
				mustCreateLabel(t, st, n)
				many = append(many, n)
			}
			if _, err := st.SetJobLabels(ctx, sub.Job.ID, many); !errors.Is(err, store.ErrTooManyLabels) {
				t.Fatalf("SetJobLabels with %d names = %v, want ErrTooManyLabels", len(many), err)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{"lighting"})

			job, err = st.SetJobLabels(ctx, sub.Job.ID, nil)
			if err != nil {
				t.Fatalf("SetJobLabels(nil): %v", err)
			}
			if job.Labels == nil || len(job.Labels) != 0 {
				t.Fatalf("SetJobLabels(nil) returned labels %#v, want empty and non-nil", job.Labels)
			}
			assertJobLabels(t, st, sub.Job.ID, []string{})

			if _, err := st.SetJobLabels(ctx, "missing", []string{"maya"}); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("SetJobLabels(missing job) = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestLabelFilterTerms(t *testing.T) {
	tests := []struct {
		names []string
		match store.LabelMatch
		terms []string
		ok    bool
	}{
		{nil, "", nil, true},
		{nil, store.LabelMatchAny, nil, true},
		{[]string{}, store.LabelMatchAny, []string{}, true},
		{[]string{"maya", "Lighting"}, "", []string{"maya", "Lighting"}, true},
		{[]string{"maya", "Lighting"}, store.LabelMatchAll, []string{"maya", "Lighting"}, true},
		{[]string{"maya", "Lighting"}, store.LabelMatchAny, []string{"maya", "Lighting"}, true},
		{[]string{"maya", "café"}, store.LabelMatchAll, nil, false},
		{[]string{"maya", "café"}, "", nil, false},
		{[]string{"maya", "café"}, "bogus", nil, false},
		{[]string{"café", "maya", "-x"}, store.LabelMatchAny, []string{"maya"}, true},
		{[]string{"café", "-x"}, store.LabelMatchAny, nil, false},
		{[]string{"maya"}, "bogus", []string{"maya"}, true},
	}
	for _, tt := range tests {
		in := slices.Clone(tt.names)
		terms, ok := store.LabelFilterTerms(tt.names, tt.match)
		if ok != tt.ok || !slices.Equal(terms, tt.terms) {
			t.Errorf("LabelFilterTerms(%q, %q) = %q, %v; want %q, %v", tt.names, tt.match, terms, ok, tt.terms, tt.ok)
		}
		if !slices.Equal(tt.names, in) {
			t.Errorf("LabelFilterTerms(%q, %q) changed its input to %q", in, tt.match, tt.names)
		}
	}
}

func TestLabelStore_ListJobsLabelFilter(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "maya")
			mustCreateLabel(t, st, "lighting")
			base := submissionFixture(ctx, t, st)
			submitLabelled(t, st, base, "job-a", "maya", "lighting")
			submitLabelled(t, st, base, "job-b", "maya")
			submitLabelled(t, st, base, "job-c")

			want := map[string][]string{"job-a": {"lighting", "maya"}, "job-b": {"maya"}, "job-c": {}}
			all, anyOf := store.LabelMatchAll, store.LabelMatchAny
			tests := []struct {
				filter []string
				match  store.LabelMatch
				ids    []string
			}{
				{nil, "", []string{"job-a", "job-b", "job-c"}},
				{[]string{"MAYA"}, "", []string{"job-a", "job-b"}},
				{[]string{"maya", "lighting"}, "", []string{"job-a"}},
				{[]string{"maya", "lighting"}, all, []string{"job-a"}},
				{[]string{"maya", "Maya"}, "", []string{"job-a", "job-b"}},
				{[]string{"nope"}, "", nil},
				{[]string{"maya", "nope"}, "", nil},
				{[]string{"café"}, "", nil},
				{[]string{"maya", "café"}, all, nil},
				{[]string{"", " "}, "", []string{"job-a", "job-b", "job-c"}},
				{[]string{"", "maya", " "}, "", []string{"job-a", "job-b"}},
				{slices.Repeat([]string{"maya", "MAYA"}, store.MaxLabelsPerJob), "", []string{"job-a", "job-b"}},

				{nil, anyOf, []string{"job-a", "job-b", "job-c"}},
				{[]string{"", " "}, anyOf, []string{"job-a", "job-b", "job-c"}},
				{[]string{"LIGHTING"}, anyOf, []string{"job-a"}},
				{[]string{"lighting", "maya"}, anyOf, []string{"job-a", "job-b"}},
				{[]string{"maya", "nope"}, anyOf, []string{"job-a", "job-b"}},
				{[]string{"café", "Lighting"}, anyOf, []string{"job-a"}},
				{[]string{"nope"}, anyOf, nil},
				{[]string{"café"}, anyOf, nil},
				{[]string{"café", "-x"}, anyOf, nil},
			}
			for _, tt := range tests {
				page, err := st.ListJobs(ctx, store.ListJobsOptions{Labels: tt.filter, LabelMatch: tt.match, SortBy: store.JobSortByName})
				if err != nil {
					t.Fatalf("ListJobs(labels %v, match %q): %v", tt.filter, tt.match, err)
				}
				var ids []string
				for _, j := range page.Items {
					ids = append(ids, j.ID)
					if j.Labels == nil {
						t.Errorf("ListJobs(labels %v) item %s has nil labels, want a populated slice", tt.filter, j.ID)
					}
					if names := labelNames(j.Labels); !slices.Equal(names, want[j.ID]) {
						t.Errorf("ListJobs(labels %v) item %s labels = %v, want %v", tt.filter, j.ID, names, want[j.ID])
					}
				}
				if !slices.Equal(ids, tt.ids) || page.Total != len(tt.ids) {
					t.Errorf("ListJobs(labels %v, match %q) = %v (total %d), want %v", tt.filter, tt.match, ids, page.Total, tt.ids)
				}
			}

			tooMany := []string{" "}
			for i := range store.MaxLabelsPerJob + 1 {
				tooMany = append(tooMany, fmt.Sprintf("l%d", i))
			}
			if _, err := st.ListJobs(ctx, store.ListJobsOptions{Labels: tooMany}); !errors.Is(err, store.ErrTooManyLabels) {
				t.Fatalf("ListJobs(%d label names) error = %v, want ErrTooManyLabels", len(tooMany)-1, err)
			}
			if _, err := st.ListJobs(ctx, store.ListJobsOptions{Labels: tooMany, LabelMatch: store.LabelMatchAny}); !errors.Is(err, store.ErrTooManyLabels) {
				t.Fatalf("ListJobs(%d label names, any) error = %v, want ErrTooManyLabels", len(tooMany)-1, err)
			}
			if _, err := st.ListJobs(ctx, store.ListJobsOptions{Labels: tooMany[:store.MaxLabelsPerJob+1]}); err != nil {
				t.Fatalf("ListJobs(%d label names and a blank): %v", store.MaxLabelsPerJob, err)
			}

			byJob, err := st.ListJobLabels(ctx, []string{"job-a", "job-c", "missing"})
			if err != nil {
				t.Fatalf("ListJobLabels: %v", err)
			}
			if len(byJob) != 1 || !slices.Equal(labelNames(byJob["job-a"]), []string{"lighting", "maya"}) {
				t.Fatalf("ListJobLabels = %v, want only job-a with [lighting maya]", byJob)
			}
			if byJob, err := st.ListJobLabels(ctx, nil); err != nil || len(byJob) != 0 {
				t.Fatalf("ListJobLabels(nil) = %v, %v; want empty", byJob, err)
			}
		})
	}
}

func TestLabelStore_DeleteLabelCascadesJobs(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			maya := mustCreateLabel(t, st, "maya")
			lighting := mustCreateLabel(t, st, "lighting")
			base := submissionFixture(ctx, t, st)
			submitLabelled(t, st, base, "job-a", "maya", "lighting")
			submitLabelled(t, st, base, "job-b", "maya")

			usage, err := st.LabelUsage(ctx)
			if err != nil {
				t.Fatalf("LabelUsage: %v", err)
			}
			want := map[string]store.LabelUsage{maya.ID: {Jobs: 2}, lighting.ID: {Jobs: 1}}
			if !maps.Equal(usage, want) {
				t.Fatalf("LabelUsage = %v, want %v", usage, want)
			}

			if err := st.DeleteLabel(ctx, maya.ID); err != nil {
				t.Fatalf("DeleteLabel: %v", err)
			}
			assertJobLabels(t, st, "job-a", []string{"lighting"})
			assertJobLabels(t, st, "job-b", []string{})
			usage, err = st.LabelUsage(ctx)
			if err != nil {
				t.Fatalf("LabelUsage after delete: %v", err)
			}
			if want := map[string]store.LabelUsage{lighting.ID: {Jobs: 1}}; !maps.Equal(usage, want) {
				t.Fatalf("LabelUsage after delete = %v, want %v", usage, want)
			}
		})
	}
}

func TestLabelStore_DeleteJobRemovesLinks(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			maya := mustCreateLabel(t, st, "maya")
			base := submissionFixture(ctx, t, st)
			submitLabelled(t, st, base, "job-a", "maya")
			submitLabelled(t, st, base, "job-b", "maya")

			if err := st.DeleteJob(ctx, "job-a"); err != nil {
				t.Fatalf("DeleteJob: %v", err)
			}
			usage, err := st.LabelUsage(ctx)
			if err != nil {
				t.Fatalf("LabelUsage: %v", err)
			}
			if want := map[string]store.LabelUsage{maya.ID: {Jobs: 1}}; !maps.Equal(usage, want) {
				t.Fatalf("LabelUsage after deleting a job = %v, want %v", usage, want)
			}
			if byJob, err := st.ListJobLabels(ctx, []string{"job-a"}); err != nil || len(byJob) != 0 {
				t.Fatalf("ListJobLabels(deleted job) = %v, %v; want empty", byJob, err)
			}
		})
	}
}

// TestLabelStore_NamesFoldASCIIOnly: a name that equals a label only under
// Unicode case folding (KELVIN SIGN for K), or that is not a valid label name
// at all, matches no label and is reported unknown, never dropped as a repeat
// or matched, by every write that takes label names; as a job filter it
// matches nothing.
func TestLabelStore_NamesFoldASCIIOnly(t *testing.T) {
	for name, st := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mustCreateLabel(t, st, "kaya")
			base := submissionFixture(ctx, t, st)
			job := submitLabelled(t, st, base, "job-a", "kaya")

			cases := []struct {
				names   []string
				unknown []string
			}{
				{[]string{"kaya", kelvinKaya}, []string{kelvinKaya}},
				{[]string{kelvinKaya}, []string{kelvinKaya}},
				{[]string{"café"}, []string{"café"}},
			}
			for _, c := range cases {
				writes := map[string]func() error{
					"SetProductLabels": func() error { _, err := st.SetProductLabels(ctx, "p", c.names); return err },
					"SetJobLabels":     func() error { _, err := st.SetJobLabels(ctx, job.ID, c.names); return err },
					"CreateJobSubmission": func() error {
						sub := submissionAs(base, "job-new")
						sub.Labels = c.names
						_, err := st.CreateJobSubmission(ctx, sub)
						return err
					},
				}
				for what, write := range writes {
					err := write()
					var unknown *store.UnknownLabelsError
					if !errors.As(err, &unknown) || !slices.Equal(unknown.Names, c.unknown) {
						t.Errorf("%s(%q) = %v, want UnknownLabelsError naming %q", what, c.names, err, c.unknown)
					}
				}
			}
			assertJobLabels(t, st, job.ID, []string{"kaya"})
			assertProductLabels(t, st, "p", nil)
			if _, err := st.GetJob(ctx, "job-new"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetJob(job-new) = %v, want ErrNotFound", err)
			}

			page, err := st.ListJobs(ctx, store.ListJobsOptions{Labels: []string{kelvinKaya}})
			if err != nil {
				t.Fatalf("ListJobs: %v", err)
			}
			if page.Total != 0 || len(page.Items) != 0 {
				t.Fatalf("ListJobs(labels [%s]) = %d items (total %d), want none", kelvinKaya, len(page.Items), page.Total)
			}
		})
	}
}
