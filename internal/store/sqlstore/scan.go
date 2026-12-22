// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/store"
)

// scanner is satisfied by both *sql.Row and *sql.Rows so scan helpers can
// accept either without duplicating code.
type scanner interface {
	Scan(dest ...any) error
}

// prefixScanner adapts a scanner so a fixed set of destinations is scanned
// ahead of whatever destinations the caller passes to Scan. It lets a joined
// query reuse an entity's own scan helper (e.g. scanUser) for its trailing
// columns instead of hand-duplicating that helper's column list, so a column
// added to the helper's query is automatically picked up here too.
type prefixScanner struct {
	row    scanner
	prefix []any
}

func (p prefixScanner) Scan(dest ...any) error {
	return p.row.Scan(append(p.prefix, dest...)...)
}

// ── Time helpers ─────────────────────────────────────────────────────────────

// timeLayout is the form every timestamp is stored in on both backends: RFC
// 3339 in UTC with all nine fractional digits, always 30 characters. The
// databases compare and order these columns as TEXT, and at a fixed width text
// order is time order.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

// TimeText formats t in UTC as [timeLayout] for storage in a TEXT column.
func TimeText(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// textToTime parses a timestamp read from a TEXT column. time.RFC3339Nano
// accepts any number of fractional digits, so it also reads the trimmed and
// three-digit fractional forms older binaries wrote.
func textToTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", s, err)
	}
	return t, nil
}

// mustTime is like textToTime but panics on error. Used only where the value
// was written by this package and a parse failure indicates a bug.
func mustTime(s string) time.Time {
	t, err := textToTime(s)
	if err != nil {
		panic(err)
	}
	return t
}

// nullTimeToText converts a *time.Time to a sql.NullString for nullable
// timestamp columns.
func nullTimeToText(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: TimeText(*t), Valid: true}
}

// nullInt converts a nullable Go int pointer to a value usable as a database
// bind argument: nil becomes SQL NULL, otherwise the dereferenced int64.
func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return int64(*p)
}

// intPtr converts a sql.NullInt64 read from a nullable INTEGER column back to
// a Go *int; NULL becomes nil.
func intPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// nullTextToTime converts a sql.NullString read from a nullable timestamp
// column back to *time.Time.
func nullTextToTime(s sql.NullString) *time.Time {
	if !s.Valid || s.String == "" {
		return nil
	}
	t, err := textToTime(s.String)
	if err != nil {
		return nil
	}
	return &t
}

// nullTextToTimeStrict is [nullTextToTime] reporting a malformed timestamp
// rather than reading it as NULL, for a column whose readers rely on a non-NULL
// row decoding to a time (the exclusion reads filter on IS NOT NULL).
func nullTextToTimeStrict(s sql.NullString) (*time.Time, error) {
	if !s.Valid {
		return nil, nil
	}
	t, err := textToTime(s.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// nullIntPtr converts a sql.NullInt64 read from a nullable integer column to
// *int, nil when the column is NULL.
func nullIntPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// nullInt64Ptr converts a sql.NullInt64 read from a nullable integer column to
// *int64, nil when the column is NULL.
func nullInt64Ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// ── JSON helpers ─────────────────────────────────────────────────────────────

// marshalJSON serializes v to a JSON string for storage in a TEXT column.
func marshalJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal json: %w", err)
	}
	return string(b), nil
}

// unmarshalJSON deserializes a JSON string from a TEXT column into a
// value of type T. Returns def if s is empty or "null".
func unmarshalJSON[T any](s string, def T) (T, error) {
	if s == "" || s == "null" {
		return def, nil
	}
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return def, fmt.Errorf("unmarshal json: %w", err)
	}
	return v, nil
}

// ── Sort helpers ──────────────────────────────────────────────────────────────

// sortDirKeyword returns the SQL keyword ("ASC" or "DESC") for the given
// [store.SortDir]. Unrecognized values default to "ASC" to prevent injection.
func sortDirKeyword(d store.SortDir) string {
	if d == store.SortDesc {
		return "DESC"
	}
	return "ASC"
}

// orderByClause renders a list's ORDER BY: col in dir, then id ascending, so
// rows that tie on col come back in one order on every backend and every page.
// A nullable col sorts NULLs first ascending and last descending, which is
// SQLite's default and the reverse of PostgreSQL's, written so both evaluate
// it alike. col and dir come from the callers' allow-lists, never from input.
func orderByClause(col, dir string, nullable bool) string {
	if !nullable {
		return " ORDER BY " + col + " " + dir + ", id ASC"
	}
	nulls := "DESC"
	if dir == "DESC" {
		nulls = "ASC"
	}
	return " ORDER BY (" + col + " IS NULL) " + nulls + ", " + col + " " + dir + ", id ASC"
}

// ── Bool helpers ──────────────────────────────────────────────────────────────

// dbBool scans a boolean column, stored as an INTEGER 0/1 on SQLite and as a
// boolean on PostgreSQL. A NULL or any other type is an error: every boolean
// column is NOT NULL.
type dbBool bool

// Scan implements [sql.Scanner].
func (b *dbBool) Scan(src any) error {
	switch v := src.(type) {
	case int64:
		*b = v != 0
	case bool:
		*b = dbBool(v)
	default:
		return fmt.Errorf("scan bool: unsupported %T", src)
	}
	return nil
}

// ── Null helpers ──────────────────────────────────────────────────────────────

// qmarks returns n "?" placeholders joined by commas, for an IN list whose
// values are all bound.
func qmarks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// nullString wraps s as a sql.NullString; empty string → invalid (NULL).
func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// nullStrPtr converts a nullable Go string pointer to a value usable as a
// database bind argument: nil becomes SQL NULL, otherwise the dereferenced
// string.
func nullStrPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// strPtr converts a sql.NullString read from a nullable TEXT column back to
// a Go *string; NULL becomes nil.
func strPtr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	v := n.String
	return &v
}

// ── Error mapping ─────────────────────────────────────────────────────────────

// mapErr converts a driver error into the store's sentinel errors: no rows, or
// an error the dialect classified as not found, becomes [store.ErrNotFound],
// and an error the dialect classified as a conflict (a unique, primary-key or
// foreign-key violation) becomes [store.ErrConflict]. Any other error is
// returned unchanged. It reads the class the dbPool/dbTx/dbStmt/dbRow wrappers
// attached, so an error that did not come through them carries none.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	switch errClass(err) {
	case ErrClassNotFound:
		return store.ErrNotFound
	case ErrClassConflict:
		return fmt.Errorf("%w: %s", store.ErrConflict, err.Error())
	default:
		return err
	}
}

// checkRowsAffected returns [store.ErrNotFound] when a DELETE or UPDATE that
// should have modified exactly one row affected zero rows instead.
func checkRowsAffected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}
