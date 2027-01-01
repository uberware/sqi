// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"cmp"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/uberware/sqi/internal/worker/openjd"
)

const redactedPlaceholder = "<redacted>"

// minRedactedLine is the shortest line of a multi-line redacted value that is
// scrubbed on its own. A shorter line, such as a lone brace, would blank
// unrelated output. The limit does not apply to the value as a whole.
const minRedactedLine = 4

// redact registers the values of a redacted set directive for scrubbing: the
// decoded value, with and without surrounding whitespace, its text as printed,
// and each line of the decoded value of at least minRedactedLine bytes, since
// output is scrubbed one line at a time. Values stay registered for the life of
// the session. Safe for concurrent use.
func (s *Session) redact(op openjd.EnvOp) {
	if op.Kind != openjd.EnvOpSet || !op.Redacted {
		return
	}
	values := []string{op.Value, strings.TrimSpace(op.Value), op.Raw}
	for line := range strings.SplitSeq(op.Value, "\n") {
		if line = strings.TrimSpace(line); len(line) >= minRedactedLine {
			values = append(values, line)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.redactedValues == nil {
		s.redactedValues = make(map[string]bool)
	}
	for _, v := range values {
		if v != "" {
			s.redactedValues[v] = true
		}
	}
}

// ShownCommand returns command, which can be the path PrepareAction found it at,
// as a log line, note or error may name it. Redacted values are scrubbed from
// it. Its directory is hidden too when it is one entry of a redacted value that
// is a PATH, in which the value as a whole does not appear. Safe for concurrent
// use.
func (s *Session) ShownCommand(command string) string {
	if filepath.IsAbs(command) && s.isRedactedPathEntry(filepath.Dir(command)) {
		command = redactedPlaceholder + string(filepath.Separator) + filepath.Base(command)
	}
	return s.scrubRedacted(command)
}

// isRedactedPathEntry reports whether dir is an entry of a redacted value.
func (s *Session) isRedactedPathEntry(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for v := range s.redactedValues {
		if hasDir(pathDirs(v, s.WorkDir), dir) {
			return true
		}
	}
	return false
}

// ScrubRedacted replaces any value registered via openjd_redacted_env in line
// with the redaction placeholder. The executor applies it to every task
// stdout/stderr line: a step inherits redacted variables in its environment,
// so a command that echoes one (e.g. `echo $SECRET`) would otherwise publish
// the cleartext value to the log stream. Safe for concurrent use. Returns
// line unchanged when no redacted values are registered.
func (s *Session) ScrubRedacted(line string) string {
	return s.scrubRedacted(line)
}

// scrubRedacted replaces any known redacted value in line with the redaction
// placeholder so secrets never reach the logger. The longest values go first,
// so that a value containing another is replaced whole. Safe for concurrent
// use.
//
// Matching is a plain substring replace, so a very short or common redacted
// value (e.g. "1") may over-redact unrelated output; callers should treat
// redacted values as opaque secrets, not arbitrary tokens.
func (s *Session) scrubRedacted(line string) string {
	s.mu.Lock()
	vals := slices.Collect(maps.Keys(s.redactedValues))
	s.mu.Unlock()
	slices.SortFunc(vals, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, v := range vals {
		line = strings.ReplaceAll(line, v, redactedPlaceholder)
	}
	return line
}

// scrubbedError is an error whose text had a redacted value in it. It still
// matches what err does.
type scrubbedError struct {
	text string
	err  error
}

func (e *scrubbedError) Error() string { return e.text }
func (e *scrubbedError) Unwrap() error { return e.err }

// ScrubError returns err with every redacted value replaced in its text, and
// err itself when there is none. The result matches what err matches. Safe for
// concurrent use.
func (s *Session) ScrubError(err error) error {
	return rewriteError(err, s.scrubRedacted)
}

// ScrubCommandError is ScrubError for an error of running command, which it
// replaces with [Session.ShownCommand] wherever the error names it.
func (s *Session) ScrubCommandError(err error, command string) error {
	shown := s.ShownCommand(command)
	return rewriteError(err, func(text string) string {
		if shown != command {
			// os/exec quotes the path in some errors and not in others.
			text = strings.ReplaceAll(text, strconv.Quote(command), strconv.Quote(shown))
			text = strings.ReplaceAll(text, command, shown)
		}
		return s.scrubRedacted(text)
	})
}

// rewriteError returns err with its text passed through rewrite, and err itself
// when that changes nothing.
func rewriteError(err error, rewrite func(string) string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	rewritten := rewrite(text)
	if rewritten == text {
		return err
	}
	return &scrubbedError{text: rewritten, err: err}
}

// taskLogNote writes a line from the worker itself into the attempt's task log,
// on stderr, scrubbed of redacted values. Without an [OutputSink] it does
// nothing.
func (s *Session) taskLogNote(text string) {
	if s.output == nil {
		return
	}
	s.output(s.ID, "stderr", "sqi: "+s.scrubRedacted(text))
}
