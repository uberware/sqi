// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

import (
	"fmt"
	"slices"
	"strings"
)

// RunOutcome is how sqi's run of a job fixture ended.
type RunOutcome int

const (
	// RunRefused means POST /api/v1/jobs answered 422: the job was
	// never created.
	RunRefused RunOutcome = iota
	// RunUnschedulable means a task of the job was flagged unschedulable: no
	// worker can ever take it, so the job never runs.
	RunUnschedulable
	// RunSucceeded means the job reached the terminal status "completed".
	RunSucceeded
	// RunFailed means the job reached any other terminal status.
	RunFailed
)

func (o RunOutcome) String() string {
	switch o {
	case RunRefused:
		return "refused"
	case RunUnschedulable:
		return "unschedulable"
	case RunSucceeded:
		return "succeeded"
	case RunFailed:
		return "failed"
	default:
		return fmt.Sprintf("RunOutcome(%d)", int(o))
	}
}

// JobRun is what sqi did with one job fixture.
type JobRun struct {
	Outcome RunOutcome
	// Detail is the refusal's response body, the unschedulable reason, or the
	// job's terminal status.
	Detail string
	// Output is the concatenated task logs of every task of every step.
	Output string
	// ExitCode is the failing attempt's exit code, when there is one.
	ExitCode *int
	// NotApplicable, on an unschedulable run, says why no worker on this host
	// could take the job (its resolved attr.worker.os.family names another
	// OS), so the run says nothing about the fixture here.
	NotApplicable string
}

// outputExcerpt bounds how much of a run's output a failure reason quotes.
const outputExcerpt = 2000

// ScoreJob scores run against fx by the rules of the spec's runner
// (conformance-tests/run_openjd_cli_tests.py):
//
//   - an .invalid fixture passes when the run failed for any reason;
//   - otherwise expected.taskFailure, when present, requires a failed run and,
//     when it names one, the failing action's exit code;
//   - every expected output line must appear in the output (one alternative
//     of an anyOf entry is enough), and no forbidden line may.
//
// A valid fixture whose run is unschedulable with NotApplicable set is not
// scored: the spec's runner runs a job on the local host whatever its host
// requirements say, while sqi's workers match them.
//
// Like the runner, a valid fixture is otherwise scored on its output alone:
// a job that failed but printed what the fixture expects passes. A valid
// fixture that expects nothing at all fails, so nothing passes unchecked.
func ScoreJob(fx JobFixture, run JobRun) Result {
	if !fx.Case.Invalid && run.Outcome == RunUnschedulable && run.NotApplicable != "" {
		return NotApplicableResult(fx, run.NotApplicable)
	}
	r := Result{Case: fx.Case, State: StateLive, Accepted: run.Outcome != RunRefused}
	if fx.Case.Invalid {
		if run.Outcome == RunSucceeded {
			r.Reason = "the run succeeded, but the fixture is .invalid"
			return withOutput(r, run)
		}
		r.Passed = true
		return r
	}

	var misses []string
	if run.Outcome == RunRefused || run.Outcome == RunUnschedulable {
		misses = append(misses, fmt.Sprintf("the job was %s: %s", run.Outcome, run.Detail))
	}
	if fx.TaskFailure != nil {
		misses = append(misses, taskFailureMisses(*fx.TaskFailure, run)...)
	}
	if len(fx.Output) == 0 && len(fx.Forbidden) == 0 && fx.TaskFailure == nil {
		misses = append(misses, "fixture expects nothing; nothing would be checked")
	}
	misses = append(misses, outputMisses(fx, run.Output)...)
	if len(misses) == 0 {
		r.Passed = true
		return r
	}
	r.Reason = strings.Join(misses, "; ")
	return withOutput(r, run)
}

// OutputComplete reports whether out already holds every line fx expects,
// so that reading more of the job's log cannot change its score: fx is valid,
// expects at least one line and forbids none (a forbidden line could still
// arrive), and out has them all.
func (fx JobFixture) OutputComplete(out string) bool {
	if fx.Case.Invalid || len(fx.Forbidden) > 0 || len(fx.Output) == 0 {
		return false
	}
	return len(outputMisses(fx, out)) == 0
}

// outputMisses checks output against fx's expected and forbidden lines.
func outputMisses(fx JobFixture, output string) []string {
	var misses []string
	for _, want := range fx.Output {
		if want.AnyOf != nil {
			if !containsAny(output, want.AnyOf) {
				misses = append(misses, fmt.Sprintf("none of %q was printed", want.AnyOf))
			}
			continue
		}
		if !strings.Contains(output, want.Text) {
			misses = append(misses, fmt.Sprintf("%q was not printed", want.Text))
		}
	}
	for _, bad := range fx.Forbidden {
		if strings.Contains(output, bad) {
			misses = append(misses, fmt.Sprintf("forbidden %q was printed", bad))
		}
	}
	return misses
}

func taskFailureMisses(tf TaskFailure, run JobRun) []string {
	if run.Outcome == RunSucceeded {
		return []string{"expected a task failure, but the run succeeded"}
	}
	// A refused or unschedulable run is already reported by ScoreJob.
	if run.Outcome != RunFailed || tf.ExitCode == nil {
		return nil
	}
	if run.ExitCode == nil {
		return []string{fmt.Sprintf("expected exit code %d, but the failed attempt has no exit code", *tf.ExitCode)}
	}
	if *run.ExitCode != *tf.ExitCode {
		return []string{fmt.Sprintf("expected exit code %d, the failing attempt exited with %d", *tf.ExitCode, *run.ExitCode)}
	}
	return nil
}

func containsAny(s string, alts []string) bool {
	for _, a := range alts {
		if strings.Contains(s, a) {
			return true
		}
	}
	return false
}

func withOutput(r Result, run JobRun) Result {
	out := run.Output
	if len(out) > outputExcerpt {
		out = out[:outputExcerpt] + "…"
	}
	r.Reason += fmt.Sprintf(" [job %s: %s; output %q]", run.Outcome, run.Detail, out)
	return r
}

// NotApplicableResult records fx as not scored, for reason.
func NotApplicableResult(fx JobFixture, reason string) Result {
	return Result{Case: fx.Case, State: StateNotApplicable, Reason: reason}
}

// HostOSFamily is the attr.worker.os.family value a worker on goos matches:
// the GOOS name, except "macos" for "darwin".
func HostOSFamily(goos string) string {
	if goos == "darwin" {
		return "macos"
	}
	return goos
}

// OSFamilyExcludes reports whether an attr.worker.os.family requirement with
// the given anyOf and allOf values rules out a worker on goos. It must match
// the scheduler's rule (checkAttributes and osFamily in
// internal/scheduler/matcher.go): values compare ignoring case, a non-empty
// anyOf must hold the family, and every allOf value must equal it.
func OSFamilyExcludes(anyOf, allOf []string, goos string) bool {
	family := HostOSFamily(goos)
	if len(anyOf) > 0 && !slices.ContainsFunc(anyOf, func(v string) bool { return strings.EqualFold(v, family) }) {
		return true
	}
	return slices.ContainsFunc(allOf, func(v string) bool { return !strings.EqualFold(v, family) })
}
