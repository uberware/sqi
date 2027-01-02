// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// assertTaskLines fails unless the recorded output is exactly want, in order on
// each stream, and holds secret nowhere.
func assertTaskLines(t *testing.T, rec *envRecorder, secret string, want []string) {
	t.Helper()
	on := func(events []string, stream string) []string {
		var out []string
		for _, ev := range events {
			if strings.HasPrefix(ev, "line:"+stream+":") {
				out = append(out, ev)
			}
		}
		return out
	}
	events := rec.all()
	for _, stream := range []string{"stdout", "stderr"} {
		if got, want := on(events, stream), on(want, stream); !slices.Equal(got, want) {
			t.Errorf("%s lines = %q; want %q", stream, got, want)
		}
	}
	for _, ev := range events {
		if strings.Contains(ev, secret) {
			t.Errorf("secret value reached the handler: %q", ev)
		}
	}
}

// TestTaskOutput_RedactedDirective pins that an openjd_redacted_env line an
// onRun prints never shows its value, in any shape of the line, and that the
// value of a well-formed one is hidden in the rest of the task's output.
func TestTaskOutput_RedactedDirective(t *testing.T) {
	skipOnWindows(t)
	const hidden = "openjd_redacted_env: <redacted>"
	tests := []struct {
		name string
		// lines are printed on stdout, one printf argument each.
		lines []string
		want  []string
	}{
		{
			name:  "plain",
			lines: []string{"openjd_redacted_env: PW=hunter2", "got hunter2 here"},
			want:  []string{"line:stdout:openjd_redacted_env: PW=<redacted>", "line:stdout:got <redacted> here"},
		},
		{
			name:  "indented",
			lines: []string{"  openjd_redacted_env: PW=hunter2"},
			want:  []string{"line:stdout:openjd_redacted_env: PW=<redacted>"},
		},
		{
			name: "JSON string, each form of the value",
			lines: []string{
				`openjd_redacted_env: "PW=hunter2 \"a\"\nhunter2-second"`,
				`raw hunter2 \"a\"\nhunter2-second`, `first hunter2 "a"`, "second hunter2-second",
			},
			want: []string{
				"line:stdout:openjd_redacted_env: PW=<redacted>",
				"line:stdout:raw <redacted>", "line:stdout:first <redacted>", "line:stdout:second <redacted>",
			},
		},
		{
			name:  "no equals sign",
			lines: []string{"openjd_redacted_env: hunter2"},
			want:  []string{"line:stdout:" + hidden},
		},
		{
			name:  "invalid variable name",
			lines: []string{"openjd_redacted_env: MY-PW=hunter2"},
			want:  []string{"line:stdout:" + hidden},
		},
		{
			name:  "unfinished JSON string",
			lines: []string{`openjd_redacted_env: "PW=hunter2`},
			want:  []string{"line:stdout:" + hidden},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec, nc, rec := newEnvOutputExecutor(t)
			msg := envOutputAssign("a-task-redact", &protocol.Action{
				Command: "sh", Args: append([]string{"-c", `printf '%s\n' "$@"`, "sh"}, tt.lines...),
			})
			msg.Environments = nil
			dispatchAndWait(t, exec, nc, msg)
			assertTaskLines(t, rec, "hunter2", tt.want)
		})
	}
}

// TestTaskOutput_RedactedDirectiveOnStderr pins that the line is replaced whole
// on stderr, where a directive is not read, as in an environment's output.
func TestTaskOutput_RedactedDirectiveOnStderr(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-task-stderr", shAction("echo 'openjd_redacted_env: PW=hunter2' >&2"))
	msg.Environments = nil
	dispatchAndWait(t, exec, nc, msg)
	assertTaskLines(t, rec, "hunter2", []string{"line:stderr:openjd_redacted_env: <redacted>"})
}

// TestTaskOutput_RedactedDirectiveSetsNoVariable pins that only an environment's
// onEnter sets variables: an onExit after the task sees none of what the task
// printed, and still has the task's redacted value hidden in its output.
func TestTaskOutput_RedactedDirectiveSetsNoVariable(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	msg := envOutputAssign("a-task-novar", shAction("echo 'openjd_redacted_env: PW=hunter2'"))
	msg.Environments[0].OnExit = shAction(`echo "PW is ${PW-unset}, not hunter2"`)
	dispatchAndWait(t, exec, nc, msg)
	assertTaskLines(t, rec, "hunter2", []string{
		"line:stdout:ENTER",
		"line:stdout:openjd_redacted_env: PW=<redacted>",
		"line:stdout:PW is unset, not <redacted>",
	})
}

// TestTaskOutput_LongRedactedDirective pins that a directive line over the
// 64 KiB a task line is delivered in is still read as one line: no piece of its
// value is shown, and its value is hidden afterwards.
func TestTaskOutput_LongRedactedDirective(t *testing.T) {
	skipOnWindows(t)
	exec, nc, rec := newEnvOutputExecutor(t)
	const script = `pad=$(head -c 100000 /dev/zero | tr '\0' x)
printf 'openjd_redacted_env: "PW=%s\\nhunter2"\n' "$pad"
echo "then hunter2"`
	msg := envOutputAssign("a-task-long", shAction(script))
	msg.Environments = nil
	dispatchAndWait(t, exec, nc, msg)
	assertTaskLines(t, rec, "hunter2", []string{
		"line:stdout:openjd_redacted_env: PW=<redacted>",
		"line:stdout:then <redacted>",
	})
}

// TestTaskOutput_RedactedValueInFailureReason pins that a value the task
// redacts is hidden in a failure reason that quotes text of the assignment,
// which was fixed before the task ran.
func TestTaskOutput_RedactedValueInFailureReason(t *testing.T) {
	skipOnWindows(t)
	tests := []struct {
		name string
		// secret is printed as the whole of a directive's value.
		secret string
		then   string
		edit   func(*testing.T, *protocol.AssignMsg)
		want   string
	}{
		{
			name:   "path of an output that was not produced",
			secret: "hunter2",
			edit: func(t *testing.T, m *protocol.AssignMsg) {
				m.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}}
				m.Staging = []protocol.StageEntry{{Path: filepath.Join(t.TempDir(), "hunter2", "f.exr"), Direction: "OUT"}}
			},
			want: "/<redacted>/f.exr",
		},
		{
			name:   "requireLine pattern",
			secret: "hunter2",
			then:   "echo 'login hunter2'",
			edit: func(_ *testing.T, m *protocol.AssignMsg) {
				m.LogChecks = &protocol.LogChecks{RequireLine: []string{"login hunter2"}}
			},
			want: `requireLine pattern "login <redacted>"`,
		},
		{
			name:   "failOn pattern",
			secret: "hunter2",
			then:   "echo 'login failed'",
			edit: func(_ *testing.T, m *protocol.AssignMsg) {
				m.LogChecks = &protocol.LogChecks{FailOn: []string{"hunter2|failed"}}
			},
			want: `failOn pattern "<redacted>|failed": "login failed"`,
		},
		{
			name:   "pattern whose quoting changes the value",
			secret: `hunter2"x`,
			edit: func(_ *testing.T, m *protocol.AssignMsg) {
				m.LogChecks = &protocol.LogChecks{RequireLine: []string{`login hunter2"x`}}
			},
			want: `requireLine pattern "login <redacted>"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec, nc, _ := newEnvOutputExecutorWith(t, executor.Config{StagingDefaults: true, StagingScratchDir: t.TempDir()})
			msg := envOutputAssign("a-task-reason", shAction("echo 'openjd_redacted_env: PW="+tt.secret+"'\n"+tt.then))
			msg.Environments = nil
			tt.edit(t, msg)
			dispatchAndWait(t, exec, nc, msg)
			last := nc.lastStatus()
			if last.Status != "failed" || !strings.Contains(last.Message, tt.want) || strings.Contains(last.Message, "hunter2") {
				t.Errorf("terminal = %q %q; want failed with %q and no secret", last.Status, last.Message, tt.want)
			}
		})
	}
}
