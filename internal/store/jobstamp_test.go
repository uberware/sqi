// SPDX-License-Identifier: AGPL-3.0-or-later

package store_test

import (
	"context"
	"errors"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// jobWrite is a store write to one job, called with the caller's now.
type jobWrite func(ctx context.Context, now time.Time) error

// jobStampCase is one store write that sets a job's updated_at: setup seeds a
// job in the state the write needs and returns its ID and the write; stmts
// names the sqlstore statements that write the column on the write's behalf.
type jobStampCase struct {
	name  string
	stmts []string
	setup func(t *testing.T, st store.Store) (string, jobWrite)
}

// errNotApplied is a write that reported leaving the job as it was.
var errNotApplied = errors.New("the write did not apply to the job")

// applied turns a write's "did it apply" result into errNotApplied.
func applied(ok bool, err error) error {
	if err == nil && !ok {
		return errNotApplied
	}
	return err
}

// stampAhead pushes job id's updated_at an hour past the wall clock with a
// pause, for a write that stamps from the server clock rather than the
// caller's now: it is then checked against a stamp later than that clock.
func stampAhead(t *testing.T, st store.Store, id string) {
	t.Helper()
	if err := st.PauseJob(t.Context(), id, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}
}

func pendingJob(t *testing.T, st store.Store) string {
	t.Helper()
	return seedGraph(t, st, graphOpts{},
		stepSpec{name: "a", status: store.StepStatusReady, tasks: []store.TaskStatus{store.TaskStatusReady}}).Job.ID
}

//nolint:maintidx // one flat table of cases
func jobStampCases() []jobStampCase {
	return []jobStampCase{
		{
			name: "UpdateJob", stmts: []string{"sqlUpdateJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := pendingJob(t, st)
				stampAhead(t, st, id)
				return id, func(ctx context.Context, _ time.Time) error {
					job, err := st.GetJob(ctx, id)
					if err != nil {
						return err
					}
					job.Name = "renamed"
					_, err = st.UpdateJob(ctx, job)
					return err
				}
			},
		},
		{
			name: "CancelJobStatus", stmts: []string{"sqlCancelJobStatus"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := pendingJob(t, st)
				stampAhead(t, st, id)
				return id, func(ctx context.Context, _ time.Time) error { return st.CancelJobStatus(ctx, id) }
			},
		},
		{
			name: "CancelJobExecution", stmts: []string{"sqlCancelJobStatus"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := pendingJob(t, st)
				return id, func(ctx context.Context, now time.Time) error {
					_, err := st.CancelJobExecution(ctx, id, "canceled", now)
					return err
				}
			},
		},
		{
			name: "DemoteStalledJobs", stmts: []string{"sqlDemoteStalledJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := seedGraph(t, st, graphOpts{jobStatus: store.JobStatusRunning},
					stepSpec{name: "a", status: store.StepStatusReady, tasks: []store.TaskStatus{store.TaskStatusReady}}).Job.ID
				return id, func(ctx context.Context, now time.Time) error {
					demoted, err := st.DemoteStalledJobs(ctx, now)
					return applied(slices.Contains(demoted, id), err)
				}
			},
		},
		{
			name: "ParkJob", stmts: []string{"sqlParkJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := pendingJob(t, st)
				return id, func(ctx context.Context, now time.Time) error {
					return st.ParkJob(ctx, id, "failure limit reached (3)", now)
				}
			},
		},
		{
			name: "ResumeJob", stmts: []string{"sqlResumeJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := seedGraph(t, st, graphOpts{jobStatus: store.JobStatusPaused}).Job.ID
				return id, func(ctx context.Context, now time.Time) error { return st.ResumeJob(ctx, id, now) }
			},
		},
		{
			name: "FinalizeJob", stmts: []string{"sqlFinalizeJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := seedGraph(t, st, graphOpts{jobStatus: store.JobStatusRunning},
					stepSpec{name: "a", status: store.StepStatusCompleted, tasks: []store.TaskStatus{store.TaskStatusSucceeded}}).Job.ID
				return id, func(ctx context.Context, now time.Time) error {
					_, finalized, err := st.FinalizeJob(ctx, id, now)
					return applied(finalized, err)
				}
			},
		},
		{
			name: "RecordTaskFailure", stmts: []string{"sqlIncrementJobFailure"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				g := seedGraph(t, st, graphOpts{jobStatus: store.JobStatusRunning},
					stepSpec{name: "a", status: store.StepStatusReady, tasks: []store.TaskStatus{store.TaskStatusRunning}})
				task := g.Tasks["a"][0]
				attempt := g.Attempts[task.ID]
				// Pausing the job leaves its running task as it is.
				stampAhead(t, st, g.Job.ID)
				return g.Job.ID, func(ctx context.Context, now time.Time) error {
					res, err := st.RecordTaskFailure(ctx, attempt.ID, task.ID, nil, "", "boom", false, store.ExclusionPolicy{}, now)
					return applied(res.FirstClose, err)
				}
			},
		},
		{
			name: "RetryTasks", stmts: []string{"sqlRetryResetJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := seedGraph(t, st, graphOpts{jobStatus: store.JobStatusFailed},
					stepSpec{name: "a", status: store.StepStatusFailed, tasks: []store.TaskStatus{store.TaskStatusFailed}}).Job.ID
				return id, func(ctx context.Context, now time.Time) error {
					revived, err := st.RetryTasks(ctx, id, nil, now)
					return applied(len(revived) > 0, err)
				}
			},
		},
		{
			name: "ReleaseBlockedJob", stmts: []string{"sqlReleaseBlockedJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				up := seedGraph(t, st, graphOpts{jobStatus: store.JobStatusRunning})
				id := blockedOn(t, st, up).Job.ID
				if _, _, err := st.FinalizeJob(t.Context(), up.Job.ID, time.Now().UTC()); err != nil {
					t.Fatalf("FinalizeJob upstream: %v", err)
				}
				return id, func(ctx context.Context, now time.Time) error {
					return applied(st.ReleaseBlockedJob(ctx, id, now))
				}
			},
		},
		{
			name: "CancelBlockedJob", stmts: []string{"sqlCancelBlockedJobRow"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := blockedOn(t, st, seedGraph(t, st, graphOpts{jobStatus: store.JobStatusRunning})).Job.ID
				return id, func(ctx context.Context, now time.Time) error {
					ok, _, err := st.CancelBlockedJob(ctx, id, "upstream failed", now)
					return applied(ok, err)
				}
			},
		},
		{
			name: "PromoteJobRunning", stmts: []string{"sqlPromoteJobRunning"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := pendingJob(t, st)
				return id, func(ctx context.Context, now time.Time) error {
					return applied(st.PromoteJobRunning(ctx, id, now))
				}
			},
		},
		{
			name: "PauseJob", stmts: []string{"sqlPauseJob"},
			setup: func(t *testing.T, st store.Store) (string, jobWrite) {
				id := pendingJob(t, st)
				return id, func(ctx context.Context, now time.Time) error { return st.PauseJob(ctx, id, now) }
			},
		},
	}
}

// TestJobStamp_EveryWriteIncreases pins that every write to a job's row
// leaves updated_at strictly after the stamp it found, even when the caller's
// now is an hour older than that stamp, so a write that commits later never
// carries an earlier stamp.
func TestJobStamp_EveryWriteIncreases(t *testing.T) {
	for name, st := range newStores(t) {
		for _, tc := range jobStampCases() {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				id, write := tc.setup(t, st)
				before := mustJob(t, st, id).UpdatedAt
				if err := write(t.Context(), before.Add(-time.Hour)); err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				if after := mustJob(t, st, id).UpdatedAt; !after.After(before) {
					t.Fatalf("%s: updated_at %v, want strictly after %v", tc.name, after, before)
				}
			})
		}
	}
}

// jobStampUpdateJobs and jobStampSetUpdatedAt match a statement that writes a
// job's stamp: an UPDATE of the jobs table that assigns updated_at. A
// RETURNING list naming the column does not match.
var (
	jobStampUpdateJobs   = regexp.MustCompile(`(?i)\bUPDATE\s+jobs\b`)
	jobStampSetUpdatedAt = regexp.MustCompile(`(?i)\bupdated_at\s*=`)
)

// TestJobStamp_CoversEveryJobStampStatement keeps the table above complete:
// every string constant in sqlstore that updates the jobs table and assigns
// updated_at must be named by one of its cases, so a new statement cannot skip
// the monotonic stamp unnoticed.
func TestJobStamp_CoversEveryJobStampStatement(t *testing.T) {
	covered := map[string]bool{}
	for _, tc := range jobStampCases() {
		for _, s := range tc.stmts {
			covered[s] = true
		}
	}
	found := sqlstoreJobStampStatements(t)
	if len(found) == 0 {
		t.Fatal("found no statement that stamps a job; the scan proves nothing")
	}
	for _, name := range found {
		if !covered[name] {
			t.Errorf("%s writes jobs.updated_at but no TestJobStamp_EveryWriteIncreases case names it", name)
		}
		delete(covered, name)
	}
	for name := range covered {
		t.Errorf("a case names %s, which is not a sqlstore statement that stamps a job", name)
	}
}

// sqlstoreJobStampStatements type-checks sqlstore's non-test files, as its
// own sqlguard test does, and returns the names of its package-level string
// constants that stamp a job row.
func sqlstoreJobStampStatements(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("sqlstore", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, p := range paths {
		base := filepath.Base(p)
		// The go command ignores files whose names start with "." or "_",
		// such as the ._ sidecars macOS writes on some volumes.
		if strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
	if _, err := conf.Check("github.com/uberware/sqi/internal/store/sqlstore", fset, files, info); err != nil {
		t.Fatalf("type-check sqlstore: %v", err)
	}
	var out []string
	for ident, obj := range info.Defs {
		c, ok := obj.(*types.Const)
		if !ok || c.Val().Kind() != constant.String || c.Parent() != c.Pkg().Scope() {
			continue
		}
		v := constant.StringVal(c.Val())
		if jobStampUpdateJobs.MatchString(v) && jobStampSetUpdatedAt.MatchString(v) {
			out = append(out, ident.Name)
		}
	}
	slices.Sort(out)
	return out
}

func TestNextStamp(t *testing.T) {
	prev := time.Date(2026, 12, 10, 12, 0, 0, 500, time.UTC)
	east := time.FixedZone("east", 3600)
	tests := []struct {
		name string
		prev time.Time
		now  time.Time
		want time.Time
	}{
		{"now after prev", prev, prev.Add(time.Second), prev.Add(time.Second)},
		{"now equal to prev", prev, prev, prev.Add(time.Nanosecond)},
		{"now before prev", prev, prev.Add(-time.Second), prev.Add(time.Nanosecond)},
		{"zero prev", time.Time{}, prev, prev},
		{"now in another zone", prev, prev.Add(time.Second).In(east), prev.Add(time.Second)},
		{"prev in another zone", prev.In(east), prev, prev.Add(time.Nanosecond)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := store.NextStamp(tt.prev, tt.now)
			if !got.Equal(tt.want) || got.Location() != time.UTC {
				t.Fatalf("NextStamp(%v, %v) = %v, want %v in UTC", tt.prev, tt.now, got, tt.want)
			}
		})
	}
}
