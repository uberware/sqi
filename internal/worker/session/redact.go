// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/uberware/sqi/internal/worker/openjd"
)

const redactedPlaceholder = "<redacted>"

// minRedactedLine is the shortest line of a multi-line redacted value that is
// scrubbed on its own. It does not apply to the value as a whole. A shorter one, such as a lone brace, would blank
// unrelated output.
const minRedactedLine = 4

// redact registers the values of a redacted set directive for scrubbing: the
// decoded value, with and without surrounding whitespace, its text as printed,
// and each line of the decoded value, since output is scrubbed one line at a
// time. Values stay registered for the life of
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

// redactPathEntry registers dir for scrubbing when it is one entry of a redacted
// value that is a PATH. A command found there, or a file that may not be run, is
// named by its own path, in which the value as a whole does not appear. Safe for
// concurrent use.
func (s *Session) redactPathEntry(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for v := range s.redactedValues {
		if hasDir(pathDirs(v, s.WorkDir), dir) {
			s.redactedValues[dir] = true
			return
		}
	}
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
	if err == nil {
		return nil
	}
	text := err.Error()
	scrubbed := s.scrubRedacted(text)
	if scrubbed == text {
		return err
	}
	return &scrubbedError{text: scrubbed, err: err}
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
