// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlstore

import (
	"context"
	"database/sql"
	"testing"

	"github.com/uberware/sqi/internal/store"
)

// Exported for the tests in package sqlstore_test, which open SQLite and
// PostgreSQL stores through internal/store/sqlite and internal/store/postgres
// (importing either from package sqlstore would be an import cycle).

// Aliases for the unexported types the tests name.
type (
	DBTx      = dbTx
	DBPool    = dbPool
	DBBool    = dbBool
	TxOutcome = txOutcome
	CasResult = casResult
	Writer    = writer
)

const (
	TxCommit      = txCommit
	TxRollback    = txRollback
	MaxTxAttempts = maxTxAttempts

	CasApplied  = casApplied
	CasSame     = casSame
	CasRejected = casRejected

	SQLExpiredJobByID = sqlExpiredJobByID
	SQLFinalizeStep   = sqlFinalizeStep
	SQLListStuckSteps = sqlListStuckSteps

	SQLCancelJobTasks            = sqlCancelJobTasks
	SQLNextAttemptNumber         = sqlNextAttemptNumber
	SQLWorkerInFlightJobIDs      = sqlWorkerInFlightJobIDs
	SQLGetWorkerCommitment       = sqlGetWorkerCommitment
	SQLListProbingJobs           = sqlListProbingJobs
	SQLListJobExclusions         = sqlListJobExclusions
	SQLListWorkerExclusions      = sqlListWorkerExclusions
	SQLListWorkerExclusionsSince = sqlListWorkerExclusionsSince
	SQLReclaimWorkerTasks        = sqlReclaimWorkerTasks
	SQLSelectTaskStatus          = sqlSelectTaskStatus
	SQLIsLatestAttempt           = sqlIsLatestAttempt
	SQLInsertClaim               = sqlInsertClaim
	SQLDeleteJobAttempts         = sqlDeleteJobAttempts
	SQLRetryTasksPrefix          = sqlRetryTasksPrefix
	SQLClearWorkerAvoidanceIn    = sqlClearWorkerAvoidanceIn
	SQLDeleteUserKeepingAdmin    = sqlDeleteUserKeepingAdmin
	SQLFinalizeJob               = sqlFinalizeJob
	SQLInsertProductLabel        = sqlInsertProductLabel
	SQLInsertJobLabel            = sqlInsertJobLabel
	SQLReclaimTaskSet            = sqlReclaimTaskSet
	SQLInsertTasksHead           = sqlInsertTasksHead
	SQLBeginRetirement           = sqlBeginRetirement
	SQLPutCapacityGroupState     = sqlPutCapacityGroupState
)

var (
	MapErr             = mapErr
	ClassifyErr        = classifyErr
	TextToTime         = textToTime
	CasWriteTaskStatus = casWriteTaskStatus
	CasTaskStatusTx    = casTaskStatusTx
	ExpiredJobsQuery   = expiredJobsQuery
	PurgeExpiredJobTx  = purgeExpiredJobTx

	ReadyStepsQuery       = readyStepsQuery
	ReadyTasksInStepQuery = readyTasksInStepQuery
)

// TimingQueries returns the remaining-time read's per-step and running-task
// statements, scoped to jobs (byQueues false) or to queues, with their args.
func TimingQueries(byQueues bool, ids []string) (steps, running string, args []any) {
	sc := timingByJobs(ids)
	if byQueues {
		sc = timingByQueues(ids)
	}
	return timingStepsQuery(sc), timingRunningQuery(sc), sc.args
}

// WriteDB and ReadDB return the store's write and read pools.
func (s *Store) WriteDB() *sql.DB { return s.w.db }
func (s *Store) ReadDB() *sql.DB  { return s.r.db }

// Dialect returns the dialect the store runs its statements through.
func (s *Store) Dialect() Dialect { return s.d }

// WritePool and ReadPool return the dialect-wrapped write and read pools.
func (s *Store) WritePool() *DBPool { return s.w }
func (s *Store) ReadPool() *DBPool  { return s.r }

// WrapTx returns tx wrapped in the store's dialect.
func (s *Store) WrapTx(tx *sql.Tx) *DBTx { return newDBTx(tx, s.d) }

// InTx runs fn in a transaction, as the store's operations do.
func (s *Store) InTx(ctx context.Context, op string, fn func(tx *DBTx) (TxOutcome, error)) error {
	return s.inTx(ctx, op, fn)
}

// Write runs fn as the store's single-statement writes do ([Store.write]).
func (s *Store) Write(ctx context.Context, op string, fn func(w Writer) error) error {
	return s.write(ctx, op, fn)
}

// AnyPreparedStmt returns one of the store's prepared statements.
func (s *Store) AnyPreparedStmt() *dbStmt { return s.stmts[0] }

// SearchClause is searchClause, for the tests that pin its output.
var SearchClause = searchClause

// StmtCount is the number of statements the store prepared.
func (s *Store) StmtCount() int { return len(s.stmts) }

// SelectExpiredJobs runs the retention eligibility SELECT inside tx.
func SelectExpiredJobs(ctx context.Context, tx *DBTx, query string, args []any) ([]store.DeletedJob, error) {
	return selectExpiredJobs(ctx, &tx.dbConn, query, args)
}

// SetRetryChunkSize makes the retry methods bind at most n task IDs per
// statement until t ends. Tests that call it must not run in parallel.
func SetRetryChunkSize(t testing.TB, n int) {
	old := retryChunkSize
	retryChunkSize = n
	t.Cleanup(func() { retryChunkSize = old })
}
