// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"slices"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
)

// TestBuildAssignMsg_FeatureBundle1 pins what a FEATURE_BUNDLE_1 step reaches
// the worker as: a SimpleAction arrives as an ordinary onRun action plus its
// embedded file, and every format-string timeout and cancelation arrives as
// the number the job's parameters resolve it to.
func TestBuildAssignMsg_FeatureBundle1(t *testing.T) {
	const tmpl = `specificationVersion: jobtemplate-2023-09
extensions: [FEATURE_BUNDLE_1]
name: FB1
parameterDefinitions:
- {name: T, type: INT, default: 45}
- {name: N, type: STRING, default: ' 20 '}
jobEnvironments:
- name: Env
  script:
    actions:
      onEnter: {command: echo, timeout: '{{Param.T}}'}
steps:
- name: Render
  bash:
    args: [--flag]
    timeout: '{{Param.T}}'
    cancelation: {mode: NOTIFY_THEN_TERMINATE, notifyPeriodInSeconds: '{{Param.N}}'}
    script: echo hi
`
	st := newCheckedFake(t)
	task, worker, job, step, queue := buildFixture(t, tmpl, store.TemplateFormatYAML, "Render")
	job.Parameters = map[string]string{"T": "45", "N": " 20 "}

	msg, err := buildAssignMsg(t.Context(), task, worker, job, step, queue, 0, newStorageLocations(st), openjd.ExprLimits{})
	if err != nil {
		t.Fatalf("buildAssignMsg: %v", err)
	}
	if msg.OnRun == nil || msg.OnRun.Command != "bash" ||
		!slices.Equal(msg.OnRun.Args, []string{"{{Task.File.SimpleAction}}", "--flag"}) {
		t.Fatalf("OnRun = %+v, want bash running the SimpleAction file", msg.OnRun)
	}
	if msg.OnRun.TimeoutSeconds != 45 {
		t.Errorf("OnRun timeout = %d, want 45", msg.OnRun.TimeoutSeconds)
	}
	if c := msg.OnRun.Cancelation; c == nil || c.Mode != "NOTIFY_THEN_TERMINATE" || c.NotifyPeriodSeconds != 20 {
		t.Errorf("OnRun cancelation = %+v, want NOTIFY_THEN_TERMINATE 20", c)
	}
	if len(msg.EmbeddedFiles) != 1 || msg.EmbeddedFiles[0].Filename != "SimpleAction.sh" || msg.EmbeddedFiles[0].Data != "echo hi" {
		t.Errorf("embedded files = %+v", msg.EmbeddedFiles)
	}
	if len(msg.Environments) != 1 || msg.Environments[0].OnEnter == nil || msg.Environments[0].OnEnter.TimeoutSeconds != 45 {
		t.Errorf("environments = %+v, want onEnter timeout 45", msg.Environments)
	}
}

// TestBuildAssignMsg_FeatureBundle1TimingUnderServerLimits pins that an
// assignment resolves an EXPR timing field under the server's configured
// limits, as Submit does: a timeout that reads a step let binding too costly
// for the default memory limit resolves when the limit is raised, and is
// refused under the defaults.
func TestBuildAssignMsg_FeatureBundle1TimingUnderServerLimits(t *testing.T) {
	const tmpl = `specificationVersion: jobtemplate-2023-09
extensions: [EXPR, FEATURE_BUNDLE_1]
name: FB1
steps:
- name: Render
  let:
  - "n = len('y' * 2000000) // 100000"
  script:
    actions:
      onRun: {command: echo, timeout: '{{ n + len(Step.Name) }}'}
`
	st := newCheckedFake(t)
	task, worker, job, step, queue := buildFixture(t, tmpl, store.TemplateFormatYAML, "Render")

	raised := openjd.ExprLimits{SubmissionMemoryBytes: 10_000_000}
	msg, err := buildAssignMsg(t.Context(), task, worker, job, step, queue, 0, newStorageLocations(st), raised)
	if err != nil {
		t.Fatalf("buildAssignMsg(raised limits): %v", err)
	}
	if msg.OnRun == nil || msg.OnRun.TimeoutSeconds != 26 {
		t.Errorf("OnRun = %+v, want timeout 26 (20 from the let, 6 from Step.Name)", msg.OnRun)
	}

	if _, err := buildAssignMsg(t.Context(), task, worker, job, step, queue, 0, newStorageLocations(st), openjd.ExprLimits{}); err == nil {
		t.Error("buildAssignMsg(default limits) = nil error, want the over-limit let refused")
	}
}
