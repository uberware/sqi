// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/uberware/sqi/internal/worker/isolation"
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

// prepareAction is PrepareAction, returning the action with the command it
// starts, and its environment.
func prepareAction(s *Session, a *protocol.Action, extra map[string]string) (*protocol.Action, []string, error) {
	launch, err := s.PrepareAction(context.Background(), nopLogger(), a, extra)
	if err != nil {
		return nil, nil, err
	}
	started := *launch.Action
	started.Command = launch.Path
	return &started, launch.Env, nil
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
		same    bool                           // want the action as it was given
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

			got, env, err := prepareAction(s, a, map[string]string{"EXTRA": "1"})
			if err != nil {
				t.Fatalf("PrepareAction: %v", err)
			}
			want := tc.want
			if tc.wantRel != "" {
				want = protocol.Action{Command: filepath.Join(s.WorkDir, tc.wantRel, filepath.Base(envTool)), Args: a.Args}
			}
			if tc.same {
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
	got, env, err := prepareAction(s, a, map[string]string{"PATH": "/rules"})
	if err != nil || got.Command != a.Command {
		t.Errorf("PrepareAction = %+v, %v; want the same command", got, err)
	}
	if !slices.Contains(env, "PATH=/rules") {
		t.Error("the returned environment lacks the extra PATH")
	}
}

// A relative entry the worker's own PATH has is the same directory on the
// session's PATH, so a program there is not an environment's.
func TestPrepareAction_RelativeEntryOfTheBasePath(t *testing.T) {
	t.Setenv("PATH", pathList("bin", os.Getenv("PATH")))
	s, rec := createWithEnvs(t, commands.Table{pathTool: {Path: "/opt/mapped"}}, setsPath(t.TempDir(), "bin"))
	writePathTool(t, filepath.Join(s.WorkDir, "bin"), pathTool, "rel")
	got, _, err := prepareAction(s, &protocol.Action{Command: pathTool}, nil)
	if err != nil || got.Command != "/opt/mapped" {
		t.Errorf("PrepareAction = %+v, %v; want the mapping", got, err)
	}
	if notes := rec.lines("stderr"); len(notes) != 0 {
		t.Errorf("notes = %q; want none", notes)
	}
}

// stubFindExecutable replaces the lookup under an account's rights for the
// test, and returns the candidates of each call.
func stubFindExecutable(t *testing.T, cred *isolation.Credential, path string, denied []string, err error) *[][]string {
	t.Helper()
	var calls [][]string
	orig := findExecutable
	t.Cleanup(func() { findExecutable = orig })
	findExecutable = func(_ context.Context, got *isolation.Credential, candidates []string) (string, []string, error) {
		if got != cred {
			t.Errorf("the lookup was given credential %p; want the session's, %p", got, cred)
		}
		calls = append(calls, candidates)
		return path, denied, err
	}
	return &calls
}

// With a credential the account's lookup decides, whatever the worker can see.
func TestPrepareAction_LooksUpAsTheAccount(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	writePathTool(t, first, pathTool, "first")
	usable := writePathTool(t, second, pathTool, "second")
	table := commands.Table{pathTool: {Path: "/opt/mapped"}}
	a := &protocol.Action{Command: pathTool}
	candidates := []string{filepath.Join(first, pathTool), filepath.Join(second, pathTool)}
	cred := &isolation.Credential{}

	t.Run("found", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, setsPath(first, second))
		s.cred = cred
		defer func() { s.cred = nil }()
		calls := stubFindExecutable(t, cred, usable, nil, nil)
		got, _, err := prepareAction(s, a, nil)
		if err != nil || got.Command != usable {
			t.Errorf("PrepareAction = %+v, %v; want %s", got, err, usable)
		}
		if len(*calls) != 1 || !slices.Equal((*calls)[0], candidates) {
			t.Errorf("lookups = %q; want one of %q", *calls, candidates)
		}
	})

	t.Run("not seen", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, setsPath(first, second))
		s.cred = cred
		defer func() { s.cred = nil }()
		stubFindExecutable(t, cred, "", nil, nil)
		_, _, err := prepareAction(s, a, nil)
		if want := "(" + pathList(first, second) + ")"; err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("error = %v; want it to end with %s", err, want)
		}
	})

	// Neither the worker's rights nor the mapping stands in for a lookup that
	// did not run.
	t.Run("failed", func(t *testing.T) {
		s, _ := createWithEnvs(t, table, setsPath(first, second))
		setRedacted(s, "TOKEN", "hunter2")
		s.cred = cred
		defer func() { s.cred = nil }()
		cause := errors.New("no hunter2 rights")
		stubFindExecutable(t, cred, "", nil, cause)
		got, _, err := prepareAction(s, a, nil)
		if got != nil || !errors.Is(err, cause) || !fault.IsAmbiguous(err) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("PrepareAction = %+v, %v; want the lookup's error, scrubbed, as an ambiguous fault", got, err)
		}
	})

	t.Run("PATH not changed", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil)
		s.cred = cred
		defer func() { s.cred = nil }()
		calls := stubFindExecutable(t, cred, "", nil, nil)
		if got, _, err := prepareAction(s, a, nil); err != nil || got.Command != a.Command {
			t.Errorf("PrepareAction = %+v, %v; want the same command", got, err)
		}
		if len(*calls) != 0 {
			t.Errorf("lookups = %q; want none", *calls)
		}
	})

	t.Run("no credential", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, setsPath(second))
		calls := stubFindExecutable(t, nil, "", nil, errors.New("not wanted"))
		if _, _, err := prepareAction(s, a, nil); err != nil {
			t.Errorf("PrepareAction: %v", err)
		}
		if len(*calls) != 0 {
			t.Errorf("lookups = %q; want none", *calls)
		}
	})

	// A cancel during the lookup is reported as a cancel, not as a fault.
	t.Run("canceled", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, setsPath(first))
		s.cred = cred
		defer func() { s.cred = nil }()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		stubFindExecutable(t, cred, "", nil, errors.New("killed"))
		err := s.runEnvAction(ctx, a, nopLogger(), nil)
		if !errors.Is(err, context.Canceled) || fault.IsWorker(err) {
			t.Errorf("error = %v; want the cancel, not a fault", err)
		}
	})
}

func TestPathDirs_Windows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("entries with a volume or a root without one exist only on Windows")
	}
	got := pathDirs(`\tools;/more;C:bin;D:;bin;C:\abs`, `E:\work\s1`)
	if want := []string{`E:\tools`, `E:\more`, `E:\work\s1\bin`, `C:\abs`}; !slices.Equal(got, want) {
		t.Errorf("pathDirs = %q; want %q", got, want)
	}
}

func TestPrepareAction_NotFound(t *testing.T) {
	a := &protocol.Action{Command: pathTool}
	first, second := t.TempDir(), t.TempDir()
	path := pathList(first, second)

	t.Run("names the PATH", func(t *testing.T) {
		s, _ := createWithEnvs(t, nil, setsPath(first, second))
		_, _, err := prepareAction(s, a, nil)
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
		_, _, err := prepareAction(s, a, nil)
		if want := `command "` + pathTool + `" not found on the session's PATH (<redacted>)`; err == nil || err.Error() != want {
			t.Errorf("error = %v; want %s", err, want)
		}
	})

	// A later environment can keep only some directories of a redacted PATH, in
	// which the value as a whole does not appear.
	t.Run("directory of a redacted PATH", func(t *testing.T) {
		other := t.TempDir()
		s, _ := createWithEnvs(t, nil, protocol.AssignEnvironment{})
		setRedacted(s, "PATH", path)
		s.applyEnvOp(s.layers[0], openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "PATH", Value: pathList(other, second)})
		_, _, err := prepareAction(s, a, nil)
		if want := "session's PATH (" + pathList(other, "<redacted>") + ")"; err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("error = %v; want it to end with %s", err, want)
		}
	})

	// Quoting would change a value with a quote in it, so that it no longer
	// matched.
	t.Run("redacted value in the command", func(t *testing.T) {
		const secret = `se"cret`
		s, _ := createWithEnvs(t, nil, setsPath(first))
		setRedacted(s, "TOKEN", secret)
		_, _, err := prepareAction(s, &protocol.Action{Command: "run-" + secret}, nil)
		if want := `command "run-<redacted>" not found`; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("error = %v; want it to start with %s", err, want)
		}
	})
}

// notFound returns the error text for command on a session whose PATH is
// pathValue, when the lookup was refused the files in denied.
func notFound(t *testing.T, s *Session, command, pathValue string, denied ...string) string {
	t.Helper()
	s.applyEnvOp(s.layers[0], openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "PATH", Value: pathValue})
	s.cred = &isolation.Credential{}
	defer func() { s.cred = nil }()
	stubFindExecutable(t, s.cred, "", denied, nil)
	_, _, err := prepareAction(s, &protocol.Action{Command: command}, nil)
	if err == nil {
		t.Fatal("PrepareAction found a command that exists nowhere")
	}
	text := err.Error()
	if len(text) > maxCommandError || !utf8.ValidString(text) {
		t.Errorf("error is %d bytes, valid UTF-8 %t; want at most %d and valid: %s",
			len(text), utf8.ValidString(text), maxCommandError, text)
	}
	return text
}

// An error too long to show whole keeps what was not found and what may not be
// run, and marks each place it was cut.
func TestPrepareAction_LongNotFoundError(t *testing.T) {
	const (
		prefix = `command "` + pathTool + `" not found on the session's PATH (`
		reason = "; not allowed to run "
	)
	root := t.TempDir()
	tool := filepath.Join(root, pathTool)
	longPath := root + strings.Repeat(string(filepath.ListSeparator)+filepath.Join(root, "another"), 100)
	var manyDenied []string
	for range 100 {
		manyDenied = append(manyDenied, tool)
	}
	deniedList := strings.Join(manyDenied, ", ")
	newSession := func(t *testing.T) *Session {
		s, _ := createWithEnvs(t, nil, protocol.AssignEnvironment{})
		return s
	}

	t.Run("fits exactly", func(t *testing.T) {
		tail := ")" + reason + tool
		path := strings.Repeat("a", maxCommandError-len(prefix)-len(tail))
		if got, want := notFound(t, newSession(t), pathTool, path, tool), prefix+path+tail; got != want {
			t.Errorf("error = %s; want %s", got, want)
		}
	})

	t.Run("long PATH", func(t *testing.T) {
		kept := longPath[:maxCommandError-len(prefix)-len("…)")]
		if got, want := notFound(t, newSession(t), pathTool, longPath), prefix+kept+"…)"; got != want {
			t.Errorf("error = %s; want %s", got, want)
		}
	})

	t.Run("long PATH, denied file", func(t *testing.T) {
		tail := "…)" + reason + tool
		kept := longPath[:maxCommandError-len(prefix)-len(tail)]
		if got, want := notFound(t, newSession(t), pathTool, longPath, tool), prefix+kept+tail; got != want {
			t.Errorf("error = %s; want %s", got, want)
		}
	})

	t.Run("many denied files", func(t *testing.T) {
		got := notFound(t, newSession(t), pathTool, root, manyDenied...)
		list, ok := strings.CutPrefix(got, prefix+root+")"+reason)
		kept, cut := strings.CutSuffix(list, "…")
		if !ok || !cut || !strings.HasPrefix(kept, tool) || !strings.HasPrefix(deniedList, kept) {
			t.Errorf("error = %s; want the whole PATH and a marked cut in the list", got)
		}
	})

	t.Run("long PATH, many denied files", func(t *testing.T) {
		got := notFound(t, newSession(t), pathTool, longPath, manyDenied...)
		if !strings.HasPrefix(got, prefix+root) || !strings.Contains(got, "…)"+reason+tool) || !strings.HasSuffix(got, "…") {
			t.Errorf("error = %s; want part of the PATH and of the list, each with a marked cut", got)
		}
	})

	t.Run("long command name", func(t *testing.T) {
		name := strings.Repeat("n", 2*maxCommandError)
		got := notFound(t, newSession(t), name, longPath, filepath.Join(root, name))
		if !strings.HasPrefix(got, `command "nnn`) ||
			!strings.Contains(got, `n…" not found on the session's PATH (`+root) ||
			!strings.Contains(got, "…)"+reason+filepath.Join(root, "nnn")) || !strings.HasSuffix(got, "n…") {
			t.Errorf("error = %s; want part of the name, the PATH and the file, each with a marked cut", got)
		}
	})

	// 255 bytes is the longest file name common file systems allow.
	t.Run("longest file name", func(t *testing.T) {
		name := strings.Repeat("n", 255)
		if got := notFound(t, newSession(t), name, longPath, tool); !strings.HasPrefix(got, `command "`+name+`" not found`) {
			t.Errorf("error = %s; want the whole name", got)
		}
	})

	// The pads put each cut at every offset in a three-byte character.
	t.Run("cut between characters", func(t *testing.T) {
		for pad := range 3 {
			long := strings.Repeat("a", pad) + strings.Repeat("€", maxCommandError)
			for _, tc := range []struct{ name, command, path, denied string }{
				{"PATH", pathTool, long, tool},
				{"denied", pathTool, root, long},
				{"command", long, root, tool},
			} {
				got := notFound(t, newSession(t), tc.command, tc.path, tc.denied)
				if !strings.Contains(got, "€…") {
					t.Errorf("%s, pad %d: error = %s; want a whole character before the cut", tc.name, pad, got)
				}
			}
		}
	})

	// The value is moved over each cut one byte at a time. No other text in the
	// error has a Q.
	t.Run("redacted value across a cut", func(t *testing.T) {
		const secret = "QQQQQQQQ"
		s := newSession(t)
		setRedacted(s, "TOKEN", secret)
		for at := range maxCommandError {
			long := strings.Repeat("a", at) + secret + strings.Repeat("b", maxCommandError)
			for _, tc := range []struct{ name, command, path, denied string }{
				{"PATH", "tool", long, "/denied/tool"},
				{"denied", "tool", "/dir", long},
				{"command", long, "/dir", "/denied/tool"},
			} {
				if got := notFound(t, s, tc.command, tc.path, tc.denied); strings.Contains(got, "Q") {
					t.Fatalf("%s, value at %d: the error shows part of it: %s", tc.name, at, got)
				}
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
	_, _, err := prepareAction(s, a, nil)
	if want := "(" + path + "); not allowed to run " + tool; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error = %v; want it to end with %s", err, want)
	}

	// The file is still named when the PATH is too long to show whole.
	s, _ = createWithEnvs(t, nil, setsPath(path, strings.Repeat("a", maxCommandError)))
	_, _, err = prepareAction(s, a, nil)
	if want := "…); not allowed to run " + tool; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error = %v; want it to end with %s", err, want)
	}

	// One directory of a redacted PATH is hidden in the error, and nowhere else.
	s, _ = createWithEnvs(t, nil, protocol.AssignEnvironment{})
	setRedacted(s, "PATH", path)
	_, _, err = prepareAction(s, a, nil)
	if want := "(<redacted>); not allowed to run <redacted>/" + pathTool; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error = %v; want it to end with %s", err, want)
	}
	if line := "ls " + dir; s.scrubRedacted(line) != line {
		t.Errorf("later output %q became %q", line, s.scrubRedacted(line))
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
			// The directory on its own is no redacted value, so output that
			// names it is left alone.
			if line := "ls " + filepath.Dir(name); tc.value != "hunter2" && s.scrubRedacted(line) != line {
				t.Errorf("later output %q became %q", line, s.scrubRedacted(line))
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

// An action can register its own path, or the directory it is in, as redacted
// while it runs. Nothing logged or returned after that shows it.
func TestRunEnvAction_RedactsItsOwnPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell script")
	}
	dir := filepath.Join(t.TempDir(), "hunter2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"part of the path":        "hunter2",
		"its directory in a PATH": pathList(dir, "/elsewhere"),
	} {
		t.Run(name, func(t *testing.T) {
			tool := filepath.Join(dir, pathTool)
			script := "#!/bin/sh\necho 'openjd_redacted_env: T=" + value + "'\necho problem >&2\nexit 3\n"
			if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			s, _ := createWithEnvs(t, nil)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			err := s.enterOne(context.Background(), protocol.AssignEnvironment{
				Name: "inner", OnEnter: &protocol.Action{Command: tool},
			}, logger)
			if err == nil || !strings.Contains(err.Error(), "<redacted>") {
				t.Errorf("error = %v; want the failure with the path redacted", err)
			}
			if !strings.Contains(logs.String(), "env action stderr") {
				t.Errorf("log = %q; want the action's output", logs.String())
			}
			for where, text := range map[string]string{"error": fmt.Sprint(err), "log": logs.String()} {
				if strings.Contains(text, "hunter2") {
					t.Errorf("the %s shows the redacted value: %s", where, text)
				}
			}
		})
	}
}

// The stall watch is given its log attributes when the action starts and logs
// them later, after the action may have registered a redacted value.
func TestStallConfig_CommandIsRedactedWhenLogged(t *testing.T) {
	s := &Session{}
	s.pushLayer(nil)
	path := filepath.Join(t.TempDir(), "hunter2", pathTool)
	launch := &Launch{Path: path, Action: &protocol.Action{Command: path}, session: s}
	attrs := stallConfig(launch, "sess", 1, 0, nopLogger()).Attrs
	setRedacted(s, "T", "hunter2")
	var text, encoded bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).LogAttrs(context.Background(), slog.LevelWarn, "m", attrs...)
	slog.New(slog.NewJSONHandler(&encoded, nil)).LogAttrs(context.Background(), slog.LevelWarn, "m", attrs...)
	got := map[string]string{"text": text.String(), "JSON": encoded.String()}
	for _, a := range attrs {
		got["sink"] += a.Value.String() + " " // as internal/log's Sink reads it
	}
	for where, line := range got {
		if strings.Contains(line, "hunter2") || !strings.Contains(line, "redacted") || !strings.Contains(line, pathTool) {
			t.Errorf("%s log = %s; want the command with its path redacted", where, line)
		}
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
