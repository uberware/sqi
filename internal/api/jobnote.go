// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxJobNoteLen caps a job note, in characters (code points) after
// normalization.
const maxJobNoteLen = 1000

// lineEndings turns CRLF and a lone CR into LF. A Replacer tries its pairs in
// order at each position, so CRLF becomes one LF, not two.
var lineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// normalizeJobNote returns the note every write path stores for raw: line
// endings turned into "\n" and surrounding whitespace trimmed, so an empty
// result means no note. problem is empty on success; otherwise it is the 400
// detail and note is empty.
//
// Control characters other than newline and tab are refused. That includes
// NUL, which PostgreSQL text cannot hold, so a note SQLite would store is
// refused on both backends alike.
func normalizeJobNote(raw string) (note, problem string) {
	if !utf8.ValidString(raw) {
		return "", "note must be valid UTF-8"
	}
	note = strings.TrimSpace(lineEndings.Replace(raw))
	for _, r := range note {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return "", "note must not contain control characters other than newline and tab"
		}
	}
	if n := utf8.RuneCountInString(note); n > maxJobNoteLen {
		return "", fmt.Sprintf("note must be at most %d characters (got %d)", maxJobNoteLen, n)
	}
	return note, ""
}
