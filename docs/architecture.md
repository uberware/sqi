# sqi-server Architecture

This document describes the internal component layout of `sqi-server` and
traces the complete data flow for a job's lifecycle — from API submission
through scheduling, worker execution, and final state.

---

## Component overview

```
┌─────────────────────────────────────────────────────────────────────────────┐
│                              sqi-server process                             │
│                                                                             │
│  ┌──────────────┐   HTTP/WS    ┌──────────────────────────────────────────┐ │
│  │   CLI client │ ──────────► │  REST API + WebSocket gateway            │ │
│  │   Web UI     │             │  (chi router, middleware stack)           │ │
│  │   sqi-sdk │ ◄────────── │  /api/v1/…  /api/v1/ws  /metrics        │ │
│  └──────────────┘             └───────────────┬──────────────────────────┘ │
│                                               │                             │
│                                    ┌──────────▼──────────┐                 │
│                                    │     Scheduler        │                 │
│                                    │  lease handler       │                 │
│                                    │  worker registry     │                 │
│                                    │  heartbeat sweep     │                 │
│                                    │  usage pool gating   │                 │
│                                    └──────┬───────────────┘                 │
│                                           │                                 │
│             ┌─────────────────────────────▼──────────────────────────────┐ │
│             │   NATS broker: embedded, or an external cluster            │ │
│             │                                                            │ │
│             │  work.lease.<worker>.<queue>   task.status.<worker>.<job>  │ │
│             │  task.logs.<worker>.<task>     task.cancel.<worker>        │ │
│             │  worker.register.<worker>      worker.heartbeat.<worker>   │ │
│             │  worker.deregister.<worker>    worker.diag.<worker>        │ │
│             │  worker.control.<worker>                                   │ │
│             └────────┬────────────────────────────────────────────────┬─┘ │
│                      │                                                │    │
│          ┌───────────▼──────────┐                   ┌────────────────▼──┐ │
│          │  SQLite / PostgreSQL  │                   │  WebSocket fanout  │ │
│          │  jobs  tasks  workers │                   │  per-client subs   │ │
│          │  farms queues pools   │                   │  backpressure      │ │
│          │  audit_log  storage   │                   └───────────────────┘ │
│          └──────────────────────┘                                          │
└─────────────────────────────────────────────────────────────────────────────┘
                   ▲                              ▲
                   │ NATS                         │ NATS
                   │ (sqi-server's broker, or     │
                   │  the external cluster)       │
        ┌──────────┴────────┐         ┌──────────┴────────┐
        │    sqi-worker A   │  . . .  │    sqi-worker N   │
        │  task executor    │         │  task executor    │
        │  log streamer     │         │  log streamer     │
        └───────────────────┘         └───────────────────┘
```

### Key packages

| Package | Path | Role |
|---|---|---|
| REST + WebSocket | `internal/api`, `internal/ws` | chi router, REST handlers, OpenAPI spec, WebSocket upgrade and subscription hub |
| Boot orchestration | `internal/server` | Process startup and graceful shutdown; wires the store, bus, scheduler, auth, and router together |
| Auth | `internal/auth` | Opt-in authentication and authorization: `password` (argon2id local login), `session` (server-side cookie sessions), `apikey`, `policy` (RBAC), `rolemap`, `ldap`, `oidc`, plus the `Authenticator` interface and `chain` that select among them (see [`docs/auth.md`](auth.md)) |
| Scheduler | `internal/scheduler` | Assignment loop, worker registry, heartbeat sweep, usage pool gating |
| NATS bus | `internal/bus` | The `Broker` interface and its two implementations, `Embedded` (an in-process nats-server) and `Remote` (an operator-run server or cluster); the account `Layout` both share; the auth-callout `Responder`; the one-server-per-account guard; the typed JetStream client wrapper; stream, subject, and consumer definitions (see [Broker topologies](#broker-topologies)) |
| Store | `internal/store` | `Store` interface, the shared SQL implementation (`sqlstore`), the SQLite and PostgreSQL openers and dialects (`sqlite`, `postgres`), the factory that opens the configured one (`backend`), the in-memory fake, and one migration set per backend (see [Store layout](#store-layout)) |
| PostgreSQL DSNs | `internal/pgdsn` | Reads a PostgreSQL connection string the way the driver does, to redact it for `config print` and logs and to strip its password before `pg_dump` sees it |
| Diagnostics | `internal/diag` | Bounded, per-component in-memory ring buffer of server + worker operational log records; backs `GET /api/v1/diagnostics/logs` and the `diagnostics` WebSocket subject (see [`docs/observability.md`](observability.md)) |
| Logging | `internal/log` | `slog` setup plus the fan-out `Handler`/`Sink` (`NewWithSink`) that tees every record to stderr *and* to a sink — the diag buffer on the server, the `worker.diag.<workerID>` publisher on a worker |
| Products | `internal/product` | Product/preset catalog above OpenJD: embedded built-ins overlaid on stored `custom`/`installed` products |
| OpenJD | `internal/openjd` | Template parser, validator, parameter-space expansion |
| Worker protocol | `internal/worker/protocol` | Shared worker wire-protocol types (the rest of `internal/worker` is the sqi-worker binary; the server-side status/log ingestion lives in `internal/scheduler`) |
| Config | `internal/config` | Typed config struct, layered loader (defaults → file → env → flags) |
| Middleware | `internal/middleware` | Recovery, CORS, request ID, gzip, structured-logging, auth (see [`docs/auth.md`](auth.md)) |
| Metrics | `internal/metrics` | Prometheus counter, gauge, and histogram definitions |
| Health | `internal/health` | `/healthz` (liveness) and `/readyz` (readiness) handlers |
| Discovery | `internal/discovery` | mDNS `_sqi._tcp` responder |
| Preset library | `internal/presetlib` | Fetches and caches the remote preset index; verifies SHA-256 on install |
| UI | `internal/ui` | Embeds `web/dist`; SPA fallback handler |
| Version | `internal/version` | Build metadata (version, commit, date, Go version) |

---

## Startup sequence

```
main()
  └─ cobra: serve subcommand
       1. Load and validate configuration (config.Load + config.Validate)
       2. Initialize slog structured logger
       3. Open the store named by store.driver through internal/store/backend
          and run its pending migrations. First take the single-server lock
          (SQLite: the <sqlite_path>.lock file; PostgreSQL: an advisory lock),
          and startup fails if another server holds it. Then the version
          guard: a database whose schema version is above the newest
          migration this binary carries is refused (migrations.ErrSchemaTooNew,
          naming both versions) before anything is migrated. Register the
          store as the "sqlite" or "postgres" readiness checker, named after
          the driver (Store.Ping, read pool)
       4. SQLite only: start the background WAL checkpointer
          (store.checkpoint_interval)
       5. Start the expired-session sweeper (no-op when auth is disabled)
       6. Seed a default farm + queue on first start (no-op once any farm exists)
       7. Start the broker nats.mode selects (see "Broker topologies"):
            - embedded: boot an in-process nats-server with the SQI and AUTH
              accounts, JetStream on SQI, and, with nats.auth.enabled, the
              auth callout; open sqi's own in-process connections and
              provision the streams;
            - external: dial nats.external.urls until connect_timeout, refuse
              a broker below the version floor, require JetStream on the
              account, take the one-server-per-account guard, provision the
              streams with stream_replicas, then, with nats.auth.enabled,
              start answering the auth callout and open the system
              connection when one is configured.
          Then compare the broker's identity with the one the database last
          ran against and, when it differs, fence every open attempt (as
          restore does) before recording the new one. Register the broker as
          the "nats" readiness checker
       8. Create the typed NATS client (internal/bus) on sqi's data
          connection credential
       9. Create WebSocket hub (internal/ws) — before the scheduler, so it can be
          passed in as the notifier — then wire the diagnostic buffer's notify
          callback to it
      10. Create and run Scheduler (internal/scheduler). Scheduler.Run is what
          registers every NATS consumer: worker registration/heartbeat/deregister,
          task status, task logs and the core-NATS worker.diag.> subscriber. It
          then finalizes, once, any step left stuck and
          releases any pending step a retry reset but never released
          (reconcileStuckSteps and reconcilePendingSteps, see "Store
          invariants"), and only after that subscribes the core-NATS
          work.lease.> request/reply handler and starts the heartbeat sweep
      11. Wire auth (internal/server wireAuthDeps) — skipped to the anonymous
          superuser when auth.enabled is false, so auth-off boot is unchanged:
            a. Bootstrap the first admin account (no-op once any user exists)
            b. Select the authenticator chain (API key → session cookie)
            c. Build the LDAP verifier    (if auth.ldap.enabled)
            d. Build the OIDC provider    (if auth.oidc.enabled; issuer
               discovery is lazy — a brief provider outage must not block boot)
      12. Build chi router, mount middleware and route handlers
      13. Start HTTP server
      14. Start mDNS responder (if discovery.enabled)
      15. Block on SIGINT / SIGTERM
      16. Graceful shutdown (30 s deadline, server.ShutdownTimeout):
            a. Stop the mDNS responder (goodbye packets first)
            b. Stop accepting new HTTP connections and drain in-flight requests
            c. Stop Scheduler
            d. Drain NATS in-flight messages, flush JetStream
            e. Shut the broker down. Embedded: stop the server through lame
               duck mode. External: release the guard and close sqi's
               connections; the cluster keeps running
            f. Close the store. SQLite: wait for the checkpointer goroutine's
               final WAL checkpoint in TRUNCATE mode (bounded by the shutdown
               deadline), then close both pools, then release the lock file.
               PostgreSQL: release the advisory lock, then both pools
```

A server with `ha.enabled` starts as a standby instead and runs the
leader-only steps (seeding, bootstrap, the broker-layout fence, the
scheduler, mDNS) only when it is promoted; see
[High availability](#high-availability).

---

## Job lifecycle data flow

Every `/api/v1` REST call below passes through the auth middleware first
(anonymous superuser by default, auth off); `/api/v1/ws` is gated by its own
upgrade hook instead, and `/healthz`, `/readyz`, `/metrics`, and
`/api/v1/openapi.yaml` stay public regardless. See [`docs/auth.md`](auth.md).

### 1. Submission

A client sends `POST /api/v1/jobs` with a raw OpenJD template (YAML or JSON).

```
client
  │
  │  POST /api/v1/jobs (OpenJD YAML/JSON body)
  ▼
REST handler (internal/api/jobs.go)
  │
  ├─ Parse body → raw template bytes + detected content-type
  │
  ├─ openjd.Submitter.Submit(...)
  │     openjd.Parse(template)           → structured JobTemplate
  │     openjd.Validate(template)        → []ValidationError (reject if non-empty)
  │     openjd.ExpandParameterSpace(...) → []TaskParams (one per parameter combination)
  │       Expansion runs to completion in memory first: a template that cannot
  │       expand never reaches the store.
  │
  │     store.CreateJobSubmission(job, dependsOn, steps, tasks)
  │       Writes in a single transaction:
  │         jobs row (status=pending, blocked or paused, template verbatim)
  │         job_dependencies rows (one per cross-job dependency edge)
  │         steps rows (one per step)
  │         tasks rows (one per expanded task, status=pending or ready)
  │
  └─ HTTP 201 Created  { id, name, status, step_count, task_count }
```

The submission is one write so that a job is never partially created. Writing
those rows through separate store calls would allow two defects: a failure
partway through would strand a `pending` job that nothing reaps, and a *store*
failure on a later step would leave the earlier steps persisted while that
step's row is lost, producing a job that `checkJobCompletion`, which derives
job status from the steps that *exist*, would later mark `completed` having
lost work.

**On SQLite a submission holds the write connection for its full duration,
which is why reads run on a second connection pool.** The write pool is
`SetMaxOpenConns(1)` (`internal/store/sqlite/store.go`), so one submission owns
it from `BeginTx` to `Commit`. Anything queuing behind it queues in Go's
`database/sql` pool, which is not `SQLITE_BUSY` and which `busy_timeout` does
not affect: nothing surfaces it as a lock error, it stalls. If reads shared
that pool, `GET /readyz` would stall with them: its `sqlite` checker is
`Store.Ping`, and `internal/health` gives all checkers a 5 s budget per
request, so a submission that ran longer than that budget (tens of thousands of
tasks) would return HTTP 503 `degraded`, which an orchestrator treats as
endpoint removal.

WAL mode lets readers proceed alongside a writer, so `Store` opens a second
pool over the same file for `SELECT`s only, and `Store.Ping`, the readiness
checker, uses it. See the Concurrency section of `internal/store/sqlite`'s
package doc for how a statement is routed and why the classification is by SQL
verb rather than by Go method.

**Other writes queue**: lease transitions, task-status writes and the sweeps
all go through the one write connection, and a long submission delays them.
They wait for one contiguous transaction. `GET /healthz` (liveness) registers
no checkers and is not affected.

**On PostgreSQL a submission holds one connection of the write pool**
(`store.postgres.max_conns`), and other writers run on the rest. A submission
with `depends_on` reads its upstream jobs once, unlocked, before it inserts a
step or a task, so one naming a failed, canceled or missing upstream fails
before doing that work (on both backends). It checks them again after the last
insert and holds their rows `FOR SHARE` from that check to its commit. A writer
that locks an upstream job row exclusively (a completion, cancel, retry or reap
of one of its tasks, a finalize, a delete) waits only for that short window,
not for the inserts
(`TestPGRace_SubmissionDoesNotHoldItsUpstreamWhileInserting`). A submission
without `depends_on` locks no other job's row.

Leases into the submission's own queue and farm do not wait for it. The new
job row's foreign keys hold `FOR KEY SHARE` on its queue and farm rows until
the commit, and a lease locks a capped queue or farm `FOR NO KEY UPDATE`, which
does not conflict with that
(`TestPGRace_SubmissionDoesNotBlockLeasesOnItsQueue`). A write that takes
`FOR UPDATE` on the queue or farm row does wait for the whole submission:
deleting the queue or the farm, renaming either, or moving the queue to another
farm (those columns are in a unique index, and an `UPDATE` that changes a
uniquely indexed column locks the row `FOR UPDATE`). An update that leaves
those columns unchanged does not wait.

Every `SELECT` runs on a separate read pool (`store.postgres.read_max_conns`,
16 by default; four on SQLite), and `Ping` uses it, so readiness
answers during a large submission (`TestPostgres_PingWhileLargeSubmission`
submits 50,000 tasks). A PostgreSQL submission inserts its tasks 500 rows per
statement; SQLite inserts one row per statement.

**Every multi-row rule is one store operation.** A rule that spans more than
one row (a usage claim exists only while its attempt is open, a step finalizes
only when every task is terminal, a pool never exceeds its cap) is enforced by
a single store operation. On SQLite the write
connection provides the serialization those operations rely on, and the
anchor-lock hook most of them call (`Dialect.LockAnchors`) is a no-op in the
SQLite dialect. On PostgreSQL the same operations take row locks on their
anchor rows instead: [Store invariants](#store-invariants) lists each
operation's anchors, the global lock order, and the races the anchors leave
open.

**Cross-job dependencies (`depends_on`).** A submission — raw `POST /api/v1/jobs`
or `POST /api/v1/products/{name}/jobs`, from the REST API, the web UI, or the
Python SDK (`submit_job`/`submit_and_wait`/`submit_product_job`) — may include
`depends_on`, a list of upstream job IDs that must all reach `completed` before
this job's work may run. The upstreams must already exist and be in the same
farm as the new job (cross-farm dependencies are not supported); this is
validated at submit time and recorded as edges in `job_dependencies`. The
submitter's check runs before the write, so `CreateJobSubmission` re-checks
every upstream inside its own transaction: one that failed, was canceled or
was deleted in between makes it refuse the whole submission
(`store.ErrDependencyUnsatisfiable`, HTTP 422, worded exactly as the
submitter's own pre-check words the same cause), while one that completed in
between is left to the sweep, which releases the job on its next tick. A job
with a non-empty `depends_on` is created in `blocked` status instead of
`pending`, and, unlike a normal submission, every step and task is
written `pending` up front, even steps with no step-level dependencies that
would otherwise be immediately `ready`; the job is held entirely until it is
released. Dependencies work across queues within a farm: readiness is
farm-wide and queue affinity is only applied when a worker leases work, so a
released job's tasks are immediately leasable regardless of which queue they
or their upstreams belong to.

The job row's `dependency_hold` flag records that this hold is still in place.
The store sets it on every job created `blocked`, whatever the caller passes,
and `store.ReleaseBlockedJob` clears it in the same `UPDATE` that releases the
job (a task retry's job reset clears it too). It exists because a held job can
also be `paused`, by being submitted with `paused=true`, paused while
`blocked`, or auto-parked, and its steps stay held `pending` while it is.
`store.ReleaseStep` declines a step whose job holds its dependencies, so no
step-level release (the start-up step reconcile, a retry, completion
propagation) can run the job early: a held job's tasks stay `pending`, and the
lease path only ever considers `ready` tasks. `store.ResumeJob` sends a held
job back to `blocked` rather than to `pending`; a resume to `pending` would
leave held steps that nothing ever releases. The job `PATCH` handler then
reconciles the job immediately, through the same path the sweep uses. A paused
job is not reconciled while it stays paused, so an upstream that fails
meanwhile cancels the job only once it is resumed. Because the flag is cleared
on release, a job that was released, ran and was paused later resumes to
`pending` even if its upstream has since been purged.

A `blocked` job is reconciled whenever an upstream job reaches a terminal
status: if every upstream in its `depends_on` list is now `completed`, the job
is released to `pending` and `openjd.ResolveDependencies` re-runs to promote
its no-dependency steps' tasks to `ready`, same as a fresh submission; if any
upstream is `failed`, `canceled`, or deleted, the blocked job is itself
canceled with an upstream-failed reason, and the cancellation cascades to any
of *its* own dependents in turn. This reconcile is primarily event-driven,
triggered from the same choke point that detects job completion
(`checkJobCompletion` in `internal/scheduler/taskstatus.go`) and from the job
cancel and delete paths — with the periodic heartbeat sweep acting as a backstop pass over
all `blocked` jobs to catch anything missed by the event-driven path. Both
moves are single guarded store writes: `store.ReleaseBlockedJob` re-checks
every upstream inside the `UPDATE` that releases the job, and neither it nor
`store.CancelBlockedJob` touches a job that is no longer `blocked`, so a
reconcile can never undo a user's cancel.

### 2. Task readiness

After a job is created, the store marks tasks `ready` when their step's
dependencies are satisfied. For jobs with no step dependencies (the common
case), all tasks of the first step are immediately `ready`. Tasks in later
steps become `ready` only after all tasks in their dependency steps have
reached `succeeded`. A `blocked` job's steps and tasks skip this evaluation at
submit time and are all held `pending` regardless of step dependencies, until
the job is released and this same evaluation runs (see above).

For the initial set this evaluation happens before the write, not inside it:
`buildStepWithTasks` decides each step's and task's starting status while
expanding the template in memory, and the `CreateJobSubmission` transaction only
persists the statuses it already chose. It runs again via the scheduler's
`handleTaskTerminal` → `propagateStepDependencies` path whenever a task reaches a
terminal state, once its step has been finalized (`store.FinalizeStep`). Each
release is `store.ReleaseStep`, which moves a step that is still `pending`, and
its pending tasks, to `ready` in one guarded transaction; a failed or canceled
upstream step instead cancels its dependents through `store.CancelPendingStep`,
with the same guard plus a second one: the cancel re-checks, inside its own
transaction, that one of the step's upstream steps is still `failed` or
`canceled`. A retry that revives the upstream between the cascade's read of the
step list and its write therefore leaves the downstream step `pending`, to run
once the retried upstream completes. A release needs no such re-check, because
a `completed` step never reopens.

### 3. Assignment (lease-on-request)

Ready tasks stay `ready` until a worker asks for work. Workers keep exactly one
outstanding lease request per queue on `work.lease.<worker>.<queue>` (core-NATS
request/reply). When a request arrives the server:

```
handleLeaseRequest(workerID, queueID)
  │
  ├─ Refuse (empty batch, held ~1 s so the worker's loop cannot spin) if the worker is
  │     disabled, or the request comes from a worker process whose registration has not
  │     landed (its instance_id differs from the stored one, both non-empty); the latter
  │     carries not_registered or worker_id_in_use when the row shows which it is
  ├─ store.GetWorkerCommitment(workerID) → what the worker's assigned and running tasks hold:
  │     Σ required_cores (the whole CPUCount for a task declaring none), and the memory
  │     and GPUs their steps state (StepHostRequirements.Reserves). One statement; through
  │     index tasks_worker_open it reads only the worker's open tasks, then their steps by
  │     primary key. Nothing is stored per task or kept in memory, so a task stops holding
  │     them when its status leaves assigned/running, and a new leader reads the same ledger
  ├─ free = the worker's cores, memory and GPUs − committed
  │     If no core is free: park request in the per-queue waiter registry (~30 s hold).
  │     No free memory or GPU does not end the walk: a task needing none can still run
  │
  ├─ store.ListReadySteps(farmID, worker.queue_ids, now, after, limit) → one row per
  │     (step, declared core reservation) holding leasable ready tasks, for up to
  │     limit steps after the cursor, in the lease's priority order: job priority
  │     DESC, job created_at ASC, job ID, step order ASC, step ID, declared cores
  │     ASC. Scoped to the worker's queue_ids (every queue when empty) and, for a
  │     scheduler managing every farm, to the worker's farm. A row carries the step
  │     and its job's farm, queue, order keys and declared extensions, but no tasks:
  │     a step is one row whatever its number of ready tasks, so work the worker
  │     cannot take never hides work behind it. The read walks the leasable jobs in
  │     that order (index jobs_lease_order) and stops at the page's end, so its cost
  │     follows the steps it returns and the jobs ahead of them, never the farm's
  │     ready tasks; a step's reservations come from index seeks on
  │     tasks_ready_step. The walk reads the first page (64 steps) and reads the
  │     next, twice as large up to 1024, only once it has passed over every step of
  │     the one before
  │
  │  Walk over the rows (internal/scheduler/leasewalk.go):
  ├─ Judge each row once, without reading a task. Cheapest first:
  │     a recorded refusal covers the row's farm, queue, usage pool, job or step;
  │     the declared cores (the worker's whole CPUCount when undeclared), memory or
  │     GPUs do not fit free; the step does not match the worker (capability/queue/farm/location/
  │     amounts); an EXPR or worker-enforced extension job meets a worker that cannot
  │     run it; the queue's or farm's MaxConcurrentTasks is reached; a requested usage
  │     pool is full or not configured. A job, queue, farm or pool refusal found
  │     here is recorded for the rest of the walk, keyed by what it is about, so it
  │     covers every later row of that farm, queue, pool or job with no further
  │     read. A resource misfit and a step that does not match the worker are not
  │     recorded, because neither costs a read: what is free only falls, so the same
  │     arithmetic fails again, and the match is computed from the row alone
  ├─ Worker holds (internal/scheduler/holdwalk.go), only when
  │     scheduler.hold_worker_after is set: a row passed over for lack of room
  │     starts a clock, and once it is overdue the walk may hold its worker for it.
  │     A held worker's walk subtracts what the row's task needs from free where it
  │     meets the row, so later rows get only what is left. See Worker holds below
  ├─ Drain a passing row with store.ListReadyTasksInStep, in the order task
  │     created_at, id (index tasks_ready_step, each page starting at its
  │     cursor in the index). The first page is what the worker's free
  │     resources and the reply can still take; a later one, read only because tasks of
  │     the page before were not leased, doubles, up to 1024, so a step of
  │     skipped tasks costs a few reads. A job found paused, terminal, deleted or
  │     moved to another queue or farm when the drain reads it, or a paused or
  │     deleted queue, is refused whole
  ├─ Lease marks (internal/scheduler/leasemarks.go): walks for different
  │     workers run at once and read a step's ready tasks in the same order, so
  │     without marks they would race for the same first tasks and lose most of
  │     their lease transactions. Before building a task the walk claims it in an
  │     in-memory table keyed by task ID. It passes over a task another walk
  │     leased after its page was read (a counter, not a clock, orders the two),
  │     and sets aside one another walk is leasing now. Once the row's pages are
  │     read it revisits the tasks it set aside, waiting for the other walks'
  │     leases at most 250 ms per walk in total: one the other lease took is
  │     passed over, one it did not take (any other outcome, a lost lease
  │     included, removes the mark) is leased here, and one still in flight when
  │     the wait is spent is leased anyway. A taken mark is kept at least 30 s.
  │     The marks only steer walks; LeaseTask decides. Only the leader leases,
  │     so one in-memory table sees every walk
  ├─ For each task, build the AssignMsg for this worker, before anything is written:
  │     a store read failed → lease nothing more, stop the walk;
  │     a loc:// storage location has no root for this worker's compute
  │       location → skip the task for this worker (not charged; it stays
  │       ready for a worker that has one). When the task's own parameters
  │       reference that location, the location is refused for the rest of the
  │       walk: a later task whose parameters reference it, in any step, is
  │       skipped without being built (each build parses the job's template).
  │       Otherwise the location comes from the job or the step, every task of
  │       the step fails the same way, and the step is refused;
  │     the stored template does not parse, the step is missing, or a storage location
  │       does not exist → lease it anyway and, once leased, apply the attempt
  │       as a failed report through the retry policy (reason "server could
  │       not build the task's assignment: …"). Such a task counts against the
  │       reply's size like a leased one, so a step that never builds fails at
  │       most that many tasks per request. When the task's own parameters name
  │       no loc:// location, the failure comes from the job, the step or the
  │       worker and so applies to every task of the step: the step is refused
  │       for the rest of the walk. Otherwise the walk goes on to the next task
  ├─ store.LeaseTask(task, worker, attempt ID, now, usage claims)
  │     One transaction (the decision):
  │       guarded ready→assigned (task still leasable), stamp assigned_at,
  │       re-check the queue's and farm's MaxConcurrentTasks,
  │       lock the requested usage-pool rows (after the task write, so a
  │       lease that lost its task never queues on a pool row),
  │       insert the running attempt (attempt_number = MAX + 1),
  │       per usage pool: re-read its max_concurrent, count, insert the claim
  │     Any outcome but Leased (Lost, QueueFull, FarmFull, PoolFull) writes
  │     nothing and the task stays ready for the next request. A full queue, farm
  │     or pool is recorded as a refusal that ends the row and covers later rows;
  │     a lost lease skips the task, which is no longer ready (or no longer
  │     this worker's to take), so the walk pages on to other tasks. After three
  │     lost leases in a row the walk re-reads the worker and ends only if it
  │     may no longer take work (disabled, retiring, asleep, or offline or gone
  │     when it was read online); after three in a row
  │     in one row it also re-reads that row's job and queue, refusing a job that
  │     is paused, terminal, moved or deleted, or a queue that is paused or
  │     deleted, and ending the row. Each lost lease uses up one ready task of the
  │     row, so the walk always ends
  ├─ Leased: stamp the attempt ID and the lease time (the stored assigned_at)
  │     into the AssignMsg; decrement free; add to batch. The walk ends when no core
  │     is free or the reply and the tasks settled as undeliverable together hold
  │     scheduler.AssignBatchSize tasks (default 50); it is not a limit on the work
  │     passed over
  │
  └─ bus.Reply(batch []AssignMsg)
         Each AssignMsg includes: task/job/step/attempt IDs, resolved OnRun action
         (command, args, timeout, stall timeout), embedded files, ordered
         environments, job and task parameters, path map + path deliveries,
         compute location, and the isolation identity (username only — see
         docs/auth.md#task-isolation).
         It says how many GPUs the task reserved, when the task can share its
         worker; the worker chooses which (internal/worker/gpualloc).
         It does NOT carry a session_id: the session is created worker-side and
         travels back on the task-status message.
```

A parked request is woken in one of three ways, by what made work leasable.
**New work of a known size** starts a hand-off chain on the queue that wakes one
parked request per task made ready at once, from the queue's key and the
wildcard key (where workers with no queues park): a job submitted, a step's
dependents promoted, a job or task retried, a failed task requeued after its
backoff, a worker fault's task requeued, or a task reclaimed from a stale
assignment, an offline worker or a restarted one (one chain per queue, for the
reclaimed tasks of that queue's jobs; if a job cannot be read, every parked
request is woken instead). A failed task's requeue never wakes the worker the
task avoids after failing on it, nor the worker that reported a worker fault on
it: that walk could not see the task, or should not take it, and would stop the
chain. A task that avoids a worker after a worker fault also gets a wake when
its avoidance ends (the retry delay, capped at the exclusion cooldown), for a
farm where that worker is the only one that can take it, unless the fault
excluded the worker from the job for longer. The cores the failed attempt
freed get a hand-off of their own, the failing worker's request first. With
fewer requests parked than tasks it wakes them all, and with none parked the
chain is kept pending as below. **New work of
unknown size** is a broadcast that wakes every request parked on the queue and
on the wildcard key: a job resumed or released from its dependencies, or a queue
unpaused. **Freed capacity** starts a hand-off chain on the queue, which wakes
one request at a time. Three events start one: a task's terminal report, which
frees the worker's cores and the attempt's usage-pool slots; the heartbeat
sweep, which starts one chain on every queue with leasable ready tasks; and the
end of a worker hold by the sweep or a takeover. A
terminal report's chain wakes the finishing worker's own parked request first,
on whichever key it is parked, since that worker's cores just freed; so does a
failed report whose task is not requeued (a cancel landed first), since its
cores are free all the same. The chain for an ended hold wakes the held worker's
own parked request first. Otherwise, and for the sweep and new work, a chain
wakes the longest-parked request on the queue's key or the wildcard key whose
worker is not busy. A request is busy when its walk found the worker with no
free cores; a chain passes over it, because its cores free only through its own
terminal report or a reclaim of its task, both of which wake its own parked
request first, or through a reclaim of all its tasks when it goes offline, or
its hold running out. A chain never wakes the same request twice, and on a
server that schedules more than one farm it passes over a request whose worker
belongs to another farm than the work's jobs: that worker's walk reads only
jobs of its own farm, so it could take none of the chain's work. A job names
its farm and its queue separately, so the chain takes the job's farm, not the
queue's. When nothing at all is parked on the two keys, the chain is kept as a
pending hand-off (at most four per key) that the next request to park there
takes at once instead of sleeping. A new-work chain's first wake is kept pending
whenever it wakes no one, whatever is parked (busy requests, or requests of
another farm or of a worker the chain skips), and only a request that is not
busy takes it, so a request that read the store just before the work was
committed and parks just after leases it at once. A pending hand-off that no
request takes within one heartbeat-sweep interval (15 s by default) is
discarded, since by then the sweep's own chain covers its queue; without that, a
chain no parked request may take (its task avoids the only worker on the queue,
or every other worker is busy) would hold its slot for good, and a key with all
four slots held keeps no pending hand-off at all.

The woken request walks, and passes the chain on by what its walk found. A walk
that leased tasks and ran out of free cores or reply room passes it to two more
requests, since more work may be ready. A walk that passed over work for a
reason of its own worker's (a hold on it, cores, memory, GPUs, OS, tags, attributes, queue affiliation, EXPR
or extension caps, a storage location with no root for it, a job that excludes
it or is probing it) passes it to one, as does a walk that found the worker busy
or failed. A walk that found no ready work, or only work held back for every
worker (a full or unconfigured usage pool, a paused, full or deleted queue, a
full farm, a paused, terminal, moved or deleted job), stops the chain, and so
does a walk that leased tasks and then ran out of ready work with cores to spare
and nothing passed over for its own worker's sake: it took all there was. A walk
by a worker affiliated with queues read only those queues, so it stops the chain
only when the chain's queue is one of them and no request the chain has not
woken is parked on the wildcard key; otherwise it passes to one. A woken request
whose walk leases nothing and does not fail parks again at the tail of its key
for the rest of its original hold, so identical idle workers take turns, and
replies empty only when that hold (~30 s) runs out; the worker then re-requests
at once. A completion's hand-off starts once the finished step's dependents have
been promoted, so the request it wakes sees the dependent step ready and leases
it ahead of later jobs. Completion and promotion are separate writes, so a new
request that arrives between them can still lease another job's task. A wake
that lands after a request has read the store but before it parks is not lost.
The scheduler counts the broadcasts on each key, and remembers the latest
hand-off that named each worker as the one to wake first and the latest
new-work chain started on each key. A request for which one of those has
happened since its read walks again at once, as one woken by that chain: busy
or not for a hand-off that named its worker, and only when not busy for a
new-work chain (a chain that may not wake it, because it skips the worker or is
for another farm, does not count). The scheduler forgets a chain one to two
times the longer of the sweep interval and the lease hold (30 s) after it
remembered it, so workers and queues that come and go do not grow its memory: a
request that takes longer than that between its read and its park has used up
its hold by then, and asks again at once instead of sleeping. A hand-off that
finds nothing parked is kept pending for a request that parks later still.

Two backstops bound a lost or stopped chain. Every request walks at least once
per hold, and every heartbeat-sweep tick (15 s by default) starts a chain on
every queue with leasable work, one for each farm whose jobs hold that work, so
work a hand-off misses waits at most one tick. A chain ends early, leaving its
work to these backstops, in two cases:

- a chain that finds parked on its keys only requests it may not wake (busy
  requests, requests it has already woken, requests of another farm, or of a
  worker it skips) wakes no one and is not kept pending (except a new-work
  chain's first wake): it ends, counted as `exhausted`;
- a walk that sees no work because the only ready task avoids the walking
  worker, after failing on it, stops the chain: the avoidance leaves no trace
  in the walk's verdict.

The `sqi_scheduler_lease_walks_total` and `sqi_scheduler_lease_handoffs_total`
counters show the walks and chains, `sqi_scheduler_lease_outcomes_total` the
lease transactions the walks made, and `sqi_scheduler_lease_marks_total` and
`sqi_scheduler_lease_mark_wait_seconds_total` how walks met each other's marks
([observability](observability.md#lease-wake-metrics)).

**Worker holds.** A worker passes over a task that does not fit what it has free,
so smaller tasks behind a large one can keep it waiting without end. With
[`scheduler.hold_worker_after`](configuration.md#schedulerhold_worker_after) above
`0`, the scheduler holds a worker for a row (a step and its declared core count)
that has been passed over that long. The state is in memory on the server that
schedules (`internal/scheduler/workerholds.go`), so a restart or a new leader
starts every wait again. Holds only steer walks: `LeaseTask` still decides, so a
wrong hold can leave cores idle but never overbooks a worker.

- **The clock** starts when a walk passes over a row only for lack of free cores,
  memory or GPUs, on a worker that has enough in total and matches the row in
  every other way that costs no store read. It keeps running when one of the row's
  tasks starts. At most 10,000 rows have a clock. A row no walk has passed over
  for an hour is looked up by the heartbeat sweep, at most 100 per tick, and loses
  its clock when it has no leasable ready task.
- **Taking a hold.** A walk that passes over an overdue row holds its worker for
  it when the worker is online and may take new work, the worker is held for no
  other row, no other worker is held for this one, the farm is below its limit
  (one in ten of its online workers that may take new work, rounded down, and at
  least one; a worker in no farm counts for each), and the job is not probing the
  worker. Then it reads the store, for one row per walk at most, to check that
  nothing but room stops the row: the job and queue are leasable, the queue, farm
  and usage-pool limits have room, the worker passes the EXPR and extension gates
  and has a storage root for one of the row's first 16 ready tasks, and it runs no
  task of the row already. A failed check is remembered for a minute, and so is
  the cause of a hold that ended as `blocked`.
- **On a held worker** the walk keeps its order. Rows ahead of the held row lease
  as usual. At the held row, a task that fits is leased and the hold ends; one that
  does not has its need subtracted from what is free. The part the task is
  short of goes below zero, so later rows can use only what the task does not
  need. After subtracting, the walk starts no clock and takes no hold. When other
  workers have leased all of the row's tasks by the time the walk drains it,
  nothing is subtracted, and the next walk ends the hold unless the row has ready
  tasks again.
- **Takeover.** A hold older than one hour, or than `hold_worker_after` when that
  is longer, can be taken over by another worker that passes over the row, or by
  another overdue row when the farm is at its limit. Each takeover doubles that
  time for the row that lost its worker.
- **The end.** The held worker's own walk ends a hold when it leases a task of the
  row, when something other than room stops the row, when the worker no longer has
  enough in total, or when it passes the row's place in the order without meeting
  it. `sweepWorkerHolds` (`internal/scheduler/holdsweep.go`), a step of the
  heartbeat-sweep tick, ends the hold of a worker that is offline or may not take
  new work, or whose walks have not met the row for five minutes. The row keeps
  its clock, so a worker can be held for it again.

The outcomes are listed under
[Worker hold metrics](observability.md#worker-hold-metrics).

**Compute-location registry.** sqi maintains a curated, auto-populated catalog
of named compute locations (`compute_locations` table; served at
`GET /api/v1/compute-locations`). The catalog is informational only; it does
not gate scheduling. The matcher (`internal/scheduler/matcher.go`) keys
directly on the raw `step.ComputeLocation` string (promoted from the step's
`attr.worker.computelocation` host requirement) and on the worker's
`ComputeLocation` field, not on the registry. A worker
whose location name does not appear in the registry is fully eligible for
matching tasks, and a registry entry with no matching workers reports
`worker_count: 0`. See [`docs/compute-locations.md`](compute-locations.md).

**Unschedulable detection.** On every heartbeat-sweep tick (the same tick that
reaps stale-`assigned` tasks and reclaims stale workers), the scheduler also
re-evaluates each `ready` task against the current online-worker set using the
same `WorkerEligible` check used above for lease assignment — read-only, it
never changes scheduling, only an annotation. A task that has waited longer
than `scheduler.unschedulable_grace` with no eligible online worker is flagged
with a human-readable `unschedulable_reason`, cleared automatically once a
matching worker appears or the task leaves `ready`. A task that references a
`loc://` storage location is also checked against each otherwise eligible
worker's compute location, by building its assignment as the lease does: when
no such worker has a root for one of its locations, the reason names the
location and the compute location. The reason is written only
while the task is still `ready`, a condition evaluated inside the write itself,
so a task leased between the sweep's read and its write is never stamped. See
[`docs/observability.md`](observability.md#why-isnt-my-job-running--unschedulable-tasks)
for the operator-facing view and
[`scheduler.unschedulable_grace`](configuration.md#schedulerunschedulable_grace)
for the config knob.

While worker holds are on, a task that has waited longer than the grace period,
has an eligible worker, and whose row has a clock (see Worker holds above) is
flagged as waiting for room, with what it needs. That reason depends on the row
alone, so a hold taken or ended rewrites no task.

**Attempt reconciliation.** On the same tick, after the stale-assignment
reaper, `reconcileAttempts` (`internal/scheduler/attemptreconcile.go`) reclaims
attempts a live worker has stopped reporting. Every heartbeat from a current
worker carries `attempts_reported: true` and `active_attempt_ids`, the attempts
its process holds from lease decode until the task's goroutine exits. A worker
that sends neither field is never reconciled, and a worker holding nothing
sends `attempts_reported: true` with no IDs, which is a report like any other.
The heartbeat handler records each report in an in-memory, per-process
`reconciler`, unless the worker's timestamp is more than
`scheduler.heartbeat_timeout` from its receipt. The sweep takes the attempts
the fresh reports hold, then lists every open attempt in the store
(`store.ListOpenAttempts`), in that order, so that every attempt a report
names was leased before the list was read. The reconciler keeps each
worker's recent reports (up to 32, none but the latest older than
`scheduler.reconcile_grace`) and decides on the newest one the task-status
consumer has applied everything before: the consumer's effective time (see
[After a backlog: waiting for the consumers](#after-a-backlog-waiting-for-the-consumers))
has reached that report's broker stamp. It reclaims an open attempt through
`store.ReclaimTaskAttempt` when that report omits it and was received at least
`scheduler.reconcile_grace` after the later of the attempt's creation and the
last report that named it (on the server's clock), and the worker's latest
report is fresh and omits it too. The deciding report shows that the worker
no longer held the attempt when it sent it and that any terminal report it
sent before has been applied, so an attempt still open was lost. Deciding on
the latest report alone would only be later: a worker that heartbeats more
often than the 2 s markers always has a report newer than the newest marker
applied. Cancel resends are judged on the latest report, which alone says
what the worker holds now. The sweep leaves alone an attempt that a status
report waiting to be applied again names, so a status consumer that falls
behind holds reconciliation back rather than reclaiming a finished task before
its report is read. A reclaim counts in
`sqi_scheduler_tasks_reconciled_total`.

The same sweep repairs the opposite case. An attempt a fresh report still
holds that is missing from the open list has been closed in the store (a
cancel, a reclaim, a restore fence, a newer lease) while its worker still runs
it, so the cancel that should have stopped it was lost. The sweep looks the
attempt up and publishes a cancel naming it (`attempt_id`) to the worker, on
every tick for as long as the worker reports it. A report received before the
store closed the attempt is ignored: it says nothing about the run since. An
attempt the store has no record of (a database restored from before its
lease, or a job deleted while it ran) is sent a cancel naming the attempt
alone, with no `task_id`. The reports are read before the open attempts are
listed, so every attempt they name was leased before that read, and one the
store lacks is gone rather than not yet written. Neither repair runs during
the first `reconcile_grace` after the scheduler starts, or at all with
`reconcile_grace` 0. See [Reconciliation](operations.md#reconciliation).

### 4. Worker execution

```
sqi-worker
  │
  ├─ Keeps one outstanding lease request per queue (work.lease.<worker>.<queue>)
  │     Long-poll (~35 s timeout); re-issues immediately on return
  ├─ Receives batch of AssignMsgs from server
  ├─ Executes each task (spawns child process, manages lifecycle)
  ├─ Streams log chunks → NATS task.logs.<worker_id>.<task_id>
  └─ Reports status changes → NATS task.status.<worker_id>.<job_id>
         { task_id, attempt_id, status, exit_code, timestamp, ended_ago_ms }
```

**Status reports are acknowledged.** A terminal status, and each attempt's
first `running`, is a JetStream publish that expects stream `SQI_TASK` and
waits for the stream's ack (`internal/worker/status/publisher.go`). It carries
the header `Nats-Msg-Id: <attemptID>:<kind>`, where the kind is `running`,
`succeeded`, `failed`, `canceled` or `shutdown` (a hand-back: a `failed` whose
`hand_back` is `worker_shutdown` or `worker_unhealthy`), so the stream stores a
repeated publish once. The first try is inline and gives up after a 2 s ack
timeout. Retries then run in the background, waiting 250 ms and doubling to 5
s, with no limit on attempts, so a status in flight when the server or broker
stops is stored after it returns. A terminal drops a first `running` that is
still pending. A terminal also carries `ended_ago_ms`, the worker's monotonic
age of the task's end, which is rebuilt on every try. A try is not made while
the worker's connection is reconnecting: the client would hold it in its
reconnect buffer and send it on reconnect with the age it was built with, and
the stream would then drop the correctly aged retries as duplicates of its
message ID, counting the outage as run time
(`internal/worker/status/transport.go`). This narrows that window but does not
close it: the status check and the publish are not atomic, so a try written
just before the client notices the connection has dropped can still be buffered
and sent with its old age once the connection comes back. A closed connection
drops the report. Progress snapshots are plain core publishes with no ack,
because only the latest matters.

**Log chunks are acknowledged too.** The log publisher queues each chunk it
flushes and one sender goroutine per worker delivers the queue with JetStream
publishes that expect stream `SQI_LOGS`, up to 32 chunks sent in order before
it waits for their acks (`internal/worker/logstreamer/outbox.go`), so a worker
far from the broker is not limited to one chunk per round trip. Chunks are
stored in the order they were sent, except that a chunk which fails while a
later chunk in the same send is stored lands after that chunk when it is
retried. The log view shows chunks in stored order, so after a fault one may
appear out of place; each chunk keeps its `seq_num`. Every try of a chunk carries
`Nats-Msg-Id: <attemptID>/<seq>`, and a failed try is retried, waiting 250 ms
and doubling to 5 s, until the stream stores it, so a chunk sent while a
stream cannot store, while the broker restarts or while the connection is
down still lands. Queueing never waits on the broker, so a slow or broken
broker does not hold up a task's output. The queue holds at most 32 MiB of
encoded chunks per worker; past that the oldest are dropped with a Warn
(`logstreamer: dropped log chunks the broker has not stored`) at most once a
minute. An attempt's log also carries its environments' `onEnter` and
`onExit` output: the session hands each line to the log publisher
(`session.WithOutput`, `executor.Config.EnvironmentOutput`), bypassing the
OpenJD interceptor. Before an attempt's terminal status the executor exits the
session's environments, then calls `FlushLogs` once (`Executor.endSession`,
run first by every terminal publish), which waits up to 5 s for that attempt's
chunks to be stored; what is still pending after the wait lands after the
terminal status, which ingest accepts. The flush closes the attempt in the
publisher: a line handed over for it later is dropped (debug-logged), since
its chunks would reuse sequence numbers already sent and be discarded as
duplicates. The publisher remembers the last 1,024 attempts it flushed. A
hand-back (the shutdown drain giving an attempt back) is not held up by the
environments: the executor flushes, publishes the hand-back, and exits the
environments afterwards in cleanup, where the publisher drops their output. An
attempt whose environments could not all be entered is the exception:
`session.Manager.Create` runs the `onExit` actions before it returns, so the
failure or hand-back is published after them, each bounded only by its own
timeout.
Nor is an outcome the run has already reached held up for long by an `onExit`
that is slow or hung: the drain cancelling execution, or
`worker.environment_exit_wait` running out, ends the wait
(`Executor.exitEnvironments`), and the executor flushes and publishes at once.
A cancel does not end it: the server closed the attempt and released its
claims before it sent the cancel, so an early status would gain nothing and
lose `onExit` output. The `onExit` keeps running to its own timeout, its later
output dropped by the publisher (a line racing the flush is either in its final
drain or dropped), and the session's cleanup, and the drain, wait for it. The
run's cores are freed on the worker once the status is out.

**Session environment.** A session keeps one layer per environment entered and
not yet exited, outermost first (`internal/worker/session/envlayers.go`). A
layer holds the environment's `variables:`, resolved at entry, and what its
`onEnter` printed (`openjd_env`, `openjd_unset_env`). `Session.ActionEnv`
applies the layers over the session's filtered base environment, and exiting an
environment drops its layer. Redacted values stay registered for the whole
session. Every job-supplied command, a task's `onRun` and an environment's
`onEnter` and `onExit`, is started from `Session.PrepareAction`
(`internal/worker/session/command.go`), which returns the command and its whole
environment. When a layer changed `PATH`, it looks a bare command name up there,
with the run-as account's rights under isolation (`isolation.FindExecutable`),
and a program found in a directory the worker's own `PATH` does not have is the
one that runs. In every other case (`PATH` not changed, or the command not found
there or found in a directory the worker's own `PATH` also has) it applies the
worker's `worker.commands` entry or detected install for the name. With neither,
a command that is not on a changed `PATH` fails. An environment is recorded for
exit once its `onEnter` is about to start, so a failed or canceled `onEnter`
still gets its `onExit`. The server gives an `onExit` with no timeout 300
seconds (`convertEnvironment`, `internal/scheduler/assign.go`).

A worker's heartbeat lists the attempts its executor holds plus the attempts
the publisher still has a status pending for, so the server's reconciliation
does not reclaim an attempt whose terminal status is waiting for the stream.

**Stall detection.** The lease walk resolves each task's stall timeout (the
queue's `stall_timeout_seconds`, else the farm's, else
`scheduler.default_stall_timeout`; `ResolveStallTimeout` in
`internal/scheduler/stalltimeout.go`) and writes it into
`Action.StallTimeoutSeconds` of the task's `onRun` and of every environment's
`onEnter` and `onExit`, `0` meaning off. Each of those actions, once its
process has started, gets one watcher from `internal/worker/stall`, started
beside the action's OpenJD timeout by the executor (`onRun`,
`internal/worker/executor/run.go`) and by the session (environment actions,
`runAction` in `internal/worker/session/session.go`). The watcher samples
every 30 s (`stall.DefaultInterval`): the tree's total CPU time from
`proctree.Tree.CPUTime` (on Windows the job object's accounting plus the
processes followed out of the job; `utime + stime + cutime + cstime` of every
process in the process group from `/proc` on Linux; `proc_pid_rusage` user +
system + waited-for children's times over the `kern.proc.pgrp` members on
macOS, converted at `hw.tbfrequency`) and the bytes read from
the action's stdout and stderr pipes (`stall.Activity`). A sample is quiet when
the CPU time grew by less than a hundredth of the interval and no byte arrived;
`ceil(timeout / interval)` quiet samples in a row, after a first baseline
sample, make the watcher send one `stall.Stall` on its channel and close it.
Counting samples rather than wall time keeps a worker that wakes from sleep
from killing every task at once, since a ticker fires once on wake. A failed
read counts as activity. The wait selects on that channel beside the timeout,
cancel and process exit (whichever comes first wins, a cancel taking
precedence). Where it commits to the stop it logs the WARN line
(`stall.LogStopped`), kills the tree by the action's cancelation method and,
for `onRun` or `onEnter`, reports `failed` with
`protocol.StallReason` (`stalled: no CPU time or output for <timeout>`),
`TaskStatusMsg.Stalled` set and no `fault`, so the server treats it as the
job's failure. The server's failure handler counts a report with `Stalled` in
`sqi_scheduler_task_stalls_total{queue}`, once per attempt, and otherwise
handles it as any failure. `StallTimeoutSeconds` and `Stalled` are part of
the worker wire protocol (`ProtocolVersion`): a worker built without them
would ignore the timeout.

**Worker shutdown order.** On SIGTERM the worker runs `DrainAndShutdown`
(waiting up to the drain grace for tasks to finish, then interrupting the rest
and handing them back as `failed` with `hand_back: worker_shutdown`), then
`Flush` of the status publisher and then of the log publisher, then stops the
heartbeat, then `Deregister`, then drains the NATS connection. The two flushes
share a 10 s budget, separate from the grace, and the status reports go first
so a broken log stream cannot spend it. A status still pending when it ends is
dropped with a Warn naming it, and the task is re-run after the server reclaims
the attempt; log chunks still pending are dropped with a Warn (`logstreamer:
shutdown left log chunks unsent`) giving the count.

### 5. Status ingestion

```
NATS consumer (internal/scheduler/taskstatus.go)
  │
  ├─ Receive task.status message   { …, message }  ← worker's human-readable reason, if any
  ├─ Check the attempt exists, belongs to the task and is held by the subject's worker
  ├─ If running:
  │     store.StartTaskAttempt(attempt, task, session_id)  ← one transaction: acts only while the attempt is
  │                                           still running and is the task's latest and the task is
  │                                           assigned or running; moves assigned → running, records
  │                                           session_id. A stale report is acked and emits no event
  │     store.PromoteJobRunning(job_id)            ← only a pending job; never un-pauses or revives one
  ├─ If failed with hand_back "worker_shutdown" or "worker_unhealthy" (a hand-back;
  │  the message alone never makes one, since a task's openjd_fail text can be anything):
  │     store.ReclaimTaskAttempt(...)       ← a reclaim, not a failure: the task goes back to
  │                                           ready, no retry is consumed (its ended_at is the
  │                                           server's now)
  ├─ If failed: store.RecordTaskFailure(...), then retry, park or go terminal (see Auto-retry below)
  ├─ If terminal (succeeded/failed/canceled):
  │     store.CompleteTaskAttempt(report)   ← one transaction: close the attempt if it is still
  │                                           running, release its usage claims, then, only if
  │                                           it is still the task's latest attempt and the task is
  │                                           assigned or running, move the task (state-machine
  │                                           guarded) and stamp failure_reason
  │     notifier.NotifyTask(...)                          ← triggers WebSocket fanout
  │     checkStepCompletion: store.FinalizeStep → propagateStepDependencies → store.FinalizeJob
  └─ ack message (a refused transition is acked too; its claims were still released)
```

**An attempt's `ended_at`** is the broker's stamp of the stored terminal status
minus the report's `ended_ago_ms`, clamped to the range from the attempt's
`started_at` to the time the server received the message. `TaskStatusMsg.At`,
the worker's clock, is sent but does not drive it, so a worker whose
clock runs behind or ahead cannot record an attempt that ends before it
started or after the server heard of it, and the retry delay of a status that
needed retries is not counted into the task's run time. A report that carries no
`ended_ago_ms` ends at the broker's stamp. The receipt-time bound is applied
first and the `started_at` bound last, so `ended_at` is never before
`started_at`: when another server, its clock ahead of this one's, leased the
attempt (high availability), the run is recorded as zero-length.

A message whose processing fails for any other reason (the store is
unreachable, say) is Nak'd with a delay: 1 s, doubling with each delivery up
to 30 s. The server's task-status, task-log and worker consumers allow ten
deliveries. The delays are 1, 2, 4, 8, 16, 30, 30 s and so on, so deliveries
land at about 0, 1, 3, 7, 15, 31, 61, 91, 121 and 151 s. A task status or
log report therefore outlives about 2.5 minutes of store outage (a
PostgreSQL restart, an HA failover while the database is down, or the gap
between a leader fencing itself and its successor taking over). A registration or
heartbeat is bounded by the `SQI_WORKER` stream's 2-minute `MaxAge`, which
removes the message before the ninth delivery at about 121 s: the last
delivery it can get is the eighth at about 91 s, so it survives only if the
store is back within about 1.5 minutes.
That matters most for a registration: a worker registers only at start and
after reconnecting to the broker, so one whose registration is dropped idles,
unseen, until its next reconnect. A heartbeat held back this way is
superseded by the next one, and once that has been recorded the late one is
ignored, since heartbeats are ordered by their broker timestamp. The cost is
a lag after a long outage: a message already waiting out a 30 s delay when
the store comes back waits the rest of it, so recovery can trail the store by
up to 30 s.

**Stored run time.** `tasks.run_ms` holds a succeeded task's measured run
time in milliseconds: its latest attempt's `ended_at − started_at`, set by
`CompleteTaskAttempt` in the same transaction that marks the task succeeded,
and NULL when the task is not succeeded, its latest attempt did not succeed,
has no `ended_at`, or ended before it started (clock skew). The remaining-time
read sums it per step from the `tasks(step_id, status, run_ms)` index instead
of finding each succeeded task's latest attempt on every read. Nothing moves a
task out of `succeeded` or gives it a newer attempt, so the stored value never
goes stale. The fake store derives it from attempts on each read, so the
parity tests catch any write path that fails to store it.

**Durable failure reason.** Every `task_attempts` row carries a `message`
column next to `exit_code` — the worker's human-readable reason for that
attempt, sent in `TaskStatusMsg.Message` on every failure path (pre-exec/
staging error, `openjd_fail`, timeout, process error, plain non-zero exit).
`tasks.failure_reason` denormalizes the *latest terminal* reason onto the task
itself (mirroring `unschedulable_reason`), so the REST layer and web UI don't
need to join into attempts to explain a failure. It is set only when a task
reaches terminal `failed`/`canceled` and cleared on retry (auto or manual).
The reason is worker-reported where available, or synthesized by the
scheduler for the paths that have none:

| Path | Reason | Where |
|---|---|---|
| Worker-reported failure/cancel | the worker's `Message` verbatim | `handleTaskTerminal`, stamped by `store.CompleteTaskAttempt` in the same transaction that moves the task, and only if the task ends up in the reported status |
| Failed with no worker message | `"failed (exit N)"` or `"failed"` | `handleTaskTerminal` fallback |
| Worker reclaimed (heartbeat timeout or graceful deregister) | `"worker went offline"` | `store.OfflineStaleWorker` / `store.OfflineWorker` — set on the attempt `message` only; reclaim is not a task failure, so `tasks.failure_reason` is left untouched |
| Worker restarted (a new process registers under the same worker ID) | `"worker restarted"` | `store.RegisterWorker`, in the registration's own transaction — attempt `message` only, as above |
| Worker shut down (a `failed` report flagged `hand_back: worker_shutdown`) | `"worker shut down"` | `store.ReclaimTaskAttempt` — attempt `message` only, as above |
| Worker unhealthy (a `failed` report flagged `hand_back: worker_unhealthy`: the worker handed back, unstarted, a task leased to it while it judged itself unfit for work) | `"worker unhealthy"` | `store.ReclaimTaskAttempt` — attempt `message` only, as above |
| Restore fence or attempt reconciliation (an attempt a restored database records as open, its task assigned or running, or one its live worker stopped reporting) | `"worker shut down"` | `store.ReclaimTaskAttempt`, called by `restore.Fence` and `Scheduler.reconcileAttempts` — attempt `message` only, as above |
| Cascade-canceled (an upstream step failed or was canceled, or a blocked job's upstream job failed, was canceled or was deleted) | `"canceled: upstream step failed"` | stamped inside the same UPDATE that cancels the tasks: `store.CancelPendingStep` (called by `openjd.CancelDependents`) for a step, `store.CancelBlockedJob` for a blocked job |
| User-initiated cancel | `"canceled by user"` | stamped inside the UPDATE that cancels the tasks: `store.CancelJobExecution` for `CancelJob`, `store.CancelTaskExecution` for `CancelTask` |

Both server-originated task reasons (the two cancel rows) are stamped only on a
task that has no reason yet, so a cascade-cancel's more specific reason always
wins regardless of ordering. No reason is a separate write after the status
change: each is part of the guarded write that moves the task (or, for the
reclaims, closes the attempt).

These server-originated reason strings are shared constants in `internal/store`
(`FailureReasonCanceledByUser`, `FailureReasonUpstreamFailed`,
`FailureReasonWorkerOffline`, `FailureReasonWorkerRestarted`,
`FailureReasonWorkerShutdown`, `FailureReasonWorkerUnhealthy`) —
`FailureReasonSummary` groups by exact string, so producers must not drift.

**Attempt history.** `GET /api/v1/tasks/{id}/attempts` (backed by
`store.ListTaskAttempts`) returns the task's full attempt history, including
each attempt's `message`, oldest first:

```json
{
  "items": [
    {
      "attempt_number": 1,
      "status": "failed",
      "worker_id": "worker-abc",
      "exit_code": 1,
      "message": "openjd_fail: ...",
      "started_at": "2026-07-10T12:00:00Z",
      "ended_at": "2026-07-10T12:00:05Z"
    }
  ]
}
```

`status` is the attempt's own terminal/in-flight status
(`running`/`succeeded`/`failed`/`canceled`) — independent of the task's
current status, since a retried task's latest attempt may be `running` while
earlier attempts read `failed`. `worker_id`, `exit_code`, `message`, and
`ended_at` are omitted rather than sent empty (an in-flight attempt has no
`exit_code`/`ended_at`; a synthesized reclaim has no `worker_id`). Returns
`404` for an unknown task id, and `{"items":[]}` (not `404`) for a task with
no attempts yet.

Because `failure_reason` is cleared on retry, a mid-retry task (one that
failed, was retried, and is now `running` or `ready` again) has an empty
task-level `failure_reason`; the attempt row where the earlier failure
happened still carries its `message`.

`GET /api/v1/jobs/{id}` (job detail) additionally exposes a `failure_summary`
(`failed_count`, `dominant_reason`, `distinct_reasons`), aggregated across the
job's failed tasks by `store.FailureReasonSummary`, and powers the web UI's
job-level failure banner. See
[`docs/observability.md`](observability.md#why-did-my-task-fail) for the
operator-facing view.

### 6. Log ingestion

```
NATS consumer (internal/scheduler/logingest.go)
  │
  ├─ Receive task.logs message on a JetStream push-consumer over SQI_LOGS
  ├─ store.CreateTaskLog(store.TaskLog{…})   ← the NATS stream sequence is
  │     persisted as the chunk's pagination cursor for the logs REST endpoint
  └─ notifier.NotifyLog(task_id, chunk)      ← triggers WebSocket fanout for live tail
```

Ingest is idempotent per chunk. `task_logs` is unique on `(attempt_id,
worker_seq)` (migration `00038`, which removes existing duplicates, keeping
the row received first), so a redelivered chunk inserts nothing:
`CreateTaskLog` returns `store.ErrConflict` and the consumer acks it. A
foreign-key failure (a chunk for an attempt that no longer exists) returns
the same error and is acked too, since redelivery cannot cure it. Chunks for a
closed attempt are stored on it like any other, which is where a ghost run's
output lands after a restore.

### 7. Real-time delivery to clients

```
WebSocket hub (internal/ws/hub.go)
  │
  ├─ The scheduler calls the hub's Notifier methods (NotifyTask/NotifyLog/
  │     NotifyJob/NotifyWorker) after it ingests each NATS message — the hub
  │     itself is not a NATS subscriber
  ├─ For each notification:
  │     Look up subscribed WebSocket connections
  │     Enqueue to per-client send channel (drops on overflow / backpressure)
  └─ WebSocket write loop drains the send channel to the client
```

A subject's replay ring is never evicted while it has a subscriber, so one
connection may hold at most `http.websocket.max_subscriptions` subjects
(default 64, 0 = no cap). `Hub.Join` refuses a new subject past the cap before
creating its ring, and the refusal reaches the client as the subscribe's ack
error; a re-subscribe to a held subject takes no new slot. When a subject's
last subscriber leaves (an unsubscribe or a disconnect) and its ring holds no
push, the ring is dropped at once rather than left for the idle sweep, so a
client cycling subscriptions over fresh subjects cannot pile up rings.

The `jobs` WebSocket subject carries normal job-status updates and also a
synthetic `removed` status event when a job is hard-deleted — either manually
via `DELETE /api/v1/jobs/{id}` or by the retention sweep. Clients that display
a job list (including the web UI `JobList`) should remove the row when they
receive `status: "removed"` for a job ID. The retention sweep runs on the same
heartbeat-sweep tick that handles offline-worker cleanup, controlled by
`scheduler.job_retention` and `scheduler.job_retention_include_failed`.

The `labels` subject carries an empty push (`Hub.NotifyLabels`), sent by the
label and product-defaults handlers after a label is created, changed or
deleted or a product's default labels are set. It is not owner-scoped, since it
names nothing; subscribing needs `jobs.read`, as `GET /labels` does. A job's
own label change
(`PUT /jobs/{id}/labels`) is a job event with `change: "labels"`; like a note
edit it leaves the job's `updated_at` as it was.

---

## State machine: task status

```
                     ┌─────────────────┐
                     │     pending     │  (dependency not yet met)
                     └────────┬────────┘
                              │ step dependencies satisfied
                              ▼
                     ┌─────────────────┐
                     │      ready      │  (eligible for assignment)
                     └────────┬────────┘
                              │ worker requests work; scheduler leases task
                              ▼
                     ┌─────────────────┐
                     │    assigned     │  (worker leased; brief window before running)
                     └────────┬────────┘
                              │ worker picks up task
                              ▼
                     ┌─────────────────┐
                     │     running     │  (child process active on worker)
                     └──┬──────────┬───┘
              exit 0    │          │ exit ≠ 0      │ cancel received
                        ▼          ▼               ▼
               ┌──────────┐ ┌──────────┐  ┌──────────────┐
               │succeeded │ │  failed  │  │   canceled   │
               └──────────┘ └──────────┘  └──────────────┘
```

The diagram shows the happy path only. The complete permitted set
(`internal/store/statemachine.go`) is:

| From | To | When |
|---|---|---|
| `pending` | `ready` | dependency resolution: all dependency steps completed |
| `pending` | `canceled` | job canceled before step dependencies were satisfied |
| `ready` | `assigned` | scheduler leases the task to a worker |
| `ready` | `canceled` | task canceled while waiting for a worker |
| `assigned` | `running` | worker confirms execution started |
| `assigned` | `ready` | reclaim: the assigned worker went offline, restarted or shut down, or the stale-assigned reaper fired |
| `assigned` | `canceled` | task canceled after assignment, before confirmation |
| `assigned` | `succeeded` / `failed` | the terminal status arrived with no `running` before it (see below) |
| `running` | `succeeded` | worker reports clean exit (exit code 0) |
| `running` | `failed` | worker reports non-zero exit or a fatal error |
| `running` | `ready` | reclaim (worker offline, restarted or shut down) or auto-retry re-queue |
| `running` | `canceled` | task canceled while executing |

`succeeded`, `failed`, and `canceled` are terminal — no outgoing transitions.

Transitions are validated by `store.ValidateTaskTransition`
(`internal/store/statemachine.go`) and enforced, in both store implementations,
by the two writes that move a task on a worker's report: `StartTaskAttempt`
(the `running` report, which writes only `assigned` → `running`) and
`CompleteTaskAttempt` (a terminal report). Both are a compare-and-set: the
store reads the current status, checks the arrow, and writes the new status
only while the row still holds the status it read. `CompleteTaskAttempt`
validates the arrow against the table and re-reads a bounded number of times
if another writer moved the row in between. The check therefore cannot race a
concurrent writer on any store, not only under SQLite's single write
connection; the in-memory fake does the same under its mutex. A transition
outside the permitted set returns `store.ErrInvalidTransition` (a `Rejected`
result, from `CompleteTaskAttempt`) and leaves the task row unchanged.

**A worker's report moves a task only from the attempt the server still
considers live.** `StartTaskAttempt` acts only while the report's attempt is
still `running` and is the task's latest and the task is `assigned` or
`running`; otherwise it reports `started = false`, nothing is written, and the
consumer acks the message and emits no event. `CompleteTaskAttempt` always
closes the attempt and releases its claims, but moves the task only when the
attempt is the task's latest and the task is `assigned` or `running` (a
task already holding the reported status is a no-op). A task that went back to
`ready` or `pending`, or reached another terminal status, refuses the move, so
a canceled task's late `canceled` echo cannot re-cancel a task that was
retried in the meantime. `RequeueTaskForRetry` (the failure fork's requeue)
likewise acts only while its attempt is the task's latest, so a reclaim and a
new lease landing between `RecordTaskFailure` and the requeue leave the new
lease alone. `store.Store` has no general-purpose task-status setter: a task
changes status only through the named, guarded operations described here.

The one path the table does not describe is a manual retry: `RetryTasks`
revives `failed` and `canceled` tasks in its own guarded SQL, to `pending`, or
to `ready` when the task's step is itself `ready` (a sibling still in flight;
nothing would otherwise release a `pending` task from a step that is already
released). A step still recorded as the legacy `running` status is treated as
`ready` here.

**There are two state machines, in two packages, with two sentinel errors.**
The **task** machine is `store.ValidateTaskTransition` /
`store.ErrInvalidTransition` (`internal/store/statemachine.go`), enforced on
every task status write above. The **step** machine is
`openjd.ValidateStepTransition` / `openjd.ErrInvalidTransition`
(`internal/openjd/statemachine.go`), and beside the task machine sits a **job**
table, `store.JobTransitions`. Unlike the task machine, the step and job tables
are not consulted at run time: they are specifications that tests check. Every
step and job status write is a named store operation (`FinalizeStep`,
`ReleaseStep`, `CancelPendingStep`, `FinalizeJob`, `PromoteJobRunning`,
`PauseJob` and the rest) whose precondition is in its own SQL, and a
table-driven test per table asserts that each operation's from-states are legal
arrows there. Steps have no `running` status: nothing writes it, so a step goes
`pending` → `ready` → `completed`/`failed`/`canceled`, or straight from
`pending` to `canceled` when an upstream step fails or is canceled
(`CancelPendingStep`), its blocked job is canceled (`CancelBlockedJob`) or its
job is canceled (`CancelJobExecution`), and back to `pending` only on a retry.
There is no `pending` → `failed` arrow: the only way a pending
step could be judged failed is a retry interrupted before dependency
resolution. When the server stops in that window, the start-up reconcile
releases the step first (see *Upgrade repair* under
[Operator-visible behavior](#operator-visible-behavior)); when only the store
call fails and the server stays up, the window stays open until the next start
(see [Known gaps](#known-gaps)). The `running` value remains in the enum
and wire types. The
task machine lives in `store` and not in `openjd` because `openjd`
imports `store`, so `store` cannot import `openjd` back. Do not merge the
two sentinels: `errors.Is` against the wrong one silently stops matching.

Two rules keep enforcement safe given that task status arrives over JetStream
(at-least-once delivery):

- **Writing a task's current status is a no-op, not an error** — a redelivered
  message must not fail.
- **The consumer acks an invalid transition instead of Nak'ing it.** A message
  describing a state the task has already left cannot become legal on
  redelivery, so Nak'ing would loop forever. It is discarded with a warning,
  the same treatment a malformed payload gets.

Cancellation follows the same principle. `CancelTask` is one store call,
`store.CancelTaskExecution`, whose `UPDATE` cancels the task only while it is
non-terminal. A task that finished first, before the call or during it, is
reported as not canceled and nothing is written: canceling a completed task is
not an error, regardless of which side of the race the caller landed on. Other
store failures still propagate. A single-task cancel keeps the task's
`assigned_worker_id`, so a canceled task still shows the worker that held it; a
job-wide cancel (`store.CancelJobExecution`) clears it.

**A cancel finishes the work it leaves behind.** After `CancelTaskExecution`
reports a task canceled, `Scheduler.CancelTask` drives the same completion path
a terminal worker report does (`checkStepCompletion`: finalize the step,
propagate dependencies, finalize the job, reconcile cross-job dependents), so
canceling a step's last open task finishes the step and, if it was the last,
the job. The cancel has already committed, so an error from that path is
logged at Warn and not returned: the caller never sees a 500 for a cancel that
happened, and the stuck-step pass, which runs at start and on every sweep tick,
is the backstop. A job-wide cancel
finalizes in the store instead: `CancelJobExecution` finalizes every open step
of the job in the same transaction, last, after the tasks, attempts and claims
(a pending step, or one with no tasks, becomes `canceled`; any other gets
`FinalizeStep`'s outcome rule), and then cancels the job row itself, under the
same guard as `CancelJobStatus` (a completed, failed or already canceled job is
left as it is). A job cancel is therefore one write: no server stop, store error
or dropped HTTP request between two writes can leave a job live with all of its
work canceled, and a worker's late `canceled` echo finds the job already
terminal instead of finalizing it `failed` ahead of the cancel. The REST
handler's `CancelJobStatus` after it is an idempotent confirmation that still
reports a job that completed or failed first. After a job cancel every step is
terminal, so `RetryJob` on a canceled job works: the revived tasks sit under a
step that `RetryTasks` resets and `ResolveDependencies` releases.

**Delivering a cancel.** After the store write, the scheduler publishes a
cancel for each task that was assigned or running, to the worker holding it, on
`task.cancel.<worker_id>`. Each worker subscribes to its own subject once,
before its first lease request, and waits for the broker to confirm the
subscription, so a cancel committed after any lease the worker takes finds it
in place. A job or task cancel names no attempt and stops every run of the task
on that worker.

**Resending a missed cancel.** Core NATS keeps nothing for an absent
subscriber, and nothing on the worker reads the `SQI_CANCEL` stream's copy, so
a worker disconnected when a cancel goes out misses it. A cancel that arrives
between the lease reply and the worker recording the run also finds nothing to
stop. Two repairs cover both. When `StartTaskAttempt` refuses a `running`
report because its attempt is already closed (a cancel, a reap, an offline or
unreported-attempt reclaim) or a newer lease superseded it, the scheduler
publishes a cancel that names the attempt (`attempt_id`), and the worker stops
that attempt. A worker whose `running` report is dropped, or that is
disconnected when that resend goes out, still lists the attempt in its
heartbeats, and attempt reconciliation (see the heartbeat sweep above) sends
the cancel again on every sweep while it does. A cancel that names an attempt
leaves the task's other attempts alone.

A worker tracks each run by its attempt ID. A worker leased a task again while
a stale attempt of it still runs holds both: a cancel naming one
stops only it, one naming none stops both, and the stale attempt's exit leaves
the newer one running.

Two arrows need explaining. `assigned` → `succeeded`/`failed` is permitted even
though it appears to skip `running`: a worker that starts the task's process
publishes `running` first, but acks and retries it in the background, and drops
a first `running` still pending when the task's terminal status is handed over,
so the terminal status can land on a task still `assigned`. A task that ends
before its process starts (a refused or failed dispatch) sends no `running` at
all. Rejecting the terminal message would strand finished work. Separately,
the auto-retry re-queue described below (`running` → `ready` on a transient
failure) is a policy-driven store call (`RequeueTaskForRetry`) with its own
guarded SQL, as are the other paths that move tasks for the server's own
reasons: `LeaseTask`, `RetryTasks`,
`ReleaseStep` / `CancelPendingStep`, `CancelBlockedJob`, `CancelJobExecution` /
`CancelTaskExecution`, and the reclaim operations (`ReclaimStaleAssignedTasks`,
`OfflineStaleWorker`, `OfflineWorker`, `ReclaimTaskAttempt`, and the restart
reclaim inside `RegisterWorker`). None of them consults the transition table (only
`CompleteTaskAttempt` does); each carries its own guard in SQL and writes only
the rows its own `WHERE` still matches (see
[Store invariants](#store-invariants)).

### Auto-retry on worker-reported failure

A worker-reported `failed` status does not route straight to a terminal
state. The scheduler (`internal/scheduler/failure.go`) resolves the effective
[retry policy](configuration.md#retry--failure-limits) (Job → Queue → Farm →
server default) and records the genuine failure via
`store.RecordTaskFailure`, then picks one of three outcomes:

- **Retry.** The task's genuine-failure count is still below its resolved
  `max_attempts` and the job has not hit its `failure_limit` — the attempt
  closes as failed, usage-pool claims are released, and the task re-enters
  `ready` (`store.RequeueTaskForRetry`) stamped with a `retry_after` backoff
  timestamp (`now + retry_delay`). The requeue acts only while the failed
  attempt is still the task's latest, so a reclaim and a new lease landing
  between the two writes are left alone. It does not go through the
  terminal / step-completion path, since the step isn't actually done.
- **Exhausted.** The task's genuine-failure count reaches `max_attempts` with
  no failure limit tripped — the task goes terminal-`failed`, cascading to its
  step and job.
- **Auto-park.** The *job's* cumulative genuine-failure count reaches its
  resolved `failure_limit` — the job is parked first (`store.ParkJob`, sets
  `status=paused` and a `park_reason` like `"failure limit reached (3)"`),
  then the tripping task still goes terminal-`failed` so the step/job
  completion cascade runs normally rather than leaving the job half-running.

**Lost/reclaimed work is separate and uncapped.** A task reclaimed because its
worker went offline (heartbeat timeout or graceful deregister), because its
worker process restarted and registered again, because its worker handed it
back (`failed` flagged `hand_back: worker_shutdown` while stopping, or
`worker_unhealthy` while it judges itself unfit for work), or because it
lingered in `assigned` past the stale-assigned reaper's timeout is returned to
`ready` — it never consumes any of the task's `max_attempts` and never counts
toward the job's `failure_limit` (a hand-back report is routed to
`ReclaimTaskAttempt` before the failure policy is consulted), nor toward the
worker's exclusion from the job. Only the worker sets `hand_back`: a task that
prints `openjd_fail: worker_shutdown` fails like any other, its text the
failure reason. Only a task failure the worker reports
counts, and a hand-back is not one. A rolling restart of the farm's workers
therefore cannot park jobs, and a worker's `worker_shutdown` report and its
deregister end in the same task, claim and counter state whichever the server
applies first (only the closed attempt's `message` differs: `worker shut down`
or `worker went offline`, depending on which landed first).

**A parked job is not stuck forever.** Parking only sets `status=paused`; it
does not force every other task in the job to a terminal state. If the job
still has non-terminal (`pending`/`ready`) tasks elsewhere — the common case,
since a job usually parks with work still in flight — it stays
`paused` until an operator resumes it (`PATCH /api/v1/jobs/{id}` with the
existing resume action), because job completion is still evaluated by "have
all steps reached a terminal state," which stays false while
non-terminal work remains. But if the tripping task was the job's last
non-terminal work, the completion check finalizes the job to `failed`
immediately — a parked job is not exempted from normal completion.

**Un-parking re-arms the failure limit.** Both recovery paths clear the park
state (`store.ResumeJob` for the resume action, the retry reset inside
`store.RetryTasks` for a manual retry): `park_reason` is cleared and the
job's `failed_attempts` is reset to zero — without the reset, the next
genuine failure would compare against the already-tripped counter and
instantly re-park the job. A *manually* paused job (empty `park_reason`)
keeps its accumulated `failed_attempts` across pause/resume, and a manual
pause is never overridden by a task retry.

**Worker exclusions** live in `job_worker_exclusions`, one row per (job, worker)
holding the failures the worker reported for the job's tasks, the worker faults
among them, `first_failed_at` (stamped when the row is created and never moved,
so it dates the worker's current run of failures at the job), and, once the job
has excluded the worker, `excluded_until`, the current cooldown and
`first_excluded_at`. The row is deleted with its job
(`worker_id` has no foreign key, like `task_attempts.worker_id`) and by every
way a worker is removed or re-enabled. `RecordTaskFailure` and
`RecordWorkerFault` count a failure in the transaction that closes its attempt,
so a crash cannot record the failure and lose its count, and a redelivered
report counts nothing. They, `CompleteTaskAttempt` (a success deletes the
pair's row) and `RequeueTaskForRetry` write it inside the transaction that
already holds the job's anchor, so a failure and a success of the same pair
serialize and leave either no row or a row with the failure counted, never a
torn one. They take no worker anchor. A task's retry avoidance
(`tasks.avoid_worker_id`, `avoid_worker_until`) is written by
`RequeueTaskForRetry` under the same job anchor. A report holding a job's
anchor waits on a row another transaction holds, so a write that held one of a
worker's rows and then waited for the job's anchor would deadlock with it. A
re-enable (below), which writes under the job anchors, therefore takes each
job's anchor before it touches the job's rows. A worker's removal
(`DeleteWorkerIfRemovable`; retention's `DeleteOfflineWorkersBefore`, which
locks each candidate's worker row first; and the ephemeral deletes
`DeleteEphemeralWorker`, `DeleteVanishedEphemeralWorker` and
`FinishRetirement`) holds only worker rows while it deletes the worker's rows
and takes no job anchor, so it cannot close that cycle.
Each of them also refuses a worker with a task assigned or running, so no
report writes the worker's exclusion row after it is deleted. Retention needs
the check because a worker can be leased to while offline (see
[Known gaps](#known-gaps)), so going offline does not guarantee it holds no
task.

Quarantine (`AutoDisableWorker`) runs afterwards in its own transaction,
taking the worker row and then the row of the farm of the job whose failure
tripped it, in the global order, so nothing takes a worker anchor while
holding a job anchor. The disable is charged to that one farm
(`workers.disabled_farm_id`, `''` for a job with no farm) and is judged
against that farm's cap alone: the workers still auto-disabled whose disable
was charged to the farm with `disabled_at` inside `worker_quarantine.window`.
Every write that charges a farm holds its row, so concurrent disables cannot
take a farm past its cap (`TestPGRace_AutoDisableSameFarmCap`). A worker with
no farm disabled through farm A's job is lost to every farm but uses only A's
slots. An auto-disable older than the window keeps the worker disabled but no
longer holds a slot. Enabling the worker clears the charge.

**Re-enabling a worker clears its exclusions and avoidance.**
`SetWorkerDisabled` with `disabled = false` deletes the worker's exclusions and clears every
task's avoidance of it in one transaction: after the worker row it reads the
jobs holding an exclusion row of the worker or a task avoiding it, locks their
job rows in id order, the global order, and only then deletes the rows and
clears the avoidance of those jobs, so both are written under their job's
anchor (`TestPGRace_EnableDoesNotDeadlockWithAReportOfTheWorker`). A job that
gains an exclusion row of the worker or a task avoiding it after that read (a
failure the worker reported for a task it held before it was disabled) keeps
the row and the avoidance, as if it had followed the enable. A retry by an operator
(`RetryTasks`) clears the retried tasks' avoidance; retrying a worker's failed
tasks (`RetryTasksAndDependents`) keeps it, so those tasks still avoid that
worker.

**A policy change releases exclusions it no longer supports.** On every
heartbeat-sweep tick, before the unschedulable sweep, `reconcileExclusions`
(`internal/scheduler/exclusionreconcile.go`) lists the unfinished jobs holding
an exclusion row with `excluded_until` set (`ListJobsWithExclusions`, which
reads only the columns the retry policy needs and the fewest failures among
those rows), resolves each job's `worker_failure_limit` through job, queue,
farm and server default (each queue and farm read once per pass), and, unless
the limit is above 0 and no excluded row's failures are below it, calls
`ReleaseJobExclusions` under the job's anchor. A limit of 0 releases every row
of the job and clears the avoidance of every task of the job; a limit above 0
releases the rows whose failures are below it. A release clears
`excluded_until` and keeps the counts, `first_failed_at` and
`first_excluded_at`, so the row still counts toward its worker's quarantine but
excludes nothing and has nothing to probe, and a worker that reaches the limit
again is excluded as if for the first time. Only the limit decides: a changed
cooldown applies to a worker's next first exclusion from the job (a repeat
exclusion after a failed probe doubles the cooldown the row already records,
capped at `worker_failure_max_cooldown`), and a lowered limit excludes no one
until their next failure. A job whose release freed anything has its queue
woken, so the release reaches the lease within one sweep tick.

**Two ready-selection gates support this.** `store.ListReadySteps` and
`store.ListReadyTasksInStep`, which the lease-assignment path reads through,
and `store.ListReadyStepDemand`, the capacity sweep's read, exclude:

1. **Backoff gate** — tasks whose `retry_after` is in the future are skipped
   until the timestamp passes.
2. **Job-status gate** — tasks belonging to a `paused` or terminal
   (`completed`/`failed`/`canceled`) job are skipped.

`ListReadySteps` and `ListReadyTasksInStep` also take the requesting worker's
ID and apply the worker filters in SQL, before the page's limit: a step of a job
that has excluded the worker (an unexpired `job_worker_exclusions` row) is not
returned, and a task that avoids the worker until a later time is not
returned, so excluded work never fills a page and hides the work behind it. A
job whose exclusion of the worker has ended (a probe) stays visible; the lease
walk gives the worker one task of it per lease, and none while a probe task of
that job is already assigned or running. The probes are read
(`ListProbingJobs`) only once one of the worker's exclusions can have ended:
the scheduler keeps, per worker and in memory, the earliest `excluded_until`
still ahead that the last read returned, lowers it on every exclusion it
writes, and forgets it after a failure write that returned an error or a
retry that reopens a finished job. A worker it holds no time for (after a
restart or a change of leader) is read.

The job-status gate is defense-in-depth, checked again by the lease walk
and, decisively, inside `store.LeaseTask`, whose guarded
`ready` → `assigned` write applies the same predicate as the list (backoff
elapsed, queue unpaused, job neither paused nor terminal), so a job paused
between the list and the lease leaves its task unleased. The gate applies to
both manually paused and auto-parked jobs: without it, the `ready` tasks of a
job paused via the REST API would still be leased and run.

A paused **queue** leases nothing either: its `ready` tasks fail the same
`LeaseTask` predicate, and a worker's request on it parks as an idle one does.
`POST /queues/{id}/pause` and `POST /queues/{id}/resume` write only the flag
(`store.SetQueuePaused`), and resume wakes the parked requests through
`Scheduler.WakeQueue`, so they are leased the queue's work at once. A
`PUT /queues/{id}` that clears the flag does not wake: its work is leased when
the next heartbeat sweep wakes every queue with leasable work, or when a parked
request's `leaseHoldTimeout` (30 s) runs out.

`failed` and `canceled` tasks can also be retried manually — individually via
`POST /api/v1/tasks/{id}/retry` or in bulk via `POST /api/v1/jobs/{id}/retry`.
On retry the task resets to `pending`, and its step and the job also reset to
`pending` when they were terminal; the scheduler's step-dependency propagation
then re-gates `pending`→`ready`, so tasks whose step dependencies are already
met land in `ready` immediately. The exception is a task whose step is still
`ready` (a sibling is in flight, so the step is not reset and nothing would
release the task from `pending`): it is revived straight to `ready`. A manual
retry also resets the task's and job's genuine-failure counters, independent of the automatic retry policy
above, and clears the task's `failure_reason` — both the automatic and manual
retry paths above leave a fresh task with no stale reason attached. See
[Durable failure reason](#5-status-ingestion) for how `failure_reason` is set
in the first place.

---

## Store layout

`internal/store` defines the `Store` interface. `internal/store/sqlstore`
implements it: every store method's SQL lives there, written once with `?`
placeholders. A `Dialect` supplies what differs between databases:
placeholder rewriting (`Rebind`), error classes (`Classify`), anchor locking
(`LockAnchors`, with a `LockMode` per anchor, and `ForUpdate` for other row
locks), time and boolean binding (`BindTime`, `BindBool`), and
case-insensitive matching (`CIEqual`, `CILike`). Two packages open a database and supply its dialect:

- `internal/store/sqlite` opens SQLite (the write and read pools, PRAGMAs,
  migrations), takes the single-server lock file, runs WAL checkpointing, and
  backs up with `VACUUM INTO`.
- `internal/store/postgres` opens PostgreSQL (a write pool of
  `store.postgres.max_conns` connections and a read pool of
  `store.postgres.read_max_conns`, both over
  `pgx`, with READ COMMITTED pinned on every connection), takes the
  single-server advisory lock, migrates, and backs up with `pg_dump`.

Both implement `Ping` on their read pool. `internal/store/backend` is the
factory the server and the CLIs call: it opens whichever store `store.driver`
names and returns it as a `Backend` (`store.Store` plus `Ping` and `Backup`);
the SQLite checkpointer is reached through an optional interface that only the
SQLite store implements. `internal/store/fake` is the in-memory implementation
that tests inject.

Each backend has its own migration set, applied through a goose provider (not
goose's package-level state, which would race between two stores in one
process). SQLite's is `internal/store/migrations/*.sql`, `00001` onwards.
PostgreSQL's is `internal/store/migrations/postgres/*.sql`, which starts at
`00037_baseline.sql`: the schema SQLite reaches at `00037`, written natively,
so version N is the same schema on both. Every later schema change ships as a
pair of files with the same version, and `TestSchemaParity` fails when the two
backends' newest versions, tables, columns (names, order, types and
nullability), indexes or foreign keys differ. Migrations are forward-only: there is no
`migrate down`, and a binary refuses a database whose version is above the
newest migration it embeds (`migrations.CheckVersion` against
`migrations.MaxVersion`, run in `sqlite.Open` and `postgres.Open` whether or
not they migrate, and by `migrate up`, `restore` and `store copy`). `backup`
does not check, so it can back up a database a newer binary migrated; rolling
back means restoring the backup taken before the upgrade with the older
binary.

### Two backends

**SQLite** has one writer. The write pool is a single connection, so every
write transaction runs alone and sees everything committed before it.
`LockAnchors` is a no-op, and no transaction is ever aborted for a conflict, so
nothing is retried.

**PostgreSQL** has many writers: up to `store.postgres.max_conns` write
transactions run at once, each at READ COMMITTED (pinned per connection
through the `default_transaction_isolation` runtime parameter, whatever the
server's default). The rules in [Store invariants](#store-invariants) hold
there because:

- every guarded `UPDATE` re-checks its predicate against the row it locks, and
  each statement takes a fresh snapshot;
- every operation whose decision reads *other* rows first locks its anchor rows
  ([Anchor rows](#anchor-rows)), in one global order ([Lock
  order](#lock-order));
- a transaction PostgreSQL aborts for a serialization failure (`40001`) or a
  deadlock (`40P01`) is run again from the start, up to 5 attempts in all, with
  a jittered 5–50 ms pause between them. Each retry is logged at Debug with the
  operation and the error, which carries the SQLSTATE. When the attempts run
  out, the caller gets the error as it gets any store error (an HTTP 500, or a
  Nak). Every transaction body must be safe to re-run: one that produces a
  value returns it through `inTxValue` rather than setting a variable outside
  the body. `make test-postgres` checks this by running the store packages a
  second time with every transaction rehearsed once and rolled back
  (`SQI_TEST_PG_FORCE_TX_RETRY=1`).

The PostgreSQL schema is SQLite's, with these differences:

- **Text.** Every text column is `TEXT COLLATE "C"`, so ordering is byte order,
  the same as SQLite's `BINARY`, whatever the database's locale. The database
  can be created with any locale.
- **Timestamps.** Every timestamp column has the `ts` domain: `TEXT COLLATE
  "C"` with a `CHECK` that admits only the store's 30-character form
  (`YYYY-MM-DDTHH:MM:SS.nnnnnnnnnZ`), so text order stays time order, and a
  write in any other form fails.
- **Case-insensitive names.** The `COLLATE NOCASE` uniques on SQLite
  (`users.username`, `products.name`, `usage_pools.name`) are unique indexes on
  `lower(col)`. Under `COLLATE "C"`, `lower()` folds ASCII only, as `NOCASE`
  does, so the same names collide on both backends. The store looks up
  `users.username` and `products.name` through `lower()` (`Dialect.CIEqual`)
  and lists them ordered by `lower(col), col`, so lookups and listings ignore
  ASCII case on both backends.
- **Integers and flags.** Every integer column that is not a flag is
  `BIGINT`, since SQLite's integers and the store's values are 64-bit. The
  flags (`paused`, `disabled`, `enabled`, `ephemeral`, `dependency_hold`),
  `INTEGER` on SQLite, are `BOOLEAN NOT NULL
  DEFAULT false`.
- **No data repairs.** SQLite's repair migrations (`00031`, `00033`, `00035`,
  `00037`) fix rows older releases wrote; a PostgreSQL database starts empty
  at `00037` and has none to fix.

**One server per database.** On SQLite the server takes an exclusive,
non-blocking OS lock (`internal/fslock`: `flock` on POSIX, `LockFileEx` on
Windows) on `<sqlite_path>.lock` before it opens the database, and releases it
in `Close`. `sqlite.LockPath` names the lock after the database file itself,
symlinks resolved (a dangling link is followed to the file SQLite would create
through it), so two names for one database cannot give two servers a lock
each, though a hard link can. The server (`openStore`) and the CLI (`target`,
`store copy`) also resolve the configured path once with `sqlite.ResolvePath`,
so every consumer works on that one file: restore moves aside and replaces
the file itself rather than a link to it, and SQLite on Windows, which names
the `-wal` and `-shm` after the name it is given, sees one set of them. A
`file:` URI is refused as a database path (`config.SQLitePathIsURI`), because
backup, restore and store copy read the path as a file. The lock file is
created owner-only and never deleted; the OS drops the lock when the process
exits, so a crash leaves nothing stale. A second holder fails with `another
sqi-server is using <resolved path> (lock file <resolved path>.lock is held);
stop it first`. On a network filesystem the lock is only as good as that
filesystem's lock emulation.

On PostgreSQL the server takes the advisory lock `0x7371692d73727672` (the
bytes spell `sqi-srvr`) with `pg_try_advisory_lock`, on a connection it takes
out of the write pool and holds for its whole life, so `max_conns: 16` leaves
15 connections for work. If another server holds the lock, start-up fails:

```
another sqi-server, or a command that needs the database alone (migrate up, restore, store copy), is already using this database (PostgreSQL advisory lock 0x7371692d73727672 is held); stop it first. Servers can share a database only when high availability is enabled on all of them
```

Advisory locks are per database, so servers on different databases of one
PostgreSQL cluster do not collide. On both backends, `migrate up`, `restore`
and `store copy` take the same lock (`store copy` the SQLite lock on its
source and the advisory lock on its target), hold it for their whole run, and
open the store without taking it again, so they refuse to run beside a
server. `migrate status`, `backup` and the `worker` credential commands do
not: a backup or a worker-credential change against a running server is
legitimate. The server pings the lock's connection every 30 s. If
that connection is lost, so is the lock: the server logs it at Error and keeps
running, because exiting would turn a network blip into an outage. In that
window a second server could start on the same database.

Servers with `ha.enabled` share a PostgreSQL database instead (see
[High availability](#high-availability)). They take the same advisory lock
shared, so they coexist with each other and exclude a server without HA and
the commands above, which take it exclusive. An HA server asks for it
exclusive first, migrates if it got it (no other server is running), and then
takes it shared before dropping the exclusive lock; otherwise it joins the
shared holders, waiting up to 30 s while a session holds it exclusive, and
refuses to join if the schema is behind it
(`postgres.ErrSchemaBehindWithOtherServers`). Its sessions set
`idle_in_transaction_session_timeout` to `ha.lease_ttl / 3` and
`client_connection_check_interval` to 1 s, so a frozen leader's open
transaction cannot hold row locks the next leader waits on. A server without
HA sets neither.

---

## Store invariants

Five rules hold across the store's rows. Each is enforced by one store
operation: the scheduler and the REST handlers never assemble one out of
several store calls, because a decision made on one call's answer can be stale
by the time the next call writes. They are written down here because the
PostgreSQL store, which has genuinely concurrent writers, upholds them with row
locks, where SQLite gets most of them from its single write connection (see
[Two backends](#two-backends)).

- **I1. No blind status writes.** Every status change states its precondition
  in its own `WHERE`. Zero rows affected means the world moved on: the
  operation reports a typed no-op (or `store.ErrConflict` where the API needs
  one, such as a pause of a job that has finished) and never overwrites. Task
  status follows the same rule: writing a task's current status is a
  no-op, not an error, and a task status write driven by a worker report is a
  compare-and-set on the status read in the same transaction.
- **I2. A set-returning operation returns exactly the rows it changed.** It
  uses `UPDATE … RETURNING`. Where the caller needs the *pre*-update value,
  which SQLite's `RETURNING` cannot report (a job cancel clears the worker it
  must then signal), the transaction keeps a `SELECT` and takes its anchor lock
  before it.
- **I3. An active usage claim exists if and only if its attempt is open.**
  Whatever closes an attempt releases its claims in the same transaction: a
  terminal report (`CompleteTaskAttempt`), a recorded failure
  (`RecordTaskFailure`), a cancel (`CancelJobExecution`, `CancelTaskExecution`),
  a reap (`ReclaimStaleAssignedTasks`), a shutdown reclaim
  (`ReclaimTaskAttempt`) and an offline or restart reclaim
  (`OfflineStaleWorker`, `OfflineWorker`, `RegisterWorker`). A claim is inserted only by
  `LeaseTask`, in the transaction that assigns the task and opens the attempt,
  and a lease that does not complete writes nothing at all, so there is no
  rollback path to leak from.
- **I4. A derived decision is made inside the statement that writes it.** Step
  and job finalization (`FinalizeStep`, `FinalizeJob`), blocked-job release
  (`ReleaseBlockedJob`), the step-failure cascade (`CancelPendingStep`, which
  re-checks that an upstream step is failed or canceled), stalled-job demotion
  (`DemoteStalledJobs`) and the last-admin guard (`UpdateUserKeepingAdmin`, `DeleteUser`) compute their
  condition in the `UPDATE` or `DELETE` itself and report what they decided;
  `FinalizeStep`, which runs for every terminal report, answers its check of the step's tasks from the
  `tasks (step_id, status)` index (migration `00032`) rather than the task rows.
- **I5. A capacity check and its write are atomic.** `LeaseTask` re-checks the
  queue's and the farm's `max_concurrent_tasks` and each usage pool's
  `max_concurrent` at write time, against values read in its own transaction
  under the rows' locks.
  The scheduler's earlier checks (the lease walk's refusals, `WorkerEligible`) are cheap
  filters, not the decision.

Single-row rules are guarded the same way: `SetTaskUnschedulableReason` writes
only while the task is `ready` (otherwise a no-op), `PauseJob` only while the job is `pending` or `running`, and
`DeleteWorkerIfRemovable` only while the worker is still removable and holds
no task: the in-flight check (no task `assigned` or `running` on the worker)
is part of the `DELETE` statement itself.

### Anchor rows

Under READ COMMITTED, I1 and I2 hold as written, because a guarded single-row
`UPDATE` re-checks its predicate against the row it locks. I3, I4 and I5 do
not: their conditions read *other* rows. Each operation that guards one of them
therefore names **anchor rows** to lock before it reads, by calling
`Dialect.LockAnchors` (`internal/store/sqlstore/dialect.go`). Each anchor
carries a lock mode: `LockUpdate`, `LockShare` or `LockNoKeyUpdate`.
A missing anchor row locks nothing and is not an error: the operation's own
guarded statements decide what its absence means.

**On SQLite the dialect's `LockAnchors` is a no-op, and I3–I5 hold because the
single write connection serializes every write transaction.** On PostgreSQL
the dialect locks the rows in the order given, with one `SELECT 1 FROM <table>
WHERE id … ORDER BY id FOR …` per run of anchors on one table in one mode:
`FOR UPDATE` (`LockUpdate`), `FOR SHARE` (`LockShare`) or `FOR NO KEY UPDATE`
(`LockNoKeyUpdate`). Job, worker and user anchors are `LockUpdate` unless
marked shared. Queue, farm and usage-pool anchors are `LockNoKeyUpdate`.
That mode conflicts with itself and with an `UPDATE` or `DELETE` of the row,
so two leases on one capped row serialize (which makes I5's count and write
atomic; `TestPGRace_PoolCapHoldsUnderConcurrentLeases`
covers pools) and a cap change waits for a lease in flight. It does not
conflict with the `FOR KEY SHARE` lock a foreign-key check takes, so inserting
a job into the queue and farm and leasing from them never wait for each other.
The anchors each operation takes:

| Operation | Anchor rows, in lock order | Notes |
|---|---|---|
| `LeaseTask` | the requesting worker's row (shared), the task's job row (shared), the queue row (only if it has a cap), the farm row (only if it has a cap); then, after the guarded task write and the queue and farm re-counts, each requested usage-pool row, sorted by id; the queue, farm and pool rows `FOR NO KEY UPDATE` | A scope read before the locks names the anchors and says which caps exist. The pool rows are locked only once the lease holds its task, so a lease that lost its task to another walk is refused at the task row and never queues on a pool row. A lease waiting for a pool row holds no task row but its own, and besides leases only a pool's `UPDATE` or `DELETE` holds a pool row, waiting while it does only on other pool writes or on claim rows, none of which waits on a row a lease holds; so this adds no lock cycle. A transaction that locked a pool row and then waited on a task, job, worker, queue or farm row would add one. Under the locks the lease refuses a worker that is now disabled, retiring or asleep, and re-reads the job's queue and farm and their caps: if the job moved to another queue or farm meanwhile the lease is `Lost` (its anchors and counts would be for the old rows), and otherwise the caps it enforces are the re-read ones. See [Lock order](#lock-order) for why the worker and job rows are shared. |
| `CompleteTaskAttempt`, `RecordTaskFailure`, `RecordWorkerFault` | the task's job row | They also write the pair's `job_worker_exclusions` row, which needs no anchor of its own (see below). |
| `ReleaseJobExclusions` | the job row | With a limit of 0 it also clears the avoidance of the job's tasks, which is written under the same anchor. |
| `RecordAttemptPeakMemory` | the task's job row | The job's highest peak is compared and raised under it. |
| `StartTaskAttempt`, `ReclaimTaskAttempt` | the task's job row | No task-row lock is needed for the latest-attempt check: a lease holds the job row shared, so no lease commits between the check and the write. `ReclaimTaskAttempt` takes no worker row: it neither reads nor writes one. |
| `RequeueTaskForRetry` | the task's job row | As above: the guarded `UPDATE`'s latest-attempt check runs under it. |
| `CancelJobExecution`, `CancelTaskExecution` | the job row (the task's job, for a single task) | A lease holds the job row shared, so none commits between the `SELECT` of the tasks to report and the cancel's `UPDATE`: the reported set is exact. `CancelJobExecution` writes the job's steps after the tasks, attempts and claims, and the job row itself last; the step write touches only `steps`, which no lease or report writes, and the job row is the anchor this transaction already holds, so neither adds a lock-order inversion. |
| `RetryTasks`, `RetryTasksAndDependents` | the job row | `RetryTasks` clears the retried tasks' avoidance; `RetryTasksAndDependents` keeps it. |
| `UpdateJob`, `CancelJobStatus`, `ParkJob`, `ResumeJob`, `PromoteJobRunning`, `PauseJob` | the job row | Each is one guarded `UPDATE` of the job row, which needs no anchor for its own guard; the anchor orders its `updated_at` stamp against the job's other writers (see the note on `updated_at` below the table). |
| `FinalizeStep`, `FinalizeJob` | the job row (the step's job, for a step) | The current status, reported when the step or job was already terminal, is read under the lock. |
| `ReleaseStep`, `CancelPendingStep` | the step's job row | |
| `ReleaseBlockedJob`, `CancelBlockedJob` | the job row, then each upstream job row sorted by id, shared | |
| `CreateJobSubmission` (dependency re-check) | each upstream job row, sorted by id, shared | |
| `DeleteJob` | the job row, then (not an anchor) each of the job's tasks that has an attempt, `FOR UPDATE` | The task locks hold off a log append, whose foreign-key check takes `FOR KEY SHARE` on its task row; see [What the anchors leave open](#what-the-anchors-leave-open). As a backstop the cascade is retried on a foreign-key violation (`23503`) or a deadlock (`40P01`). |
| `DeleteTerminalJobsBefore` (retention) | each candidate's job row, one job per transaction, candidates sorted by id, then that job's tasks as for `DeleteJob` | The candidates are read unlocked; each job is deleted only if its eligibility, re-checked under its lock, still holds. A job that no longer qualifies (a retry revived it) is skipped. The cascade is retried as for `DeleteJob`. On an error the result lists the jobs already deleted. |
| `ReclaimStaleAssignedTasks` | per batch of up to 500 candidates, the batch's job rows sorted by id, taken before the `UPDATE` | The candidates are read unlocked, then each batch runs `UPDATE … RETURNING` re-guarded on the candidate ids, `status = 'assigned'` and the cutoff, so no task row is locked before its job row. A candidate in the `skip` set (the tasks a status report waiting to be applied again names) is dropped before the batches. Each batch commits on its own; on an error the result lists the tasks earlier batches reclaimed. |
| `DemoteStalledJobs` | each candidate's job row, one job per transaction, in id order | The candidates are read unlocked; each job is demoted only if the stalled predicate, re-run under its lock, still holds. A lease in flight holds the job row shared, so it is waited for and the task it assigned is seen. On an error the result lists the jobs already demoted. |
| `OfflineStaleWorker`, `OfflineWorker` | the worker row, then the job row of each of the worker's assigned or running tasks, sorted by id | A lease holds the worker row shared, so the offline transition waits for a lease in flight and reclaims what it committed. |
| `RegisterWorker` | the worker row, then, only when the registration is from a new process, the job row of each of the worker's assigned or running tasks, sorted by id | `offlineWorker`'s order. |
| `SetWorkerDisabled` (enabling) | the worker row, then the job row of each job with an exclusion row of the worker or a task avoiding it, sorted by id | The jobs are read after the worker row is held. The worker's exclusion rows are deleted and its avoidance cleared only for the jobs locked, after their rows are held, so a failure or success the worker reports (which holds its job's row while it writes the job's exclusion row) never waits on a row the enable holds while the enable waits on the job's. |
| `AutoDisableWorker` | the worker row, then the farm row of the job whose failure tripped it | The farm's held count and the disable run under the farm row, which every write that charges a disable to that farm holds. |
| `ClaimFarmFailureAlert` | the farm row | Two servers' trips cannot both claim one reason refresh. |
| `BeginRetirement` | the worker row | A lease holds the worker row shared and re-checks the power state under it, so the two serialize: a lease that committed first holds a task the in-flight condition sees, and one that waits sees the worker `retiring` and is `Lost`. Pinned in both orders by `TestPGRace_LeaseVersusBeginRetirement`. |
| `FinishRetirement`, `AbortRetirement` | the worker row | `FinishRetirement` puts the member to sleep and offline, then deletes an ephemeral one with the same statement and credential revoke as `DeleteEphemeralWorker`, in the same transaction. |
| `MarkWaking` | each named worker row, sorted by id | |
| `FailWakes`, `ExpireRetirements` | each candidate's worker row, sorted by id | The candidates are read unlocked; the `UPDATE` re-checks the group, the power state and the cutoff under the locks, so a candidate that changed meanwhile is skipped. |
| `DeleteWorkerIfRemovable` | the worker row | The `DELETE` carries the whole rule (offline, no task assigned or running), and the worker's exclusion rows are deleted in the same transaction. A lease holds the worker row shared, so one that committed first holds a task the in-flight condition sees, and the worker is kept (`ErrConflict`). Pinned by `TestDeleteWorkerIfRemovable_RefusesAWorkerWithWorkInFlight`. |
| `DeleteEphemeralWorker`, `DeleteVanishedEphemeralWorker` | the worker row | The `DELETE` carries the whole rule (ephemeral, offline, no task assigned or running; the vanished delete adds not disabled and last seen before the cutoff). The credential revoke and the exclusion rows go in the same transaction, only when the worker was deleted. A lease holds the worker row shared, so one that committed first holds a task the in-flight condition sees, and the worker is kept. Both share one `WHERE`, whose in-flight condition `TestParity_DeleteEphemeralWorker` pins; `TestParity_DeleteVanishedEphemeralWorker` pins the vanished delete's own conditions. |
| `DeleteOfflineWorkersBefore` (retention) | each candidate's worker row, sorted by id | The candidates are read unlocked; the `DELETE` re-checks the rule, the in-flight condition included, under the locks. A lease holds the worker row shared, so a lease that is writing a task to a candidate commits before the `DELETE` reads the tasks, and the worker is kept. Pinned by `TestRace_OfflineWorkerDeleteKeepsAWorkerALeaseIsWriting`. |
| `UpdateUserKeepingAdmin`, `DeleteUser` (last-admin guard) | every enabled admin's user row, sorted by id | The admin set is read before the locks; the guard in the statement re-counts the enabled admins after them. An account promoted to admin in between is not locked, but a promotion only adds admins, so it cannot make the guard pass wrongly. |

**A job's `updated_at` strictly increases.** Most job writes take `now` from
their caller before the transaction starts, so a write that commits later could
otherwise store an earlier stamp than the one it follows. Every statement that
writes `jobs.updated_at` binds the value `stampJobTx`
(`internal/store/sqlstore/jobstamp.go`) returns: the caller's `now`, or the
stored stamp plus one nanosecond when `now` is not after it. It reads the
stored stamp under the job's anchor held exclusively, and refuses to run
without it (`errJobNotAnchored`), so the stamps of one job follow its commit
order. `completed_at` and `started_at` keep the caller's `now`; `SetJobNote`
does not touch `updated_at`. The fake store applies the same rule.
`TestJobStamp_EveryWriteIncreases` drives every such write, and
`TestJobStamp_CoversEveryJobStampStatement` fails when a statement that writes
the column is missing from it.

### Lock order

Every operation takes the anchors it needs in one global order:

> worker → jobs, sorted by id → queue → farm → usage pools, sorted by id →
> users, sorted by id

Rows of one table are locked in id order, and a table is never locked after a
table later in the list, so two transactions whose anchors overlap take them in
the same order and do not deadlock on them. The one exception is the
blocked-job operations: `ReleaseBlockedJob` and `CancelBlockedJob` lock their
own job exclusively first, then its upstream jobs shared, and their own job can
sort after an upstream, so such a transaction can deadlock with another that
locks the same jobs in id order. PostgreSQL detects the deadlock and aborts one
of the two with `40P01`, which the store retries like any aborted transaction
(see [Two backends](#two-backends)). The same holds for locks PostgreSQL takes
implicitly, outside this order (the row an `UPDATE` writes, the referenced row
a foreign key checks).

The store enforces the anchor order on both backends: a transaction that locks
a table out of order, or rows of one table and mode out of id order, is
refused before the lock is taken (`lockOrder.check` in
`internal/store/sqlstore/anchor.go`), so an inversion fails the SQLite tests
too. Task rows locked outside the anchors (a delete's `lockJobLoggedTasksTx`,
the row a lease's `UPDATE` writes) are not part of this check.

**Labels are not an anchor.** A transaction that names labels (a job
submission, setting a job's labels or a product's default labels) looks them up
by name and, on PostgreSQL, locks the rows it finds
`FOR SHARE` (`resolveLabelNamesTx` in `internal/store/sqlstore/label.go`), so
a label delete waits for it and it never links a label a delete has removed
(SQLite's single writer needs no row lock).
Nothing that holds a label row lock (that lookup, a label update or delete)
then waits for a worker, job, queue, farm, usage-pool or user row: a label
delete cascades only into `job_labels` and `product_labels`. So the lookup may
run while any anchors are held, and no anchor is taken after it.
`SetJobLabels` locks the job's anchor first. `CreateJobSubmission` checks its
labels unlocked before its first step insert and locks them only after its
locked upstream check, its last anchor lock, so the label locks are held just
until the commit.
`SetProductLabels` first takes a transaction-scoped lock on the product's
key (`Dialect.LockKey`, a two-key advisory lock on PostgreSQL), since a
product's defaults have no row to lock; that lock is taken before any label
row lock, and nothing that holds a label lock takes it, so there is no cycle.

**The lease takes the worker and job rows shared.** Concurrent leases of one
job, or for one worker, do not wait on each other for those rows. Every
operation that holds either row `FOR UPDATE` and a lease in flight wait for
each other: a cancel, a completion or any other job-anchored writer on the same
job, and an offline or restart reclaim of the same worker. That makes the
cancel's reported set exact, the latest-attempt checks sound, the offline
reclaim complete and demotion safe. The cost: job-row writers serialize briefly
with leases on the same job, a write to a worker row (such as a heartbeat)
waits briefly for that worker's lease in flight, and a row share-locked by more
than one transaction costs PostgreSQL multixact bookkeeping.

### Statement order

Inside these transactions the order of the statements matters on PostgreSQL.
Every operation that cancels or reclaims tasks writes
the task rows first, and only then closes their attempts and releases
their claims: `CancelJobExecution`, `CancelTaskExecution`,
`ReclaimStaleAssignedTasks`, `ReclaimTaskAttempt`, `OfflineStaleWorker`,
`OfflineWorker` and the restart reclaim inside `RegisterWorker`. A
concurrent writer already holding one of those task rows then makes the task
`UPDATE` wait, and once that writer commits, READ COMMITTED gives the later
statements a fresh snapshot, so they see the attempt and claims it wrote.
Closing attempts first would miss an attempt a lease created in between, or
let a worker's report move a task after its attempt had been closed.

Whether an in-flight writer is waited for depends on the predicate. The
`UPDATE` waits only when its predicate matches the row as that writer found
it. A cancel matches any non-terminal task, so it waits for a lease moving the
task from `ready` to `assigned` and then cancels what the lease committed. The
reaper (`status = 'assigned'`, assigned before the cutoff) and the offline
reclaim (the worker's `assigned` or `running` tasks) do not match a `ready`
row, so they skip a task a lease is moving out of `ready` rather than wait
for it; what they wait for is a worker's report on a task they do match.

`CompleteTaskAttempt` and `RecordTaskFailure` run the other way round (close
the attempt, release its claims, then move the task; `CompleteTaskAttempt`
first checks that the attempt is still the task's latest and refuses the move
when it is not), so the claims are freed even when the task move is refused.
The two orders coexist only because these
operations lock the task's job row first, so they cannot interleave on the same
job; the reaper locks its candidates' job rows too, before its `UPDATE`.
`LeaseTask` writes its task row before any count, so that row lock orders it
against a cancel of the same task and every count after it includes the task
itself; it inserts the attempt before the claims that reference it.

### What the anchors leave open

None of the following can happen on SQLite, where the single write connection
serializes every writer. On PostgreSQL they remain open:

- **A log line that races a job delete is lost.** `CreateTaskLog` runs
  without a transaction and takes no anchor. `DeleteJob` and retention lock,
  after the job row, each of the job's tasks that has an attempt `FOR UPDATE`
  before the cascade (claims, logs, attempts, tasks, steps, dependency edges,
  then the job row). A log insert's foreign-key check takes `FOR KEY SHARE` on
  its task row, so an append arriving after that waits for the delete and then
  fails on the foreign key; one already past the check commits first and the
  cascade deletes its row (`TestPGRace_DeleteJobHoldsOffALogThatRaced`). The
  task rows are locked rather than the attempt rows because an insert checks
  its task before its attempt: holding the attempts would let an insert hold
  its task while waiting, and the cascade's delete of the tasks would deadlock
  with it. As a backstop both operations retry the cascade on a foreign-key
  violation (`23503`) or a deadlock (`40P01`), within the usual 5-attempt
  bound; inside them a `23503` is retried rather than reported as
  `store.ErrConflict`. The log ingest consumer logs the failed insert at Warn,
  Naks the message, and discards the redelivery once it finds no attempt.
- **A queue or farm read as uncapped stays unanchored.** The lease locks the
  queue and farm rows only when the scope read found a cap. A cap set
  concurrently on one read as uncapped orders after the lease, as if the lease
  had committed first. Setting a cap never evicts running work, so this does
  not violate I5.
- **One server per database.** The anchors make concurrent *transactions*
  safe, not concurrent *servers*: each scheduler keeps in-memory state (its
  parked lease requests and its caches) that assumes it is the only one. The
  advisory lock refuses a second server, but if the connection holding it
  drops, the lock goes with it: the server logs that at Error and keeps
  running, and a second server could then start on the same database (see
  [Two backends](#two-backends)).

### Operator-visible behavior

The server treats reports, registrations and cancels as follows.

- A worker's late, echoed or redelivered report never rewrites an attempt that
  is already closed, whether the server closed it (a cancel, a reap, an
  offline reclaim) or an earlier delivery of the same report did. The attempt
  keeps the `status`, `ended_at` and `message` it was closed with, and its
  `exit_code` and `session_id` are not overwritten either. A report the state
  machine refuses still releases the attempt's usage claims, and the consumer
  acks it.
- A worker's late terminal report for an attempt that is not the task's
  latest (the attempt was reaped or its worker taken offline, and the task was
  leased again) is refused and acked the same way. It still closes that
  attempt and releases its claims, but it does not end the task under the new
  lease.
- A submission with `depends_on` whose upstream job fails, is canceled or is
  deleted between the server's dependency check and the write is rejected
  with 422, as one whose upstream had already ended that way is. The message
  is the same in both cases (`openjd: submit: depends_on job "<id>" already
  terminated unsuccessfully (<status>)` or `openjd: submit: depends_on job
  "<id>" not found`).
- `SetTaskUnschedulableReason` on a task that is not `ready` is a no-op, not
  an error, so a task leased while the unschedulable sweep was deciding is
  never stamped. It reports `written=false`, and the sweep sends no task event
  for it.
- Canceling a job's last open task, canceling a job, and retrying a failed
  task while a sibling is still in flight (its step is `ready`) all finish the
  step and job, and `RetryJob` after a cancel runs the tasks again (see
  Cancellation above).
- **A worker's queue affinity is a list.** `workers.queue_ids` is a JSON array
  of the queue IDs the worker registered (`'[]'` for every queue in its farm),
  replaced by each registration. It has no foreign key: an ID whose queue is
  deleted, or never existed, stays in the list and matches no job, so a worker
  can lose queues but never gain every queue. The registration handler logs a
  warning for such an ID, and for a queue in another farm.
- **Disabled is a flag, not a status.** `workers.status` is liveness only
  (`online`/`offline`), written by registration, deregistration and the
  heartbeat sweep; `workers.disabled` is written by the enable/disable
  endpoints (`SetWorkerDisabled`) and by quarantine (`AutoDisableWorker`). The API, the `status` filter and the
  worker gauge report the effective status (`disabled` while the flag is set);
  offline-worker retention never deletes a disabled worker.
- A disabled worker finishes the tasks it holds and is leased nothing new:
  its lease requests are parked for `leaseHoldTimeout` (30 s), as an idle
  worker's are, and answered with an empty batch, so a worker left disabled for
  days neither spins its request loop nor polls about once a second per queue.
  Enabling it (`POST /workers/{id}/enable`) wakes the parked requests through
  `Scheduler.WakeWorker`, and the woken request is leased work at once. Because
  no liveness write touches the flag, it stays disabled across reconnects,
  restarts and a graceful deregister. If it dies, the heartbeat sweep takes it
  offline and reclaims its tasks like any other worker, and it stays disabled.
  A worker is removable when it is offline, disabled or not;
  `DELETE /workers/{id}` also refuses a worker that still holds an assigned or
  running task with the same 409 as any worker that is not removable.
- With broker authentication on, a worker whose credential was revoked through
  `Server.RevokeWorker` (`DELETE /workers/{id}/credential`, or deleting the
  worker) is leased nothing new, its requests parked like a disabled worker's.
  `Scheduler.NoteWorkerRevoked` records it before the broker disconnect, and
  `leaseAfterPark` checks the record, so a request the worker parked before the
  revoke is not served to the closed connection. The record is held in memory
  by the leading server and ends when the worker registers with an active
  credential, which wakes any request it has held; a restart or failover
  forgets it (see [Revocation](auth.md#revocation-two-paths-deliberately-distinct)).
- A worker process that restarts within the heartbeat timeout does not leave
  its previous process's tasks `running`. Each worker process sends a random
  `instance_id` in every registration (optional: a worker that sends none is
  treated as having no instance). When the stored one is non-empty and differs
  from a non-empty incoming one, the registration transaction reclaims the
  worker's assigned and running tasks. A worker upgraded by `kill -9` or a
  crash (so no deregister) is reclaimed this way when it registers again;
  an orderly SIGTERM stop deregisters, and the deregister reclaims its tasks,
  so drain or stop workers gracefully before upgrading them. The lease request
  carries the same optional `instance_id`, and the scheduler refuses to serve a
  request whose instance differs from the stored non-empty one until the
  registration has landed (the registration travels through JetStream, the
  lease is core NATS request/reply, so a restarted process can ask for work
  first, and a task leased to it before its registration landed would be
  reclaimed by that registration while the process runs it). The refusal is
  held for `leaseRefusalDelay` (1 s), about as long as a registration takes to
  land.
- Heartbeats carry the same optional `instance_id`, and one from another
  process than the registered one (both non-empty and different) is acked and
  otherwise ignored: `UpdateWorkerHeartbeat` writes nothing and reports
  `OtherInstance`, so it neither refreshes the row's liveness nor overwrites
  its health reason, and its attempt list never feeds the reconciler's
  reclaim, which would take the registered process's tasks. It feeds only the
  cancel resend (`reconciler.recordOther`): a closed attempt that process
  still reports is canceled, by attempt ID, on the worker's cancel subject.
  The row's `last_heartbeat_at` is therefore the registered process's own,
  which is what lets the lease refusal say why another process is refused:
  - the row is offline (the heartbeat sweep found the registered process
    silent): `not_registered`, and the worker registers again. This is how a
    restarted worker whose own registration was lost recovers, within about
    `heartbeat_timeout` plus the worker's 30 s re-register interval.
  - the row is online, the registered process has heartbeated since this
    process's first refusal, and this process has been refused for at least
    `heartbeat_timeout`: `worker_id_in_use`. Two live processes share the
    worker ID; the refused one logs an Error asking for a `worker.data_dir` of
    its own. A heartbeat's `last_heartbeat_at` is the broker's stamp of when it
    was sent, so a dead process's heartbeats are never later than its
    successor's first refusal, however late they are applied. Two rarer
    writes can still produce a transient false `worker_id_in_use` after a
    restart, cleared once the sweep takes the dead row offline: a registration
    of the dead process applied late (a registration stamps
    `last_heartbeat_at` with the server's receipt time), and a successor
    that sends no `instance_id`, whose heartbeats then match the dead row
    and are recorded on it.
  - otherwise no reason: a restart whose registration is still landing.

  Only the start of each process's run of refusals is in memory (pruned by the
  sweep once a process stops asking), so a new leader can delay
  `worker_id_in_use` by up to `heartbeat_timeout` but never send it wrongly.
  Only a process whose registered predecessor's row is offline is told to
  register again, so the lease path does not move the ID between two live
  processes. A worker also registers on every reconnect (a server restart with
  the embedded broker reconnects every worker); one told `worker_id_in_use`
  stops registering (`Registrar.SetYielding`) until it is told
  `not_registered` or leased work, so a reconnect does not take the ID back
  either. Before the first `worker_id_in_use` (up to `heartbeat_timeout` after
  the second process starts), or when the registered one loses the broker for
  longer than `heartbeat_timeout`, a reconnect can still move the
  registration, handing the other's running tasks back to ready; the cancel
  resend above then stops those runs on the process that lost it. The remedy
  for `worker_id_in_use` is to stop one of the two processes. An offline row that may not take new work only for a reason a registration
  clears (a health reason the dead process reported, or a capacity sleep) is
  told `not_registered` too; a disabled, revoked or retiring one stays held.
- `started_at` (migration pair `00049`) is when the worker's current process
  started, which the web UI's Uptime counts from. `registered_at` is written
  once, by the worker's first registration, and kept by every later one, so it
  says nothing about the process running now. Two writes set `started_at`:
  - A registration sets it to the time of the write on insert, and when its
    non-empty `instance_id` differs from the stored one, even an empty stored
    one (an upgrade from a build that sent none is a new process, though it
    reclaims nothing). A reconnect of the same process and a registration with
    no `instance_id` keep it.
  - A heartbeat refines it. The heartbeat carries `uptime_seconds`, a duration
    the worker measures, and the scheduler subtracts it from the broker's
    stamp of the heartbeat, so no worker clock is read. `UpdateWorkerHeartbeat`
    keeps the earliest such estimate: a heartbeat that waited in the worker's
    outbound buffer estimates late and changes nothing. It ignores the
    estimate from an unstamped heartbeat, from one stamped before
    `registration_broker_at` (it may come from the process a restart
    replaced, and would undo the restart), and from an uptime that is not
    positive or exceeds ten years (`maxReportedUptime`).

  The registration's value is a little late (it is when the server applied
  the registration), and the first heartbeat corrects it. A worker that was
  running when the migration ran gets one from its next heartbeat, with no
  restart. The UI shows `—` for an offline worker.
- A late or redelivered registration cannot roll a worker back to an
  earlier process. After a scheduler failover JetStream can redeliver an older
  registration after a newer one; applied, it would restore the earlier
  `instance_id`, and the live process's next registration would read that as a
  restart and reclaim its tasks. Registrations are therefore ordered by the
  broker's own stream timestamp for the message, recorded on the worker row as
  `registration_broker_at`; no worker clock is consulted, so a worker with a
  wrong clock is ordered like any other. `RegisterWorker` writes nothing and
  reclaims nothing when both the incoming and the stored timestamps are set and
  the incoming one is strictly earlier (`store.ErrStaleRegistration`); the
  scheduler acks the message (redelivery cannot make it current) and logs
  `scheduler: stale registration — discarding` at Info, naming both
  timestamps. A late redelivery keeps its original timestamp, so it is still
  detected, while a restarted worker's fresh registration carries a current
  one. A message whose broker metadata cannot be read is applied unordered.
  Heartbeats are ordered the same way, by their stream timestamp,
  recorded as `heartbeat_broker_at`: `UpdateWorkerHeartbeat` ignores (and the
  scheduler acks) one the broker stamped before the recorded one, and records
  any other. The time recorded as `last_heartbeat_at`, which the liveness sweep
  judges against `scheduler.heartbeat_timeout` before the time up to which the
  worker consumer has applied its stream (see
  [After a backlog: waiting for the consumers](#after-a-backlog-waiting-for-the-consumers)),
  is that same broker stamp, never the worker's own clock: a worker whose clock
  runs behind, or is stepped back, stays online and keeps its tasks. The stamp
  is the moment the heartbeat was published, so a backlog delivered late
  (after a store outage or a failover) does not make a worker that has since
  died look alive. With the embedded broker the stamp comes from the server's
  own clock; with an external cluster, keep the sqi-server and NATS hosts'
  clocks synchronized. A heartbeat whose broker metadata cannot be read is
  recorded unconditionally, at the server's receipt time. The worker's own
  timestamp is still used by attempt reconciliation, which ignores a delayed or
  skewed heartbeat (see the Reconciliation notes in
  [Operations](operations.md)).
- A heartbeat carries the worker's health (`unhealthy`: why it judges itself
  unfit for work, empty while it is fit), and `UpdateWorkerHeartbeat` stores
  it as `health_reason` without reading the stored value back. The scheduler
  keeps each worker's reason in memory to tell a change from a repeat: a
  registration sets it empty, as the store does; a worker it holds none for
  (after a restart or a change of leader) has its reason read from the store
  once; a heartbeat write that fails drops it, so the next heartbeat reads it;
  and a late heartbeat the store ignores leaves it as it was. Only a change is
  logged, sent to the live clients and wakes the worker's held lease
  request.
- A late or redelivered deregister cannot take a restarted worker
  offline. The deregister carries the same optional `instance_id`, and
  `OfflineWorker` writes nothing when it and the stored one are both non-empty
  and differ: the message comes from a process a later registration replaced,
  and applying it would mark the live process offline and reclaim the tasks it
  is running (the worker would then stay `offline` until its next heartbeat
  made the server ask it to register again). The server acks it and emits no
  event. A deregister with no `instance_id` applies unconditionally.
- A deregister is applied only after the task-status consumer has applied
  everything stored before it. The worker publishes its last statuses to
  `SQI_TASK` and then deregisters on `SQI_WORKER`, two streams with separate
  consumers, so a terminal status stored before the deregister could otherwise
  find its attempt already closed and its task back in `ready`
  (`internal/scheduler/taskstatuswait.go`). While the consumer's effective time
  is behind the deregister's broker stamp, or one of the worker's statuses
  stored before it failed to apply and waits to be delivered again, the whole
  `OfflineWorker` call waits: the message is Nak'd with a 2 s delay and the
  worker stays online meanwhile.
  The wait is bounded by delivery count, not by elapsed time: the eighth
  delivery is applied anyway with a Warn, so a stalled task consumer cannot
  keep a departed worker's attempts open. The worker consumer allows eleven
  deliveries, so a message that waited the whole bound still has the three
  30 s retries that let it outlive the same store outage as any other
  message on `SQI_WORKER` (about 1.5 minutes) before the stream's 2-minute
  MaxAge removes it. A deferral is not an ingest failure and does not hold
  back the liveness sweep.
  The `instance_id` guard above is applied when the deregister is finally
  applied, inside `OfflineWorker`, so a deferred deregister from a superseded
  process still cannot take its successor offline.
- A restarted worker's registration waits the same way. A registration whose
  `instance_id` differs from the stored one reclaims the previous process's
  assigned and running tasks inside `RegisterWorker`, and a worker restarted
  quickly can register before the statuses its previous process stored on
  `SQI_TASK` are applied. While the previous process still holds a task and the
  task-status consumer has not caught up to the registration's broker stamp,
  the registration is Nak'd with the same 2 s delay and the same eighth-delivery
  bound (`scheduler: restart registration applied before the task-status
  consumer caught up` at Warn), and the new process's lease requests get no
  work meanwhile. A first registration, a reconnect's re-registration of the
  same process, a stale registration the write discards, and a restart whose
  previous process holds nothing are applied at once.
- A task interrupted by its worker shutting down (`failed` with
  `hand_back: worker_shutdown`) does not consume a retry or count toward the
  job's failure limit, whichever of the report and the deregister the server
  sees first. A task an unhealthy worker hands back unstarted
  (`hand_back: worker_unhealthy`) is reclaimed the same way, its attempt closed
  as `worker unhealthy`. Only the `hand_back` flag makes a report a hand-back:
  a `failed` report whose message is `worker_shutdown` (a task can print
  `openjd_fail: worker_shutdown`) is an ordinary failure.
- A late or duplicate worker report cannot move a task that was
  reclaimed, re-leased, canceled or retried: a `running` report from a
  superseded or closed attempt is acked and discarded (no event, no job
  promotion), a terminal report moves the task only while it is assigned or
  running, and the failure fork's requeue acts only for the task's latest
  attempt.
- `sqi-server migrate up` and `status` print to stdout. `up` prints one line
  per migration applied (`OK    up 00037_fixed_width_timestamps.sql (1.2s)`),
  or `no pending migrations`. `status` prints one line per migration file: the
  time it was applied (UTC, RFC 3339) or `pending`, then the file name. The
  server's start-up migration prints nothing.
- Deleting a farm that a queue, job or worker still references, or a usage
  pool that any claim (released or not) still references, is refused with 409.
- A lease is refused, writing nothing, when the worker was disabled after the
  scheduler chose it: the store re-checks the flag inside the lease's
  transaction.
- The stale-assignment reaper commits at most 500 tasks per transaction. A
  sweep that fails part-way keeps the batches it already committed: those
  tasks are `ready` again, and the scheduler announces them (a ready event
  each, and the warning log line) before it logs the error.
- Schema changes are forward-only. There is no `migrate down`; a binary
  older than the database refuses to start on it, and the way back is
  restoring the pre-upgrade backup (see [Rollback](operations.md#rollback)). A
  SQLite server creates and locks `<sqlite_path>.lock` beside its database,
  and `migrate up`, `restore` and `store copy` refuse to run while a server
  holds it.
- Attempt reconciliation is on by default (`scheduler.reconcile_grace`:
  2 minutes, or `heartbeat_timeout` if that is longer, unless set): a task a
  live worker has stopped reporting for that long is handed back and runs
  again. A worker that reports no attempts is never reconciled. Set `0` to
  turn it off.
- A redelivered log chunk is stored once (migration `00038` removes
  duplicates that already exist).
- Stalled-job demotion (a `running` job with tasks waiting but none assigned
  or running returns to `pending`) demotes each job in its own transaction,
  re-checking under the job row's lock that it is still stalled. A sweep that
  fails part-way keeps, and announces, the jobs it already demoted.

A worker's report dates only the attempt it describes: the attempt's
`ended_at`, on both the terminal path (`CompleteTaskAttempt`) and the failure
path (`RecordTaskFailure`), computed from the broker's stamp and the report's
`ended_ago_ms` rather than from the worker's clock (see
[Status ingestion](#5-status-ingestion)). A released claim's `released_at` and
every task and job row's `updated_at` are server time, including the auto-retry requeue and
the auto-park, and so is the `updated_at` on the WebSocket event announcing
each change. The web UI relies on this: it ignores a job or task event older
than the row it already holds, so a row dated by a fast worker clock would hide
the transitions after it. The auto-retry requeue's `retry_after` is likewise
server time plus the retry delay, matching the server-side wake that re-offers
the task.

**Stored timestamp form.** SQLite stores every timestamp as 30-character text
with nine fractional digits (`2026-10-10T12:00:05.500000000Z`), so text order
is time order (see "Timestamps" under the SQLite schema overview); trimming
trailing zeros would sort values within one second wrongly (`"…:05Z"` after
`"…:05.5Z"`). Migration `00037` rewrites values stored in a shorter form. It
holds the write connection until it finishes, at about 5–7 s per million rows,
and `task_logs` is usually the largest table, so a large farm's first start
after it can take minutes before the server listens. The server's own start-up
migration prints no progress line. To watch it, stop the server and run
`sqi-server migrate up` first, which prints one line per applied migration to
stdout, `OK    up 00037_fixed_width_timestamps.sql (<duration>)` for this
one.

There is no downgrade in place: a binary older than the database refuses to
start on it. Rolling back means restoring the backup taken before the upgrade
with the older binary (see [Rollback](operations.md#rollback)).

**Upgrade repair.** A database written by an older release can hold damage
these invariants prevent, which the code alone does not undo, so it is
repaired in four parts:

- Migration `00031_release_leaked_claims` releases every active claim whose
  attempt is missing or no longer running, or whose task is terminal (the I3
  checker's predicate), stamping `released_at` from SQLite's own clock. A
  healthy database comes out unchanged.
- Migration `00033_finalize_canceled_job_steps` finalizes the open steps of
  every terminal job whose tasks are all terminal, by the rule
  `CancelJobExecution` applies (a pending step, or one with no tasks,
  becomes `canceled`; any other gets `FinalizeStep`'s outcome). A step with a
  task still in flight is never touched, and steps of live jobs are left to
  the start-up reconcile below.
- Migration `00035_close_orphan_attempts` closes, as `failed` with server time,
  every `running` attempt whose task is not in flight (finished, or back in
  `ready` or `pending`) or that is not its task's latest attempt, then
  releases every active claim whose attempt is no longer running (`00031`
  repaired claims only and could not reach these). A healthy database is
  unchanged.
- Every scheduler start runs two reconcile passes before the lease subscriber
  starts, both synchronous and with no bound on how much they repair, so a
  first start on a database with a large backlog does that work before it
  leases anything. On a healthy farm neither writes anything (the first is one
  query; the second also reads each job it lists).
  - `reconcileStuckSteps`: `store.ListStuckSteps` lists each non-terminal step
    that has at least one task, no non-terminal task, and a job that is not
    itself terminal, and each one goes through the normal completion path:
    `FinalizeStep`, dependency propagation, `FinalizeJob`, cross-job dependents
    and WebSocket events. That finalizes steps stranded when a
    single-task cancel took a job's last open task and no worker report
    followed, or when a store error interrupted the completion after a task's
    terminal write on a path nothing redelivers (a REST task cancel, or an
    attempt the lease failed because its assignment could not be built). The
    job condition is what keeps a healthy farm free of writes: terminal jobs
    are the migration's, not this pass's. The same pass also runs on every
    heartbeat-sweep tick, so such a step is finalized without a restart; its
    open-task test lists the four open statuses, so the tasks
    `(step_id, status)` index answers it without scanning a step's finished
    tasks.
  - `reconcilePendingSteps`: `store.ListJobIDsWithPendingSteps` lists every
    non-terminal, non-`blocked` job with at least one `pending` step, and each
    goes through `ResolveDependencies` (release what is releasable) and
    `CancelDependents` (cancel what can never run), then `FinalizeJob` if that
    left every step terminal. A retry commits its revived tasks and the step
    reset before dependency resolution runs, so a server stop in between
    leaves a `pending` step that nothing else would release. A `blocked` job is
    excluded because its steps wait on another job, not on their own upstream
    steps.
- Every heartbeat-sweep tick finalizes the live jobs whose steps are all
  terminal (`finalizeSettledJobs`). `store.ListJobIDsWithAllStepsTerminal`
  lists each non-terminal job (a paused one included) that has steps and no
  open step, reading jobs and steps but never tasks, and each goes through
  `checkJobCompletion`: `FinalizeJob`, the job's WebSocket event, and its
  cross-job dependents. Such a job is left when the `FinalizeJob` after a
  cancel cascade never ran, because the server stopped or the write failed
  with the server up (a REST task cancel or retry logs that error and moves
  on, and nothing redelivers it). It runs on every tick rather than at start
  so that the second case heals without a restart. On a healthy farm the
  query returns nothing and nothing is written.

Neither start-up pass touches in-flight attempts. A server restarting on its own
database and JetStream directory needs no such repair: reports that reached
the stream before it stopped are still there, and attempt reconciliation
recovers a task whose report a worker could not deliver. A database that was
put back (a backup, point-in-time recovery, a snapshot) records as open the
attempts that were in flight (assigned or running) when it was taken, and the
JetStream directory beside it does not match it. `sqi-server restore`
(`internal/restore`) therefore fences before any server starts: with the
single-server lock held, it lists every open attempt (`store.ListOpenAttempts`),
reclaims each through `store.ReclaimTaskAttempt`
(task back to `ready`, attempt closed as `worker shut down`, claims released,
no retry used), fails if any is still open afterwards, and then clears the
broker: it renames the embedded broker's `nats.embedded.data_dir` to
`<dir>.pre-restore-<time>`, or, on an external broker, purges sqi's streams
and deletes the server's durable consumers while holding the account's guard. Workers still running a fenced
task become ghost runs: their status reports name a closed attempt and are
discarded, and their log chunks land on that closed attempt. Once the restored
server has run for `scheduler.reconcile_grace`, attempt reconciliation sends
each ghost run a cancel on every sweep while its worker's heartbeats list it,
including a ghost of an attempt the backup never recorded, which the cancel
names by attempt alone. A database restored without the fence is recovered by
attempt reconciliation instead (see the heartbeat sweep above), within
`scheduler.reconcile_grace` once a worker's heartbeats show it no longer holds
the attempt.

### Known gaps

The store does not close the following.

- **An `offline` worker that keeps asking for work is leased to.** The
  lease handler refuses a `disabled` worker and a restarted process whose
  registration has not landed, but it looks at no other status, so a worker
  the server has declared offline (a missed heartbeat window) that is in fact
  alive and keeps requesting work is served. Such a worker is not offline for
  long: its next recorded heartbeat makes the server ask it to register again
  (see [Bringing a live worker back online](#bringing-a-live-worker-back-online)),
  and the registration puts it back `online`. If it dies before then, the
  heartbeat sweep reclaims the task it was leased once
  `scheduler.heartbeat_timeout` has passed with no heartbeat and no lease to
  it. Refusing its
  lease requests would idle it until then, and for good if that request never
  reached it. A
  request that parked while its worker was online, and is woken after the
  worker went offline (a graceful deregister or the heartbeat sweep), is
  answered empty rather than leased a task, so a departed process's last
  request does not take a task into a dead inbox for the stale-assignment
  reaper to recover. The same
  holds when the worker goes offline, or its row is deleted, after the request
  read it online but before the lease commits: the scheduler sets
  `RequireOnline` on a lease for a worker it read online, and `LeaseTask`
  refuses it under the worker anchor. A preempted worker produces exactly that
  order, since its own shutdown reports wake its parked request just before its
  deregister lands. A live worker that hits this is refused once, and its
  next request is served.
- **A refused process re-requests about once a second per queue.** The refusal
  of an unregistered process's lease request is held for `leaseRefusalDelay`
  (1 s) so the worker's lease loop does not spin, but the loop does
  ask again as soon as the empty reply arrives, so a worker whose registration
  never lands (the message was discarded, or two live processes share a worker
  ID) asks about once a second per queue for as long as that lasts, and gets no
  work. While the stored row is online and nothing shows the registered
  process alive, the refusal carries no reason: it may be a restart whose
  registration is still landing. Once the sweep has taken the row offline the
  process is told `not_registered` and registers again, and once the
  registered process has heartbeated through `heartbeat_timeout` of refusals
  it is told `worker_id_in_use` (see the instance-ID notes above). Once such a
  process has been refused 30 times in a row the server logs a Warn naming
  the worker and both instance IDs, at most once every 5 minutes per process.
  A request from a worker ID the store does not hold (its registration has
  not landed yet, or never will), or one the store fails to read, is held
  for the same `leaseRefusalDelay` but counts
  toward no Warn. Without that delay every worker waiting to register would
  ask again immediately, each ask a store read, and on PostgreSQL those reads
  take the connections the registrations need, so a large fleet starting
  together would stop registering. A worker the store does not hold is told
  so (`refusal.code` `not_registered` in the lease reply), and registers
  again, at most once every 30 s counted from its last registration or
  attempt, so a registration that was discarded, or a row deleted while its
  worker ran, comes back by itself, and one still on its way is not sent twice
  within that window. A store read error carries no reason. A disabled worker
  is not refused this way: its requests are parked for the full lease hold.
- **A retry whose dependency resolution fails with the server up can
  finalize a pending step `failed`.** The start-up reconcile closes the window
  for a server stop between `RetryTasks` and `ResolveDependencies`, but
  `RetryJob`/`RetryTask` return an error if `ResolveDependencies` fails after
  `RetryTasks` committed, leaving the step `pending` with a revived task and
  nothing to release it until the next start. Until then, canceling that task
  drives step completion, and `FinalizeStep`'s guard admits `pending`, so a
  step whose other task is still `failed` is finalized `failed` directly from
  `pending`, an arrow the step table lacks. Closing it fully means
  `FinalizeStep` refusing a `pending` step.
- **Removing a busy worker revokes its credential first.** `DELETE
  /workers/{id}` revokes the worker's broker credential before the guarded
  delete (a decommissioned machine loses broker access along with its record), and the in-flight check lives in the delete. Going offline
  reclaims a worker's tasks in the same transaction, so this needs an offline
  worker that was leased a task afterwards (the lease path does not check
  liveness); such a worker loses its credential and receives the 409.

---

## Broker topologies

`nats.mode` chooses where the broker runs. Both modes use the same account
layout and the same auth-callout responder; only who hosts the broker
differs.

**Embedded** (`nats.mode: embedded`, the default). The broker is a
nats-server inside the `sqi-server` process, with JetStream in
`nats.embedded.data_dir`. `sqi-server`'s own connections to it are in-process
pipes; workers connect to its client listener, `nats.embedded.addr`.

```
┌─────────────────────────── sqi-server ───────────────────────────┐
│  scheduler · API · store                                          │
│        │ data connection (SQI)         │ callout connection (AUTH) │
│        │ in-process                    │ in-process, auth on only  │
│  ┌─────▼───────────────────────────────▼──────────────────────┐   │
│  │ nats-server                                                 │   │
│  │   account SQI   streams SQI_TASK SQI_LOGS SQI_WORKER        │   │
│  │                 SQI_CANCEL, R1; the workers                 │   │
│  │   account AUTH  the callout connection                      │   │
│  └───────────────────────────▲─────────────────────────────────┘   │
└──────────────────────────────┼─────────────────────────────────────┘
                               │ nats.embedded.addr (0.0.0.0:4222)
                        sqi-worker × N
```

The embedded broker can restart in place. nats-server keeps a stream's write
error for good, so a stream whose write failed on a full data volume or for
want of a file descriptor stores nothing more until its store is reopened.
`Embedded` recognizes the broker's log line for such a break, reports it
through the `nats` readiness check, and once the data directory takes a write
and descriptors are free stops the nats-server and starts a new one on the
same data directory, port and keys. Every in-process connection dials through
`Embedded` itself (it is the `nats.InProcessConnProvider`), so the
reconnecting connections land on the new server. See [When the broker cannot
store](operations.md#when-the-broker-cannot-store-a-full-data-volume-or-no-file-descriptors).

**External** (`nats.mode: external`). The broker is a NATS server or cluster
the operator runs, normally configured from the fragment
`sqi-server nats external init` writes. `sqi-server` is one more client of it:
it dials `nats.external.urls`, provisions its streams there with
`nats.external.stream_replicas` copies, and reconnects to another node when
one is lost. Workers dial the same cluster, not `sqi-server`.

```
                ┌──────────── NATS cluster (operator-run) ────────────┐
sqi-worker × N ─►  node 1 · node 2 · node 3                           │
 (nats.url)     │  account SQI   streams SQI_*, R = stream_replicas;   │
                │                KV bucket SQI_SERVER; the workers     │
                │  account AUTH  the callout user                      │
                │  account SYS   the system user (optional)            │
                └───────▲───────────────────▲──────────────────▲──────┘
                        │ data (SQI)        │ callout (AUTH)    │ system (SYS)
                        │                   │ auth on only      │ optional
                ┌───────┴───────────────────┴───────────────────┴──────┐
                │                       sqi-server                     │
                └──────────────────────────────────────────────────────┘
```

### The account layout

sqi lives in two NATS accounts, in both modes:

- **`SQI`** (in external mode, the name `nats.external.account` sets) holds
  sqi's four streams and their consumers, in external mode the guard's KV
  bucket, every worker connection, and `sqi-server`'s data connection.
  The data connection may publish and subscribe to everything (`>`), which
  is safe only because the account boundary scopes it, so the account must be
  dedicated to sqi.
- **`AUTH`** holds `sqi-server`'s callout connection, which answers the
  broker's authorization requests on `$SYS.REQ.USER.AUTH` in the queue group
  `sqi-auth`. It exists only with `nats.auth.enabled` on.

The two connections authenticate with their own nkeys and are exempt from the
callout (they are its `auth_users`), so neither needs the responder running
before it can connect. In embedded mode those keys, and the account key the
responder signs with, are generated in memory at every start; in external mode
they are the files `sqi-server nats external init` writes. That command
renders this layout as nats-server configuration, and a test boots a broker
from each form and checks they agree.

With `nats.auth.enabled` off there is no callout: the broker maps every
anonymous connection into `SQI` with no permission limits. With it on, the
broker asks the responder about every other connection; see
[How a connection is authorized](auth.md#how-a-connection-is-authorized).

### The one-server-per-account guard

Two `sqi-server`s on one account would both answer every lease (the lease
subscription is not a queue group) and split the status stream between two
databases, so external mode refuses a second one. The guard lives on the
broker because only the broker sees both: two servers with two databases
never meet at either database's lock. The embedded broker cannot be shared,
so it has no guard.

The guard is the key `active` in the JetStream KV bucket `SQI_SERVER`, with a
30 s TTL and the stream replica count:

- At startup, after it finds JetStream on the account and before it
  touches the streams, `sqi-server` creates the key with its instance ID,
  host, PID and start time. If the key exists, startup fails naming the
  holder:

  ```
  bus: another sqi-server holds this broker account: host render-db-01, pid 4242, started 2026-11-02T09:14:03Z (instance 3f9c2a7d1e5b8046); it is still running, or exited less than 30s ago
  ```

  A crashed server's key expires within 30 s, so a supervisor's restart
  loop gets through on its own.
- The holder refreshes the key every 10 s by compare-and-set, never a plain
  write, so a server whose key expired during a partition and was taken by
  another server cannot overwrite the new holder. It logs an ERROR when a
  refresh fails and keeps running. While the last successful refresh is
  older than 30 s the `nats` readiness check, and `/readyz` with it,
  reports degraded; once another server has taken the key it reports
  degraded until this server restarts. A key that merely expired, with no
  other holder in between, is retaken with a WARN. So is one whose only
  later write may be this server's own refresh whose reply was lost: a
  refresh accepted shortly before the broker lost quorum is written when it
  recovers, stamped with the time it was accepted, and can expire unseen.
  Another server that took the key and released it meanwhile is still seen.
- A clean shutdown deletes the key.
- `sqi-server restore` takes the guard as well, and holds it for the whole
  restore, so no server can start on the account while it runs; a server
  refused meanwhile names the restore as the holder. The exception is
  `restore --skip-nats-purge`, which does not connect to the broker and so
  takes no guard.

The guard stops a copied configuration from pointing a second server at a
live account. It does not fail over or elect a standby: that is the leader
lease's job (see [High availability](#high-availability)).

Under HA the guard binds the account to one database rather than to one
process. The servers of a group share the account; the leader holds the key,
taking it as it promotes itself (`Remote.TakeLeadership`), and a standby
checks it before it reports ready (`CheckGuard`). The value's instance ID is
looked up in the database's `server_members`:

- **A member's key** (the leader's, or a leader's that crashed) passes a
  standby's check and is overwritten at once by a promoting server, so a
  crash costs a failover no guard TTL.
- **A non-member's key** is watched for one guard TTL (30 s). If its revision
  advances, the holder is a live server on another database: a standby
  refuses to start, and a promotion fails, with the holder named and
  `and is not a member of this database: is this server pointed at the wrong
  database?`. If it is not, its holder is gone (the last server without HA, or
  a finished restore) and it is taken. So the first promotion after moving a
  farm to HA can take up to 30 s longer, and a server on the wrong database is
  refused up to 30 s later than a single server would be.
- **A leader whose key is taken** loses its leadership (`guard_lost`) and
  exits, instead of reporting degraded and running on as a single server
  does.

### Changing broker: identity and fencing

In-flight JetStream messages (status reports, log chunks, cancels for open
attempts) stay behind in the broker or account a farm leaves. The server
therefore records, in the database, the identity of the broker it ran
against: `embedded:SQI` for the embedded broker, and
`external:<account>@<cluster>` for an external one (the cluster name the
broker reports, or a standalone server's configured `server_name`;
`external:<account>` for a standalone server with neither). At every
start, after the broker is up and before anything consumes, it compares that
identity with the current one. When they differ, it applies `restore`'s
fence — every open attempt closes as failed, its task returns to `ready`,
and no retry is used — then records the new identity and logs
`bus: broker layout changed; open attempts fenced` with the count. A
database with no recorded identity counts as a change, logged as
`bus: no broker identity recorded; open attempts fenced`, or, on a new
database with nothing to fence, as `bus: broker identity recorded`. On a
database with no open attempts the fence does nothing. See
[Switching broker mode](operations.md#switching-broker-mode).

An embedded broker whose `data_dir` contains `jetstream/$G` (streams in
nats-server's global account, which sqi does not use) logs one INFO at each
start naming that directory as abandoned and safe to delete. It deletes
nothing.

### After a broker outage: the reconnect grace

Worker heartbeats travel over the broker, so while the server's connection
to it is down, or has just come back, missing heartbeats say nothing about
the workers. After the server's bus connection comes up, at startup or after
a reconnect, the heartbeat sweep and the stale-assignment reaper stand down
for:

```
scheduler.heartbeat_timeout + the worker's longest redial wait with its jitter
  + one heartbeat interval
= 30 s + 2 min × 1.2 + 15 s = 189 s at the defaults
```

A live worker lost the same broker and redials on its own backoff, capped at
2 minutes with ±20 % jitter, so a shorter grace would reclaim the tasks of a
worker that is still waiting to reconnect. The cost is that a worker that
died is marked offline, and its tasks reclaimed, up to about 3 minutes late
after a server restart or a broker outage. The sweep logs the
deferral once per window, with the time it resumes: `scheduler: bus
connected at startup; liveness sweep deferred for the reconnect grace` after
a start, `scheduler: bus reconnected recently; liveness sweep deferred` after
a reconnect, and `scheduler: bus is down; liveness sweep deferred until it
reconnects` once per outage.

### After a backlog: waiting for the consumers

The reconnect grace covers a broker outage. It does not cover a server whose
broker connection stayed up while the server itself fell behind: a process
stopped and resumed (a VM pause, `SIGSTOP`), a stalled database that writes
nothing while heartbeats and status reports queue in the broker, or a consumer
that is slow. Afterwards the store still holds the state from
before, and the messages that would change it wait in `SQI_WORKER` and
`SQI_TASK`. Judged against `now`, that state reads as dead workers and stuck
tasks. The liveness checks therefore judge by how far each consumer has
applied its stream, not by the clock alone.

**Ingest markers.** Every 2 s the scheduler (the leader, with high
availability) publishes an empty message on `sqi.marker.worker` into
`SQI_WORKER` and on `sqi.marker.task` into `SQI_TASK`, and receives each on its
own consumer. A consumer that has handled a marker has handled everything
stored in its stream before it, so the broker's timestamp on the newest marker
it has handled is the time up to which the store reflects that stream. An
in-memory tracker per consumer (`internal/scheduler/ingest.go`) keeps that
time, and the messages the consumer nak'd and will see again, each with the
worker, task and attempt it names. A nak'd message is forgotten when it is
acked, on its last delivery, once the consumer's ack floor has passed it, or
once the stream would have dropped it. The heartbeat sweep reads each
consumer's ack floor from the broker at the start of every tick: the broker
delivers nothing at or below it, so a message whose last delivery never
reached the handler, whose ack was lost, or that was removed from the stream
is forgotten there instead of being kept for the stream's whole `MaxAge` (24
hours for `SQI_TASK`). The floor passes an acked or removed message at once,
and one whose deliveries ran out at the next ack that leaves the consumer
nothing else unacknowledged, which a marker brings whenever the consumer is
caught up. When the floor cannot be read, nothing is forgotten. The
tracker's *effective* time is the newest marker handled, held back in three
cases:

- **A process pause.** When two marker ticks are more than 6 s apart, or one
  tick's own work takes longer than that (three marker intervals; a tick's two
  publishes are bounded at 2 s each), the process was not running. The gap is
  the larger of the monotonic and the wall-clock difference, because on some
  systems the monotonic clock stops while the host sleeps; a forward step of
  the wall clock therefore holds the trackers too. On resume a marker can be
  stored before the heartbeats the workers buffered during the pause, so for
  `scheduler.heartbeat_timeout` after
  the resume both trackers report no later than the moment before the gap:
  long enough for every live worker to publish a fresh heartbeat. The server
  logs `scheduler: process pause detected` at Warn, with the gap.
- **A consumer interruption.** A message the broker sent while a consumer's
  pull was lost is redelivered only after the consumer's `AckWait`, so after a
  lost pull or a bus reconnect the worker tracker is held at the moment of the
  interruption for 10 s and the task tracker for 30 s. The marker loop reads
  the interruption time every tick, and the heartbeat sweep and the
  stale-assigned reap read it again before they compute their cutoffs, so a
  check that runs between an interruption and the next tick is held too.
- **Heartbeats that expired unread** (worker tracker only). The markers vouch
  only for messages the stream still holds, and `SQI_WORKER` keeps a message
  for 2 minutes. A worker consumer more than that far behind loses heartbeats
  before it reads them, and a marker read after them says nothing about what
  they carried. The consumer detects the loss from stream sequences: for the
  one consumer of a work-queue stream, first deliveries (`NumDelivered` 1)
  arrive in increasing stream sequence, so a first delivery more than one past
  the previous first delivery means the messages between were removed unread.
  Redeliveries can arrive in any order and are not counted, and a marker can
  be the message that shows a skip. On a skip the worker tracker is held at
  the newest marker handled before it (zero when there was none) until it has
  handled a marker stamped `scheduler.heartbeat_timeout` or more after the
  first message read past the skip. Until then the sweep's cutoff stays a
  heartbeat timeout before a time up to which everything was read; once it is
  released, the heartbeat timeout before the effective time lies wholly after
  the skip and was wholly read, so every live worker has a heartbeat applied
  inside it. A further skip while held keeps the hold's time and moves its
  release to that skip's first message plus the heartbeat timeout. The server
  logs `scheduler: worker messages expired from the stream unread; liveness
  held until the consumer reads a heartbeat timeout past them` at Warn once
  per hold, with the number of messages skipped. This covers two cases: a
  blocking stall longer than about two and a half minutes (a database proxy
  that stops forwarding, or a SQLite write lock that holds every write) after
  which the consumer resumes two minutes behind and reads on from where the
  stream now starts, and a consumer that cannot keep up with its fleet and
  sits at the stream's expiry front, losing heartbeats while later markers
  arrive. In the second case skips keep coming and the effective time stays
  where it was, so a worker that really dies meanwhile is not marked offline
  until the consumer recovers. That is the trade-off: without the hold the
  sweep would take live workers offline in bulk and their tasks would run
  again. `sqi_scheduler_ingest_lag_seconds` for the
  worker consumer shows the condition. A first delivery the client lost
  before the handler (an interruption) also reads as a skip, which only holds
  the tracker longer.

Before a consumer has handled its first marker its effective time is zero and
the checks that depend on it do nothing, so a newly promoted leader judges
nothing until the backlog ahead of its first markers has been applied. A new
process counts stream sequences from the first message it reads, so it
detects no skip in a backlog it starts behind; its zero tracker and the
start-up grace cover that. None of these intervals is configuration.

**The three checks** run on the heartbeat-sweep tick, each after its own
start-up grace:

- **The heartbeat sweep** takes a worker offline when its `last_heartbeat_at`
  is older than `scheduler.heartbeat_timeout` before the worker tracker's
  effective time, the same cutoff `ListStaleWorkers` and `OfflineStaleWorker`'s
  re-check apply. A worker already offline is a candidate only while it holds
  an assigned or running task, which it can after being leased to while
  offline (see [Known gaps](#known-gaps)), and was leased none since the
  cutoff: the lease is newer evidence of life than its heartbeat. Its task is
  reclaimed and it stays offline, and the task tracker must first reach the
  worker tracker's effective time, since the worker's reports can be newer
  than its heartbeat. Taking a worker offline reclaims its attempts, and a dead
  worker can still have a terminal report queued, so a candidate is also left
  for a later tick while a message naming it waits to be applied again by
  either consumer, or while the task tracker's effective time has not reached
  the candidate's `last_heartbeat_at` plus `heartbeat_timeout` (anything it
  published before it stopped was published before then).
- **The stale-assigned reap** returns a task to `ready` when its `assigned_at`
  is more than `AssignedTaskTimeout` (30 s) before the task tracker's
  effective time, and passes `ReclaimStaleAssignedTasks` the tasks a status
  report waiting to be applied again names, which it leaves alone.
- **Attempt reconciliation** reclaims an attempt only once the task tracker's
  effective time has reached the broker timestamp of the heartbeat that
  omitted it, and never while a status report waiting to be applied again
  names it.

The capacity sweep's removal of a vanished ephemeral member (an offline
member last heard from more than its group's boot timeout ago, deleted with
its credential revoked) judges by the worker tracker's effective time in the
same way, and keeps a member a message waiting to be applied again names: the
delete cannot be undone, and a queued heartbeat or registration would show the
member came back.

When either consumer's effective time trails `now` by more than a sweep
interval, the sweep logs `scheduler: liveness sweep held back until the
consumers catch up` at Info once per episode, with `worker_caught_up_to` and
`task_caught_up_to`. `sqi_scheduler_ingest_lag_seconds` and
`sqi_scheduler_ingest_pending`, by `consumer` (`worker` or `task`), show the
same from outside (see [Observability](observability.md#ingest-lag-and-liveness)).

A worker that really died is still marked offline once the markers move past
its cutoff, with no worker traffic needed. While a consumer is behind, a dead
worker is marked offline correspondingly late, which is the price of never
taking a live one offline on unapplied state.

A server too slow for its fleet's heartbeat rate (see
[Open questions](load-testing.md#open-questions), question 1) is not cured by
any of this: the hold after expired heartbeats keeps it from taking live
workers offline, at the cost of not detecting dead ones while it lasts.

The comparisons mix three clocks: the server's (an assignment's `assigned_at`,
a pause), the clock of the node that leads `SQI_WORKER` (heartbeat stamps and
worker markers) and the one that leads `SQI_TASK` (task markers). With the
embedded broker all three are the server's. With an external cluster they can
be three hosts, which must keep their clocks synchronized to NTP quality; a
skew shifts each decision by about as much.

### Bringing a live worker back online

The heartbeat sweep can mark offline a worker that is alive: one that slept
through the timeout, or one whose heartbeats were delayed past the checks
above. Recording a heartbeat never changes a worker's status, since
registration is the one way back to `online`, and a worker registers again on
its own only when its broker connection drops. So when the heartbeat handler
records a heartbeat for a worker the store holds `offline`,
`UpdateWorkerHeartbeat` reports that status (with the power state) in its
`store.HeartbeatOutcome`, and the scheduler sends the worker a `reregister`
request on `worker.control.<worker_id>`. The worker replies and publishes its
registration, which runs the whole registration path and puts it back
`online`; a disabled worker stays disabled.

- A worker is asked at most once per `scheduler.heartbeat_timeout` while it
  stays offline, at most 32 requests wait for a reply at once, and each
  request times out after 5 s. A request runs off the worker consumer, so a
  worker that does not answer holds nothing up; its next heartbeat asks again
  once the interval has passed.
- A capacity-group member whose power state is `retiring` or `asleep` is
  offline on purpose and is not asked. The worker also refuses `reregister`
  (`already retiring`) while it is carrying out a sleep or shutdown, in case
  the server's row lags.
- Each request is logged at Debug, `scheduler: asked an offline worker to
  register again`, and counted in
  `sqi_scheduler_worker_reregister_requests_total` by `outcome`: `accepted`,
  `refused`, or `error` (no reply, or one that would not decode).

The command needs a worker at the server's protocol version. The
server discards every message
from a worker of another version, so a mixed farm is not supported; upgrade
servers before workers.

### Health

The `nats` readiness check never makes a round trip to the broker, so it
answers within `/readyz`'s 5 s budget even during a partition. It reports
degraded unless:

- the data connection is connected;
- with `nats.auth.enabled`, the callout connection is connected too, since
  without it every worker connect is refused;
- on the embedded broker, the in-process server is running, no stream has a
  write error it has not recovered from, and every server consumer came back
  after its last restart;
- on an external broker, this server still holds the guard: its last refresh
  succeeded within 30 s and no other server took the key.

The external system connection is not checked: without it revocation waits
for expiry, but workers keep working.

---

## High availability

With `ha.enabled`, servers that share a PostgreSQL database and an external
NATS account form a group: one leader, which does everything a single server
does, and warm standbys (`internal/ha`, `internal/server/ha*.go`). Without
`ha.enabled` none of this runs. The operator's guide is
[Running more than one server](operations.md#running-more-than-one-server-high-availability).

**The lease.** The `server_lease` row (holder, epoch, expiry) and the
`server_epoch` row (the fencing epoch) live in the database, and acquire,
renew and release are single SQL statements that compare the expiry with the
database's own clock, so no server's clock decides. They run on a pool of
their own, so the leader's writes never delay a renewal. A standby tries to
acquire every second; an acquire after an expiry or a release bumps the epoch.
The leader renews every `ha.lease_ttl / 3` and retries a failed renewal every
`ha.lease_ttl / 10`. It notes its monotonic clock before sending each renewal
and treats a success as authority for `0.8 × ha.lease_ttl` from that instant:
the database set the expiry no earlier than the request was sent, so no
standby can take over before the leader's authority has run out.

**The fence.** Everything the leader does as leader runs under a context
carrying its epoch (`store.WithLeaderEpoch`). Every write made under it, in a
transaction or a single statement, ends with `SELECT 1 FROM server_epoch
WHERE id = 1 AND epoch = $1 FOR SHARE` before its commit; no row means another
server has taken over, and the write rolls back with `store.ErrFenced`. A
takeover's `UPDATE` of the epoch row waits only for commits already past their
check. The leader's own writes therefore cannot land after a successor
started, however long it was frozen before committing. A fenced write is a
loss of leadership.

**Losing it.** Any loss of authority (a refused renewal, the self-fence
deadline, a fenced write, the broker guard taken, the broker lost while a
standby has it, a failed promotion step) logs one Error, stops the process in
bounded steps, releases the lease and exits with code 75 (`server.ExitDemoted`),
for the supervisor to start it again as a standby. A fresh process has no
stale state, which making the scheduler, the consumers and the hub stoppable
in place could not promise.

**Membership.** Every server upserts its row in `server_members` (instance
ID, name, host, PID, version, worker-grants fingerprint, start time, last
seen, and when it last reached the broker) every `ha.lease_ttl / 3`. The
broker guard reads it to tell a member from a stranger, the broker-loss rule
reads it to see whether a standby reaches the broker, and
`GET /api/v1/servers` and `sqi-server ha status` render it.

### What runs where

| Component | Single server | In a group |
|---|---|---|
| Store open and the single-server lock | exclusive lock; migrate on open | every server; lock shared, migrations only by a server that got it exclusive |
| PostgreSQL lock watcher | logs a lost lock | every server, unchanged |
| SQLite WAL checkpointer | yes | n/a (no HA on SQLite) |
| Expired-session sweeper | yes | leader only (also prunes member rows unseen for a day) |
| Seeding the default farm and queue | at boot | leader only, at promotion |
| Bootstrapping the first admin | at boot | leader only, at promotion |
| Broker connections | yes | every server connects; leader only provisions the streams |
| Broker account guard | held and refreshed | leader only holds it; standbys check it |
| Broker-layout reconcile and fence | at boot | leader only, at promotion, under its epoch |
| Auth-callout responder (`sqi-auth`) | yes | every server, once its standby checks pass and while its worker-grants fingerprint matches the leader's |
| Worker registration, heartbeat and deregister consumer (`sqi-worker-srv`) | yes | leader only |
| Task status consumer (`sqi-task-status-srv`) | yes | leader only |
| Task log consumer (`sqi-task-logs-srv`) | yes | leader only |
| Stuck- and pending-step reconcile | in `scheduler.Run` | leader only, at promotion, before leasing |
| Worker diagnostic subscription | yes | every server, so a new leader has worker log history |
| Lease subscription (`work.lease.<queue>`) | yes | leader only |
| Heartbeat sweep (liveness, reclaim, reap, reconcile) | yes | leader only; its reconnect grace counts from the promotion |
| Capacity sweep step (evaluation, gauges, vanished-ephemeral cleanup) | yes | leader only; its idle and step-up state starts empty on a new leader |
| Retry-wake timers | in memory | in the leader's memory; lost on failover, the sweep is the backstop |
| REST API, WebSocket hub, cancel, retry, revoke | yes | leader only; a standby answers 503 |
| HTTP listener | yes | every server: probes and metrics on a standby |
| Per-IP rate limiter, OIDC state key, diagnostics ring | in memory | per process |
| mDNS responder | if enabled | leader only |
| `/healthz`, `/readyz` | yes | every server, role-aware; plus `/leaderz` |
| Prometheus metrics | yes | every server; scheduler gauges meaningful on the leader only; plus `sqi_server_ha_*` |
| Preset library cache | yes | every server |

"Leader only" work starts in the promotion's order (guard, streams, layout
fence, seeding, bootstrap, scheduler, sweeper, mDNS, API) and the API opens
last, so a client never reaches a leader that has not finished promoting.

---

## Capacity groups

A capacity group is a named set of machines the server publishes a scaling
signal for. For a group with `provider: external` the server computes and
exports the signal and acts on no machine; for `wake_on_lan` and
`script:<name>` groups it also acts on it, through the actuator described
below. The operator's guide is [Capacity groups](capacity.md). With no group
defined the scheduler reads the group list on each tick and does nothing more:
no member or demand query, no log line and no `sqi_capacity_*` series.

**Schema (migration pair `00046`).** `capacity_groups` holds the group (kind,
provider, min and max machines, priority, `max_step_up`, the cooldown, idle and
boot timeouts in milliseconds, `retire_action`, the queue allow-list and the
machine profile as JSON). `workers` gains `capacity_group_id` (a foreign key
with no `ON DELETE` action, so a group cannot be deleted while a worker belongs
to it) and `ephemeral`. `worker_join_tokens` gains `capacity_group_id` (a token
goes with its group) and `revoked_at`, and `worker_credentials` gains
`capacity_group_id`, the group the credential enrolled into, which is
not a foreign key, like its `worker_id`. A worker belongs to at
most one group, and the membership write is a compare-and-set under the worker's
anchor.

**Power state (migration pair `00047`).** `workers` carries `power_state`
(`awake`, `waking`, `retiring`, `asleep` or `wake_failed`; never empty),
`power_state_at`, `power_reason`, `interfaces` (JSON, what a wake-on-LAN packet
is addressed with) and `cloud_instance_id`; a registration writes the last two,
except that an empty report keeps the stored value.
The same upsert moves a `waking`, `asleep` or `wake_failed` worker to `awake`
and keeps a `retiring` one retiring, and leaving a group resets the state to
`awake`. The lease guard (`sqlLeaseTaskGuarded`) refuses a `retiring` or
`asleep` worker, as it does a disabled one: a retiring worker keeps asking for
leases until its machine suspends. A heartbeat writes only `last_heartbeat_at`,
so it cannot change the power state. `capacity_group_state` holds what the
server decides about a group at run time (machines requested, degraded reason,
backoff); it is a table of its own so that replacing an operator's fields in
`UpdateCapacityGroup` cannot overwrite it, and it is deleted with its group.
The power transitions the leader makes (`MarkWaking`, `FailWakes`,
`BeginRetirement`, `FinishRetirement`, `AbortRetirement`, `ExpireRetirements`)
are each one guarded `UPDATE` under the anchors of the workers it may move (see
[Anchor rows](#anchor-rows)), fenced like every leader write; a transition that
no longer applies writes nothing and is reported, not an error. The one
exception is `FinishRetirement` on a retiring member that still holds a task:
it returns `ErrConflict` and leaves the member retiring, for a later attempt or
the boot timeout to settle.

**The capacity sweep step.** `sweepCapacity` is one step of the heartbeat sweep
tick (`sweepOnce`), after the unschedulable sweep and before the blocked-job
sweep, so it runs on the leader only and stops when the scheduler is deposed.
Each tick it:

1. lists the groups of the scheduler's farm; with none, it clears any state and
   returns;
2. reads each group's members and deletes the vanished ephemeral members
   (ephemeral, not disabled, offline, last heartbeat older than the group's
   `boot_timeout`, whatever their deregistration said), revoking their
   credentials. It skips this while the liveness sweeps are deferred after a
   broker outage, measures the time offline up to how far the worker consumer
   has applied `SQI_WORKER` rather than up to now, and keeps a member a
   message waiting to be applied again names (see
   [After a backlog](#after-a-backlog-waiting-for-the-consumers));
3. expires the power transitions that overran: for every group of the farm,
   enabled or not and whatever its provider, a `waking` member older than the
   group's `boot_timeout` becomes `wake_failed` (`FailWakes`) and a `retiring`
   one goes back to `awake` (`ExpireRetirements`). This runs before the
   evaluation, so a member whose wake failed is no longer counted as pending;
4. for the enabled groups, reads the per-worker commitments, the other online
   workers, and the ready work per step (`ListReadyStepDemand`: under the
   lease walk's eligibility, one row per step and core reservation with
   leasable ready tasks, carrying the step and the count, for the whole farm,
   then one job read each). The count reads every leasable ready task, in the
   database, once per tick and never per lease; the rows and job reads follow the number of steps
   with ready work, never their tasks; and,
   when any group is a sized script group, the launch records
   (`ListCapacityGroupStates`), held under a lock to the end of the tick.
   What a held worker's waiting task needs is added to that worker's commitments;
5. runs the pure policy in `internal/capacity` (`Evaluate`), whose
   `couldRun` check is the lease path's static eligibility and nothing that
   varies with load, and fills each sized group's profile mismatches;
6. acts, for each group whose provider acts (the actuator, below);
7. publishes the statuses (read by `GET /api/v1/capacity-groups`) and the
   `sqi_capacity_*` gauges, deleting the series of groups that are gone,
   renamed or disabled, and records which acting groups could bring a machine
   for the unschedulable sweep's `waiting for capacity group …` reason.

If any read fails the step logs a warning and keeps the previous evaluation and its
gauges, rather than publishing zeros that would read as "no demand" and scale a
farm in.

**The actuator (`internal/scheduler/capacityact.go`).** For a group whose
provider acts (`wake_on_lan`, or a `script:<name>` the server's configuration
defines; a script it does not define is recorded as the group's last action and
logged once), the actuator follows one rule: record the intent, then act.
It first writes each transition the evaluation chose: `MarkWaking` for the wake
candidates, `BeginRetirement` for each retire candidate (a compare-and-set
under the worker's row lock that refuses a member holding an assigned or running
task, so it serializes with `LeaseTask`; see [Anchor rows](#anchor-rows)), and,
for a sized script group, the launch record (`PutCapacityGroupState`) before a
`grow`. It then starts one provider call per group, on a goroutine of its own,
never two at once for a group, carrying every intent of the group this process
has not yet sent: each `waking` member, each `retiring` member that is online,
and the group's grow or orphan cleanup. The call's results are written back
through fenced writes behind a write gate that shutdown closes. The actuator
acts only on named candidates, or for a sized group on the size it recorded,
never on a count alone.

**The re-issue rule.** The actuator remembers, in memory, each intent it has
sent, keyed by subject (member or group), intent and the time it was recorded,
and never sends the same one twice in a process. A new leader starts with an
empty set, so it sends every intent it finds recorded once: a member still
`waking` or `retiring`, or an unmet launch younger than the boot timeout
(stamped afresh first, so its machines get a whole boot timeout). Every request is
absolute, so a repeat is harmless; a worker told to sleep while it is already
retiring answers `already retiring`, which the provider treats as success. A
retirement finishes when the worker deregisters (any kind;
`FinishRetirement` makes a named member `asleep` and offline and deletes an
ephemeral one with its credential, refusing either while the member still holds
a task) or, for a script, when the script answers `ok`. The actuator also
remembers which retirements it began itself: a `wake_on_lan` sleep or shutdown
that finds no responders on the member's control subject aborts the retirement
to `awake` when this process began it (nothing was delivered), and leaves it
`retiring` when it is a re-sent request (the worker may already have left).
A retirement put back to `awake`, aborted or expired, wakes the member's parked
lease request through `Scheduler.WakeWorker`. At shutdown, `Scheduler.Run`
waits up to 20 s for provider calls still running, so it returns inside
`scheduler.StopCeiling` (30 s), then closes the gate; a call cut off writes
nothing more, and the next leader repeats its recorded request.

**In-memory state, and why it resets on failover.** The step keeps, per
process: when each online member was first seen idle, when each group last
stepped up, each group's last desired size, and which mismatches it has already
logged. None of it is persisted. A restart or a failover therefore starts it
empty. Idle times restart, so no machine is offered for retirement sooner than
its idle timeout after the new leader first sees it idle. The step-up record is
lost too, so for up to one `boot_timeout` the desired size can fall below the
machines that were still booting, except for a sized script group, whose pacing
is seeded from its launch record. What must survive a failover is in the store:
the power states and the launch records (`capacity_group_state`); the
actuator's record of what it has sent is in memory, which is what makes a new
leader repeat each recorded intent once.

**Membership.** At registration the scheduler touches the worker's broker
credential and, when the worker may be an ephemeral member or the farm's groups
manage power, reads its row first, so a cloned worker ID can be reported and a
member the registration woke is logged and its parked lease request released. With broker authentication on, only the
credential's group counts and the worker's own `worker.capacity_group` is
ignored with a warning; with it off, the worker's setting names a sized group of
its farm. A deregistration of kind `retired` or `preempted` deletes an
ephemeral member (offline, no assigned or running task) and revokes its
credential in one transaction; any other kind keeps the row. A deregistration
of any kind from a member the actuator is retiring finishes its retirement. The
offline-worker retention sweep skips every capacity-group member: an ephemeral
one is deleted, and its credential revoked, only by the capacity sweep or a
deregistration.

---

## NATS subjects and streams

| Subject pattern | Transport | Direction | Purpose |
|---|---|---|---|
| `work.lease.<worker_id>.<queue>` | Core NATS request/reply | worker → server (request); server → worker (reply) | Worker requests a batch of tasks (`protocol.LeaseRequest`: `worker_id`, optional `instance_id` and `protocol_version`); server replies with assignments or empty on timeout (`protocol.LeaseReply`). Neither envelope is version-gated; an empty reply may carry a `refusal` with a `code` and the server's `server_protocol_version`, whose names are frozen so a worker of any version can read them |
| `task.status.<worker_id>.<job_id>` | JetStream (`SQI_TASK`, MaxAge 24 h) | worker → server | Terminal and first-`running` reports, published with a stream ack, a `Nats-Msg-Id` of `<attemptID>:<kind>` and retried until acked; progress snapshots are plain publishes |
| `task.logs.<worker_id>.<task_id>` | JetStream (`SQI_LOGS`, removed on ack, MaxAge 96 h) | worker → server | Log chunk delivery |
| `task.cancel.<worker_id>` | JetStream (`SQI_CANCEL`, MaxAge 5 min) | server → worker | Cancellation signal for a run the worker holds; the worker interrupts the process. Each worker receives its own on one core subscription made before its first lease request, and nothing reads the stream's copy. An `attempt_id` limits it to that attempt (sent for an attempt the server has closed: in answer to a `running` report, or while heartbeats still list it) |
| `worker.register.<worker_id>` | JetStream (`SQI_WORKER`, MaxAge 2 min) | worker → server | Registration at startup and on reconnect; carries the worker process's `instance_id` (a changed one reclaims the previous process's tasks); the broker's timestamp for it orders registrations (one stamped earlier than the recorded one is discarded) |
| `worker.heartbeat.<worker_id>` | JetStream (`SQI_WORKER`, MaxAge 2 min) | worker → server | Liveness heartbeat |
| `worker.deregister.<worker_id>` | JetStream (`SQI_WORKER`, MaxAge 2 min) | worker → server | Graceful departure; marks the worker offline without waiting for heartbeat timeout (a disabled worker stays disabled) and reclaims its tasks. Ignored when its `instance_id` names a process a later registration replaced. Its optional `kind` (`retired` or `preempted`) makes the server delete an ephemeral capacity-group member and revoke its credential; with no kind the worker is kept |
| `worker.diag.<workerID>` | Core NATS (best-effort) | worker → server | Diagnostic log records |
| `worker.control.<worker_id>` | Core NATS request/reply (no stream) | server → worker (request); worker → server (reply) | Power command for a capacity group: `sleep` or `shutdown` (the worker's own host), or `wake` (send Wake-on-LAN packets for a peer); and `reregister`, sent to a worker the store holds offline whose heartbeats still arrive, which answers by registering again. Each worker subscribes once before its first lease request. No stream covers it, because a stream would answer the request with a JetStream ack in place of the worker's reply; a worker that is not connected answers with no responders |
| `sqi.marker.worker` | JetStream (`SQI_WORKER`) | server → server | Ingest marker: an empty message the scheduler publishes every 2 s and receives on its own worker consumer, showing that consumer has applied everything stored before it. Workers hold no grant for it |
| `sqi.marker.task` | JetStream (`SQI_TASK`) | server → server | The same for the task-status consumer |

Every worker → server subject carries the publishing worker's ID directly after
its class prefix. A worker's permissions are fixed when its connection is
authorized and JetStream does not stamp publisher identity onto a message, so this placement is what lets the
broker restrict a worker to its own traffic, and what lets the server recover
who published a message it received (`bus.ParseWorkerSubject`).

A queue-unaffiliated worker leases on the reserved queue token
`work.lease.<worker_id>._any` (`bus.WildcardQueueToken`).

**Transport security.** Every subject above crosses the broker's client
listener, which is plaintext unless TLS is configured on it
(`nats.embedded.tls`, or the external cluster's own TLS); see
[`docs/tls.md`](tls.md). That matters most for `work.lease.*`, whose reply
carries the whole `AssignMsg`: command lines, embedded file contents, job
parameters, environment and the run-as-user name. Broker *authentication*
(`nats.auth`, [`docs/auth.md`](auth.md)) is a separate setting: it decides who
may connect and constrains which subjects they may use, but it does not encrypt
anything. The server's own connections to the embedded broker never touch this
listener at all — they run in-process over a pipe. Its connections to an
external broker are ordinary client connections, with their own TLS settings
(`nats.external.tls`).

JetStream streams use file-backed storage and age messages out by `MaxAge`.
`SQI_LOGS` also removes each chunk once the server's consumer acks it
(interest retention), and is capped at three quarters of the account's
storage (768 MiB on an account with no storage limit), past which it drops its
oldest chunks: an account at its storage
limit refuses writes to every stream, so the log stream must not be able to
fill it. On the embedded broker the account's storage is capped by
`nats.embedded.max_store_mb`; on an external broker storage limits are the
account's, set by the cluster's operator, and each stream keeps
`nats.external.stream_replicas` copies.
`work.lease.<worker_id>.<queue>` uses core NATS request/reply — no stream is created for
it. The server holds an unfulfillable request in memory for up to 30 s before
replying with an empty batch; the worker re-requests immediately. A disabled
worker's request is held the same way (enabling the worker wakes it). A request
from a worker process whose registration has not landed yet is refused with an
empty batch, but only after holding it for about a second, so the worker's
request loop cannot spin.

---

## SQLite schema overview

Full DDL lives in `internal/store/migrations/`. The PostgreSQL schema
(`internal/store/migrations/postgres/`) has the same tables, columns and
indexes, which `TestSchemaParity` checks; how its types differ is under
[Two backends](#two-backends).

**Timestamps** are TEXT, compared and ordered as text, and always stored in
one 30-character form: RFC 3339 in UTC with all nine fractional digits
(`timeLayout` in `internal/store/sqlstore/scan.go`). At a fixed width text
order is time order, which every cutoff comparison and every `ORDER BY *_at`
relies on. Go code writes through `sqlstore.TimeText`; SQL that stamps a time
itself writes `strftime('%Y-%m-%dT%H:%M:%f', 'now') || '000000Z'`, and
`TestMigrations_StampTimesInTheStoredForm` fails on a migration whose SQL,
comments aside, uses strftime's `%SZ` or `%fZ`. Reads accept the older forms too.

The primary tables are:

| Table | Purpose |
|---|---|
| `farms` | Top-level organizational unit; holds default scheduling policy |
| `queues` | Belongs to a farm; jobs are submitted to a queue |
| `jobs` | One row per submitted job; holds verbatim OpenJD template and the job's `note` (written at submission and by `SetJobNote` only, never by `UpdateJob`) |
| `job_dependencies` | Cross-job `depends_on` edges; gates dependents in `blocked` |
| `steps` | One row per step in a job; tracks dependency graph |
| `tasks` | Atomic work unit; one per expanded parameter combination |
| `task_attempts` | One row per execution attempt; holds exit code, timing, session_id |
| `task_logs` | Persisted task process output |
| `workers` | Registered workers with capabilities and status |
| `capacity_groups` | Named or sized sets of machines the server publishes a scaling signal for ([Capacity groups](#capacity-groups)) |
| `capacity_group_state` | Runtime state of a capacity group: machines requested, degraded reason, backoff |
| `products` | Product/preset catalog above OpenJD (built-in, installed, custom) |
| `labels` | Admin-defined job labels: `name` (unique ignoring ASCII case, kept as typed), `color` (a palette key), `description` |
| `job_labels` | The labels each job carries, `(job_id, label_id)`; cascades from both a job and a label delete. `job_labels_label_id` serves the `?label=` filter and the per-label job count |
| `product_labels` | Each product's default labels, `(product_key, label_id)`. The key is the product's name in lower case, with no foreign key to `products`: a built-in product has no row, and the defaults outlive a deleted product |
| `compute_locations` | Named compute-location registry (curated catalog; auto-populated from worker registrations) |
| `storage_locations` | Named storage locations with per-compute-location root mappings |
| `usage_pools` | Named concurrency limits (usage pools) with `max_concurrent` cap |
| `usage_claims` | Active usage claims tied to task attempts |
| `audit_log` | Append-only log of state-changing API operations |
| `users` | Local and external accounts: role, `auth_source`, `external_id` (opt-in auth only) |
| `sessions` | Server-side browser sessions backing the session cookie |
| `api_keys` | Hashed API-key credentials with owner and revocation state |

The last three exist regardless of whether auth is enabled — the migrations
always run — but stay empty and unread until `auth.enabled` is true. See
[`docs/auth.md`](auth.md).

WAL mode is always enabled (`PRAGMA journal_mode=WAL`). Foreign keys are
enforced (`PRAGMA foreign_keys=ON`). A busy timeout of 5 s prevents immediate
SQLITE_BUSY errors under concurrent write load. Both are per connection, so
they are given in the connection string, which the driver applies to every
connection it opens, including one opened to replace a dropped connection.

**Sessions are not a first-class table.** A session is an ephemeral,
worker-side grouping of one attempt's environment setup, task and teardown. It
is identified only by the `session_id` carried on
`task_attempts` rows and on the status and log messages a worker publishes.
Persisting sessions as their own table would add no scheduling value, so
attempts reference a session by ID alone.

---

## sqi-sdk (Python library)

`sqi-sdk` (the `sqi-sdk` box in the component overview, per the [roadmap](roadmap.md))
is a pure-Python client library that talks to `sqi-server` over the same public
surface as the web UI: the REST API for everything, plus the WebSocket gateway
for live events. It lives in the repository at `clients/python/` (import name
`sqi_client`) and is versioned and released alongside the binaries.

**Module layout** (`clients/python/src/sqi_client/`):

| Module | Role |
|---|---|
| `client.py` | `SqiClient` — the HTTP transport core (default headers, `/api/v1` prefix, typed-error mapping, GET retry/backoff, health probes) plus every resource method (submit, query, manage, CRUD) and the conveniences. |
| `models.py` | Frozen dataclasses and status enums mirroring the OpenAPI component schemas, with a tolerant `from_dict` parsing layer and the `Page`/`iter_pages`/`parse_page` pagination primitives. |
| `errors.py` | The `SqiError` exception hierarchy and RFC 7807 problem-details parsing. |
| `events.py` | The optional WebSocket event stream (`SqiEventStream`, `Event`), imported lazily so the core needs no `websockets`. |

**Design notes:**

- **Sync-first.** The client is synchronous only (backed by
  `httpx.Client`).
- **Minimal dependencies.** The only required runtime dependency is `httpx`, so
  the library can be embedded in DCC Python environments (Maya, Houdini, Nuke).
  `PyYAML` and `websockets` are optional extras (`sqi-sdk[yaml]`,
  `sqi-sdk[ws]`), imported lazily and never required by the core.
- **Authentication.** `SqiClient` takes a `token` argument, falling back to
  `$SQI_TOKEN` then `$SQI_API_KEY`, and sends it as `Authorization: Bearer` on
  every request and on the WebSocket upgrade. A `headers` mapping is still
  accepted and is merged in afterwards, so an explicit header wins over the
  resolved token, for a gateway that expects its own scheme. A 401 or
  403 raises `SqiAuthError`. The credential to use is an API key issued from the
  web UI or `POST /api/v1/api-keys`; see [`docs/auth.md`](auth.md).

See [`docs/python-client.md`](python-client.md) for the full client reference.

---

## OpenJD extensions

sqi validates template `extensions` against a registry and supports a vendor
(`SQI_`) namespace for sqi-defined extensions, with a promotion path to upstream.
See `docs/openjd-extensions.md` for the registry, namespacing convention, and the
contribution-doc pattern.

## Product catalog

Products are the catalog layer over OpenJD templates: a named, versioned wrapper
(metadata + stored template) that lets clients submit jobs without handling raw
template files. The `internal/product` package overlays embedded built-ins on
stored `custom`/`installed` products; the REST surface is at `/api/v1/products`.
See [`docs/products.md`](products.md) for the full reference.

The **preset library** (`internal/presetlib`) extends the product catalog with a
remote index of ready-made product definitions. It exposes `/api/v1/presets`
endpoints for browsing and installing presets; installed presets become products with
`source: installed`. See [`docs/preset-library.md`](preset-library.md).

---

## Further reading

- [`docs/configuration.md`](configuration.md) — Every configuration option with defaults and environment variable names.
- [`docs/api.md`](api.md) — REST API reference with worked examples.
- [`docs/python-client.md`](python-client.md) — Python client (`sqi-sdk`) reference.
- [`docs/development.md`](development.md) — Local setup, test commands, adding a new endpoint.
- [`docs/compute-locations.md`](compute-locations.md) — Compute-location registry: auto-registration, curation, step affinity, and storage-location roots.
- [`internal/store/migrations/`](https://github.com/uberware/sqi/tree/main/internal/store/migrations) — Full schema DDL.
