// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance_test

import (
	"strings"
	"testing"

	"github.com/uberware/sqi/test/conformance"
)

func jobFixture(path string) conformance.JobFixture {
	return conformance.JobFixture{Case: conformance.ParseTestCase(path)}
}

func TestScoreJob_Invalid(t *testing.T) {
	fx := jobFixture("base/jobs/1.1--bad.invalid.test.yaml")
	tests := []struct {
		outcome    conformance.RunOutcome
		wantPassed bool
	}{
		{conformance.RunRefused, true},
		{conformance.RunUnschedulable, true},
		{conformance.RunFailed, true},
		{conformance.RunSucceeded, false},
	}
	for _, tt := range tests {
		t.Run(tt.outcome.String(), func(t *testing.T) {
			r := conformance.ScoreJob(fx, conformance.JobRun{Outcome: tt.outcome, Detail: "d"})
			if r.State != conformance.StateLive || r.Passed != tt.wantPassed {
				t.Fatalf("ScoreJob = %+v, want live, passed=%v", r, tt.wantPassed)
			}
			if !tt.wantPassed && !strings.Contains(r.Reason, "the run succeeded") {
				t.Errorf("Reason = %q, want it to say the run succeeded", r.Reason)
			}
		})
	}
}

func TestScoreJob_ValidOutputOnly(t *testing.T) {
	fx := jobFixture("base/jobs/1.1--good.test.yaml")
	fx.Output = []conformance.ExpectedLine{{Text: "A"}, {AnyOf: []string{"X", "Y"}}}
	fx.Forbidden = []string{"Z"}
	tests := []struct {
		name       string
		run        conformance.JobRun
		wantPassed bool
		wantIn     []string
	}{
		{"failed job, output matches", conformance.JobRun{Outcome: conformance.RunFailed, Output: "..A..Y.."}, true, nil},
		{"succeeded, output matches", conformance.JobRun{Outcome: conformance.RunSucceeded, Output: "A X"}, true, nil},
		{"missing A", conformance.JobRun{Outcome: conformance.RunSucceeded, Output: "X"}, false, []string{`"A"`}},
		{"no alternative", conformance.JobRun{Outcome: conformance.RunSucceeded, Output: "A"}, false, []string{`"X"`, `"Y"`}},
		{"forbidden present", conformance.JobRun{Outcome: conformance.RunSucceeded, Output: "A X Z"}, false, []string{`"Z"`}},
		{"refused", conformance.JobRun{Outcome: conformance.RunRefused, Detail: "422 bad template"}, false, []string{"422 bad template"}},
		{"unschedulable", conformance.JobRun{Outcome: conformance.RunUnschedulable, Detail: "no worker has amount.custom.licenses"}, false, []string{"amount.custom.licenses"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := conformance.ScoreJob(fx, tt.run)
			if r.Passed != tt.wantPassed {
				t.Fatalf("Passed = %v, want %v (reason %q)", r.Passed, tt.wantPassed, r.Reason)
			}
			for _, s := range tt.wantIn {
				if !strings.Contains(r.Reason, s) {
					t.Errorf("Reason = %q, want it to contain %s", r.Reason, s)
				}
			}
		})
	}
}

func TestScoreJob_TaskFailure(t *testing.T) {
	fx := jobFixture("base/jobs/1.1--exit.test.yaml")
	fx.TaskFailure = &conformance.TaskFailure{ExitCode: new(42)}
	tests := []struct {
		name       string
		run        conformance.JobRun
		wantPassed bool
		wantIn     []string
	}{
		{"exit 42", conformance.JobRun{Outcome: conformance.RunFailed, ExitCode: new(42)}, true, nil},
		{"exit 1", conformance.JobRun{Outcome: conformance.RunFailed, ExitCode: new(1)}, false, []string{"42", "1"}},
		{"succeeded", conformance.JobRun{Outcome: conformance.RunSucceeded}, false, []string{"the run succeeded"}},
		{"no exit code", conformance.JobRun{Outcome: conformance.RunFailed}, false, []string{"no exit code"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := conformance.ScoreJob(fx, tt.run)
			if r.Passed != tt.wantPassed {
				t.Fatalf("Passed = %v, want %v (reason %q)", r.Passed, tt.wantPassed, r.Reason)
			}
			for _, s := range tt.wantIn {
				if !strings.Contains(r.Reason, s) {
					t.Errorf("Reason = %q, want it to contain %q", r.Reason, s)
				}
			}
		})
	}
}

func TestScoreJob_NoExpectationIsFailure(t *testing.T) {
	r := conformance.ScoreJob(jobFixture("base/jobs/1.1--empty.test.yaml"),
		conformance.JobRun{Outcome: conformance.RunSucceeded, Output: "anything"})
	if r.Passed || !strings.Contains(r.Reason, "fixture expects nothing") {
		t.Fatalf("ScoreJob = %+v, want a failure saying the fixture expects nothing", r)
	}
}

func TestNotApplicableResult(t *testing.T) {
	r := conformance.NotApplicableResult(jobFixture("base/jobs/1.1--env.test.yaml"), "runOn excludes posix")
	if r.State != conformance.StateNotApplicable || r.Passed || r.Reason != "runOn excludes posix" {
		t.Fatalf("NotApplicableResult = %+v", r)
	}
}

func TestJobFixture_OutputComplete(t *testing.T) {
	valid := jobFixture("base/jobs/1.1--ok.test.yaml")
	valid.Output = []conformance.ExpectedLine{{Text: "A"}, {AnyOf: []string{"B1", "B2"}}}
	forbids := valid
	forbids.Forbidden = []string{"BAD"}
	invalid := jobFixture("base/jobs/1.1--bad.invalid.test.yaml")
	invalid.Output = valid.Output
	empty := jobFixture("base/jobs/1.1--empty.test.yaml")
	tests := []struct {
		name string
		fx   conformance.JobFixture
		out  string
		want bool
	}{
		{"every line present", valid, "A\nB2\n", true},
		{"a line missing", valid, "A\n", false},
		{"forbidden lines could still arrive", forbids, "A\nB1\n", false},
		{".invalid never settles early", invalid, "A\nB1\n", false},
		{"nothing expected", empty, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.fx.OutputComplete(tt.out); got != tt.want {
				t.Errorf("OutputComplete(%q) = %v, want %v", tt.out, got, tt.want)
			}
		})
	}
}

// TestScoreJob_HostOSExcluded pins that a valid fixture whose job no worker on
// this host can take, because its resolved attr.worker.os.family names
// another OS, is not scored here.
func TestScoreJob_HostOSExcluded(t *testing.T) {
	const reason = "host requirements exclude macos"
	valid := jobFixture("EXPR/jobs/3.3.2.1--ok.test.yaml")
	valid.Output = []conformance.ExpectedLine{{Text: "RAN"}}
	invalid := jobFixture("EXPR/jobs/3.3.2.1--bad.invalid.test.yaml")

	r := conformance.ScoreJob(valid, conformance.JobRun{Outcome: conformance.RunUnschedulable, NotApplicable: reason})
	if r.State != conformance.StateNotApplicable || r.Passed || r.Reason != reason {
		t.Errorf("valid fixture: ScoreJob = %+v, want not applicable for %q", r, reason)
	}
	r = conformance.ScoreJob(invalid, conformance.JobRun{Outcome: conformance.RunUnschedulable, NotApplicable: reason})
	if r.State != conformance.StateLive || !r.Passed {
		t.Errorf(".invalid fixture: ScoreJob = %+v, want a live pass", r)
	}
	r = conformance.ScoreJob(valid, conformance.JobRun{Outcome: conformance.RunSucceeded, Output: "RAN", NotApplicable: reason})
	if r.State != conformance.StateLive || !r.Passed {
		t.Errorf("a run that ran: ScoreJob = %+v, want a live pass", r)
	}
}

func TestOSFamilyExcludes(t *testing.T) {
	tests := []struct {
		name         string
		anyOf, allOf []string
		goos         string
		want         bool
	}{
		{"allOf linux on darwin", nil, []string{"linux"}, "darwin", true},
		{"allOf linux on linux", nil, []string{"linux"}, "linux", false},
		{"allOf macos on darwin", nil, []string{"macos"}, "darwin", false},
		{"allOf case-insensitive", nil, []string{"MacOS"}, "darwin", false},
		{"anyOf without this OS", []string{"linux", "windows"}, nil, "darwin", true},
		{"anyOf with this OS", []string{"linux", "macos"}, nil, "darwin", false},
		{"anyOf windows on windows", []string{"windows"}, nil, "windows", false},
		{"no values", nil, nil, "darwin", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := conformance.OSFamilyExcludes(tt.anyOf, tt.allOf, tt.goos); got != tt.want {
				t.Errorf("OSFamilyExcludes(%q, %q, %q) = %v, want %v", tt.anyOf, tt.allOf, tt.goos, got, tt.want)
			}
		})
	}
}
