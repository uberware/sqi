// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// Dialect is what differs between the SQL databases the store runs on. The
// store writes every statement with "?" placeholders and binds Go values; the
// dialect rewrites, converts and classifies at the boundary.
type Dialect interface {
	// Rebind rewrites "?" placeholders into the driver's form.
	Rebind(query string) string
	// Classify reports what an error from the driver means.
	Classify(err error) ErrClass
	// LockAnchors locks each anchor row, in the order given, in tx.
	LockAnchors(ctx context.Context, tx *sql.Tx, anchors ...Anchor) error
	// LockKey serializes transactions on a name that has no row to lock (a
	// product's default labels: a built-in product has no row): it waits for
	// any other transaction holding key and holds key until tx ends. SQLite,
	// whose single write connection already serializes every writer, does
	// nothing.
	LockKey(ctx context.Context, tx *sql.Tx, key string) error
	// BindTime and BindBool return the value a Go time or bool is bound as.
	BindTime(t time.Time) any
	BindBool(b bool) any
	// CIEqual returns "<col> = ?" compared case-insensitively.
	CIEqual(col string) string
	// CILike returns "<col> LIKE ?" matched case-insensitively, in the dialect's
	// own form (PostgreSQL: "<col> ILIKE ? ESCAPE ''"). Like CIEqual it may carry
	// only the column, a "?" and literals.
	CILike(col string) string
	// JSONArrayContains returns a predicate that is true when col, a TEXT
	// column holding a JSON array of strings, has an element equal to "?".
	// Like CIEqual it may carry only the column, a "?" and literals.
	JSONArrayContains(col string) string
	// ForUpdate returns the clause that makes a SELECT lock the rows it reads
	// until the transaction ends (PostgreSQL: " FOR UPDATE"), or "" where the
	// database takes no row locks (SQLite, whose single write connection
	// serializes every writer). A statement that exists only to take those
	// locks is not run when it is "".
	ForUpdate() string
	// ForShare is ForUpdate's shared form (PostgreSQL: " FOR SHARE"): the rows
	// a SELECT reads cannot change until the transaction ends, though other
	// readers may share them. It is "" where the database takes no row locks.
	ForShare() string
	// ClockMicros returns a SQL expression for the database's wall clock now
	// as integer microseconds since the Unix epoch. It reads the clock at
	// each evaluation, not once per transaction.
	ClockMicros() string
	// EpochSeconds returns a SQL expression for the stored timestamp expr as
	// float seconds since the Unix epoch.
	EpochSeconds(expr string) string
}

// ErrClass is what a driver error means to the store.
type ErrClass int

// The error classes. ErrClassRetry marks a transaction the database aborted
// for a concurrent writer; it is safe to run again.
const (
	ErrClassOther ErrClass = iota
	ErrClassNotFound
	ErrClassConflict
	ErrClassRetry
)

// LockMode is how LockAnchors locks a row.
type LockMode int

// LockUpdate excludes other writers of the row; LockShare only keeps the row
// from changing (an upstream job a dependent waits on). LockNoKeyUpdate
// (PostgreSQL's FOR NO KEY UPDATE) excludes other writers too: it conflicts
// with itself, with LockUpdate and LockShare, and with an UPDATE or DELETE of
// the row. It does not conflict with the FOR KEY SHARE lock a foreign-key
// check takes on a referenced row, so inserting a row that references the
// anchor (a job referencing its queue and farm, a claim referencing its pool)
// does not wait for it, nor it for the insert. SQLite ignores every mode.
const (
	LockUpdate LockMode = iota
	LockShare
	LockNoKeyUpdate
)

// Anchor is a row a transaction locks before it writes, per the anchor-row
// table in docs/architecture.md.
type Anchor struct {
	Table string
	ID    string
	Mode  LockMode
}

// classifiedError carries the class the dialect gave a driver error.
type classifiedError struct {
	class ErrClass
	err   error
}

func (e *classifiedError) Error() string { return e.err.Error() }
func (e *classifiedError) Unwrap() error { return e.err }

// classifyErr tags err with its class; nil stays nil.
func classifyErr(d Dialect, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*classifiedError](err); ok {
		return err
	}
	return &classifiedError{class: d.Classify(err), err: err}
}

// errClass returns the class a wrapper gave err, or ErrClassOther.
func errClass(err error) ErrClass {
	if ce, ok := errors.AsType[*classifiedError](err); ok {
		return ce.class
	}
	return ErrClassOther
}

// bindArgs converts Go time and bool arguments through the dialect.
func bindArgs(d Dialect, args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case time.Time:
			out[i] = d.BindTime(v)
		case *time.Time:
			if v == nil {
				out[i] = nil
			} else {
				out[i] = d.BindTime(*v)
			}
		case bool:
			out[i] = d.BindBool(v)
		default:
			out[i] = a
		}
	}
	return out
}

// dbRow is a single-row result whose Scan error is classified. A read's is an
// [*sql.Row]; a write's (an INSERT, UPDATE or DELETE with RETURNING) is its
// rows, which Scan reads to the end after the first.
//
// SQLite runs its automatic checkpoint only when a committing statement steps
// to its end. A write outside a transaction commits as its statement
// finishes, and an [*sql.Row] stops it after one row, so it would commit
// without the checkpoint, and the WAL would grow until the periodic one.
type dbRow struct {
	row  *sql.Row
	rows *sql.Rows
	err  error
	d    Dialect
}

// queryRow runs a single-row query on q: a read as [*sql.Row], a write so
// that Scan reads its rows to the end (see dbRow).
func queryRow(ctx context.Context, d Dialect, q interface {
	QueryRowContext(ctx context.Context, args ...any) *sql.Row
	QueryContext(ctx context.Context, args ...any) (*sql.Rows, error)
}, write bool, args ...any,
) *dbRow {
	if !write {
		return &dbRow{row: q.QueryRowContext(ctx, args...), d: d}
	}
	rows, err := q.QueryContext(ctx, args...) //nolint:rowserrcheck // Scan checks rows.Err (scanToEnd)
	return &dbRow{rows: rows, err: err, d: d}
}

func (r *dbRow) Scan(dest ...any) error {
	if r.row != nil {
		return classifyErr(r.d, r.row.Scan(dest...))
	}
	return classifyErr(r.d, scanToEnd(r.rows, r.err, dest))
}

// errRawBytes is [sql.Row.Scan]'s refusal of a *sql.RawBytes destination,
// which would point into memory the driver reuses once the row is gone.
var errRawBytes = errors.New("sql: RawBytes isn't allowed on Row.Scan")

// scanToEnd scans the first of rows into dest, as [sql.Row.Scan] does, and
// then reads the rest so the statement runs to its end, whether or not the
// scan succeeded: the write commits as its statement finishes either way.
func scanToEnd(rows *sql.Rows, err error, dest []any) error {
	if err != nil {
		return err
	}
	defer rows.Close()
	var scanErr error
	if slices.ContainsFunc(dest, func(d any) bool { _, raw := d.(*sql.RawBytes); return raw }) {
		scanErr = errRawBytes
	} else {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return sql.ErrNoRows
		}
		scanErr = rows.Scan(dest...)
	}
	for rows.Next() { // drained for the statement to finish, not read
	}
	if scanErr != nil {
		return scanErr
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return rows.Close()
}

// querier is the statement half of *sql.DB and *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// dbConn runs statements on a pool or in a transaction through the dialect:
// every query is rebound, every time and bool argument converted, every error
// classified.
type dbConn struct {
	q querier
	d Dialect
}

func (c *dbConn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	res, err := c.q.ExecContext(ctx, c.d.Rebind(q), bindArgs(c.d, args)...)
	return res, classifyErr(c.d, err)
}

func (c *dbConn) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	rows, err := c.q.QueryContext(ctx, c.d.Rebind(q), bindArgs(c.d, args)...)
	return rows, classifyErr(c.d, err)
}

func (c *dbConn) QueryRowContext(ctx context.Context, q string, args ...any) *dbRow {
	return queryRow(ctx, c.d, boundQuery{q: c.q, query: c.d.Rebind(q)}, !isReadStatement(q), bindArgs(c.d, args)...)
}

// boundQuery is one query on a querier, in the shape of a prepared
// statement, for queryRow.
type boundQuery struct {
	q     querier
	query string
}

func (b boundQuery) QueryRowContext(ctx context.Context, args ...any) *sql.Row {
	return b.q.QueryRowContext(ctx, b.query, args...)
}

func (b boundQuery) QueryContext(ctx context.Context, args ...any) (*sql.Rows, error) {
	return b.q.QueryContext(ctx, b.query, args...)
}

// dbPool runs statements on a connection pool through the dialect. db is the
// raw pool, for what the wrapper does not cover: Prepare, BeginTx and Close.
type dbPool struct {
	dbConn

	db *sql.DB
}

func newDBPool(db *sql.DB, d Dialect) *dbPool {
	return &dbPool{q: db, d: d, db: db}
}

// Stmt returns stmt itself: a statement prepared on the pool runs on it. It is
// [dbTx.Stmt]'s counterpart, so [Store.write]'s function runs the same code on
// the pool or in a transaction. The result is the store's own statement, shared
// by every call; closing it is a no-op (see dbStmt), where closing a
// transaction's closes that transaction's copy.
func (*dbPool) Stmt(_ context.Context, stmt *dbStmt) *dbStmt { return stmt }

// dbTx runs statements in a transaction through the dialect. tx is the raw
// transaction, for Stmt and the anchor locks. order is where it stands in the
// global lock order ([lockOrder]), and held the anchors it has locked, in the
// mode it locked them; a dbTx is built for each run of a transaction, so it
// never outlives one.
type dbTx struct {
	dbConn

	tx    *sql.Tx
	order lockOrder
	held  []Anchor
}

func newDBTx(tx *sql.Tx, d Dialect) *dbTx {
	return &dbTx{q: tx, d: d, tx: tx, order: newLockOrder()}
}

// Stmt returns stmt bound to this transaction.
func (t *dbTx) Stmt(ctx context.Context, stmt *dbStmt) *dbStmt {
	return &dbStmt{st: t.tx.StmtContext(ctx, stmt.st), d: t.d, write: stmt.write}
}

// lockAnchors locks each anchor row, in the order given, in this transaction.
// Anchors out of the global lock order are refused ([lockOrder.check]).
func (t *dbTx) lockAnchors(ctx context.Context, anchors ...Anchor) error {
	if err := t.order.check(anchors); err != nil {
		return err
	}
	if err := t.d.LockAnchors(ctx, t.tx, anchors...); err != nil {
		return err
	}
	t.held = append(t.held, anchors...)
	return nil
}

// lockKey takes the transaction-scoped lock on key ([Dialect.LockKey]).
func (t *dbTx) lockKey(ctx context.Context, key string) error {
	return t.d.LockKey(ctx, t.tx, key)
}

// holds reports whether this transaction locked a, in a's mode. A row locked
// shared does not count as held exclusively.
func (t *dbTx) holds(a Anchor) bool { return slices.Contains(t.held, a) }

// dbStmt is a prepared statement whose arguments and errors go through the
// dialect. Its query was rebound when it was prepared. shared marks one of the
// store's own statements, which every call uses: Close does nothing on it, so a
// write that closes the statement [writer.Stmt] gave it (as it would a
// transaction's) cannot close the store's. write marks a statement that is
// not a plain SELECT, whose single-row results are read to the end (see
// dbRow).
type dbStmt struct {
	st     *sql.Stmt
	d      Dialect
	shared bool
	write  bool
}

func (s *dbStmt) ExecContext(ctx context.Context, args ...any) (sql.Result, error) {
	res, err := s.st.ExecContext(ctx, bindArgs(s.d, args)...)
	return res, classifyErr(s.d, err)
}

func (s *dbStmt) QueryContext(ctx context.Context, args ...any) (*sql.Rows, error) {
	rows, err := s.st.QueryContext(ctx, bindArgs(s.d, args)...)
	return rows, classifyErr(s.d, err)
}

func (s *dbStmt) QueryRowContext(ctx context.Context, args ...any) *dbRow {
	return queryRow(ctx, s.d, s.st, s.write, bindArgs(s.d, args)...)
}

// Close closes the statement, unless it is one of the store's own (see
// dbStmt), whose lifetime is the store's: [Store.Close] closes those.
func (s *dbStmt) Close() error {
	if s.shared {
		return nil
	}
	return s.st.Close()
}
