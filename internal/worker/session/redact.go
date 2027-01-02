// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"cmp"
	"context"
	"log/slog"
	"os"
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
	next := slices.Clone(s.redactedValues)
	for _, v := range values {
		if v != "" {
			next = append(next, v)
		}
	}
	// Equal values end up next to each other, which is what Compact removes.
	slices.SortFunc(next, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	s.redactedValues = slices.Compact(next)
}

// shownCommand returns command, which can be the path PrepareAction found it at,
// as a log line, note or error may name it. Redacted values are scrubbed from
// it. Its directory is hidden too when it is one entry of a redacted value that
// is a PATH, in which the value as a whole does not appear. Safe for concurrent
// use.
func (s *Session) shownCommand(command string) string {
	if filepath.IsAbs(command) && s.isRedactedPathEntry(filepath.Dir(command)) {
		command = redactedPlaceholder + string(filepath.Separator) + filepath.Base(command)
	}
	return s.scrubRedacted(command)
}

// shownPathList returns pathList, a PATH value, as an error may show it: redacted
// values are scrubbed from it, and a directory that is one entry of a redacted
// value is hidden, as [Session.shownCommand] hides it. Safe for concurrent use.
func (s *Session) shownPathList(pathList string) string {
	// The list is scrubbed first, so that one redacted as a whole is hidden as
	// a whole.
	pathList = s.scrubRedacted(pathList)
	entries := filepath.SplitList(pathList)
	hidden := false
	for i, entry := range entries {
		if dirs := pathDirs(entry, s.WorkDir); len(dirs) == 1 && s.isRedactedPathEntry(dirs[0]) {
			entries[i], hidden = redactedPlaceholder, true
		}
	}
	if !hidden {
		return pathList
	}
	return strings.Join(entries, string(os.PathListSeparator))
}

// isRedactedPathEntry reports whether dir is an entry of a redacted value.
func (s *Session) isRedactedPathEntry(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.redactedValues {
		if hasDir(pathDirs(v, s.WorkDir), dir) {
			return true
		}
	}
	return false
}

// ScrubTaskLine returns the text to show for line, which a task's onRun printed
// on stream. An openjd_redacted_env line on stdout has its value replaced, and
// the value is registered, so it is also hidden in every later line of the
// session. One that is malformed, or on stderr, is replaced whole. In any other
// line the registered values are replaced: a task inherits redacted variables,
// so its command may echo one. Safe for concurrent use.
//
// The directive sets no variable here: OpenJD lets only an environment's onEnter
// set one, but asks for the value to be redacted wherever the line is printed.
func (s *Session) ScrubTaskLine(ctx context.Context, logger *slog.Logger, stream, line string) string {
	text, _ := s.loggedActionLine(ctx, logger, nil, stream, line)
	return text
}

// ScrubRedacted returns text with every registered value replaced. It is for text
// other than a task's output, such as a failure reason that quotes part of the
// assignment; output goes through [Session.ScrubTaskLine]. Safe for concurrent
// use.
func (s *Session) ScrubRedacted(text string) string {
	return s.scrubRedacted(text)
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
	vals := s.redactedValues
	s.mu.Unlock()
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

// ScrubError is [Session.ScrubError] for an error of running l, in which the
// program's path is also replaced with the form that may be shown. That form is
// worked out again here: l itself may have registered a redacted value.
func (l *Launch) ScrubError(err error) error {
	shown := l.String()
	return rewriteError(err, func(text string) string {
		if shown != l.Path {
			// os/exec quotes the path in some errors and not in others.
			text = strings.ReplaceAll(text, strconv.Quote(l.Path), strconv.Quote(shown))
			text = strings.ReplaceAll(text, l.Path, shown)
		}
		return l.session.scrubRedacted(text)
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
