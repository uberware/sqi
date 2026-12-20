// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// FileURI returns a file: URI DSN for the database at path, with sqi's
// busy_timeout, read-only (mode=ro) when readOnly is set. The path is made
// absolute and percent-escaped by url.URL, so a "?", "#", "%" or space in it
// stays part of the name (handed to the driver raw, "?" would start the query
// and open, or create, a truncated name), and a Windows drive path becomes
// file:///C:/..., the form SQLite reads as that drive.
func FileURI(path string, readOnly bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	query := fmt.Sprintf("_pragma=busy_timeout(%d)", busyTimeoutMS)
	if readOnly {
		query = "mode=ro&" + query
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: query}
	return u.String(), nil
}

// DSN returns the name to hand the driver for the database at path. The driver
// reads everything after a name's first "?" as its own query, so a path
// holding one is opened by its [FileURI], which escapes it. Any other path is
// handed over unchanged — the driver reads no other character specially in a
// plain name — as are a "file:" URI the caller wrote and an in-memory or
// temporary database.
func DSN(path string) (string, error) {
	if !strings.Contains(path, "?") || isURI(path) || !isSharedPath(path) {
		return path, nil
	}
	return FileURI(path, false)
}

// WriteDSN returns the name sqi opens a database's write pool with: [DSN]'s,
// with sqi's busy_timeout, foreign keys on and, when walSizeLimit is above
// zero, that journal_size_limit, all as _pragma parameters.
//
// The driver runs a DSN's pragmas on every connection it opens, so a
// connection database/sql opens to replace one it dropped has them too. These
// pragmas are per connection: one run once after sql.Open reaches only the
// connection that ran it.
func WriteDSN(path string, walSizeLimit int64) (string, error) {
	pragmas := []string{"foreign_keys(1)"}
	if walSizeLimit > 0 {
		pragmas = append(pragmas, fmt.Sprintf("journal_size_limit(%d)", walSizeLimit))
	}
	return pragmaDSN(path, pragmas...)
}

// pragmaDSN returns [DSN]'s name for path with sqi's busy_timeout and each of
// pragmas added as a _pragma parameter. A pragma the name already sets (a
// [FileURI] carries the busy_timeout) is not added twice.
func pragmaDSN(path string, pragmas ...string) (string, error) {
	dsn, err := DSN(path)
	if err != nil {
		return "", err
	}
	sep := "?"
	_, query, hasQuery := strings.Cut(dsn, "?")
	if hasQuery {
		sep = "&"
	}
	var b strings.Builder
	b.WriteString(dsn)
	for _, p := range append([]string{fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS)}, pragmas...) {
		name, _, _ := strings.Cut(p, "(")
		if strings.Contains(query, "_pragma="+name+"(") {
			continue
		}
		b.WriteString(sep + "_pragma=" + p)
		sep = "&"
	}
	return b.String(), nil
}

// isURI reports whether path is already a "file:" URI. config.SQLitePathIsURI
// is the same test, refusing a URI as a configured database path.
func isURI(path string) bool {
	return len(path) >= 5 && strings.EqualFold(path[:5], "file:")
}
