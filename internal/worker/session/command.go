// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/uberware/sqi/internal/worker/envutil"
	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// foldPaths reports whether this host treats paths that differ only in case as
// the same path.
const foldPaths = runtime.GOOS == "windows"

// maxCommandError is the most bytes the error of a command that was not found
// takes. It lists the session's PATH, which has no useful bound.
const maxCommandError = 1024

// The most bytes the quoted command and the files that may not be run take of an
// error that does not fit in maxCommandError. Their sum must leave room for the
// wording and some of the PATH. maxShownName holds a quoted name of 255 bytes,
// the longest file name common file systems allow.
const (
	maxShownName   = 260
	maxShownDenied = 512
)

// findExecutable looks for a command with a run-as-user account's rights. It is
// a seam like applyCredential: a fake account has no rights to look with.
var findExecutable = isolation.FindExecutable

// Launch is a command ready to start.
type Launch struct {
	// Path is the program to start. It can hold a redacted value, so a log line
	// or an error names Action.Command, or the Launch itself, instead.
	Path string
	// Action is the action to run. Its Command is what [Launch.String] returned
	// before the start, and is not what to start.
	Action *protocol.Action
	// Env is the process's whole environment.
	Env []string

	session *Session
}

// String returns Path as it may be shown, scrubbed of every value redacted so
// far. The program can register more while it runs, so anything logged after the
// start takes the Launch, not a name worked out earlier. Safe for concurrent
// use.
func (l *Launch) String() string { return l.session.shownCommand(l.Path) }

// LogValue returns what [Launch.String] does when a log line is written.
func (l *Launch) LogValue() slog.Value { return slog.StringValue(l.String()) }

// PrepareAction returns what to start for a, and the whole environment to start
// it with: [Session.ActionEnv] with extra on top. a is never changed: it can
// belong to the assignment message, which a retry reuses.
//
// A command with no path in it is looked up on the PATH the process gets when
// an environment set one. A program found in a directory the worker's own PATH
// lacks beats the operator's worker.commands entry for the name, and a line in
// the task log says so. In every other case the command is what
// resolveAction makes of it, found on the worker's PATH when the process starts.
//
// The error, of a command that is not found or a lookup that could not run, is
// an ambiguous fault, as a failed start is, and is scrubbed of redacted values.
// A caller passes an error of starting or running the command through
// [Launch.ScrubError].
//
// Every place that starts a job-supplied command calls this: the executor for a
// task's onRun, and runEnvAction for an environment's onEnter and onExit. A new
// one must call it too, or it ignores the operator's mapping and the
// environments' PATH.
func (s *Session) PrepareAction(ctx context.Context, logger *slog.Logger, a *protocol.Action, extra map[string]string) (*Launch, error) {
	env := s.ActionEnv()
	// Read before extra goes on: only an environment's PATH changes how a
	// command is found.
	pathList, _ := lookupEnv(env, "PATH", foldEnvNames)
	overlayEnv(env, extra, foldEnvNames)
	prepared, err := s.findCommand(ctx, logger, a, pathList)
	if err != nil {
		return nil, err
	}
	shown := *prepared
	launch := &Launch{Path: prepared.Command, Action: &shown, Env: envutil.Flatten(env), session: s}
	shown.Command = launch.String()
	return launch, nil
}

// findCommand is PrepareAction's choice of what to start, given the PATH the
// environments leave.
func (s *Session) findCommand(ctx context.Context, logger *slog.Logger, a *protocol.Action, pathList string) (*protocol.Action, error) {
	basePath, _ := lookupEnv(s.baseEnv, "PATH", foldEnvNames)
	// The name test is exec.Command's own for whether to search the PATH. It is
	// also false for an empty command.
	if filepath.Base(a.Command) != a.Command || pathList == "" || pathList == basePath {
		return s.resolveAction(a), nil
	}
	found, denied, err := s.lookUp(ctx, a.Command, pathList)
	if err != nil {
		return nil, fault.Ambiguous(s.ScrubError(err))
	}
	mapped := s.commands.Contains(a.Command)
	if found == "" {
		if mapped {
			return s.resolveAction(a), nil
		}
		return nil, fault.Ambiguous(s.notFoundError(a.Command, pathList, denied))
	}
	if mapped {
		if hasDir(pathDirs(basePath, s.WorkDir), filepath.Dir(found)) {
			return s.resolveAction(a), nil
		}
		// Scrubbed before it is quoted, which could change a redacted value so
		// that it no longer matches.
		name, shown := s.scrubRedacted(a.Command), s.shownCommand(found)
		s.taskLogNote(fmt.Sprintf("%q is %s, from the PATH an environment set; this worker's own setting for it is not used", name, shown))
		s.actionLogger(logger).InfoContext(
			ctx, "session: an environment's PATH has the command — not using worker.commands for it",
			slog.String("session_id", s.ID),
			slog.String("command", name),
			slog.String("path", shown),
		)
	}
	out := *a
	out.Command = found
	return &out, nil
}

// notFoundError is the error for a command that is not on the session's PATH,
// scrubbed of redacted values. denied lists the files that were found and may
// not be run. An error over maxCommandError bytes is shortened: the command and
// the denied files each to a limit of their own, and the PATH to the room they
// leave. A "…" marks each cut.
func (s *Session) notFoundError(command, pathList string, denied []string) error {
	// The command is scrubbed before it is quoted, as in findCommand.
	name := strconv.Quote(s.scrubRedacted(command))
	shown := make([]string, len(denied))
	for i, path := range denied {
		shown[i] = s.shownCommand(path)
	}
	files := strings.Join(shown, ", ")
	pathList = s.shownPathList(pathList)
	text := s.scrubRedacted(notFoundText(name, pathList, files))
	if len(text) <= maxCommandError {
		return errors.New(text)
	}
	// Each part is scrubbed before it is cut, which could otherwise leave part of
	// a redacted value that no longer matches.
	name, pathList, files = s.scrubRedacted(name), s.scrubRedacted(pathList), s.scrubRedacted(files)
	if len(name) > maxShownName {
		name = shorten(name, maxShownName-1) + `"`
	}
	files = shorten(files, maxShownDenied)
	pathList = shorten(pathList, maxCommandError-len(notFoundText(name, "", files)))
	return errors.New(notFoundText(name, pathList, files))
}

// notFoundText is notFoundError's wording. denied is empty when no file was
// found.
func notFoundText(name, pathList, denied string) string {
	text := "command " + name + " not found on the session's PATH (" + pathList + ")"
	if denied != "" {
		text += "; not allowed to run " + denied
	}
	return text
}

// shorten returns text when it is at most limit bytes, and otherwise as many of
// its first characters as fit in limit bytes with a "…" after them.
func shorten(text string, limit int) string {
	const mark = "…"
	if len(text) <= limit {
		return text
	}
	end := limit - len(mark)
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + mark
}

// resolveAction returns a with the operator's worker.commands entry for its
// command applied: a itself when there is none, otherwise a copy that runs the
// entry's executable with the entry's arguments ahead of the action's own.
//
// It does not look at the PATH the environments set. [Session.PrepareAction]
// does, and is what starts a command.
func (s *Session) resolveAction(a *protocol.Action) *protocol.Action {
	command, args := s.commands.Resolve(a.Command, a.Args)
	if command == a.Command && len(args) == len(a.Args) {
		return a
	}
	out := *a
	out.Command, out.Args = command, args
	return &out
}

// lookUp finds name in pathList with the rights the process will have: the
// run-as-user account's when the session has one, otherwise the worker's.
func (s *Session) lookUp(ctx context.Context, name, pathList string) (path string, denied []string, err error) {
	if s.cred == nil {
		path, denied = findOnPath(name, pathList, s.WorkDir)
		return path, denied, nil
	}
	return findExecutable(ctx, s.cred, pathCandidates(name, pathList, s.WorkDir))
}

// findOnPath looks name up in pathList with the worker's own rights and, on
// Windows, its PATHEXT, and returns "" when it is not there. denied lists, on
// POSIX, files that may not be run or whose directory may not be searched.
// Windows does not say why a file was passed over, so there it is empty.
func findOnPath(name, pathList, workDir string) (path string, denied []string) {
	for _, candidate := range pathCandidates(name, pathList, workDir) {
		found, err := exec.LookPath(candidate)
		if err == nil {
			return found, nil
		}
		if errors.Is(err, fs.ErrPermission) {
			denied = append(denied, candidate)
		}
	}
	return "", denied
}

// pathCandidates returns the paths name could be at, in pathList's order.
func pathCandidates(name, pathList, workDir string) []string {
	var candidates []string
	for _, dir := range pathDirs(pathList, workDir) {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	return candidates
}

// pathDirs splits a PATH value into clean directories. A relative entry is
// taken from workDir, where the process runs, and an empty one is skipped. On
// Windows an entry with a root and no volume (\tools) is on workDir's volume,
// and one with a volume and no root (C:bin) is skipped: it depends on a current
// directory of that volume, which the process does not have.
func pathDirs(pathList, workDir string) []string {
	var dirs []string
	for _, dir := range filepath.SplitList(pathList) {
		switch {
		case dir == "":
			continue
		case filepath.IsAbs(dir):
		case filepath.VolumeName(dir) != "":
			continue
		case os.IsPathSeparator(dir[0]):
			dir = filepath.VolumeName(workDir) + dir
		default:
			dir = filepath.Join(workDir, dir)
		}
		dirs = append(dirs, filepath.Clean(dir))
	}
	return dirs
}

// hasDir reports whether dirs, as pathDirs returns them, has dir.
func hasDir(dirs []string, dir string) bool {
	return slices.ContainsFunc(dirs, func(d string) bool {
		return d == dir || foldPaths && strings.EqualFold(d, dir)
	})
}
