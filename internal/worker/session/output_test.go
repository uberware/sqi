// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// sinkRecord is one line an OutputSink received.
type sinkRecord struct {
	sessionID, stream, line string
}

// recordingSink collects the lines a session hands its OutputSink.
type recordingSink struct {
	mu      sync.Mutex
	records []sinkRecord
}

func (r *recordingSink) sink(sessionID, stream, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, sinkRecord{sessionID: sessionID, stream: stream, line: line})
}

func (r *recordingSink) all() []sinkRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

// lines returns the lines received on stream, in order.
func (r *recordingSink) lines(stream string) []string {
	var out []string
	for _, rec := range r.all() {
		if rec.stream == stream {
			out = append(out, rec.line)
		}
	}
	return out
}

func newOutputTestManager(t *testing.T) *Manager {
	t.Helper()
	return NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
}

func shEnvAction(script string) *protocol.Action {
	return &protocol.Action{Command: "sh", Args: []string{"-c", script}}
}

// TestEnvironmentOutput_ReachesSink pins that every line an environment's
// onEnter and onExit prints reaches the sink, on its own stream and tagged
// with the session ID, in session order: entries in declaration order, exits
// in reverse.
func TestEnvironmentOutput_ReachesSink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	mgr := newOutputTestManager(t)
	msg := &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "a", OnEnter: shEnvAction("echo enter-a; echo err-a >&2"), OnExit: shEnvAction("echo exit-a")},
			{Name: "b", OnEnter: shEnvAction("echo enter-b"), OnExit: shEnvAction("echo exit-b")},
		},
	}
	s, err := mgr.Create(context.Background(), msg, WithOutput(rec.sink))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.ExitEnvironments(context.Background(), nopLogger()); err != nil {
		t.Fatalf("ExitEnvironments: %v", err)
	}
	mgr.Cleanup(context.Background(), s, false)

	if got, want := rec.lines("stdout"), []string{"enter-a", "enter-b", "exit-b", "exit-a"}; !slices.Equal(got, want) {
		t.Errorf("stdout lines = %q; want %q", got, want)
	}
	if got, want := rec.lines("stderr"), []string{"err-a"}; !slices.Equal(got, want) {
		t.Errorf("stderr lines = %q; want %q", got, want)
	}
	for _, r := range rec.all() {
		if r.sessionID != s.ID {
			t.Errorf("record %+v has session ID %q; want %q", r, r.sessionID, s.ID)
		}
	}
}

// TestEnvironmentOutput_RedactedInSink pins that the sink sees the redacted
// text: an openjd_redacted_env directive with its value replaced, and the
// value replaced when a later action echoes it.
func TestEnvironmentOutput_RedactedInSink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	mgr := newOutputTestManager(t)
	msg := &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "exporter", OnEnter: shEnvAction("echo 'openjd_redacted_env: SECRET=shh'")},
			{Name: "echoer", OnEnter: shEnvAction(`echo "x$SECRET"`)},
		},
	}
	s, err := mgr.Create(context.Background(), msg, WithOutput(rec.sink))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	mgr.Cleanup(context.Background(), s, false)

	want := []string{"openjd_redacted_env: SECRET=" + redactedPlaceholder, "x" + redactedPlaceholder}
	if got := rec.lines("stdout"); !slices.Equal(got, want) {
		t.Errorf("stdout lines = %q; want %q", got, want)
	}
	for _, r := range rec.all() {
		if strings.Contains(r.line, "shh") {
			t.Errorf("secret value reached the sink: %+v", r)
		}
	}
}

// TestEnvironmentOutput_DirectiveLinesRedacted pins that no environment line
// carries a redacted value or a redacted directive's secret in the clear: an
// openjd_env line holding a registered value is scrubbed, and an
// openjd_redacted_env line that is malformed, or printed on stderr (where
// directives are not applied), is replaced whole. A malformed directive on
// stdout is followed by a warning that names the directive but quotes nothing.
func TestEnvironmentOutput_DirectiveLinesRedacted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	const malformed = "openjd_redacted_env: " + redactedPlaceholder
	const ignored = "sqi: ignored a malformed "
	const badName = "a variable name is letters, digits and underscores, and does not start with a digit"
	tests := []struct {
		name       string
		script     string
		wantStdout []string
		wantStderr []string
	}{
		{
			name:   "openjd_env holding a redacted value",
			script: "echo 'openjd_redacted_env: PW=shh'; echo 'openjd_env: DB_URL=postgres://u:shh@h'",
			wantStdout: []string{
				"openjd_redacted_env: PW=" + redactedPlaceholder,
				"openjd_env: DB_URL=postgres://u:" + redactedPlaceholder + "@h",
			},
		},
		{
			name:       "invalid variable name",
			script:     "echo 'openjd_redacted_env: MY-TOKEN=shh'",
			wantStdout: []string{malformed},
			wantStderr: []string{ignored + "openjd_redacted_env line: " + badName},
		},
		{
			name:       "no equals sign",
			script:     "echo 'openjd_redacted_env: shh'",
			wantStdout: []string{malformed},
			wantStderr: []string{ignored + "openjd_redacted_env line: want NAME=value"},
		},
		{
			name:       "malformed openjd_env",
			script:     "echo 'openjd_env: NOVALUE'",
			wantStdout: []string{"openjd_env: NOVALUE"},
			wantStderr: []string{ignored + "openjd_env line: want NAME=value"},
		},
		{
			name:       "on stderr",
			script:     "echo 'openjd_redacted_env: TOKEN=shh' >&2",
			wantStderr: []string{malformed},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingSink{}
			mgr := newOutputTestManager(t)
			msg := &protocol.AssignMsg{
				JobID:        "j",
				Environments: []protocol.AssignEnvironment{{Name: "e", OnEnter: shEnvAction(tt.script)}},
			}
			s, err := mgr.Create(context.Background(), msg, WithOutput(rec.sink))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			mgr.Cleanup(context.Background(), s, false)

			if got := rec.lines("stdout"); !slices.Equal(got, tt.wantStdout) {
				t.Errorf("stdout lines = %q; want %q", got, tt.wantStdout)
			}
			if got := rec.lines("stderr"); !slices.Equal(got, tt.wantStderr) {
				t.Errorf("stderr lines = %q; want %q", got, tt.wantStderr)
			}
			for _, r := range rec.all() {
				if strings.Contains(r.line, "shh") {
					t.Errorf("secret value reached the sink: %+v", r)
				}
			}
		})
	}
}

// TestEnvironmentOutput_StoppedEntrySinksEarlierExit pins that when an
// onEnter fails, the sink has the entered environments' output, the failing
// action's own output, and the onExit Create runs for what it had entered.
func TestEnvironmentOutput_StoppedEntrySinksEarlierExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	mgr := newOutputTestManager(t)
	msg := &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "one", OnEnter: shEnvAction("echo enter-1"), OnExit: shEnvAction("echo exit-1")},
			{Name: "two", OnEnter: shEnvAction("echo enter-2; exit 3")},
		},
	}
	if _, err := mgr.Create(context.Background(), msg, WithOutput(rec.sink)); err == nil {
		t.Fatal("Create succeeded; want the failing onEnter's error")
	}
	if got, want := rec.lines("stdout"), []string{"enter-1", "enter-2", "exit-1"}; !slices.Equal(got, want) {
		t.Errorf("stdout lines = %q; want %q", got, want)
	}
}

// TestEnvironmentOutput_JSONDirective pins that the JSON string form of a
// redacted directive sets the decoded value, and that both the decoded value
// and its quoted text are scrubbed from later output.
func TestEnvironmentOutput_JSONDirective(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	mgr := newOutputTestManager(t)
	msg := &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "exporter", OnEnter: shEnvAction(`printf '%s\n' 'openjd_redacted_env: "SECRET=sh\"h"'`)},
			{Name: "echoer", OnEnter: shEnvAction(`printf '%s\n' "$SECRET"; printf '%s\n' 'sh\"h'`)},
		},
	}
	s, err := mgr.Create(context.Background(), msg, WithOutput(rec.sink))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	mgr.Cleanup(context.Background(), s, false)

	want := []string{"openjd_redacted_env: SECRET=" + redactedPlaceholder, redactedPlaceholder, redactedPlaceholder}
	if got := rec.lines("stdout"); !slices.Equal(got, want) {
		t.Errorf("stdout lines = %q; want %q", got, want)
	}
}
