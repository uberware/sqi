// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/uberware/sqi/internal/worker/commands"
	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/openjd"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// pathTool is a command name no host has, so it runs only when a test put it
// somewhere.
const pathTool = "sqi-test-path-tool"

// writePathTool writes a program called name in dir, which it creates, that
// prints output. It returns the program's path.
func writePathTool(t *testing.T, dir, name, output string) (path string) {
	t.Helper()
	path, text := filepath.Join(dir, name), "#!/bin/sh\necho '"+output+"'\n"
	if runtime.GOOS == "windows" {
		path, text = path+".bat", "@echo "+output+"\r\n"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// pathList joins dirs as a PATH value.
func pathList(dirs ...string) string {
	return strings.Join(dirs, string(filepath.ListSeparator))
}

// createWithEnvs returns a live session that entered envs on a worker with
// table, cleaned up when the test ends, and what its sink received.
func createWithEnvs(t *testing.T, table commands.Table, envs ...protocol.AssignEnvironment) (*Session, *recordingSink) {
	t.Helper()
	rec := &recordingSink{}
	mgr := newMappedManager(t, table)
	s, err := mgr.Create(context.Background(), &protocol.AssignMsg{JobID: "j", Environments: envs}, WithOutput(rec.sink))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { mgr.Cleanup(context.Background(), s, false) })
	return s, rec
}

// setsPath returns an environment whose variables set PATH to dirs.
func setsPath(dirs ...string) protocol.AssignEnvironment {
	return protocol.AssignEnvironment{Name: "path", Variables: map[string]string{"PATH": pathList(dirs...)}}
}

func TestPrepareAction_Command(t *testing.T) {
	// Directories shared by every case: one on the worker's own PATH and one
	// only an environment adds.
	baseDir, envDir, emptyDir := t.TempDir(), t.TempDir(), t.TempDir()
	baseTool := writePathTool(t, baseDir, pathTool, "base")
	envTool := writePathTool(t, envDir, pathTool, "env")
	writePathTool(t, envDir, "sqi-test-env-only", "env")
	t.Setenv("PATH", pathList(baseDir, os.Getenv("PATH")))

	table := commands.Table{pathTool: {Path: "/opt/mapped", Args: []string{"--mapped"}}}
	mapped := protocol.Action{Command: "/opt/mapped", Args: []string{"--mapped", "-x"}}
	withSeparator := filepath.Join(envDir, "sub", pathTool)
	note := `sqi: "` + pathTool + `" is ` + envTool +
		`, from the PATH an environment set; this worker's own setting for it is not used`

	for _, tc := range []struct {
		name    string
		table   commands.Table
		env     *protocol.AssignEnvironment
		prepare func(t *testing.T, s *Session) // after the environment is entered
		command string                         // default pathTool
		same    bool                           // want the action itself back
		want    protocol.Action
		wantRel string // a wanted command below the working directory
		note    bool
	}{
		{name: "no environment", same: true},
		{name: "no environment, mapped", table: table, want: mapped},
		{name: "another variable", env: &protocol.AssignEnvironment{Variables: map[string]string{"V": "a"}}, same: true},
		{
			name: "another variable, mapped", table: table,
			env:  &protocol.AssignEnvironment{Variables: map[string]string{"V": "a"}},
			want: mapped,
		},
		{name: "environment's directory", env: new(setsPath(envDir)), want: protocol.Action{Command: envTool, Args: []string{"-x"}}},
		{
			name: "environment's directory, mapped", table: table, env: new(setsPath(envDir, baseDir)),
			want: protocol.Action{Command: envTool, Args: []string{"-x"}}, note: true,
		},
		{
			name: "base directory", env: new(setsPath(emptyDir, baseDir, envDir)),
			want: protocol.Action{Command: baseTool, Args: []string{"-x"}},
		},
		{
			name: "base directory spelled differently, mapped", table: table,
			env:  new(setsPath(baseDir+string(filepath.Separator), envDir)),
			want: mapped,
		},
		{name: "mapped but not on the PATH", table: table, env: new(setsPath(emptyDir)), want: mapped},
		{name: "path separator", env: new(setsPath(envDir)), command: withSeparator, same: true},
		{name: "empty command", env: new(setsPath(envDir)), command: "-", same: true},
		{
			name: "PATH unset", env: &protocol.AssignEnvironment{}, same: true,
			prepare: func(_ *testing.T, s *Session) {
				s.applyEnvOp(s.layers[0], openjd.EnvOp{Kind: openjd.EnvOpUnset, Name: "PATH"})
			},
		},
		{name: "PATH set empty", env: new(setsPath("")), same: true},
		{
			name: "relative entry", env: new(setsPath("bin")), wantRel: "bin",
			prepare: func(t *testing.T, s *Session) { writePathTool(t, filepath.Join(s.WorkDir, "bin"), pathTool, "rel") },
		},
		{
			name: "empty entry", env: new(setsPath("", envDir)),
			want:    protocol.Action{Command: envTool, Args: []string{"-x"}},
			prepare: func(t *testing.T, s *Session) { writePathTool(t, s.WorkDir, pathTool, "workdir") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var envs []protocol.AssignEnvironment
			if tc.env != nil {
				envs = append(envs, *tc.env)
			}
			s, rec := createWithEnvs(t, tc.table, envs...)
			if tc.prepare != nil {
				tc.prepare(t, s)
			}
			a := &protocol.Action{Command: pathTool, Args: []string{"-x"}, TimeoutSeconds: 30}
			switch tc.command {
			case "":
			case "-":
				a.Command = ""
			default:
				a.Command = tc.command
			}
			given := *a

			got, env, err := s.PrepareAction(context.Background(), nopLogger(), a, map[string]string{"EXTRA": "1"})
			if err != nil {
				t.Fatalf("PrepareAction: %v", err)
			}
			want := tc.want
			if tc.wantRel != "" {
				want = protocol.Action{Command: filepath.Join(s.WorkDir, tc.wantRel, filepath.Base(envTool)), Args: a.Args}
			}
			if tc.same {
				if got != a {
					t.Errorf("PrepareAction = %+v; want the same action back", got)
				}
				want = given
			}
			// The extension's case comes from PATHEXT on Windows.
			sameCommand := got.Command == want.Command ||
				runtime.GOOS == "windows" && strings.EqualFold(got.Command, want.Command)
			if !sameCommand || !slices.Equal(got.Args, want.Args) {
				t.Errorf("PrepareAction = %q %q; want %q %q", got.Command, got.Args, want.Command, want.Args)
			}
			if got.TimeoutSeconds != 30 {
				t.Errorf("TimeoutSeconds = %d; want it carried over", got.TimeoutSeconds)
			}
			if a.Command != given.Command || !slices.Equal(a.Args, given.Args) {
				t.Errorf("the action given was changed: %+v", a)
			}
			if !slices.Contains(env, "EXTRA=1") {
				t.Error("the returned environment lacks the extra variable")
			}
			var wantNotes []string
			if tc.note {
				wantNotes = []string{note}
			}
			if notes := rec.lines("stderr"); !slices.EqualFunc(notes, wantNotes, strings.EqualFold) {
				t.Errorf("notes = %q; want %q", notes, wantNotes)
			}
		})
	}
}

// A variable given for one action is not an environment's: with no environment
// the command is found as it is without the variable.
func TestPrepareAction_ExtraPathIsNotAnEnvironments(t *testing.T) {
	s, _ := createWithEnvs(t, nil)
	a := &protocol.Action{Command: pathTool}
	got, env, err := s.PrepareAction(context.Background(), nopLogger(), a, map[string]string{"PATH": "/rules"})
	if err != nil || got != a {
		t.Errorf("PrepareAction = %+v, %v; want the same action back", got, err)
	}
	if !slices.Contains(env, "PATH=/rules") {
		t.Error("the returned environment lacks the extra PATH")
	}
}

func TestPrepareAction_NotFound(t *testing.T) {
	a := &protocol.Action{Command: pathTool}
	first, second := t.TempDir(), t.TempDir()
	path := pathList(first, second)

	t.Run("names the PATH", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, setsPath(first, second))
		_, _, err := s.PrepareAction(context.Background(), nopLogger(), a, nil)
		if want := `command "` + pathTool + `" not found on the session's PATH (` + path + `)`; err == nil || err.Error() != want {
			t.Errorf("error = %v; want %s", err, want)
		}
		if !fault.IsAmbiguous(err) {
			t.Error("the error is not an ambiguous fault, as a failed start is")
		}
	})

	t.Run("redacted PATH", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, protocol.AssignEnvironment{})
		setRedacted(s, "PATH", path)
		_, _, err := s.PrepareAction(context.Background(), nopLogger(), a, nil)
		if want := `command "` + pathTool + `" not found on the session's PATH (<redacted>)`; err == nil || err.Error() != want {
			t.Errorf("error = %v; want %s", err, want)
		}
	})

	// A redacted value that lies across the cut is replaced before the cut.
	t.Run("cut after scrubbing", func(t *testing.T) {
		const secret = "hunter2hunter2"
		s, _ := createWithEnvs(t, nil, protocol.AssignEnvironment{})
		setRedacted(s, "TOKEN", secret)
		prefix := `command "` + pathTool + `" not found on the session's PATH (`
		filler := strings.Repeat("a", maxCommandError-len(prefix)-5)
		s.applyEnvOp(s.layers[0], openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "PATH", Value: filler + secret + "/bin"})
		_, _, err := s.PrepareAction(context.Background(), nopLogger(), a, nil)
		if want := prefix + filler + "<reda"; err == nil || err.Error() != want {
			t.Errorf("error = %v; want %s", err, want)
		}
	})

	t.Run("cut between characters", func(t *testing.T) {
		for pad := range 3 {
			s, _ := createWithEnvs(t, nil, setsPath(strings.Repeat("a", pad)+strings.Repeat("€", maxCommandError)))
			_, _, err := s.PrepareAction(context.Background(), nopLogger(), a, nil)
			if err == nil {
				t.Fatal("PrepareAction found a command that exists nowhere")
			}
			if n := len(err.Error()); n > maxCommandError || n < maxCommandError-2 || !utf8.ValidString(err.Error()) {
				t.Errorf("pad %d: error is %d bytes, valid UTF-8 %t; want at most %d and valid",
					pad, n, utf8.ValidString(err.Error()), maxCommandError)
			}
		}
	})
}

// setRedacted sets name as an openjd_redacted_env directive of the innermost
// environment does.
func setRedacted(s *Session, name, value string) {
	s.applyEnvOp(s.layers[len(s.layers)-1], openjd.EnvOp{
		Kind: openjd.EnvOpSet, Name: name, Value: value, Raw: value, Redacted: true,
	})
}

func TestPrepareAction_DeniedIsNamed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no execute permission bit")
	}
	dir := t.TempDir()
	tool := writePathTool(t, dir, pathTool, "x")
	if err := os.Chmod(tool, 0o644); err != nil {
		t.Fatal(err)
	}
	path := pathList(dir, t.TempDir())
	a := &protocol.Action{Command: pathTool}

	s, _ := createWithEnvs(t, nil, protocol.AssignEnvironment{Variables: map[string]string{"PATH": path}})
	_, _, err := s.PrepareAction(context.Background(), nopLogger(), a, nil)
	if want := "(" + path + "); not allowed to run " + tool; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error = %v; want it to end with %s", err, want)
	}

	// One directory of a redacted PATH is scrubbed like the whole of it.
	s, _ = createWithEnvs(t, nil, protocol.AssignEnvironment{})
	setRedacted(s, "PATH", path)
	_, _, err = s.PrepareAction(context.Background(), nopLogger(), a, nil)
	if want := "(<redacted>); not allowed to run <redacted>/" + pathTool; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error = %v; want it to end with %s", err, want)
	}
}

// The path a command was found at can hold a redacted value. Neither the note,
// the log nor the error of a command that fails shows it.
func TestPrepareAction_RedactedDirectoryIsNotShown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hunter2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A file the PATH lookup accepts and the host cannot start.
	name := filepath.Join(dir, pathTool)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(name, []byte("\x7fnot a program"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, value, path string }{
		{"part of a directory", "hunter2", dir},
		{"a directory of the whole PATH", pathList(dir, filepath.Dir(dir)), pathList(dir, filepath.Dir(dir))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := createWithEnvs(t, commands.Table{pathTool: {Path: "/opt/mapped"}}, protocol.AssignEnvironment{})
			setRedacted(s, "TOKEN", tc.value)
			s.applyEnvOp(s.layers[0], openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "PATH", Value: tc.path})
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			err := s.enterOne(context.Background(), protocol.AssignEnvironment{
				Name: "inner", OnEnter: &protocol.Action{Command: pathTool},
			}, logger)
			if err == nil {
				t.Fatal("a file that is no program was started")
			}
			if !fault.IsAmbiguous(err) {
				t.Errorf("error %v lost its fault", err)
			}
			notes := strings.Join(rec.lines("stderr"), "\n")
			if !strings.Contains(notes, "<redacted>") {
				t.Errorf("notes = %q; want the redacted note", notes)
			}
			for where, text := range map[string]string{"error": err.Error(), "note": notes, "log": logs.String()} {
				if strings.Contains(text, "hunter2") {
					t.Errorf("the %s shows the redacted value: %s", where, text)
				}
			}
		})
	}
}

func TestPrepareAction_EnvironmentUsesIt(t *testing.T) {
	dir := t.TempDir()
	writePathTool(t, dir, pathTool, "from-the-environment")
	use := &protocol.Action{Command: pathTool}
	s, rec := createWithEnvs(
		t, nil,
		setsPath(dir, os.Getenv("PATH")),
		protocol.AssignEnvironment{Name: "inner", OnEnter: use, OnExit: use},
	)
	if err := s.ExitEnvironments(context.Background(), nopLogger()); err != nil {
		t.Fatalf("ExitEnvironments: %v", err)
	}
	var got []string
	for _, line := range rec.lines("stdout") {
		got = append(got, strings.TrimSpace(line))
	}
	if want := []string{"from-the-environment", "from-the-environment"}; !slices.Equal(got, want) {
		t.Errorf("stdout = %q; want %q", got, want)
	}
}

// An environment whose onEnter command is not on the PATH was attempted, so its
// onExit still runs.
func TestPrepareAction_NotFoundOnEnterIsExited(t *testing.T) {
	dir := t.TempDir()
	writePathTool(t, dir, pathTool, "exited")
	env := setsPath(dir, os.Getenv("PATH"))
	env.OnEnter = &protocol.Action{Command: "sqi-test-absent-tool"}
	env.OnExit = &protocol.Action{Command: pathTool}
	rec := &recordingSink{}
	_, err := newMappedManager(t, nil).Create(context.Background(),
		&protocol.AssignMsg{JobID: "j", Environments: []protocol.AssignEnvironment{env}}, WithOutput(rec.sink))
	if err == nil || !strings.Contains(err.Error(), "not found on the session's PATH") {
		t.Errorf("Create error = %v; want the command not found", err)
	}
	if got := rec.lines("stdout"); len(got) != 1 || strings.TrimSpace(got[0]) != "exited" {
		t.Errorf("stdout = %q; want the onExit's line", got)
	}
}

func TestScrubError(t *testing.T) {
	s := &Session{}
	s.pushLayer(nil)
	setRedacted(s, "T", "hunter2")
	cause := errors.New("open hunter2")
	if got := s.ScrubError(fault.Ambiguous(cause)); got.Error() != "open <redacted>" || !errors.Is(got, cause) || !fault.IsAmbiguous(got) {
		t.Errorf("ScrubError = %v; want it scrubbed and still matching its cause", got)
	}
	if plain := errors.New("plain"); s.ScrubError(plain) != plain { //nolint:errorlint // the same value is the point
		t.Error("ScrubError replaced an error with nothing to scrub")
	}
	if got := s.ScrubError(nil); got != nil {
		t.Errorf("ScrubError(nil) = %v", got)
	}
}
