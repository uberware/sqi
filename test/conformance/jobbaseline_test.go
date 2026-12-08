// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/test/conformance"
)

func writeBaseline(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline-jobs.txt")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadReasonedBaseline(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    map[string]string
		wantErr string
	}{
		{
			name: "entries with reasons",
			body: "# header\n\n# U7: round\nEXPR/jobs/a.test.yaml  # round returns int\nbase/jobs/b.test.yaml # gap\n",
			want: map[string]string{
				"EXPR/jobs/a.test.yaml": "round returns int",
				"base/jobs/b.test.yaml": "gap",
			},
		},
		{name: "missing reason", body: "# h\nbase/jobs/b.test.yaml\n", wantErr: "line 2"},
		{name: "empty reason", body: "base/jobs/b.test.yaml   #   \n", wantErr: "line 1"},
		{name: "duplicate", body: "a.test.yaml # x\na.test.yaml # y\n", wantErr: "duplicate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := conformance.LoadReasonedBaseline(writeBaseline(t, tt.body))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadReasonedBaseline_MissingFileIsEmpty(t *testing.T) {
	got, err := conformance.LoadReasonedBaseline(filepath.Join(t.TempDir(), "absent.txt"))
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an empty baseline", got, err)
	}
}

func TestDiffJobBaseline_RunOnSkipIsNeitherStaleNorOrphan(t *testing.T) {
	win := jobFixture("base/jobs/1.1--win.test.yaml")
	env := jobFixture("base/jobs/1.1--env.test.yaml")
	fail := jobFixture("base/jobs/1.1--fail.test.yaml")
	results := []conformance.Result{
		conformance.NotApplicableResult(win, "runOn excludes posix"),
		conformance.NotApplicableResult(env, "standalone environment templates are not supported"),
		{Case: fail.Case, State: conformance.StateLive, Passed: false, Reason: "x"},
	}
	baseline := map[string]string{
		win.Case.Path:  "windows-only failure",
		env.Case.Path:  "should never be listed",
		fail.Case.Path: "known",
	}
	regressions, stale, orphaned := conformance.DiffJobBaseline(results, baseline,
		map[string]struct{}{win.Case.Path: {}})
	if len(regressions) != 0 || len(stale) != 0 {
		t.Errorf("regressions %q, stale %q; want none", regressions, stale)
	}
	if !slices.Equal(orphaned, []string{env.Case.Path}) {
		t.Errorf("orphaned = %q, want only %q", orphaned, env.Case.Path)
	}
}
