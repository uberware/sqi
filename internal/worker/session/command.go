// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/uberware/sqi/internal/worker/envutil"
	"github.com/uberware/sqi/internal/worker/fault"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// foldPaths reports whether this host treats paths that differ only in case as
// the same path.
const foldPaths = runtime.GOOS == "windows"

// maxCommandError is the most bytes the error of a command that was not found
// takes. It lists the session's PATH, which has no useful bound.
const maxCommandError = 1024

// PrepareAction returns what to start for a, and the whole environment to start
// it with: [Session.ActionEnv] with extra on top. a is never changed: it can
// belong to the assignment message, which a retry reuses.
//
// A command with no path in it is looked up on the PATH the process gets when
// an environment set one. A program found in a directory the worker's own PATH
// lacks beats the operator's worker.commands entry for the name, and a line in
// the task log says so. In every other case the command is what
// [Session.ResolveAction] makes of it, found on the worker's PATH when the
// process starts.
//
// The error of a command that is not found is an ambiguous fault, as a failed
// start is, and is scrubbed of redacted values. The returned action's command
// is not scrubbed, so a caller that logs it or puts it in an error must do so.
//
// Every place that starts a job-supplied command calls this: the executor for a
// task's onRun, and runEnvAction for an environment's onEnter and onExit. A new
// one must call it too, or it ignores the operator's mapping and the
// environments' PATH.
func (s *Session) PrepareAction(ctx context.Context, logger *slog.Logger, a *protocol.Action, extra map[string]string) (*protocol.Action, []string, error) {
	env := s.ActionEnv(nil)
	// Read before extra goes on: only an environment's PATH changes how a
	// command is found.
	pathList, _ := lookupEnv(env, "PATH", foldEnvNames)
	overlayEnv(env, extra, foldEnvNames)
	prepared, err := s.findCommand(ctx, logger, a, pathList)
	if err != nil {
		return nil, nil, err
	}
	return prepared, envutil.BuildFromBase(env, nil, nil), nil
}

// findCommand is PrepareAction's choice of what to start, given the PATH the
// environments leave.
func (s *Session) findCommand(ctx context.Context, logger *slog.Logger, a *protocol.Action, pathList string) (*protocol.Action, error) {
	basePath, _ := lookupEnv(s.baseEnv, "PATH", foldEnvNames)
	// The name test is exec.Command's own for whether to search the PATH. It is
	// also false for an empty command.
	if a == nil || filepath.Base(a.Command) != a.Command || pathList == "" || pathList == basePath {
		return s.ResolveAction(a), nil
	}
	found, denied := findOnPath(a.Command, pathList, s.WorkDir)
	mapped := s.commands.Contains(a.Command)
	if found == "" {
		if mapped {
			return s.ResolveAction(a), nil
		}
		return nil, fault.Ambiguous(s.notFoundError(a.Command, pathList, denied))
	}
	dir := filepath.Dir(found)
	if mapped && hasDir(pathDirs(basePath, s.WorkDir), dir) {
		return s.ResolveAction(a), nil
	}
	s.redactPathEntry(dir)
	if mapped {
		s.taskLogNote(fmt.Sprintf("%q is %s, from the PATH an environment set; this worker's own setting for it is not used", a.Command, found))
		s.actionLogger(logger).InfoContext(
			ctx, "session: an environment's PATH has the command — not using worker.commands for it",
			slog.String("session_id", s.ID),
			slog.String("command", s.scrubRedacted(a.Command)),
			slog.String("path", s.scrubRedacted(found)),
		)
	}
	out := *a
	out.Command = found
	return &out, nil
}

// notFoundError is the error for a command that is not on the session's PATH,
// scrubbed and cut to maxCommandError bytes.
func (s *Session) notFoundError(command, pathList string, denied []string) error {
	text := fmt.Sprintf("command %q not found on the session's PATH (%s)", command, pathList)
	if len(denied) > 0 {
		for _, path := range denied {
			s.redactPathEntry(filepath.Dir(path))
		}
		text += "; not allowed to run " + strings.Join(denied, ", ")
	}
	// Scrubbed before the cut, which could otherwise leave part of a redacted
	// value that no longer matches.
	text = s.scrubRedacted(text)
	if len(text) > maxCommandError {
		end := maxCommandError
		for end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		text = text[:end]
	}
	return errors.New(text)
}

// ResolveAction returns a with the operator's worker.commands entry for its
// command applied: a itself when there is none, otherwise a copy that runs the
// entry's executable with the entry's arguments ahead of the action's own.
//
// It does not look at the PATH the environments set. [Session.PrepareAction]
// does, and is what starts a command.
func (s *Session) ResolveAction(a *protocol.Action) *protocol.Action {
	if a == nil {
		return nil
	}
	command, args := s.commands.Resolve(a.Command, a.Args)
	if command == a.Command && len(args) == len(a.Args) {
		return a
	}
	out := *a
	out.Command, out.Args = command, args
	return &out
}

// findOnPath looks name up in pathList as the session's process would, and
// returns "" when it is not there. denied lists files that were there but may
// not be run, or whose directory may not be searched. The worker does the
// looking, so both the permissions and, on Windows, PATHEXT are the worker's.
func findOnPath(name, pathList, workDir string) (path string, denied []string) {
	for _, dir := range pathDirs(pathList, workDir) {
		candidate := filepath.Join(dir, name)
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

// pathDirs splits a PATH value into clean directories. A relative entry is
// taken from workDir, where the process runs, and an empty one is skipped.
func pathDirs(pathList, workDir string) []string {
	var dirs []string
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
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
