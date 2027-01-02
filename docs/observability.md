# sqi Observability Guide

This document covers the two log channels in sqi, the in-UI diagnostic
panels, the REST and WebSocket APIs for consuming diagnostic logs, how to wire
diagnostic output to external systems (journald, Docker, Loki, ELK), and the
full configuration reference.

---

## Two log channels

sqi produces two kinds of log output, with different purposes and flows.

| | Task logs | Diagnostic logs |
|---|---|---|
| **What** | stdout/stderr of a task process running under a worker | sqi-server's and sqi-worker's own structured `slog` output |
| **Who writes** | The task's child process | The sqi binaries themselves |
| **Transport** | NATS JetStream `task.logs.<workerID>.<taskID>` | Core NATS `worker.diag.<workerID>` (best-effort); server logs go in-process |
| **Persistence** | Durable; held in JetStream until the server writes it to the state store (up to 96 h, or until the stream's share of broker storage is full) | In-memory ring buffer on the server; lost on server restart |
| **Where to read** | Task detail → log tab in the web UI | Worker detail panel, Admin → Server log, or REST/WS API |
| **Disable** | Not configurable (always streamed for running tasks) | Server: `SQI_DIAGNOSTICS_BUFFER_SIZE=0`; worker: `SQI_DIAGNOSTICS_ENABLED=false` |

### Task logs

When a worker executes a task it captures the process's stdout and stderr
through a `logstreamer` and publishes them in chunks to the JetStream subject
`task.logs.<workerID>.<taskID>`. The server's consumer writes each chunk to the state store and
fans it out over WebSocket so the task log page updates live. Because JetStream
retains messages, you can reload the log page and still see all output.

The task log also holds the output of the OpenJD environments the task runs
in, the job's and the step's: what each `onEnter` and `onExit` action prints
reaches the log in session order (every `onEnter`, the task, then every
`onExit` in reverse), on the stream it was printed on, with
`openjd_redacted_env` values replaced as in the task's own output: in an
`openjd_redacted_env` directive itself, and in every later line, an
`openjd_env` directive included. A value is known only once its directive has
been read, so a line printed on stderr just after it can reach the log before
the value is. An `openjd_redacted_env` line the worker cannot apply (a
malformed one, or one printed on stderr) is shown as
`openjd_redacted_env: <redacted>`.

The worker adds no header lines. It writes two kinds of line that start with
`sqi: `, on stderr:

- a malformed `openjd_env`, `openjd_redacted_env` or `openjd_unset_env` line an
  environment printed was ignored, and why (the line itself is not repeated);
- a command was found on a `PATH` an environment set, so the worker's
  [`worker.commands`](worker-configuration.md#workercommands) entry or detected
  install for it was not used.

It also writes one line with no prefix. When an `onEnter` or `onExit` prints a line
over 4 MB, `[output line exceeded 4 MB — truncated]` takes its place, on the same
stream, and the rest of what the action prints on that stream is dropped.

[`SQI_LOG_CHECKS`](openjd-extensions/sqi-log-checks.md) do not see these lines.

When a task ends on the worker (it succeeds or fails), the environments are
exited before its final status is reported, so the task shows done only once its
`onExit` actions have finished, with their output sent to the log first. A
canceled task shows canceled at once, and the output of the `onExit` actions the
worker then runs follows it into the log. When the worker hands a task back as
it shuts down, the task is returned at once and its `onExit` output stays in the
worker's own debug log, since the task runs again elsewhere. A task whose
environments could not all be entered, because an `onEnter` failed or a shutdown
stopped it, waits longer: its failure or hand-back is reported once the `onExit`
actions have run, each bounded only by its own `timeout`. An `onExit` that fails
is logged by the worker as a warning and does not change the task's outcome.

A finished task's status waits for its `onExit` actions for at most
[`worker.environment_exit_wait`](worker-configuration.md#workerenvironment_exit_wait)
(10 minutes by default). Stopping the worker once its shutdown grace period
has passed also ends the wait. When the wait ends early, the worker reports
the outcome the task already reached at once, logs a warning (`executor:
publishing the task's status before its environments' onExit finished`), and
lets the `onExit` run on to its own `timeout`, its further output not in the
task log. An `onExit` with no `timeout` is stopped after 300 seconds, so give a
long one a `timeout` of its own.
Canceling a task does not cut its `onExit` short, whether the task was still
running or had finished: the task shows canceled at once, and the worker still
runs its `onExit` and sends its output to the log.

A task ends when its process has exited and its output has closed. A job the
task's script started in the background stays in the task's process group (on
Windows, its job object, or among the processes
[followed out of it](#task-memory)), so the task waits for it and its output is
captured, as for any process the task waits for. A process that left the
group can keep the output open after the task exits, such as a daemon that
called `setsid`, or Unreal Editor's UnrealTraceServer. The task then ends 5
seconds after its process group has exited, and the worker logs a warning.
That process is not killed, but later output is not captured. An OpenJD
environment's `onEnter` or `onExit` action runs in a process group of its own
(on Windows, a job object), as a task does, and its 5 seconds count from its
own exit. A service it starts in the background keeps running after a normal
exit, for the session's tasks, and its later output is dropped. A `timeout:`
on the action, or a cancel, stops everything the action started, by the
action's `cancelation:` method: `TERMINATE` (the default) kills it at once;
`NOTIFY_THEN_TERMINATE` notifies it, waits until it has exited or the notify
period has passed (30 seconds when the action names none), then kills it.
A Docker container the action or task named with `--cidfile` is stopped too,
since signaling `docker run` does not stop it (see
[Stopping containers](#stopping-containers)).
Every process of a task or action carries `SQI_PROCESS_TREE` in its
environment. On Linux and macOS, when a killed worker is restarted on the same
data directory, it kills the process trees its predecessor left running before
it registers, and logs `killed a process tree the previous worker left
running` for each tree (see [`worker.data_dir`](worker-configuration.md#workerdata_dir)).
Ending the session kills nothing.

### Task progress

A task reports progress by printing directives on stdout:

```sh
echo "openjd_progress: 42.5"
echo "openjd_status: rendering frame 3"
```

`openjd_progress` takes any finite number from 0 to 100, including a float; the
worker stores it as an integer percent rounded down. `openjd_status` sets a
free-text status. Both are honored on stdout only. The worker publishes changes
as snapshots throttled to at most one per 2 s per attempt, and the server keeps
only the latest snapshot of each attempt.

The snapshot is exposed as:

- **Tasks** (`GET /api/v1/jobs/{id}/tasks`, `GET /api/v1/tasks/{id}`) and
  **attempts** (`GET /api/v1/tasks/{id}/attempts`): `progress` (integer
  percent), `status_text` and `progress_at` (RFC 3339). A task shows its latest
  attempt's snapshot; all three are omitted until one is reported, and for a
  `pending` or `ready` task (never leased, or requeued for a retry).
- **Jobs** (list items and job detail): `progress_percent`, a number from 0 to
  100. It is `(succeeded + running progress) / (total - canceled) * 100`, where
  running progress is the sum of each running task's `progress` as a fraction of
  one (a running task that reports none counts as zero). It is present on
  job list items and on job detail, and is `null` when the job has no
  non-canceled tasks or its task counts could not be read.
- **WebSocket**: task events on the `jobs` and `jobs/{id}/tasks` subjects carry
  `progress` and `status_text` when the event is a progress snapshot.

A succeeded task keeps its last progress; a retry starts a new attempt with no
progress.

Status text is cleaned before it is stored: control characters are removed
(tabs and line breaks become spaces) and the text is cut to 1024 bytes, both on
the worker and again on the server.

### Remaining time and ETA

A job's remaining work is reported as `remaining_seconds`, with the figure it
came from in `remaining_basis` and the server time it was computed in `as_of`.
All three are on job detail, and on job list items (`GET /api/v1/jobs`) only when
requested with `?include=timing`, the same opt-in the queue figures below use.

**`estimated_seconds`** is the submitter's estimate of the job's total task run
time. Set it with the `estimated_seconds` query parameter on `POST /api/v1/jobs`,
with the `estimated_seconds` field when submitting from a product, or later with
`PATCH /api/v1/jobs/{id}` (`null` clears it). It is the sum of task run time, not
wall-clock: 100 tasks of 60 s each is `6000` however many workers share them. It
stops mattering once a multi-task job has a measured succeeded task in every
step that still has work left, because the measured run times take over.

`remaining_seconds` follows five rules, tried in order:

1. A finished job (completed, failed or canceled) has `0`, basis `finished`.
2. A running job whose only unfinished tasks are running, each with progress and
   at least 30 s elapsed, sums each task's linear projection, basis `progress`.
3. A job whose every step with unfinished tasks has a succeeded task with a
   measured run time prices each not-started task at its step's mean measured
   run time and each running task at that mean less its elapsed time (or its
   linear projection when it has one), basis `measured`. A succeeded task is
   measured only when its latest attempt recorded an end no earlier than its
   start, so a step whose only succeeded tasks lack one falls through to rule 4.
4. A job with `estimated_seconds` scales it by the fraction not yet complete,
   basis `estimate` (a job with no non-canceled tasks and an estimate reports `0`).
5. Otherwise `remaining_seconds` is `null` and `remaining_basis` is omitted.

`remaining_seconds` is also `null` if the timing inputs could not be read or the
job is missing from the timing read; the response is still `200` and the failure is logged at warn.

**Queues** (`GET /api/v1/queues`, `GET /api/v1/queues/{id}`) carry the figures
below only when requested with `?include=timing` (comma-separated and repeated
values both work; an unknown value is a `400`). Without it the server does not
compute them and the keys are absent: the read costs time proportional to the
succeeded tasks in unfinished jobs, so only callers that show the figures
should ask. The fields are `unfinished_jobs`, `work_remaining_seconds` (the sum of the unfinished jobs' known
figures), `jobs_without_estimate` (unfinished jobs whose figure is `null`),
`running_tasks` and `as_of`. They are absent together if the read failed, and
from the create and update responses, which never carry them. A client refreshes the figures between
reads: displayed remaining = `max(0, work_remaining_seconds − running_tasks ×
(now − as_of))`, and ETA = `now + displayed remaining / max(1, running_tasks)`.
A paused queue shows "paused" instead of an ETA. The ETA is exact for one worker
and rough on a larger farm, since it assumes the running tasks keep draining the
work in parallel and ignores tasks that cannot run in parallel.
It also omits the `jobs_without_estimate` jobs, so show that count beside it.

A job submitted from a product also reports `product_name` and `product_version`:
the catalog product and its version at submission time, omitted for a raw
template.

### Task memory

Each attempt reports its **peak memory**: the highest total, sampled about once
a second, of every process the attempt ran. That is the task and every process
it starts, plus its environments' `onEnter` and `onExit` actions and whatever
they leave running in the background (a licence or render service, say). The
total is raised to any higher peak the operating system kept for a tree or a
process (the floor in the table below), so a spike between samples is still
seen where the OS records one. The worker sends the figure with the attempt's
terminal status. It is reported for succeeded, failed and canceled attempts,
and for an attempt that failed while entering its environments.

The figure is exposed as:

- **Attempts** (`GET /api/v1/tasks/{id}/attempts`): `peak_memory_bytes`.
- **Tasks** (`GET /api/v1/jobs/{id}/tasks`, `GET /api/v1/tasks/{id}`):
  `peak_memory_bytes` of the task's latest attempt, omitted for a `pending` or
  `ready` task, as progress is.
- **Jobs** (list items and job detail): `peak_memory_bytes`, the highest peak of
  any attempt of the job's tasks, and `peak_memory_task_id`, the task whose
  attempt reached it first. A retried attempt's peak counts too.
- **Web UI**: the job page's "Peak memory" field, the task table's "Peak memory"
  column and each attempt's entry, in 1024-byte steps (`12.4 GB`).

All of them are omitted while unknown: a worker older than 0.7.0, a platform
the worker cannot measure, or an attempt that ended before any sample.

**While a task runs**, the worker page's "Active tasks" cards show the memory it
holds now, and `GET /api/v1/workers/{id}` returns it as
`current_tasks[].memory_bytes`. It is the last sample, not a running peak, sent
on the worker's heartbeat (`worker.heartbeat_interval`, 15 s by default), so a
task shows none until its first one. The server keeps it in memory only: it is
blank after a restart or a failover until the next heartbeat, and once the
heartbeat is older than `scheduler.heartbeat_timeout`.

What is counted depends on the operating system:

| OS | Memory of each process | Floor |
|----|------------------------|-------|
| Linux | `RssAnon` + `VmSwap` from `/proc/<pid>/status`: private memory, resident or swapped out. Page cache and shared file mappings are not counted. | None: Linux keeps no per-process peak of private memory. |
| macOS | The physical footprint (`phys_footprint`, Activity Monitor's "Memory" column). | The largest lifetime peak footprint of any process in the trees. |
| Windows | Committed memory (Task Manager's "Commit size"), summed over the tree's processes. | The job's peak committed memory, which the kernel tracks constantly. |

How a tree's processes are found:

- **Windows**: each action and the task run in a job object that every process
  they start joins. Windows starts a packaged app, such as the Microsoft
  Store's Python, outside that job when another program in the job starts it
  (`cmd`, PowerShell, a virtual environment's `python.exe`), and likewise the
  programs a packaged app starts. The worker finds those by following parent
  process IDs, and counts them and stops them with the rest of the tree. An
  environment's job is kept open after its action exits, until the attempt
  ends, so the processes it left running are still read.
- **Linux and macOS**: a tree is the process group of the action or the task,
  plus every process the worker has seen being started by a member (a daemon
  that leaves the group with `setsid`, as the Deadline adaptor runtime's does,
  is counted through its parent), plus everything those start. When an
  environment action exits, the worker also adopts any process started since
  the action that carries the action's process-tree token in its environment,
  for a daemon whose launcher came and went between two samples. A tree with no
  process left is dropped (an environment action's only once that adoption has
  run), so a later process that reuses its group ID is never counted.

Known gaps:

- On Windows the job's floor leaves out a process outside the job, so that
  process's spikes between samples are missed. The process is missed altogether
  if the one that started it started and exited between two samples.
- On Linux a spike shorter than a sample is missed. On macOS and Windows the
  floor catches a spike of one process (macOS) or one tree (Windows), but not a
  combined spike of several trees between two samples.
- On macOS a process's floor is read only while it is alive, so a spike in the
  last second before it exits can be missed.
- On macOS 27 an Apple-signed program hides its environment, so the token scan
  cannot adopt one that left the group with its launcher gone within a second
  (Apple's `/usr/bin/python3` stub starting a daemon, say); a daemon seen being
  started is still counted.
- On Linux, with
  [run-as-user isolation](worker-configuration.md#isolation--run-as-user-task-execution),
  the token scan needs a worker that may read another account's process
  environment (root with `CAP_SYS_PTRACE`). Without it, only processes seen
  being started are adopted.
- A process started by a system service at the task's request (Task Scheduler,
  launchd, systemd, WMI) is outside every tree and is not counted.
- A Docker container is counted only when the task names it, as below. A
  container shorter than a second may be missed, and memory it has swapped out
  is not counted.

**Containers.** `docker run` hands the workload to the Docker daemon (containerd,
or a virtual machine under Docker Desktop and colima), outside every tree. The
worker therefore asks the daemon about each container the task names, once a
second, and adds its private memory to the attempt's total. A container is named
by an ID file in the session's working directory, `sqi-*.cid`, as `docker run
--cidfile` writes it:

```sh
docker run --rm --cidfile {{Session.WorkingDirectory}}/sqi-render.cid <image>
```

The built-in `container` product does this. A custom product or template without
the option reports only the memory of the `docker` client.

- The daemon is the one the **worker's** environment names: `DOCKER_HOST`, else
  its current Docker context. A task that points `docker` at another daemon is
  not measured.
- Only a local socket or named pipe is used. A remote daemon (`tcp://`,
  `ssh://`) is not measured.
- The worker needs access to the daemon. When it cannot reach it, it logs one
  warning and the figure counts the client alone.
- Podman is not covered.
- Each sample asks about at most 16 containers, those with the newest ID files,
  leaving out any the daemon no longer has.
- For the memory figure, the worker does not check that a container named in
  the file is the task's own: a task that names another container by its full ID
  is charged its memory. It does check before [stopping](#stopping-containers)
  one.

#### Stopping containers

Signaling or killing `docker run` leaves its container running. So when the
worker stops a task or an environment action (a cancel, a timeout, a stall,
`openjd_fail`, or the worker shutting down), it first ends the processes by the
action's `cancelation:` method and then kills the containers that action named
with `--cidfile`, before it reports the task's status. Under
`NOTIFY_THEN_TERMINATE`, an attached `docker run` relays the notification to the
container, which has the notify period to exit. A container started with
`docker run -d` gets no notification and is killed.

- A container is stopped only if it was started with an ID file in the session's
  working directory, given as an absolute path, as
  `{{Session.WorkingDirectory}}/sqi-render.cid` is. The daemon records that path,
  so a task cannot have the worker stop someone else's container by writing its
  ID into a file. Any other, one started with a relative `--cidfile` included, is
  left running, with a warning.
- Only containers named since the stopped action started are killed. A service
  container an `onEnter` started and left running stays up for the `onExit` to
  stop. A file that holds no ID yet when an action starts is not that action's,
  so a container still being started by an earlier action is left too. A
  container a background process from an earlier action starts later, during
  this one, is killed with it.
- A working directory's newest 1,024 ID files are read. With more, the worker
  logs a warning when it stops the action, and the older ones' containers are
  left running.
- Nothing is stopped when a task or action ends by itself, whatever its exit
  code.
- When a worker is killed outright, its containers run until a worker starts
  again on the same [`data_dir`](worker-configuration.md#workerdata_dir). Before
  it registers, that worker kills every container named in the working directory
  of a session its predecessor had open, a service an `onEnter` started included.
  It does not touch the containers of other workers on the host, or of sessions
  that had ended. It waits at most about 10 seconds for Docker, and starts
  whether or not Docker answers; a container it could not ask about is tried
  again at the next start.
- The limits above apply: the worker's own daemon, over a local socket or pipe,
  with access to it, and not Podman. If the worker cannot reach the daemon, or
  the daemon refuses, it logs a warning naming the container. A container that
  daemon does not have, such as one a task started on another daemon, is passed
  over without a warning.

**Overhead.** One sampler serves the whole worker. Each sample lists the
machine's processes once (on Windows once for each running task and environment
action, to follow processes that Windows starts outside the task's job object)
and reads the memory of the attempts' processes only. On Linux a process's
`/proc/<pid>/stat` is read when it first appears, and every process's is re-read
every 10 seconds rather than on every sample. The CPU time of one sample with
four tasks running, from `BenchmarkSampleTick` (`internal/worker/memwatch`)
plus, on Linux, a tenth of `BenchmarkLister_Refresh`
(`internal/worker/proctree`) for the re-read:

| Host | Processes | CPU per sample | Share of one core |
|------|-----------|----------------|-------------------|
| macOS 27, Apple silicon | 777 | 0.27 ms | 0.03 % |
| Linux (WSL 2, 12 cores), idle | 2,035 | 3.7 ms | 0.4 % |
| Linux (WSL 2, 12 cores), every core busy | 2,035 | 7.6–8.1 ms | 0.8 % |

### Diagnostic logs

Both binaries write their own operational output (scheduler decisions, worker
registration, errors, etc.) using Go's structured `slog`. This output is
written to stderr in JSON format by default (see
[Log format](#log-format-and-level)); set `log.file` to write it to a rotating
file instead. A Windows service has no stderr, so it always writes a file, by
default `C:\ProgramData\sqi\logs\<service-name>\<service-name>.log` (see
[Log destination](#log-destination)). When diagnostics are enabled (the
default), the logs are also forwarded to the server's in-memory ring buffer and
shown in the web UI, so operators can see why a worker is misbehaving without
logging in to the host.

Each worker runs a fan-out sink that publishes every log
record as a JSON `DiagLogMsg` to the core-NATS subject
`worker.diag.<workerID>`. The server subscribes to `worker.diag.>` and stores
arriving records in its buffer. The server's own slog records bypass NATS and
feed the same buffer in-process via a fan-out handler. Diagnostic records go
over core NATS, not JetStream, because they are best-effort: a brief network
outage leaves some lines missing from the UI.

### The embedded broker's own log

With the embedded broker (`nats.mode: embedded`, the default), `sqi-server`
writes nats-server's own warnings and errors to its log, and so to the
diagnostics buffer, each under a fixed message with the broker's text as an
attribute:

| Message | Level | Attribute | What it is |
|---|---|---|---|
| `bus: nats server error` | `ERROR` | `error` | A broker error: a stream that cannot store a message (`JetStream failed to store a msg on stream 'SQI > SQI_TASK': ...`, `Filestore [SQI_TASK] Critical write error: ...`), an accept error such as `too many open files`, a refused connection (`authentication error`). |
| `bus: nats server warning` | `WARN` | `warning` | A broker warning, such as `Auth callout service returned an error: not authorized`, or a slow consumer report (`Slow Consumer Detected: MaxPending of ... Exceeded`, `Slow Consumer Detected: WriteDeadline of ... exceeded`): a client too slow to keep up, whose messages are dropped or whose connection is closed. |
| `bus: nats server notice` | `DEBUG` | `notice` | A broker notice: startup and shutdown messages, and `Slow Consumer Recovered`. Logged only at `log.level: debug`. |
| `bus: nats server fatal error` | `ERROR` | `error` | A failure that stops the broker, such as a port already in use. |

The broker's debug and trace output is not logged.

A line identical to one logged at the same level in the last minute is
dropped. If any copy was dropped, the line is logged again when the minute
ends, with a `suppressed` attribute giving the number of copies dropped, and a
new minute starts; so a count is reported at most a minute late. A copy that
arrives after the minute, before that report, carries the count instead. When
the server stops, the counts still pending are logged. A broker stream that
can no longer store anything logs the same error every couple of seconds,
which is logged as one line a minute. Lines that name a connection (its
address and client ID) differ every time, so none of them is dropped.

Normal operation logs none of these at `WARN` or above. A worker whose broker
credential was revoked, or was never enrolled, retries with growing delays
(about 2, 6, 14, 30, 62 and 120 seconds after the first refusal) and gives up
after the last of them, about two minutes in. Each refusal logs a `bus: nats
server error` naming the connection, next to sqi's own `bus: auth callout
refused ...` warning, so a worker causes about seven of each. The broker's
`Auth callout service returned an error: not authorized` warning names no
connection, so it is logged at the first refusal and then once a minute with a
`suppressed` count.

An external broker (`nats.mode: external`) keeps its own log; `sqi-server`
logs none of it.

### When an embedded broker stream cannot store

A stream the embedded broker can no longer write to (a full data volume, or no
file descriptors left) is reported by `sqi-server` itself, which then
restarts the broker in place once the cause has cleared. See [When the broker
cannot store](operations.md#when-the-broker-cannot-store-a-full-data-volume-or-no-file-descriptors)
for what it does.

| Message | Level | Attributes | What it is |
|---|---|---|---|
| `bus: the broker can no longer store messages on a stream` | `ERROR` | `stream`, `error`, `impact`, `remediation` | The first break of an outage. `stream` is `all (JetStream is disabled)` when nats-server shut JetStream down. |
| `bus: another broker stream can no longer store messages` | `WARN` | `stream`, `error` | A further stream broke before the broker recovered. |
| `bus: the broker cannot restart yet` | `WARN` | `error` | The data directory does not take a write yet, or too few file descriptors are free. At most once a minute. |
| `bus: restarting the broker` | `INFO` | `stream` | The restart begins. Not logged again for the retries after a failed start. |
| `bus: the broker restarted and stores messages again` | `INFO` | `broken_for` | The restart is done. |
| `bus: the broker restart failed` | `ERROR` | `error`, `failed_attempts`, `impact` | The new broker did not start; every passing check tries again. At most once a minute; `failed_attempts` counts the attempts since the last one. Not logged when `sqi-server` stopping ended the restart. |
| `bus: consumers did not come back after the broker restarted` | `ERROR` | `consumers`, `impact`, `remediation` | Restart `sqi-server`. |

While a stream is broken, `GET /readyz` answers 503 with the `nats` check
reading `nats stream <stream> cannot store messages since <time> (<error>);
the broker restarts once its data directory is writable`.

Workers keep their log chunks meanwhile and send them again until the stream
stores them. Their own log shows it:

| Message | Level | Attributes | What it is |
|---|---|---|---|
| `logstreamer: log chunk not acknowledged; retrying` | `WARN` | `msg_id`, `failures`, `error` | The broker did not store a chunk. On the first failure, then at most once a minute. |
| `logstreamer: log chunk stored after retrying` | `INFO` | `msg_id`, `failures` | Delivery resumed. |
| `logstreamer: dropped log chunks the broker has not stored` | `WARN` | `dropped`, `max_pending_bytes` | The worker held 32 MiB of unstored chunks and dropped the oldest. At most once a minute. |
| `logstreamer: log chunk cannot be sent; dropped` | `ERROR` | `subject`, `msg_id`, `chunks`, `error` | A chunk over the broker's payload limit, or the connection closed for good. Logged at most once a minute; `chunks` counts the ones dropped since the last such line, and `subject` and `msg_id` name the first chunk of the send that logged it. |
| `logstreamer: shutdown left log chunks unsent` | `WARN` | `dropped` | The worker stopped before the broker stored them. |

---

## Task-state health signals

### `assigned` as an anomaly

Under the lease model, `assigned` is a brief handoff window: the worker that
just requested work is expected to transition the task to `running` within
seconds. A task that lingers in `assigned` is an anomaly: the worker
leased it but never reported `running`.

The scheduler's **stale-assigned reaper** runs on every heartbeat-sweep tick
and returns tasks that have been `assigned` for longer than a fixed internal
timeout (30 s, `AssignedTaskTimeout`; not a config key) to the
`ready` queue. The 30 s are counted up to the point the server has applied
the workers' status reports, not up to now, so a backlog of reports does not
make running tasks look stuck (see [Ingest lag and liveness](#ingest-lag-and-liveness)).
If the task's job is then idle (no other tasks in flight), the job is demoted
from `running` back to `pending` so it does not appear stuck.

Frequent reaper activity on a particular worker means the worker is taking
leases but failing to start them; look for WARN-level lines in the
worker's diagnostic panel (see [Worker diagnostics panel](#worker-diagnostics-panel)).

### Per-worker health from heartbeat + running state

The server infers worker health from two signals:

1. **Heartbeat staleness.** Heartbeats are retained (busy workers holding
   tasks do not issue lease requests, so the long-poll itself is not a
   liveness signal). A worker whose last heartbeat is older than
   `scheduler.heartbeat_timeout` (default 30 s) is marked offline and its
   tasks are reclaimed. The age is measured up to the point the server has
   applied the heartbeats waiting for it, not up to now (see
   [Ingest lag and liveness](#ingest-lag-and-liveness)). A worker marked
   offline whose heartbeats keep arriving is asked to register again and
   comes back online.

2. **Missing `running` within the tight window.** A task in `assigned` that
   does not transition to `running` within the fixed 30 s reaper window is
   reclaimed by the stale-assigned reaper. No worker self-report is needed: the
   server's ledger is authoritative. The one possible divergence, a task the
   server assigned whose reply was lost, is caught by the same reaper window.

### Ingest lag and liveness

Heartbeats and task status reports reach the server through two broker
streams, `SQI_WORKER` and `SQI_TASK`, and the server applies each to the store
in order. When it falls behind (the process was paused, the database stalled,
or the server is overloaded), the store holds older state than the streams.
The heartbeat sweep, the stale-assigned reaper and attempt reconciliation
judge workers and tasks by how far each stream has been applied, so they wait
rather than take live workers offline on heartbeats that are still queued.
[After a backlog: waiting for the consumers](architecture.md#after-a-backlog-waiting-for-the-consumers)
describes the mechanism.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_scheduler_ingest_lag_seconds` | gauge | `consumer` | How far the newest ingest marker each consumer has applied trails now, by `consumer` (`worker` for heartbeats and registrations, `task` for status reports). Before a consumer's first marker it is the time since the scheduler started, so a newly promoted leader or a restarted server still working through a backlog shows its whole wait. The scheduler publishes a marker into each stream every 2 s, so a healthy server reads a few seconds at most. |
| `sqi_scheduler_ingest_pending` | gauge | `consumer` | Messages the consumer failed to apply and will receive again. The liveness checks leave alone the workers, tasks and attempts these name. |
| `sqi_scheduler_worker_reregister_requests_total` | counter | `outcome` | Requests asking a worker the server holds offline, whose heartbeats still arrive, to register again, by `outcome`: `accepted`, `refused` (the worker declined, as it does while it is retiring), or `error` (no reply, or one that would not decode). |

The gauges are refreshed on the heartbeat-sweep tick, about every 15 seconds,
on the leader only. A lag that keeps growing means the server cannot keep up
with its streams: until it does, a worker that has died is marked offline
late by about the lag, and its tasks wait that much longer to be reclaimed.

Alert on `consumer="worker"` well below 120 s, a minute for instance.
`SQI_WORKER` keeps a message for 2 minutes, so a worker consumer that falls
that far behind loses heartbeats before it reads them. The server notices the
skip in the stream and holds the heartbeat sweep (and the capacity sweep's
removal of vanished ephemeral members) at the point it had read to before the
skip, until it has read a whole `scheduler.heartbeat_timeout` of the stream
past it, so the lost heartbeats do not read as silence. A consumer that stays
at the expiry front keeps skipping, and the hold keeps going: no live worker is
taken offline, but neither is a dead one until the consumer catches up. The
`task` consumer's stream keeps messages for 24 hours and has no such limit.

A rising `error` count means offline workers are not answering on their control
subject, so they stay offline until their broker connection drops.

Log lines (server log and Admin → Server log):

- `scheduler: process pause detected` (Warn, with `gap`): two of the
  scheduler's 2 s marker ticks were more than 6 s apart, or one tick's own
  work (two marker publishes, each bounded at 2 s) took longer than that, so
  the process was not running in between (a VM pause, `SIGSTOP`, a host that
  slept). For
  `scheduler.heartbeat_timeout` afterwards the liveness checks judge by the
  moment the pause began, so every live worker has time to heartbeat again.
- `scheduler: liveness sweep held back until the consumers catch up` (Info,
  with `worker_caught_up_to` and `task_caught_up_to`): a consumer trails now by
  more than a sweep interval. Logged once when such an episode starts.
- `scheduler: worker messages expired from the stream unread; liveness held
  until the consumer reads a heartbeat timeout past them` (Warn, with
  `skipped`, `first_read_after` and `heartbeat_timeout`): the worker consumer
  fell more than 2 minutes behind and `SQI_WORKER` dropped messages it had not
  read, so the heartbeat sweep is held as described above. Logged once per
  hold; skips while it lasts extend it silently.
- `scheduler: asked an offline worker to register again` (Debug, with
  `worker_id`): a heartbeat arrived from a worker the store holds offline, so
  the server asked it to register again. Each worker is asked at most once per
  `scheduler.heartbeat_timeout`.

### Why isn't my job running? — Unschedulable tasks

Unlike `assigned` lingering (an anomaly on an otherwise-progressing task),
"unschedulable" answers the more common operator question: a `ready` task
never gets picked up. It means no online worker can satisfy that task's
requirements (a farm, queue or compute-location mismatch, an unmet hardware
amount or capability-attribute requirement, or a usage pool at capacity), and
the task has waited longer than the grace period below, which rules out a
worker that has not polled since the task became ready. When
[`scheduler.hold_worker_after`](configuration.md#schedulerhold_worker_after) is
set, it can also mean that a worker could run the task but has no room for it
(see [Waiting for room](#waiting-for-room)).

The scheduler's **unschedulable sweep** runs on every heartbeat-sweep tick
(the same tick as the stale-assigned reaper above) and reuses the same
worker-eligibility check the assignment path uses to hand out leases. It is
read-only and changes only the annotation described below, never scheduling.
A `ready` task is flagged once it has waited longer than
`scheduler.unschedulable_grace` (default 30 s) with no eligible online
worker, or while it waits for room; setting the grace period to `0` disables the
sweep entirely. See
[`scheduler.unschedulable_grace`](configuration.md#schedulerunschedulable_grace)
for the config knob.

Where it surfaces:

- **Task**: the `unschedulable_reason` field on `GET /api/v1/tasks/{id}` (and
  in task list/detail responses), a human-readable string such as
  `no online workers` or `no eligible online worker: <reason>`, where
  `<reason>` is one of `farm mismatch`, `queue affinity`,
  `compute location mismatch`, `amount requirement not met`,
  `attribute requirement not met`, `usage pool at capacity`, or a
  `worker EXPR limits are tighter than this server's: …` sentence naming both
  numbers and both config keys (see below), or, for a task that references a
  `loc://` storage location,
  `storage location "<name>" has no root for compute location "<location>" and no default root`.
  When a capacity group whose
  provider acts could bring a machine that runs the task, the reason is
  `waiting for capacity group <name> to wake a machine` (a named group) or
  `… to launch a machine` (a sized group) instead; see
  [Waiting tasks](capacity.md#waiting-tasks). A task waiting for room shows
  `waiting for room on a worker: needs <what it needs>`; see
  [Waiting for room](#waiting-for-room). Empty/absent means schedulable.
- **Job**: `task_counts.unschedulable`, the number of `ready` tasks currently
  flagged. It is a subset of `ready`, not a separate task status.
- **Web UI**: an "Unschedulable" badge on the job detail page (per affected
  task) and a matching count on the job's row in the job list.

The signal clears itself: every sweep tick re-evaluates flagged tasks, so the
reason string clears once a matching worker comes online or the task leaves
`ready` (assigned to a worker or canceled), with no acknowledgement needed. If a
job's badge won't clear, check the [Worker diagnostics panel](#worker-diagnostics-panel)
and the task's reason string together: a `queue affinity` or
`compute location mismatch` reason usually points at a worker configuration
mismatch rather than a capacity shortfall. When a matching worker is online but
has no room for the task, the reason can change to
[waiting for room](#waiting-for-room) instead of clearing.

The `worker EXPR limits are tighter…` reason is a configuration mismatch,
not a capacity one. The scheduler withholds EXPR work from any worker whose
advertised `expr.*` caps undercut the limits this server accepts templates
under, and it names both numbers and both config keys. Three things to know:

- A job with a recorded extension list gets an exact answer. The gate reads
  the extension list recorded on the job row at submission, so a job flagged
  with this reason declares `EXPR`. The fix is to raise the workers'
  `expr.*` keys, or lower the server's `openjd.expr_*` keys. See
  [Server → EXPR expression limits](configuration.md#4-every-worker-must-be-at-least-as-generous-as-this-server).
- A job with no recorded list can show this reason even though it uses no
  expressions. A job row without `jobs.declared_extensions` carries no list,
  and for those alone the gate falls back to scanning the raw template for the
  bytes `EXPR` *and* `extensions`. A base-spec template that declares some other
  extension and mentions the string incidentally (a comment, or an environment
  variable such as `HOUDINI_EXPR_CACHE`) is withheld from every short worker and
  flagged with this reason. The fix is the same either way.
- With the sweep disabled (`scheduler.unschedulable_grace` ≤ `0`) this
  reason is never written, and a withheld task sits `ready` with nothing on
  it. Look at the workers instead: a short worker's page (Capabilities → EXPR
  limits) shows the same reason, and so does `expr_withheld_reason` in
  `GET /api/v1/workers/{id}`, whether or not the sweep is on. The server also
  logs one `WARN` when the short worker registers, which may predate the job.
  Find it under [Admin → Server log](#admin--server-log) (component `server`),
  not in that worker's diagnostics panel: the record is the scheduler's, so it
  never travels on `worker.diag.<id>`.

#### Waiting for room

`waiting for room on a worker: needs the whole machine` and
`waiting for room on a worker: needs 8 cores, 48 GB memory` mean that an online
worker could run the task, but a worker that asked for work passed it over
because too few of its cores, or too little of its memory or GPUs, were free. The
amounts are what the task states; a task that states no core count needs the whole
machine.

- The reason is written only while
  [`scheduler.hold_worker_after`](configuration.md#schedulerhold_worker_after) is
  above `0`. With the setting off, such a task waits `ready` with nothing written
  on it.
- It appears after `scheduler.unschedulable_grace`, not after
  `hold_worker_after`, so it does not say that a worker is held. The
  [server log and metrics](#worker-hold-metrics) do.
- It belongs to the step and the core count, and stays while any task of that
  step with that core count is ready. It can therefore still say
  "waiting for room" when the task waits because its queue or farm is at its
  concurrency limit. To tell, compare `max_concurrent_tasks` of the queue and of
  the farm with the number of their assigned and running tasks.
- A worker with no free core passes over nothing. While every worker that could
  run the task is full, a task that has not been passed over yet shows no reason.

### Why did my task fail?

sqi has two separate places that can answer "why did this fail," and they
serve different questions:

| | Durable failure reason | Diagnostics ring buffer |
|---|---|---|
| **What** | A short, human-readable string on the task itself (`failure_reason`) explaining the *last* terminal failure/cancel | Deep operational log lines (scheduler decisions, worker executor errors, NATS/DB issues) |
| **Survives a restart?** | Yes: stored in the state store on the task row | No: in-memory ring buffer, lost on server restart |
| **Where** | `GET /api/v1/tasks/{id}` `failure_reason` field, the job detail's `failure_summary`, and the web UI (per-task reason string + job-level failure banner on `JobDetail`) | Worker diagnostics panel, Admin → Server log, `GET /api/v1/diagnostics/logs` |
| **Look here first** | Yes, for "which reason, how many tasks" | Only when the reason string isn't enough context |

Start with `failure_reason`. Every task that reaches terminal `failed` or
`canceled` carries one: the worker's own reported message when it sent one
(e.g. an OpenJD validation failure, a timeout, a non-zero exit), a scheduler
fallback like `"failed (exit 1)"` when the worker didn't, or a
scheduler-synthesized reason for cancellations: `"canceled: upstream step
failed"` for a cascade-cancel, `"canceled by user"` for an operator-initiated
one. It is cleared on retry, so a task that is `ready` or `running` again never
shows a reason from a previous attempt. (Reclaiming a task because its worker
went offline, restarted, shut down or handed it back while unhealthy is not a
failure: the reclaim reason, such as `worker went offline` or `worker
unhealthy`, lands only on the closed attempt, never on the task's durable
`failure_reason`.) See
[the task state machine's durable-failure-reason table](architecture.md#5-status-ingestion)
for the full list of reasons and which code path sets each one.

Job detail rolls this up. `GET /api/v1/jobs/{id}` includes a
`failure_summary` (`failed_count`, `dominant_reason`, `distinct_reasons`)
aggregated across the job's failed tasks, and the web UI's job detail page
shows it as a failure banner (e.g. "3 tasks failed — execution timeout after
120s (2 reasons)") above the task list, next to the per-task reason string
shown alongside each failed row.

Reach for the diagnostics ring buffer when the reason string isn't enough.
`failure_reason` answers *what* happened to the task; the diagnostic logs
answer why the worker process behaved that way: for example the executor line
naming the command it failed to start, or a scheduler WARN explaining a
redelivery. The [failed-task fallback](#failed-task-fallback-the-process-not-found-case)
shows that pairing on the task log page when the task log is empty.

---

## Lease wake metrics

A worker asks for work with a lease request. The scheduler walks the ready work
for it, and a request that finds nothing parks for up to 30 s, walking again
each time it is woken. A broadcast wakes every request parked on a queue: a
resumed job or queue, a released job, a retry of a worker's failed tasks
(`POST /workers/{id}/retry-failed-tasks`) that hit an error after its write may
have committed, and the tasks reclaimed from an offline or restarted worker when
one of their jobs cannot be read (then every request on every queue). A hand-off
wakes one request (cores freed by a finished or failed task, a
[worker hold](#worker-hold-metrics) taken over or ended by the sweep, or the heartbeat
sweep), or one per task made ready (new work: a submission, a promotion, a
retry, a reclaim), and each woken request passes the wake on to zero, one or two
more by what its walk found. See
[Assignment (lease-on-request)](architecture.md#3-assignment-lease-on-request).
Five metrics (subsystem `scheduler`, served at `GET /metrics`) show what that
costs: `sqi_scheduler_lease_walks_total` divided by the tasks the farm finishes
is the walks per finished task, and `sqi_scheduler_lease_outcomes_total` counts
the lease transactions those walks made. Walks mark the tasks they are leasing
and pass over each other's, so `lost` is mostly a task canceled or deleted, or a
job, queue or worker no longer leasable. `sqi_scheduler_lease_marks_total` and
`sqi_scheduler_lease_mark_wait_seconds_total` show how often walks met each
other's marks and how long they waited on them.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_scheduler_lease_walks_total` | counter | `trigger`, `outcome` | Lease walks. `trigger` is `fresh` (a new request), `broadcast` (a request woken by a broadcast, as listed above, or a disabled worker's request woken by its enable), `handoff` (woken by a hand-off for freed cores: a finished task, or a failed attempt whether or not its task was requeued), `sweep` (woken by a hand-off from the heartbeat sweep, or for a worker hold the sweep ended or another took over) or `new_work` (woken by a hand-off for tasks made ready: a submission, a dependency promotion, a retry, a requeue or a reclaim). `outcome` is `leased` (the walk leased tasks), `blocked` (it found nothing any worker could take: no ready work, or work held back by a full usage pool, a paused or full queue, a full farm or a paused job), `worker_specific` (it passed over work for a reason of this worker's own, such as its OS, tags, free cores, memory or GPUs, a hold on it, or an exclusion), `busy` (the worker had no free cores) or `error` (a store error, or a write refused because another server has taken over scheduling under high availability; this includes a walk woken by a hand-off that leased tasks and then could not read the worker's exclusions, whose tasks are still delivered). Only a walk woken by a hand-off reads the worker's exclusions, since only it has a chain to pass on, so a `fresh` or `broadcast` walk whose worker a job excludes, and which passed over nothing else for the worker's sake, is counted `blocked`. |
| `sqi_scheduler_lease_handoffs_total` | counter | `event` | Hand-off wakes. `started` counts chains started, `passed` the parked requests a woken request passed its wake on to, `stopped` the chains a woken request ended because its walk found nothing another waiter could take (including a walk that leased all the ready work there was), `exhausted` the chains that ended because a hand-off found parked on its keys only requests it may not wake (busy requests, requests it had already woken, requests of another farm, or of a worker the chain skips) and was not kept pending, `pending_recorded` the hand-offs kept for the next request to park because none was parked, or, for a new-work chain's first wake, because it woke no one, whatever was parked, `pending_consumed` those a request took as it parked, and `pending_dropped` those dropped because the queue already held four, or because no request took them within one heartbeat-sweep interval (15 s by default; the heartbeat sweep starts a new chain by then). An expired hand-off is counted when a request next parks on one of its keys or a hand-off is next recorded there, so the count can lag, and one on a key nothing touches again is never counted. A queue with ready work and no request parked at all records about one pending hand-off, and later drops it, per heartbeat tick. `started` need not equal the sum of the events that end a chain: a request that read the store before a chain reached for it and parks after resumes that chain, which may then end a second time, and a chain still running, or held pending, has not ended yet. |
| `sqi_scheduler_lease_outcomes_total` | counter | `outcome` | Lease transactions: one per task a lease walk tried to lease. `leased` took the task; `lost` found it no longer ready (another walk took it, or it was canceled, deleted or backing off) or its job, queue or worker no longer leasable; `queue_full`, `farm_full` and `pool_full` were refused by that cap; `error` failed in the store or was refused because another server has taken over scheduling under high availability. |
| `sqi_scheduler_lease_marks_total` | counter | `event` | Tasks a lease walk met marked by another walk. `deferred`: another walk was leasing it, so the walk set it aside until the end of the step's ready tasks. `passed_over`: another walk had leased it since the walk read it, so the walk made no lease transaction for it. `waited`: a task set aside was still being leased when the walk came back to it, so the walk waited for that lease. `budget_spent`: the walk leased a task set aside while the other walk's lease was still in flight, because its wait budget (250 ms in all per walk) was spent. A task set aside and never revisited, because the walk ran out of room first, counts only as `deferred`. |
| `sqi_scheduler_lease_mark_wait_seconds_total` | counter | | Seconds lease walks spent waiting for other walks' leases of tasks they set aside. Divided by `waited`, the mean wait. |

---

## Worker hold metrics

When [`scheduler.hold_worker_after`](configuration.md#schedulerhold_worker_after)
is set, a task passed over that long for lack of room has a worker held for it.
Two metrics (subsystem `scheduler`, served at `GET /metrics`) show the holds:

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_scheduler_worker_holds` | gauge | | Workers currently held. |
| `sqi_scheduler_worker_holds_ended_total` | counter | `outcome` | Holds that ended, by how. |

| `outcome` | The hold ended because |
|---|---|
| `leased` | a task it was held for was leased to the worker |
| `blocked` | something other than room stops the task, such as a full queue, farm or usage pool, or requirements the worker no longer matches |
| `unbuildable` | there is room, but the worker has no root for a storage location the task names |
| `gone` | the worker no longer finds the task at its place in line: other workers took the step's tasks, they were canceled or wait for a retry, the job or its queue was paused, the job's priority was lowered, or the job stopped using this worker after failures |
| `taken_over` | the hold was past its time limit and moved to another worker or gave its place to another step |
| `worker` | the worker went offline, was disabled, is unhealthy, retiring or asleep, or registered again with too few cores, too little memory or too few GPUs |
| `expired` | the worker did not reach the task for five minutes, because work ahead of it filled the worker |

A step that still has ready tasks keeps its wait when a hold ends, so a worker can
be held for it again.

`leased` and `gone` are both normal. `gone` is common when several large tasks
wait at once: a worker that is already empty takes the task before the held worker
has room, so the hold is no longer needed.

A hold that lasts long without ending can mean that work ahead of the waiting task
(higher priority, or older at the same priority) keeps arriving and fills only
part of the held worker. The waiting task then does not start and the rest of the
worker stays idle. Raise the large job's priority above that work, or use
dedicated workers.

Many `taken_over` mean that running tasks last longer than the time limit of a
hold, so held workers stay partly idle for long. Dedicated workers suit such a
farm better ([Large tasks on a mixed farm](openjd-submission.md#large-tasks-on-a-mixed-farm)).

The server logs each hold at Info, as
`scheduler: worker held for a task waiting for room` (with `worker_id`, `job_id`,
`step_id` and `need`) and `scheduler: hold ended` (with the same fields,
`held_for` and `outcome`).

---

## Retry and auto-park metrics

`sqi-server` exposes two Prometheus counters (subsystem `scheduler`, served at
`GET /metrics`) for automatic retry and the failure limit. See
[`scheduler.default_max_attempts` / `retry_delay` / `default_failure_limit`
and the Server → Farm → Queue → Job precedence](configuration.md#retry--failure-limits)
for the policy that drives them, and
[the task state machine](architecture.md#state-machine-task-status) for how
retry, exhaustion, and auto-park interact.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_scheduler_task_retries_total` | counter | `queue` | Total tasks re-queued to `ready` by automatic retry after a worker-reported failure. Does not include lost or reclaimed work (worker offline, stale-`assigned` reaper), which never goes through the retry decision. |
| `sqi_scheduler_jobs_autoparked_total` | counter | `queue` | Total jobs auto-parked (`status=paused`) because their cumulative genuine task failures reached the job's resolved `failure_limit`. Does not include jobs paused manually via the API. |

Both counters increment inside `internal/scheduler/failure.go`'s
`handleTaskFailed` path, alongside a structured log line:

- A retry logs at `INFO`: `"scheduler: task auto-retry scheduled"` with
  `task_id`, `failed_attempts`, `max_attempts`, and `retry_delay` attributes.
- An auto-park logs at `WARN`: `"scheduler: job auto-parked at failure
  limit"` with `job_id` and `failure_limit` attributes.

The retry line carries `task_id` and the auto-park line `job_id`, both
[diagnostic log correlation keys](#correlation-keys), so these decisions
are visible (component `server`) in Admin → Server log and
`GET /api/v1/diagnostics/logs`, in addition to the server's own log (stderr;
`log.file` when set; or, for a Windows service with no `log.file`,
`%ProgramData%\sqi\logs\<service-name>\<service-name>.log`).

## Worker exclusion and quarantine metrics

Three more series in subsystem `scheduler`, for
[worker exclusion and quarantine](operations.md#what-the-server-does-by-itself).

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_scheduler_worker_exclusions_total` | counter | `queue` | Total times a job newly excluded a worker after its repeated failures. A failed probe that excludes the worker again is not counted. `queue` is the job's queue ID. |
| `sqi_scheduler_workers_auto_disabled_total` | counter | `farm` | Total workers the server disabled for failing tasks of several jobs. `farm` is the ID of the farm whose job tipped the worker, whose cap the disable used (a worker with no farm is counted under that farm). |
| `sqi_scheduler_farm_failure_alert` | gauge | `farm` | `1` while the farm's failure alert is raised (more workers meet the disable threshold than the cap allows), `0` once it clears. |

Log lines (component `server`):

- `INFO` `scheduler: worker excluded from job` with `job_id`, `worker_id`,
  `failures` and `until`.
- `WARN` `scheduler: worker auto-disabled` with `worker_id`, `farm_id`,
  `reason`, `jobs` (up to five of the jobs that excluded it) and `last` (the
  failure that tipped it).
- `WARN` `scheduler: farm-wide failures, not disabling more workers` with
  `farm_id` and `reason`; `INFO` `scheduler: farm failure alert cleared` with
  `farm_id`.
- `INFO` `scheduler: worker fault — task returned to ready, no attempt used`
  with `task_id` and `worker_id`.
- `WARN` `scheduler: worker reports itself unhealthy; no new work is leased to
  it` with `worker_id` and `reason`; `INFO` `scheduler: worker reports itself
  healthy again`.

The worker logs its own health checks (component `worker:<id>`, and the
worker's own log), from [`health`](worker-configuration.md#health--worker-health-checks):

- `WARN` `workerhealth: required path failed` with `path` and `reason`, when a
  path in `health.required_paths` starts failing (its check timing out
  included) or fails for a different reason; `INFO`
  `workerhealth: required path passes again` with `path` when it recovers.
- `WARN` `workerhealth: worker faults in a row reached the limit; taking no
  work until the cooldown ends` with `fault_limit`, `fault_cooldown` and
  `last_fault`, the message of the fault that reached the limit. This line is
  the only place it appears: the worker's `health_reason` names only the
  count.
- `INFO` `workerhealth: worker-fault cooldown over; taking work again`.

## Stall metrics

One counter in subsystem `scheduler`, for [stall
detection](operations.md#when-a-task-hangs): a worker killing a task whose
process tree used no CPU time and wrote no output for its stall timeout.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_scheduler_task_stalls_total` | counter | `queue` | Total task attempts a worker killed and failed as stalled. `queue` is the job's queue ID. Counted once per attempt, by the report that closes it, so a redelivered report is not counted twice. A stalled environment `onEnter` counts, since it fails the task; a stalled `onExit` does not. |

A stalled task is also an ordinary failure, so it is counted by
`sqi_scheduler_task_retries_total` when it is retried, and by
`sqi_scheduler_worker_exclusions_total` when it excludes its worker from the
job. A steady rise in one queue usually means a shared cause on the workers
(a mount that stops answering, a dialog an application shows after an update)
rather than bad jobs; the reason on each attempt gives the timeout, and the
worker's diagnostic log the WARN line `stall: no CPU time or output` with the
task, attempt, command, `pid`, `timeout`, `max_cpu_delta` and `last_active`.

The worker also logs, at WARN, `stall: cannot read the task's CPU time; no
stall is detected until a read succeeds` after three failed reads in a row,
once for each task or environment action. Stall detection works on Linux,
macOS and Windows. On any other system, where the CPU time cannot be read, it is
off: the worker logs `stall detection unavailable on this platform` at INFO,
with the `os`, once per worker process.

---

## Capacity group metrics

With at least one enabled [capacity group](capacity.md), `sqi-server` exports
three gauges per group from the capacity step of its sweep tick (about every 15 seconds,
on the leader only). The `group` label is the group name. With no enabled
group none of them has a series, and a group's series are removed when it is
disabled, renamed or deleted.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_capacity_demand_cores` | gauge | `group` | Cores of ready work assigned to the group: work one of its machines could run that no idle worker and no higher-priority group took. |
| `sqi_capacity_desired_machines` | gauge | `group` | Total machines the group should have, counting the machines it already has (not the number to add). |
| `sqi_capacity_members` | gauge | `group`, `state` | Members of the group by liveness, `state` being `online` or `offline`. A disabled member counts in whichever it is. |

A group whose provider acts (`wake_on_lan` or a script, not `external`) also
has four more families. The two gauges, `sqi_capacity_machines` and
`sqi_capacity_group_degraded`, exist only for such groups (a group naming a
script provider this server does not configure included); they go when the
group is disabled, renamed, deleted or switched to `external`. The two counters
are removed with the group's other series when it is disabled, renamed or
deleted, and kept when it is switched to `external`. A disabled group, or one
switched to `external`, can still count a wake or retirement that the boot
timeout settles or that a provider call still running finishes, so its
counters continue, or reappear after a disable; after a rename or a deletion
they do not.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_capacity_machines` | gauge | `group`, `power_state` | Members by [power state](capacity.md#power-states): `awake`, `waking`, `retiring`, `asleep` or `wake_failed`. |
| `sqi_capacity_actions_total` | counter | `group`, `action`, `result` | Provider actions. `action` is `wake`, `grow`, `retire` or `list`; `result` is `ok`, `failed`, `refused`, `unsupported`, `timeout`, or `expired` (a retirement the boot timeout ended). A call naming several members counts once per member. |
| `sqi_capacity_boot_timeouts_total` | counter | `group` | Woken machines whose worker did not register within the group's `boot_timeout_seconds` and became `wake_failed`. |
| `sqi_capacity_group_degraded` | gauge | `group` | `1` while the group is [degraded](capacity.md#degraded-groups) (a sized script group whose launch did not register), `0` otherwise. |

Alert on a rising `sqi_capacity_boot_timeouts_total` (machines that
do not wake: firmware, network card or a broken image), `sqi_capacity_group_degraded == 1`,
and `sqi_capacity_actions_total` with `result` other than `ok` and
`unsupported`. The group's `status.last_action` gives the latest message.

If the server cannot read the store during a tick it keeps the previous values
rather than zeroing them; the `evaluated_at` of the group's `status` in
`GET /api/v1/capacity-groups/{id}` shows how old they are. The same figures,
with the group's wake and retire candidates and profile mismatches, are in that
status.

`sqi_scheduler_queue_depth` (the label is the queue ID, not its name) is
set back to `0` when a queue that had ready work drains, so a scaling signal
built on it falls again. A queue the server has not seen with ready work since
it started has no series.

---

## Database pool metrics

`sqi-server` exports the state of its database connection pools, read on every
scrape. The `pool` label is `write`, `read`, or `lease` (the leader-lease pool
an [HA](operations.md#running-more-than-one-server-high-availability) server
opens). A SQLite server with an in-memory database has a `write` pool only.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_store_pool_max_connections` | gauge | `pool` | The pool's size limit. |
| `sqi_store_pool_open_connections` | gauge | `pool` | Connections now open, in use or idle. |
| `sqi_store_pool_in_use_connections` | gauge | `pool` | Connections now checked out. |
| `sqi_store_pool_wait_total` | counter | `pool` | Times a caller waited for a connection. |
| `sqi_store_pool_wait_seconds_total` | counter | `pool` | Total time callers spent waiting for a connection. |

Some waiting is normal on a busy farm, so a wait count above zero is not by
itself a problem. The signal is the average wait,
`rate(sqi_store_pool_wait_seconds_total[5m]) / rate(sqi_store_pool_wait_total[5m])`:
tens of milliseconds on the `read` pool means REST reads and leases are queuing
for a connection, and raising
[`store.postgres.read_max_conns`](configuration.md#storepostgresread_max_conns)
shortens it (a 300-worker farm averaged 34 ms at 4 connections and 11 ms at
16). A `read` pool whose `sqi_store_pool_in_use_connections` stays at
`sqi_store_pool_max_connections` is saturated. On the `write` pool, waits are
normal while writers contend for the same rows.

---

## SQLite checkpoint metrics

A SQLite server folds its write-ahead log (WAL) back into the database with a
`PASSIVE` checkpoint every
[`store.checkpoint_interval`](configuration.md#storecheckpoint_interval) (5
minutes). A checkpoint never waits for a reader, so a reader whose snapshot is
older than the newest writes holds those pages back until the next one. These
families report what each checkpoint managed; a PostgreSQL server serves none
of them.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `sqi_store_wal_checkpoints_total` | counter | `result` | Periodic checkpoints: `complete` (moved every page in the WAL), `partial` (a reader held some back), `failed`, or `busy` (another connection, such as a `sqlite3` shell or a replication tool, was checkpointing, so this one did not run). |
| `sqi_store_wal_checkpoint_pages` | gauge | — | Pages in the WAL at the last checkpoint. |
| `sqi_store_wal_checkpoint_remaining_pages` | gauge | — | Pages the last checkpoint could not move. |
| `sqi_store_wal_checkpoint_partial_streak` | gauge | — | Partial checkpoints since the last complete one. |

An occasional partial checkpoint is normal: the next one takes what it left.
`sqi_store_wal_checkpoint_partial_streak` at 3 or more (15 minutes at the
default interval), while `sqi_store_wal_checkpoint_pages` keeps rising, means
reads keep the checkpointer from catching up, usually because the server is
saturated; look at the read pool's waits
([database pool metrics](#database-pool-metrics)) and the request latencies.
If the page count falls during a streak, the WAL restarted in between:
SQLite's automatic checkpoint, which runs after each commit once the WAL holds
1,000 pages, caught up between two periodic ones, so the streak overstates how
far behind they are.

The WAL file's size is not this signal. SQLite never shrinks the file after a
checkpoint, only reuses it, so the file stays at the largest size the WAL has
reached. To cap that, see
[`store.wal_size_limit`](configuration.md#storewal_size_limitenabled).

---

## Server metrics declared but not recorded

`GET /metrics` on `sqi-server` registers five metric families that nothing in
the server records, so they never carry a sample and should not be graphed or
alerted on:

| Metric | Declared as |
|---|---|
| `sqi_scheduler_tasks_total` | task completions by queue and terminal status |
| `sqi_scheduler_assignment_duration_seconds` | time spent in one assignment attempt, by result |
| `sqi_nats_published_total` | messages published to the broker |
| `sqi_nats_consumed_total` | messages consumed from the broker |
| `sqi_db_query_duration_seconds` | store query latency |

The load harness measures the same things from the client side: task completions per second, submit-to-first-lease and job
end-to-end latency, and server CPU, memory and goroutines scraped from the
metrics that are recorded. See [Load testing](load-testing.md).

---

## In-UI diagnostics

### Worker diagnostics panel

Open **Workers** and click a worker: the **Worker diagnostics** panel
appears below the task list. It shows the most recent log records emitted by
that worker process, newest last. Use this to diagnose connection issues, task
assignment problems, or executor errors without leaving the UI.

### Admin → Server log

The top-level **Admin** nav item opens the management hub; its **Server Log**
card opens the server-log page (`/server-log`) showing `sqi-server`'s own
diagnostic records (component `server`). This is where you
look for scheduler errors, NATS broker issues, database connection problems, and
startup warnings.

### Failed-task fallback (the "process not found" case)

When a task finishes in the `failed` state with no task output, for example
because the worker could not find the configured executable, the task log page
says "No task output was produced" and shows a **Worker diagnostics** panel
below it. The panel queries the diagnostic buffer filtered by the task's ID
(`task_id` correlation key) and shows the worker log lines that accompanied the
failure, such as:

```
ERROR  executor: task process error  error="exec: \"houdini-20.5\": executable file not found in $PATH"
```

The fallback appears only when the task is failed and the task log is empty.

### Disabling in-UI diagnostics

Set `SQI_DIAGNOSTICS_BUFFER_SIZE=0` on the server to turn off the ring buffer and
the `worker.diag.>` subscription (a single knob: `0` = off, a positive value = the
per-component buffer capacity):

```sh
SQI_DIAGNOSTICS_BUFFER_SIZE=0 sqi-server serve --config /etc/sqi/sqi-server.yaml
```

When server diagnostics are disabled (`buffer_size: 0`):

- No in-memory buffer is allocated.
- The REST endpoint returns 503 Service Unavailable.
- The worker diagnostics panel and Admin → Server log show nothing.

Workers have a separate boolean toggle: set `SQI_DIAGNOSTICS_ENABLED=false` on a
worker so it logs locally only (to stderr, or to its `log.file`) and does not
publish `worker.diag` messages (workers publish rather than buffer, so there is
no size to configure there).

In this mode, operational logs are available only out-of-band (journald, Docker,
log files; see [Out-of-band wiring](#out-of-band-wiring)).

> **Buffer lifetime:** the ring buffer is in-memory only and is lost on
> server restart. For durable operational logs beyond `buffer_size` records
> per component, ship them out-of-band as well.
>
> **Component ceiling:** the buffer also caps the number of distinct component
> rings it retains at 512 (`internal/diag`'s `defaultMaxComponents`, not an
> operator setting). When the ceiling is exceeded, the component whose
> most-recent record is oldest is evicted whole (LRU by latest activity); the
> `server` component is never evicted. Buffer memory is therefore at most
> `512 × buffer_size` records, and on a farm with more than 512 workers the
> quietest workers' panels go empty.

---

## REST API

### `GET /api/v1/diagnostics/logs`

Returns records from the in-memory diagnostic log buffer.

**Query parameters:**

| Parameter | Type | Description |
|---|---|---|
| `component` | string | Exact component match: `server` or `worker:<workerID>`. Omit to return all components. |
| `level` | string | Minimum level: `DEBUG`, `INFO`, `WARN`, `ERROR`. Omit for all levels. |
| `task_id` | string | Only records whose `attrs.task_id` equals this value. |
| `since` | string | RFC3339Nano lower bound (exclusive). Records with `ts > since` are returned. |
| `limit` | int | Maximum records to return (newest kept). Default and maximum: 1000. |

**Response (200 OK):**

```json
{
  "records": [
    {
      "ts":        "2026-01-15T10:23:45.000000001Z",
      "component": "worker:a1b2c3d4",
      "level":     "ERROR",
      "msg":       "executor: task process error",
      "attrs": {
        "error":     "exec: \"houdini-20.5\": executable file not found in $PATH",
        "task_id":   "tsk_abc123",
        "worker_id": "a1b2c3d4"
      }
    }
  ]
}
```

When diagnostics are disabled the endpoint returns 503 with a problem-detail
body instead.

**Example: tail recent WARN and above from a specific worker:**

```sh
WORKER_ID="a1b2c3d4"
curl -s "http://localhost:8080/api/v1/diagnostics/logs?component=worker:${WORKER_ID}&level=WARN&limit=50" \
  | jq '.records[] | "\(.ts) [\(.level)] \(.msg)"'
```

**Example: fetch all records for a failed task:**

```sh
curl -s "http://localhost:8080/api/v1/diagnostics/logs?task_id=tsk_abc123" \
  | jq '.records'
```

**Example: poll for new records since a known timestamp:**

```sh
SINCE="2026-01-15T10:23:45.000000001Z"
curl -s "http://localhost:8080/api/v1/diagnostics/logs?since=${SINCE}" \
  | jq '.records'
```

---

## WebSocket live tail

Subscribe to the `diagnostics` subject over the existing WebSocket endpoint
(`/api/v1/ws`) to receive records as they are emitted:

```json
{ "type": "subscribe", "subject": "diagnostics" }
```

Each push frame carries a `DiagnosticsPush` payload:

```json
{
  "type":    "push",
  "subject": "diagnostics",
  "payload": {
    "component": "worker:a1b2c3d4",
    "level":     "INFO",
    "msg":       "task assigned",
    "attrs": {
      "task_id":   "tsk_abc123",
      "job_id":    "job_xyz",
      "worker_id": "a1b2c3d4"
    },
    "at": "2026-01-15T10:23:45.000000001Z"
  }
}
```

> The WebSocket payload uses the key `at` for the timestamp; the REST
> response uses `ts`. Both carry the same RFC3339Nano value.

Clients filter by component or level themselves: the server broadcasts every
record to every `diagnostics` subscriber.

---

## Diagnostic log schema

### JSON fields

| Field | Type | Description |
|---|---|---|
| `ts` / `at` | string (RFC3339Nano) | Record timestamp in UTC. `ts` in REST responses; `at` in WS push payloads. |
| `component` | string | `"server"` for sqi-server records; `"worker:<workerID>"` for worker records. |
| `level` | string | `"DEBUG"`, `"INFO"`, `"WARN"`, or `"ERROR"`. |
| `msg` | string | Log message text. |
| `attrs` | object (string→string) | Structured attributes. Omitted when empty. |

### Levels

| Level | Use |
|---|---|
| `DEBUG` | Verbose internals, such as scheduler tick details and NATS message counts. Not emitted at the default `info` level. |
| `INFO` | Normal operational events: worker registration, task assignment, startup. |
| `WARN` | Recoverable problems: missed heartbeat, executor warning, retried operation. |
| `ERROR` | Failures that need operator attention: database errors, NATS disconnection. |

### Correlation keys

The following attribute keys appear on relevant log lines and can be used to
correlate records across components:

| Key | Value | Present on |
|---|---|---|
| `task_id` | Task identifier (e.g. `tsk_abc123`) | Worker executor logs, failed-task lookup |
| `attempt_id` | Attempt identifier within a task | Worker executor logs |
| `job_id` | Job identifier | Scheduler and worker logs |
| `worker_id` | Worker identifier | Worker logs, server ingestion |
| `session_id` | Worker session identifier | Worker registration and heartbeat logs |

---

## Log format and level

Both binaries share the same `log.*` configuration keys:

```sh
# JSON (default, production-recommended)
SQI_LOG_FORMAT=json SQI_LOG_LEVEL=info sqi-server serve

# Human-readable text (local development)
SQI_LOG_FORMAT=text SQI_LOG_LEVEL=debug sqi-server serve
```

Or via config file:

```yaml
log:
  format: json    # json | text
  level:  info    # debug | info | warn | error
```

The stderr JSON lines (with `SQI_LOG_FORMAT=json`) look like:

```json
{"time":"2026-01-15T10:23:45.000Z","level":"INFO","msg":"server started","addr":"0.0.0.0:8080"}
```

Use `text` only in development; log aggregators expect structured JSON.

### Log destination

By default both binaries write their log to stderr. Three more keys (the
environment variables are `SQI_LOG_FILE`, `SQI_LOG_MAX_SIZE_MB` and
`SQI_LOG_MAX_BACKUPS` for the server, and `SQI_WORKER_LOG_FILE`,
`SQI_WORKER_LOG_MAX_SIZE_MB` and `SQI_WORKER_LOG_MAX_BACKUPS` for a worker)
send it to a file instead:

```yaml
log:
  file: "/var/log/sqi/sqi-worker.log"  # empty = stderr; the directory must already exist
  max_size_mb: 100                     # rotate when the file reaches this size
  max_backups: 5                       # keep <file>.1 ... <file>.5
```

The file is rotated by size, by the process itself: `<file>` becomes
`<file>.1`, `.1` becomes `.2`, and so on, and the oldest is dropped. The full
reference is [`log.file`](configuration.md#logfile) (server) and
[`log.file`](worker-configuration.md#logfile) (worker).

A Windows service has no stderr to write to, so with `log.file` empty it logs
to `C:\ProgramData\sqi\logs\<service-name>\<service-name>.log`, where `<service-name>` is the
name the service was installed under, and creates that directory. Rotation
applies to that file too. See
[Windows service](operations.md#windows-service) and
[worker deployment](worker-deployment.md#logs).

---

## Out-of-band wiring

By default both binaries write structured JSON to stderr; with `log.file` set,
or under a Windows service, they write it to a file instead (see
[Log destination](#log-destination)). The in-UI buffer complements out-of-band
log forwarding and does not replace it. Ship the log to your log platform for
durable, searchable operational history beyond what the ring buffer retains.

### journald (systemd)

The systemd unit files in [`docs/operations.md`](operations.md) and
[`docs/worker-deployment.md`](worker-deployment.md) route stderr to
journald via `StandardError=journal`. No additional configuration is needed.

Tail live:

```sh
journalctl -u sqi-server -f
journalctl -u sqi-worker -f
```

Query as JSON (compatible with `jq`):

```sh
# All WARN+ from sqi-server in the last hour
journalctl -u sqi-server --since "1 hour ago" -o json \
  | jq 'select(.PRIORITY <= "4") | .MESSAGE | fromjson?'
```

Filter by a correlation key. journald stores the slog JSON inside the
`MESSAGE` field, so pipe it through `jq`:

```sh
# Find all log lines for a specific task
journalctl -u sqi-worker --since "1 day ago" -o json \
  | jq -r '.MESSAGE | fromjson? | select(.task_id == "tsk_abc123")
           | "\(.time) [\(.level)] \(.msg)"'
```

Tune retention in `/etc/systemd/journald.conf`:

```ini
[Journal]
SystemMaxUse=2G
MaxRetentionSec=30day
```

### Docker

Both official images write JSON to stderr by default. Pass `--log-driver` to
route to any Docker logging plugin:

```sh
# Default json-file driver (logs in /var/lib/docker/containers/<id>/<id>-json.log)
docker run -d --name sqi-server \
  -e SQI_LOG_FORMAT=json \
  ghcr.io/uberware/sqi/sqi-server:latest serve

# Read live
docker logs -f sqi-server

# Pipe to jq for field filtering
docker logs sqi-server 2>&1 | jq 'select(.level == "WARN" or .level == "ERROR")'
```

For centralized collection, use the `fluentd` or `gelf` driver:

```sh
docker run -d --name sqi-server \
  --log-driver fluentd \
  --log-opt fluentd-address=localhost:24224 \
  --log-opt tag="sqi.server" \
  ghcr.io/uberware/sqi/sqi-server:latest serve
```

### Loki / Promtail

If you are running sqi under systemd, point Promtail at the journald source:

```yaml
# promtail-config.yaml
scrape_configs:
  - job_name: sqi
    journal:
      labels:
        job: sqi
    pipeline_stages:
      - json:
          expressions:
            level:   level
            msg:     msg
            task_id: task_id
      - labels:
          level:
          task_id:
```

For Docker deployments, use the Docker service discovery driver or mount the
container log files and parse the JSON lines directly:

```yaml
scrape_configs:
  - job_name: sqi-docker
    docker_sd_configs:
      - host: unix:///var/run/docker.sock
        filters:
          - name: name
            values: [sqi-server, sqi-worker]
    pipeline_stages:
      - json:
          expressions:
            level:     level
            component: component
      - labels:
          level:
          component:
```

### ELK / Filebeat

If sqi runs under systemd and journald writes to files under
`/var/log/journal/`, point Filebeat at the journal input:

```yaml
# filebeat.yml
filebeat.inputs:
  - type: journald
    id: sqi
    include_matches:
      - SYSLOG_IDENTIFIER=sqi-server
      - SYSLOG_IDENTIFIER=sqi-worker

output.elasticsearch:
  hosts: ["https://elasticsearch:9200"]
  index: "sqi-logs-%{+yyyy.MM.dd}"

processors:
  - decode_json_fields:
      fields: ["message"]
      target: ""
      overwrite_keys: true
```

For file-based deployments (stdout/stderr redirected to files), use the
`log` input type and set `json.keys_under_root: true` to promote top-level
JSON fields so you can filter on `level`, `msg`, `task_id`, etc. directly in
Kibana.

### Log files and Windows services

A file written through `log.file`, or a Windows service's default
`C:\ProgramData\sqi\logs\<service-name>\<service-name>.log`, is a plain file of JSON lines (with
the default `json` format). Tail it live with:

```powershell
Get-Content C:\ProgramData\sqi\logs\sqi-worker\sqi-worker.log -Wait -Tail 50
```

Point a file-based shipper (the Filebeat `log` input above, for example) at
`C:\ProgramData\sqi\logs\*\*.log`, which matches the live files and not their
rotated copies (`.log.1`, `.log.2`, ...). sqi creates each service's log directory
with full control for SYSTEM, Administrators and the service's own account, and
nothing inherited, so the shipper must run as SYSTEM or an
administrator, or be granted read access to it. The process rotates by renaming, so a
reader that holds the file open without allowing it to be renamed (`Get-Content -Wait`
is one) blocks that rotation, and some shippers can too. No output is lost: the
process keeps appending and retries after another `log.max_size_mb` of output,
so the file grows past its limit until the reader lets go.

---

## Readiness: `GET /readyz`

`/healthz` says only that the process is alive. `/readyz` runs every
registered readiness check concurrently under a 5-second deadline and returns
`200` with `{"status":"ok","checks":{…}}` when all pass, or `503` with
`{"status":"degraded","checks":{…}}` naming each failing check's error. There
are two checks:

- **The store**, named after `store.driver` (`sqlite` or `postgres`): a ping
  over the read pool, so a long submission holding the write connection does
  not make the server look down.
- **`nats`**, the broker. It never makes a round trip to the broker, so it
  answers within the deadline even during a network partition. It fails
  when:
  - sqi's data connection to the broker is not connected (the error names
    its state, such as `RECONNECTING`);
  - with `nats.auth.enabled`, the auth-callout connection is not connected:
    no worker can connect until it is back;
  - on the embedded broker, the in-process nats-server is not running;
  - on an external broker (`nats.mode: external`), this server has lost
    the [one-server-per-account guard](operations.md#one-server-per-broker-account):
    its last refresh is more than 30 seconds old (`the broker account guard
    was last refreshed … ago`), or another `sqi-server` took the account
    (`this sqi-server no longer holds it`), which lasts until this server
    restarts.

  On an external broker the system connection used for revocation is not
  checked: without it revocation is slower, but workers keep working.

After the server's broker connection comes back, `/readyz` turns ready at
once, but worker-offline detection waits about 3 minutes (at the defaults)
before acting on missing heartbeats, logging `scheduler: bus reconnected
recently; liveness sweep deferred` once with the time it resumes (after a
start, `scheduler: bus connected at startup; liveness sweep deferred for the
reconnect grace`); see
[After a broker outage](architecture.md#after-a-broker-outage-the-reconnect-grace).

In a [high-availability group](operations.md#running-more-than-one-server-high-availability)
the body also carries `role` (`leader` or `standby`), `leader` (the leader's
`ha.instance_name`, empty when none is known) and `epoch`, and a standby is
ready once it is warm and its broker checks have passed. `/readyz` says
whether the process is healthy, not whether it leads: `GET /leaderz`, 200 on
the leader and 503 on a standby, is what a load balancer routes on. Without
high availability the body is unchanged and `/leaderz` is 404. The Server Log
shows the diagnostic records of the server answering, so after a failover the
old leader's own records are gone; worker records survive, because every
server of the group collects them.

---

## Configuration reference

### Server (`sqi-server`)

| YAML key | Env var | Type | Default | Description |
|---|---|---|---|---|
| `diagnostics.buffer_size` | `SQI_DIAGNOSTICS_BUFFER_SIZE` | int | `1000` | Per-component ring-buffer capacity (`server`, each worker). `0` disables diagnostics (no buffer, no `worker.diag.>` subscription, REST 503); positive = capacity; negative is rejected. |

Example:

```yaml
diagnostics:
  buffer_size: 2000 # 0 to disable
```

### Worker (`sqi-worker`)

| YAML key | Env var | Type | Default | Description |
|---|---|---|---|---|
| `diagnostics.enabled` | `SQI_DIAGNOSTICS_ENABLED` | bool | `true` | Publish slog records to the server over `worker.diag.<workerID>`. When false, logs stay local: stderr, or `log.file` when set. |

Example:

```yaml
diagnostics:
  enabled: true
```

The `SQI_LOG_FORMAT` and `SQI_LOG_LEVEL` env vars (and their `log.format` /
`log.level` YAML equivalents) apply to both binaries and control what reaches
stderr (or `log.file`, when set) whether or not diagnostics are
enabled. See [`docs/configuration.md`](configuration.md) for the full log config
reference, including `log.file`, `log.max_size_mb` and `log.max_backups`
(worker: [`docs/worker-configuration.md`](worker-configuration.md)).

---

## Security considerations

Diagnostic log lines carry operational metadata: file paths, command names,
error strings, and correlation keys such as `task_id` and `worker_id`. They
do not carry secret values: the worker executor logs attribute keys but
not environment variable values, and secret injection in OpenJD tasks keeps
secrets out of the task's structured log output.

Operators should still follow standard practices:

- Do not set `SQI_LOG_LEVEL=debug` in production unless diagnosing a
  problem. Debug output is more verbose and may log additional internal state.
- `GET /api/v1/diagnostics/logs` requires the dedicated `diagnostics.read`
  permission (`internal/auth/policy`), not the generic read grant, and the
  WebSocket `diagnostics` subject is gated by the same permission at
  subscribe time. When auth is disabled both are open to any caller that can
  reach the port, so restrict network access to the sqi-server port accordingly.
- If you forward diagnostic logs to a third-party log aggregator, give that
  aggregator access controls suited to operational metadata.

---

## See also

- [`docs/operations.md`](operations.md): server install, upgrade, and log
  routing under systemd.
- [`docs/worker-deployment.md`](worker-deployment.md): worker install and
  log routing.
- [`docs/configuration.md`](configuration.md): full configuration reference
  including `log.level` and `log.format`.
- [`docs/architecture.md`](architecture.md): NATS subject layout and the
  task log pipeline.
