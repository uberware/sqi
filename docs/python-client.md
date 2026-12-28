# sqi-sdk (Python client API)

`sqi-sdk` is the pure-Python library for driving a `sqi-server` instance from
scripts and pipeline tooling — the same operations the web UI performs, over the
REST API (with an optional WebSocket extra for live events). It is the
foundation for the DCC submitters and for pipeline automation.

This is the reference document. For the project overview and install, see
[`clients/python/README.md`](https://github.com/uberware/sqi/blob/main/clients/python/README.md); the authoritative wire
contract is the OpenAPI spec described in [`api.md`](./api.md).

- Import name: `sqi_client` · distribution: `sqi-sdk`
- Python 3.9+ · sync-only · core dependency `httpx` only
- Optional extras: `yaml` (PyYAML), `ws` (websockets)

> **Related: `sqi-submitter`.** Building a scripted pipeline tool, a batch
> submission script, or any headless automation? Use `sqi-sdk` directly, as
> below. Building an in-application submitter for Maya, Houdini, Nuke, 3ds Max,
> Blender, Cinema 4D, After Effects, Unreal, Katana, VRED, KeyShot, Silhouette,
> Fusion, or Modo? See
> [`docs/dcc-submitters.md`](dcc-submitters.md) — the `sqi-submitter` package
> depends on `sqi-sdk` and adds the Qt form, scene-context extraction, and
> pre-fill on top of it.

## Contents

- [Installation](#installation)
- [Client construction and configuration](#client-construction-and-configuration)
- [Error handling](#error-handling)
- [Pagination: `Page` vs `iter_*`](#pagination-page-vs-iter_)
- [Submitting jobs](#submitting-jobs)
- [Querying and managing jobs](#querying-and-managing-jobs)
- [Tasks and logs](#tasks-and-logs)
- [Workers](#workers)
- [Farm, queue, and resource CRUD](#farm-queue-and-resource-crud)
- [Products](#products)
- [Labels](#labels)
- [Live events (WebSocket, `ws` extra)](#live-events-websocket-ws-extra)
- [Conveniences](#conveniences)
- [Command line (`sqi`)](#command-line-sqi)

## Installation

```sh
pip install sqi-sdk            # core (httpx only)
pip install "sqi-sdk[yaml]"    # + PyYAML
pip install "sqi-sdk[ws]"      # + websockets (live event streaming, the `sqi` command)
```

Installing the package also installs the [`sqi` command](#command-line-sqi),
which needs the `ws` extra to run.

For offline installs or a specific pre-release build, the wheel is also attached
to each GitHub release — see [`clients/python/README.md`](https://github.com/uberware/sqi/blob/main/clients/python/README.md#installation).

## Client construction and configuration

`SqiClient` is constructed from the server's root URL (no `/api/v1` suffix — the
client adds it). It owns an `httpx.Client` connection pool and works as a context
manager or with an explicit `close()`.

```python
from sqi_client import SqiClient

with SqiClient("http://localhost:8080") as sqi:
    print(sqi.ping())   # True if /healthz is OK
    print(sqi.ready())  # True if /readyz is OK (the store, sqlite or postgres, and NATS reachable)
```

Constructor options:

| Argument | Default | Purpose |
|---|---|---|
| `base_url` | — | Server root, e.g. `http://localhost:8080`. A subpath is preserved (reverse-proxy friendly). |
| `timeout` | `30.0` | Per-request timeout in seconds. |
| `token` | `None` | API key or session token, sent as `Authorization: Bearer` on every request and on the WebSocket upgrade. Falls back to `$SQI_TOKEN`, then `$SQI_API_KEY`. |
| `headers` | `None` | Extra default headers merged into every request. Merged *after* `token`, so an explicit `Authorization` header wins — useful behind a gateway with its own scheme. |
| `max_attempts` | `3` | Total attempts for a retried (idempotent GET) request; `1` disables retries. |
| `retry_backoff` | `0.5` | Base seconds for exponential backoff between retries. |
| `retry_backoff_max` | `30.0` | Cap on the computed backoff delay. |
| `retry_jitter` | `True` | Randomize each backoff delay in `[0, computed]`. |

Only idempotent `GET` requests are retried (on connection errors, 5xx, and 429 —
honoring `Retry-After`). `POST`/`PATCH`/`PUT`/`DELETE` are never retried. Each
request logs at `DEBUG` and each retry at `WARNING` on the `sqi_client` logger
(no handler is attached — standard library etiquette).

```python
sqi = SqiClient(
    "https://farm.studio.example",
    timeout=15.0,
    token="sqi_…",  # or leave unset and export SQI_API_KEY
    max_attempts=5,
)
```

When the server has auth enabled, a missing or rejected credential raises
`SqiAuthError` (401/403). Issue an API key from the web UI or
`POST /api/v1/api-keys` — see [`docs/auth.md`](auth.md).

## Error handling

Every error derives from `SqiError`, so a single `except` can catch any client
failure:

```
SqiError
├── SqiConnectionError      # server unreachable (DNS, refused, reset)
├── SqiTimeoutError         # request timed out / wait_for_job or watch_job deadline
├── SqiSubscriptionError    # WebSocket subscription refused (.subject, .reason)
└── APIError                # any non-2xx response
    ├── BadRequestError     # 400
    ├── SqiAuthError        # 401 / 403 (missing or rejected credential)
    ├── NotFoundError       # 404
    ├── ConflictError       # 409
    ├── ValidationError     # 422
    ├── RateLimitError      # 429 (see .retry_after)
    └── ServerError         # 5xx
```

`APIError` carries `status`, `title`, `detail`, and `request_id` (parsed from the
RFC 7807 `application/problem+json` body or the `X-Request-ID` header). `str(exc)`
includes the status, detail, and request ID so failures are diagnosable in logs.

```python
from sqi_client import NotFoundError, ValidationError

try:
    job = sqi.get_job("does-not-exist")
except NotFoundError as exc:
    print(exc.status, exc.detail, exc.request_id)

try:
    sqi.submit_job(bad_template, farm_id=f, queue_id=q)
except ValidationError as exc:
    print(exc.detail)  # e.g. "step 'Render' references undefined parameter 'Frames'"
```

## Pagination: `Page` vs `iter_*`

List endpoints come in two flavors:

- `list_*(...)` returns a single `Page[T]` mirroring the server's
  `{items, total, limit, offset}` wrapper.
- `iter_*(...)` returns a lazy iterator that walks every page for you, advancing
  `offset` until the result set is exhausted.

```python
page = sqi.list_jobs(status="running", limit=50)
print(page.total, len(page.items))

for job in sqi.iter_jobs(status="failed"):   # fetches pages on demand
    print(job.id, job.name)
```

Status filters accept either the enum or its wire string:
`sqi.list_jobs(status=JobStatus.RUNNING)` and `sqi.list_jobs(status="running")`
are equivalent. `None` filters are omitted from the request entirely.

> Farms, storage locations, compute locations, usage pools, and
> products are returned by the server as bare arrays (no pagination), so their
> `list_*` methods return a plain `list[T]`. Only queues, jobs, tasks, and
> workers are paginated.

## Submitting jobs

`submit_job(template, *, farm_id, queue_id, owner=None, priority=None, project=None, note=None, max_attempts=None, retry_delay_seconds=None, failure_limit=None, worker_failure_limit=None, worker_failure_cooldown_seconds=None, depends_on=None, estimated_seconds=None, paused=False, labels=None, parameters=None) -> Job`

The template may be a `str` (sent verbatim), a `pathlib.Path` (read from disk),
or a `dict` (serialized to JSON). The `Content-Type` is chosen automatically —
`application/json` for dicts and JSON-parseable strings/files, `application/x-yaml`
otherwise (and always for `.yaml`/`.yml` paths). Serializing a dict needs only
the standard library; the `yaml` extra is not required to submit.

`depends_on` is an optional list of upstream job IDs (same farm) this job must
wait for; if any has not `completed`, the returned job's `status` is
`blocked` instead of `pending`, and it is released automatically once every
upstream completes (or canceled if one fails, is canceled, or is deleted).
`submit_product_job` accepts the same `depends_on` keyword.

`estimated_seconds` (1 to 2147483647) is an optional estimate of the job's total task run time; `submit_product_job` accepts it too.

`note` is an optional note kept on the job, for keeping track of a submission; `submit_product_job` and `submit_and_wait` accept it too, and `set_job_note` changes it later. The server trims it and allows at most 1000 characters with no control characters other than newline and tab, raising `BadRequestError` (400) otherwise. `submit_job` sends it as a query parameter, so a reverse proxy with a small URL limit can refuse a long note; `submit_product_job` sends it in the body.

`labels` is an optional list of [label](#labels) names to put on the job,
matched ignoring case; `submit_product_job` accepts it too, where the job also
gets the product's default labels. A name that matches no label, or more than
16 labels in all, raises `BadRequestError` (400) and creates nothing.
`submit_job` sends the names as repeated `label` query parameters.

`parameters` maps job-parameter names to values; `submit_product_job` and
`submit_and_wait` accept it too. A value is a `str`, which binds as its text,
an `int` or `float`, sent as a JSON number, or a list for a `LIST[*]`
parameter. A FLOAT parameter given a number binds as Python's `repr` writes
it (`3` binds as `3.0`), while a string keeps its text (`"3"` binds as `3`).
A list's items may also be booleans (`LIST[BOOL]`) or lists
(`LIST[LIST[INT]]`). A `bool` given as a whole value, `None` anywhere, or any
other type raises `TypeError`, and a NaN or infinite `float` raises
`ValueError`, before any request is sent. `submit_job` sends
the values as one JSON-object `parameters` query parameter.

`paused=True` creates the job `paused`, so nothing runs until `resume_job` is
called. With `depends_on`, a paused job that is still waiting on an upstream
resumes to `blocked` and is then released or canceled as usual.
`submit_product_job` accepts `paused` too; `submit_and_wait` does not, since a
paused job would never finish.

`max_attempts`, `retry_delay_seconds`, and `failure_limit` are optional per-job
retry-policy overrides; each left `None` inherits the queue → farm → server
default. They are also accepted by `submit_and_wait` and `submit_product_job`,
and (as create/update fields) by `create_farm`/`create_queue`. The resolved
policy is returned on `get_job` as `Job.effective_retry` (an
`EffectiveRetryPolicy` with `max_attempts`/`retry_delay_seconds`/`failure_limit`),
alongside `Job.failed_attempts` and, once a job is auto-parked, `Job.park_reason`.

`worker_failure_limit` and `worker_failure_cooldown_seconds` are the matching
overrides for [worker exclusion](operations.md#what-the-server-does-by-itself)
(how many failures one worker may cause on a job before the job stops using it,
`0` for never, and for how many seconds); they are accepted everywhere
`failure_limit` is, and `EffectiveRetryPolicy` carries the resolved pair.
`get_job` also returns `Job.excluded_workers` (`ExcludedWorker`: `worker_id`,
`worker_name`, `failures`, `excluded_until`).

`stall_timeout_seconds` is a farm and queue setting only, accepted by
`create_farm`/`update_farm` and `create_queue`/`update_queue` and returned on
`Farm` and `Queue`: how long, in seconds, a running task may use under 1% of a
core and write no output before its worker kills it and fails it as
[stalled](operations.md#when-a-task-hangs). `0` turns stall detection off,
`60`-`86400` sets the timeout, and `None` inherits (a queue its farm's value, a
farm the server's `scheduler.default_stall_timeout`, 15 minutes unless
configured); other values raise `BadRequestError`.
Since `update_farm` and `update_queue` replace the whole resource, leaving it
`None` there returns the farm or queue to inheriting. Jobs have no stall
setting, so `submit_job` does not take it.

```python
from pathlib import Path

# From a file on disk:
job = sqi.submit_job(Path("render.yaml"), farm_id=farm_id, queue_id=queue_id)

# From a dict built in code:
job = sqi.submit_job(
    {"specificationVersion": "jobtemplate-2023-09", "name": "My Job", "steps": [...]},
    farm_id=farm_id, queue_id=queue_id, owner="alice", priority=90,
)
```

A `422` from the server (OpenJD validation failure) is raised as
`ValidationError` with the server's `detail` preserved verbatim, so a submitter
can show it to the artist.

## Querying and managing jobs

| Method | Description |
|---|---|
| `list_jobs(*, status, farm_id, queue_id, owner, project, sort_by, sort_dir, limit, offset, include_timing=False, labels=None, label_match=None) -> Page[Job]` | One page of jobs. `include_timing=True` adds each job's `remaining_seconds`, `remaining_basis` and `as_of`; otherwise they are `None`. `labels` keeps only the jobs carrying every named label, or with `label_match="any"` at least one (at most 16; no job carries an unknown name). |
| `iter_jobs(...) -> Iterator[Job]` | Same filters, auto-paged. |
| `get_job(job_id) -> Job` | Detailed job with `steps` and `task_counts`; 404 → `NotFoundError`. Each `Step` also carries its own `task_counts` and `progress_percent` (0-100, counting running tasks by their reported progress; `None` for a step with no non-canceled tasks, or when the server could not read them). `peak_memory_bytes` is the highest peak memory of any of its task attempts, and `peak_memory_task_id` that task; both are `None` until a worker reports one. `Task` and `TaskAttempt` carry `peak_memory_bytes` too. |
| `pause_job(job_id) -> Job` / `resume_job(job_id) -> Job` | Pause (a pending, running or blocked job) / resume; returns the updated job. A resumed job still waiting on `depends_on` comes back `blocked`, or already `pending`/`canceled` if its upstreams finished while it was paused. |
| `set_job_priority(job_id, priority) -> Job` | Validates `priority >= 1` client-side before sending. |
| `set_job_estimate(job_id, seconds) -> Job` | Sets the run-time estimate in seconds (1 to 2147483647); `None` clears it. Validated client-side. |
| `set_job_note(job_id, note) -> Job` | Sets the job's note, in any job status (finished jobs included); `""` clears it. Validated by the server (400 → `BadRequestError`). |
| `set_job_labels(job_id, labels) -> Job` | Replaces the job's labels with exactly the names given, in any job status, product defaults included; `[]` clears them. An unknown name or more than 16 → `BadRequestError`, with nothing changed. |
| `cancel_job(job_id) -> None` | POST `/jobs/{id}/cancel`; returns `None` on `204`. |
| `retry_job(job_id) -> RetryJobResult` | POST `/jobs/{id}/retry`; revives all `failed`/`canceled` tasks; returns `RetryJobResult(job_id, retried)`. |
| `delete_job(job_id) -> None` | DELETE; permanently deletes the job and all data (cancels active tasks first); returns `None` on `204`. |

```python
job = sqi.get_job(job_id)
print(job.status, job.task_counts.succeeded, "/", job.task_counts.total)

sqi.pause_job(job_id)
sqi.set_job_priority(job_id, 75)
sqi.resume_job(job_id)
sqi.cancel_job(job_id)   # soft-cancel; job data is retained
result = sqi.retry_job(job_id)   # revive all failed/canceled tasks; result.retried = count
sqi.delete_job(job_id)   # hard-delete; all data permanently removed
```

## Tasks and logs

| Method | Description |
|---|---|
| `list_job_tasks(job_id, *, status, sort_by, sort_dir, limit, offset) -> Page[Task]` | One page of a job's tasks. |
| `iter_job_tasks(job_id, ...) -> Iterator[Task]` | Auto-paged companion. |
| `get_task(task_id) -> Task` | A single task. |
| `list_task_attempts(task_id) -> list[TaskAttempt]` | List a task's execution attempts, oldest first — each attempt's status, exit code, and failure message. |
| `retry_task(task_id) -> RetryResult` | Retry a failed/canceled task; revives the task, its step, and the job (when terminal); response `status` is `ready` or `pending` depending on step dependencies; invalid state → `ConflictError`. |
| `cancel_task(task_id) -> CancelResult` | Cancel a non-terminal task; terminal task → `ConflictError`. |
| `get_task_logs(task_id, limit=100, after_nats_seq=0, *, last=None) -> LogPage` | One page of log chunks plus the cursor; `last=N` returns the last N chunks instead. |
| `tail_task_logs(task_id, poll_interval=1.0, from_seq=0, follow=True) -> Iterator[LogChunk]` | Polling log tail. |

`get_task_logs` returns a `LogPage` whose `after_nats_seq` is the cursor to pass
on the next call to fetch only newer chunks:

```python
cursor = 0
while True:
    page = sqi.get_task_logs(task_id, after_nats_seq=cursor)
    for chunk in page.items:
        print(chunk.data, end="")
    if not page.items:
        break
    cursor = page.after_nats_seq
```

`tail_task_logs` does this for you, yielding each chunk in order and sleeping
`poll_interval` between empty polls. With `follow=True` (the default) it stops
once the task reaches a terminal state and the final chunks have been drained;
with `follow=False` it stops at the current end of the log.

```python
for chunk in sqi.tail_task_logs(task_id, follow=True):
    print(chunk.data, end="")
```

## Workers

| Method | Description |
|---|---|
| `list_workers(*, farm_id, queue_id, compute_location, status, sort_by, sort_dir, limit, offset) -> Page[Worker]` | One page of workers. `queue_id` keeps the workers whose `queue_ids` contain it. |
| `iter_workers(...) -> Iterator[Worker]` | Auto-paged companion. |
| `get_worker(worker_id) -> Worker` | Worker detail, including `current_tasks` (`CurrentTask`), each with `memory_bytes`, its current memory use, or `None` when the worker has not reported it. |
| `disable_worker(worker_id, *, reason=None) -> WorkerAction \| None` | Drain and stop new assignments. `reason` is stored and shown on the worker page. |
| `enable_worker(worker_id) -> WorkerAction \| None` | Re-enable a disabled worker. |
| `retry_worker_failed_tasks(worker_id, since, *, dry_run=False) -> WorkerRetryResult` | Retry every task the worker failed since `since` (timezone-aware, else `ValueError`). `dry_run=True` previews. Jobs whose retry hit an error are in `failed_jobs`; repeating the call retries what is still failed. Needs `workers.manage`. |
| `remove_worker(worker_id) -> None` | Hard-delete a worker record; `204` → `None`. Only offline workers, disabled or not, are removable; an online worker raises `ConflictError`. |

```python
from datetime import datetime, timedelta, timezone

for worker in sqi.iter_workers(status="online"):
    print(worker.hostname, worker.status)

action = sqi.disable_worker(worker_id)   # WorkerAction(id=..., status=DISABLED)
sqi.enable_worker(worker_id)

since = datetime.now(timezone.utc) - timedelta(hours=1)
preview = sqi.retry_worker_failed_tasks(worker_id, since, dry_run=True)
result = sqi.retry_worker_failed_tasks(worker_id, since)
print(result.tasks, result.jobs, result.resumed_jobs)
for skipped in result.skipped_jobs:     # SkippedJob(id, reason)
    print(skipped.id, skipped.reason)
if result.failed_jobs:                  # job IDs whose retry hit an error on the server
    result = sqi.retry_worker_failed_tasks(worker_id, since)  # retries what is still failed
```

`disable_worker`/`enable_worker` return a lightweight `WorkerAction` (`id`,
`status`) — the server's response shape — rather than a full `Worker`.

A `Worker` also carries `health_reason` (what the worker reports as wrong with
itself, else `None`), `disabled_reason`, `disabled_auto` (the server disabled it
after it failed several jobs) and `disabled_at`, and, from `get_worker`,
`excluded_jobs` (`ExcludedJob`: `job_id`, `job_name`, `failures`,
`excluded_until`, `first_excluded_at`, `first_failed_at`) and `reserved`
(`WorkerReserved`: the `cpu_count`, `memory_mb` and `gpu_count` its tasks hold).
A `Farm` carries `failure_alert_reason` and `failure_alert_at` while its failure
alert is raised.

It also carries `name` (its display label; fall back to `hostname` when empty),
`arch`, `cloud_instance_id` and `has_wake_address`; its capacity-group power
cycle as `power_state` (`WorkerPowerState`: `AWAKE`, `WAKING`, `RETIRING`,
`ASLEEP`, `WAKE_FAILED`), `power_reason` and `power_state_at`; and what the
scheduler judges its EXPR work by: `expr_limits` (`WorkerExprLimits`, five ints
named like the worker's `expr.*` settings), `expr_limits_reported` (False when
those are the worker defaults because it reported none), `expr_withheld_reason`
(why it is offered no EXPR work, else `None`) and `extensions`, the
worker-enforced OpenJD extensions it advertised. From a server too old to send
them, `expr_limits` is `None` and `power_state` is `AWAKE`.

```python
worker = sqi.get_worker(worker_id)
if worker.expr_withheld_reason:
    print(f"{worker.hostname} gets no EXPR work: {worker.expr_withheld_reason}")
```

## Farm, queue, and resource CRUD

Each resource family exposes the standard create/list/get/update/delete set.
`update_*` is a full replace (PUT semantics): a field left at its default is
reset, so pass every field you want to keep.

| Family | Create | List | Get / Update / Delete |
|---|---|---|---|
| Farms | `create_farm(*, name, description=None, max_concurrent_tasks=0, max_attempts=None, retry_delay_seconds=None, failure_limit=None, worker_failure_limit=None, worker_failure_cooldown_seconds=None, stall_timeout_seconds=None)` | `list_farms() -> list[Farm]`, `iter_farms()` | `get_farm`, `update_farm`, `delete_farm` |
| Queues | `create_queue(*, farm_id, name, description=None, priority=0, max_concurrent_tasks=0, paused=False, max_attempts=None, retry_delay_seconds=None, failure_limit=None, worker_failure_limit=None, worker_failure_cooldown_seconds=None, stall_timeout_seconds=None)` | `list_queues(*, farm_id, paused, sort_by, sort_dir, limit, offset, include_timing=False) -> Page[Queue]`, `iter_queues(...)` | `get_queue(queue_id, *, include_timing=False)`, `update_queue`, `delete_queue` |
| Storage locations | `create_storage_location(*, name, description=None, roots=None)` | `list_storage_locations() -> list[StorageLocation]`, `iter_storage_locations()` | `get_storage_location`, `update_storage_location`, `delete_storage_location` |
| Compute locations | `create_compute_location(*, name, description=None)` | `list_compute_locations() -> list[ComputeLocation]`, `iter_compute_locations()` | `get_compute_location`, `update_compute_location`, `delete_compute_location` |
| Usage pools | `create_usage_pool(*, name, max_concurrent, server_hint=None)` | `list_usage_pools() -> list[UsagePool]`, `iter_usage_pools()` | `get_usage_pool`, `update_usage_pool`, `delete_usage_pool` |

```python
farm = sqi.create_farm(name="studio-a", description="Studio A render farm")
queue = sqi.create_queue(farm_id=farm.id, name="renders", priority=50, max_concurrent_tasks=200)
loc = sqi.create_storage_location(
    name="project-root", roots={"on-prem": "/mnt/farm"}
)  # type is derived by the server from the roots
pool = sqi.create_usage_pool(name="arnold-pool", max_concurrent=10)
```

`create_usage_pool`/`update_usage_pool` validate `max_concurrent >= 1`
client-side (raising `ValueError`) before sending. Every `UsagePool` response
also carries read-only, server-computed `in_use` (active claims) and
`available` (`max(max_concurrent - in_use, 0)`) fields for live utilization.

## Products

Products are named, versioned wrappers around OpenJD templates stored in the
server's catalog. Nine methods cover them:

| Method | Description |
|---|---|
| `list_products() -> list[Product]` | Every product (built-ins + custom); bare array, no pagination. |
| `iter_products() -> Iterator[Product]` | Iterator companion. |
| `get_product(name) -> Product` | One product by name; 404 → `NotFoundError`. |
| `create_product(*, name, template, format, title=None, description=None, category=None, version=None) -> Product` | Create a custom product from a raw OpenJD template. |
| `update_product(name, *, template, format, title=None, description=None, category=None, version=None) -> Product` | Full PUT replacement of a custom product. |
| `delete_product(name) -> None` | Delete a custom product; a built-in raises `SqiAuthError` (403). |
| `get_product_parameters(name) -> list[ProductParameter]` | The parsed job parameters — type, default, allowed values, and `user_interface` hints. 404 → `NotFoundError`; an unparseable stored template → `ValidationError` (422). |
| `submit_product_job(name, *, farm_id, queue_id, job_name=None, owner=None, submitter=None, priority=None, project=None, note=None, parameters=None, max_attempts=None, retry_delay_seconds=None, failure_limit=None, worker_failure_limit=None, worker_failure_cooldown_seconds=None, depends_on=None, estimated_seconds=None, paused=False, labels=None) -> Job` | Submit a job from a product. `labels` are added to the product's default labels. |
| `set_product_labels(name, labels) -> Product` | Replace a product's default labels (built-ins too); needs `products.manage`. An unknown name or more than 16 → `BadRequestError`. |

```python
products = sqi.list_products()
params = sqi.get_product_parameters("python")
for p in params:
    print(p.name, p.type, p.default)

job = sqi.submit_product_job(
    "python",
    farm_id=farm_id, queue_id=queue_id,
    job_name="My Script Run",
    parameters={"Script": "print('hello')", "Interpreter": "python3"},
)
```

`submit_product_job` uses the keyword `job_name=` (not `name=`) so it does not
shadow the positional product `name`; the wire field sent to the server is
`"name"`.

`Product.default_labels` lists the labels every job submitted from the product
carries ([default labels](products.md#default-labels)); it is empty when there
are none.

## Labels

[Labels](api.md#labels) are named, colored tags an admin defines and jobs
carry. Each is a `Label` with `id`, `name`, `color` (a palette key: `red`,
`orange`, `amber`, `yellow`, `lime`, `green`, `teal`, `cyan`, `blue`, `indigo`,
`purple`, `pink`, `gray`) and `description`. `Job.labels` holds the labels a
job carries, ordered by name ignoring case, and is empty when it carries none.

| Method | Description |
|---|---|
| `list_labels() -> list[Label]` | Every label, ordered by name ignoring case. |
| `get_label(label_id) -> Label` | One label by ID; 404 → `NotFoundError`. |
| `create_label(name, color, *, description="") -> Label` | Needs `labels.manage`. A name another label has, ignoring case, raises `ConflictError` (409); a bad name, color or description raises `BadRequestError`. |
| `update_label(label_id, *, name=None, color=None, description=None) -> Label` | Needs `labels.manage`. Sends only the fields given; `description=""` clears the description. |
| `delete_label(label_id) -> None` | Needs `labels.manage`. Removes the label from every job and product. |

`Label.job_count` and `Label.product_count` are how many jobs carry the label
and how many products apply it by default. The server returns them from
`list_labels` and `get_label` only to a caller holding `labels.manage` (always,
with auth off); otherwise they are `None`.

```python
sqi.create_label("maya", "teal", description="Maya renders")
sqi.set_product_labels("maya-layer-render", ["maya"])
job = sqi.submit_product_job(
    "maya-layer-render", farm_id=farm_id, queue_id=queue_id,
    parameters={...}, labels=["lighting"],
)
print([label.name for label in job.labels])   # ['lighting', 'maya']
for job in sqi.iter_jobs(labels=["maya", "lighting"]):
    print(job.id, job.name)
```

## Live events (WebSocket, `ws` extra)

With `pip install "sqi-sdk[ws]"`, `SqiClient.events()` opens a live event
stream over `GET /api/v1/ws`. The stream is a context manager; subscribe to one
or more subjects and iterate `Event` objects. It tracks the last `seq` per
subject and auto-reconnects + resubscribes (resuming from that `seq`) across an
idle disconnect or server restart.

```python
with sqi.events() as stream:
    stream.subscribe("workers")
    stream.subscribe(f"jobs/{job_id}/tasks")
    for event in stream:
        print(event.subject, event.seq, event.payload)
```

Subjects: `jobs`, `jobs/{job-id}`, `jobs/{job-id}/tasks`, `tasks/{task-id}/logs`,
`workers`, `diagnostics` and `labels` (see [`api.md`](./api.md#available-subjects)
for payload shapes). Subscribing to `diagnostics` requires the `diagnostics.read`
permission, and to `labels` the `jobs.read` permission. A refused subscription is raised as `SqiSubscriptionError` (whose
`reason` is the server's text, e.g. `forbidden: …`) and a server `error` frame
as `SqiError`.

`subscribe(subject, since_seq=0, *, live=False)` returns at once, so a refusal
surfaces from a later read. `subscribe_and_wait(subject, since_seq=0,
timeout=10.0, *, live=False)` blocks until the server acknowledges the
subscription and raises the refusal there instead. By default a subscription
first replays the events the server still buffers for the subject after
`since_seq`; `live=True` replays nothing, for a caller that reads the subject's
current state over REST right after subscribing (combining it with a non-zero
`since_seq` raises `ValueError`). After a reconnect a live subscription resumes
from the last event it received, or subscribes live again if it has received
none.
`next_event(timeout=None)` returns the next event, or `None` when `timeout`
passes first, so a caller can do other work between events:

```python
with sqi.events() as stream:
    stream.subscribe_and_wait(f"jobs/{job_id}")
    while True:
        event = stream.next_event(timeout=1.0)
        if event is None:
            continue  # nothing within the second
        if event.type != "push":
            continue  # an overflow, which has no payload
        print(event.payload["status"])
```

Each `Event` has `subject`, `seq`, `payload` and `type`. `type` is `"push"` for
an event, or `"overflow"` when the server dropped one or more events for
`subject` because the client read too slowly, or could not build a job event
(it then has `seq` 0 and an empty `payload`). The missing events never arrive;
refetch the subject's state over REST if you need it.

`events()` takes these keyword arguments:

| Argument | Default | Purpose |
|---|---|---|
| `reconnect` | `True` | Reconnect and resubscribe after a disconnect. |
| `reconnect_attempts` | `5` | Connection attempts per reconnect before raising `SqiConnectionError`; `None` keeps trying. A reconnect refused with 401/403 raises `SqiAuthError` at once. |
| `ping_interval` | `60.0` | Send a protocol `ping` whenever this many seconds pass without sending a frame while a read waits, so the server (which closes a connection that sends it nothing for 5 minutes) keeps a quiet stream open; `None` sends none. |
| `on_reconnect` | `None` | Called after each reconnect, once every resubscribe is acknowledged and before any further event is returned. Events can be missed across a disconnect, so this is the place to refetch state over REST. |

`tail_task_logs_live(task_id, from_seq=0) -> Iterator[LogChunk]` is the
WebSocket-backed counterpart to `tail_task_logs`:

```python
for chunk in sqi.tail_task_logs_live(task_id):
    print(chunk.data, end="")
```

Without the `ws` extra installed, `events()` itself succeeds — the `websockets`
import is deferred to `connect()`, so the `ImportError` naming the exact remedy
(`pip install "sqi-sdk[ws]"`) is raised when the stream is entered as a context
manager, and on the first iteration of `tail_task_logs_live`. The live
`tasks/{id}/logs` payload omits `id`/`nats_seq`/`received_at`, so those are
zero-valued on the yielded `LogChunk`; `seq_num` and the content fields are set.

## Conveniences

`wait_for_job(job_id, poll_interval=2.0, timeout=None) -> Job` returns the
final `Job` once the job reaches a terminal status (`completed`, `failed`,
`canceled`). It raises `SqiTimeoutError` if `timeout` elapses first and
`NotFoundError` if the job does not exist or is deleted while waiting.
`paused` is not terminal — pass a `timeout` if a job might be paused
indefinitely.

With the `ws` extra installed it waits on events (`watch_job`, below), so it
returns as soon as the server reports the end and `poll_interval` is unused.
A lost connection is retried for as long as the wait lasts. When the event
stream cannot be used at all — the WebSocket upgrade is refused (a proxy that
does not forward it, or a 401/403), the first connection fails, the server
refuses the subscription, or it answers with an `error` frame — it falls back
to polling `get_job` every `poll_interval` seconds for whatever is left of
`timeout`, and the REST response decides any error. Without
the extra it polls.

`watch_job(job_id, *, tasks=False, timeout=None, ping_interval=60.0, on_idle=None, idle_interval=1.0) -> Iterator[JobWatchEvent]`
follows one job over the event stream (it needs the `ws` extra). It subscribes
live to `jobs/{job-id}` (and `jobs/{job-id}/tasks` with `tasks=True`), reads the
job once the subscription is acknowledged and yields its current status as a
`JobStatusEvent` (`job_id`, `name`, `status`, `at`) — so a job that ended
before the subscription is reported at once — then one `JobStatusEvent` per
status change and, with `tasks=True`, a `TaskStatusEvent` (`job_id`,
`task_id`, `name`, `status`, `worker_id`, `progress`, `kind`, `at`) per task
update. A task update's `kind` is `"progress"` when it only carries a progress
snapshot of a task already running, and `"status"` otherwise. The iterator
ends after yielding a terminal status.

The server stamps each job event with the job's `updated_at`, which increases
with every write to the job, so a job event stamped no later than the state
already known (the last read or job event) is ignored without a read. A lost
connection is retried with capped backoff for as long as the watch runs, and
the job is read again after each reconnect and after an `overflow` (sent when
the server drops events to a client that falls behind, or cannot build a job
event), so its status is never missed;
task updates lost either way are not recovered. `on_idle` is
called each time `idle_interval` seconds pass with nothing yielded. Errors:
`ImportError` without the extra, `SqiConnectionError` when the first
connection fails, `SqiAuthError` when the server refuses the credential,
`SqiSubscriptionError` when it refuses the subscription (with auth on, another
user's job or a missing one), `NotFoundError` for a missing or deleted job, and
`SqiTimeoutError` when `timeout` elapses.

```python
from sqi_client import JobStatusEvent

for event in sqi.watch_job(job_id, tasks=True, timeout=3600):
    if isinstance(event, JobStatusEvent):
        print("job", event.status)
    else:
        print("task", event.name, event.status)
```

`submit_and_wait(template, *, farm_id, queue_id, owner=None, priority=None, project=None, note=None, max_attempts=None, retry_delay_seconds=None, failure_limit=None, worker_failure_limit=None, worker_failure_cooldown_seconds=None, depends_on=None, poll_interval=2.0, timeout=None) -> Job`
composes `submit_job` + `wait_for_job` for the simplest pipeline script (a
`depends_on`-blocked job is waited on through `blocked` → `pending` →
`running` → terminal like any other):

```python
from pathlib import Path

job = sqi.submit_and_wait(
    Path("render.yaml"), farm_id=farm_id, queue_id=queue_id, timeout=3600
)
if job.status != JobStatus.COMPLETED:   # compare by value, not identity
    raise SystemExit(f"job {job.id} ended as {job.status}")
```

`me() -> Principal` returns the authenticated principal — `subject`,
`display_name`, `roles`, `permissions`, `kind`, and (for local accounts)
`username` — from `GET /api/v1/auth/me`. Gate on `permissions`, not `roles`:
check for `"jobs.submit_as"` before setting a job `owner` other than your own
user; without it the server responds `403`. With auth disabled the anonymous
superuser principal is returned.

`server_version() -> ServerVersion` returns the server's build metadata from
`GET /api/v1/version`.

## Command line (`sqi`)

`sqi-sdk` installs an `sqi` command for following a job from a shell, a script
or an agent. `sqi job wait <id>` blocks until the job ends and exits with a
code that names the outcome; `sqi job watch <id>` prints one line per event
until the job ends, then exits the same way. Both follow the job over the
WebSocket event stream and never poll, so they need the `ws` extra:

```sh
pip install "sqi-sdk[ws]"
```

Without it, both exit 6 with the install hint. The `sqi` command also manages
[labels](#labels): `sqi label`, `sqi job set-labels` and
`sqi product set-labels` (see [Labels](#labels-sqi-label-and-set-labels)),
which need no extra.

### Server and credential

The server is the first of:

1. `--server URL`
2. `$SQI_SERVER_URL`
3. `server_url` in the submitter settings file, `~/.sqi/submitter.json`
   (`$SQI_SUBMITTER_SETTINGS` names another path)
4. `http://localhost:8080`

The credential, for a server with auth on, is the first of `$SQI_TOKEN`,
`$SQI_API_KEY` and `api_key` in the same settings file. There is no flag for
it, which keeps it out of shell history and process listings. A machine set up
through a [DCC submitter](dcc-submitters.md) therefore needs nothing more. A
missing or unreadable settings file, or one that is not a JSON object, is
ignored.

### `sqi job wait`

```
sqi job wait <job-id> [--server URL] [--timeout SECONDS] [--json]
```

Prints nothing while waiting. When the job ends it prints one line,
`job <id> <status> (<name>)`. For a failed job, a failure summary follows: up
to 10 failed tasks, each with its latest attempt, the ID of the worker that ran
it and the failure reason, then `… and N more failed tasks` if there are more,
and the last 50 lines of the first failed task's latest attempt log:

```
$ sqi job wait 77a34218-d1a9-4054-ba34-80ec1c8f1809
job 77a34218-d1a9-4054-ba34-80ec1c8f1809 failed (lighting test)
task Render[Frame=1] (93f8fcef-a533-45b4-883e-842155fd1deb) attempt 1 on 505d47f2-d867-4a5d-90b2-93e766a01a1d failed: process exited with code 1
  last 2 log lines of attempt 1:
    rendering frame 1
    ERROR: missing texture /mnt/tex/wood.exr
task Render[Frame=2] (2af916d4-0867-468c-b91c-ab9b9a8267a1) attempt 1 on 505d47f2-d867-4a5d-90b2-93e766a01a1d failed: process exited with code 1
task Render[Frame=3] (a86723a7-e31d-47b0-99e9-8f1f582f29b1) attempt 1 on 505d47f2-d867-4a5d-90b2-93e766a01a1d failed: process exited with code 1
$ echo $?
1
```

A job only ends when every task has, so a failed task does not end it while
another task is still waiting for an eligible worker (for example, the only
worker has been excluded from the job by
[bad-worker protection](operations.md#what-the-server-does-by-itself)); bound
such a wait with `--timeout`.

The result goes to stdout; anything else (a timeout, an unknown job, an
unreachable server, a failed read of the failed tasks) is one line on stderr
starting with `sqi:`. The log tail is read with one `GET /tasks/{id}/logs?last=`
request, never a full log download.

With `--json` it prints a single JSON object on one line instead (wrapped and
shortened here). `failed_tasks` is empty and `more_failed_tasks` is 0 unless
the job failed:

```json
{"job": {"id": "77a34218-…", "name": "lighting test", "status": "failed"},
 "failed_tasks": [{"task_id": "93f8fcef-…", "name": "Render[Frame=1]", "attempt": 1,
                   "worker_id": "505d47f2-…", "reason": "process exited with code 1",
                   "log_tail": ["rendering frame 1", "ERROR: missing texture /mnt/tex/wood.exr"]},
                  …],
 "more_failed_tasks": 0}
```

A script can act on the exit code:

```sh
JOB_ID=$(…submit…)
if sqi job wait "$JOB_ID" --timeout 7200 > result.txt; then
    echo "rendered"
else
    echo "job did not complete (exit $?)"; cat result.txt
fi
```

### `sqi job watch`

```
sqi job watch <job-id> [--server URL] [--timeout SECONDS] [--json] [--progress-every PERCENT]
```

Prints one line per job status change, per task status change and per step
progress milestone, each starting with the event's UTC time, until the job
ends; for a failed job the failure summary follows, as for `wait`, and the
exit code is the same:

```
$ sqi job watch b9dedc78-8cbc-4bd5-8c97-3faa5551b38a --progress-every 25
2026-12-09T23:27:40Z job running
2026-12-09T23:27:41Z task Render[Frame=1] succeeded on da52a78d-b2ca-4576-8adc-ab5cc546bfc2
2026-12-09T23:27:41Z task Render[Frame=2] running on da52a78d-b2ca-4576-8adc-ab5cc546bfc2
2026-12-09T23:27:42Z task Render[Frame=2] succeeded on da52a78d-b2ca-4576-8adc-ab5cc546bfc2
2026-12-09T23:27:43Z progress Render 25%
…
2026-12-09T23:27:50Z task Render[Frame=10] succeeded on da52a78d-b2ca-4576-8adc-ab5cc546bfc2
2026-12-09T23:27:50Z progress Render 100%
2026-12-09T23:27:50Z job completed
```

- The first line is the job's status when the watch starts. Task changes from
  before that are not printed.
- A task line is printed when a task's status changes; `assigned` is skipped.
  A failed task's line ends with its failure reason
  (`… failed on <worker-id>: process exited with code 1`). A progress report
  that does not change a task's status prints no task line.
- A progress line is printed each time a step's progress reaches a new
  high multiple of `--progress-every` percent (default 10; 1 to 50, or 0 for
  no progress lines). A step's progress counts its running tasks by the
  progress they report, so it can fall when a failed task is retried; only a
  new high is printed, and several multiples crossed at once print one line
  naming the highest. The progress is read from `GET /jobs/{id}` at most once
  every 2 seconds while tasks change, plus once 2 seconds after the last
  change of a burst, so a long single-task step that reports progress still
  gets lines. A progress line's time is when it was read.
- With `--json`, each line is a JSON object with `kind` and `at`:
  `"job"` (`job_id`, `status`, `name`), `"task"` (`task_id`, `name`, `status`,
  `worker_id`, `reason`), `"progress"` (`step_id`, `step`, `percent`) and, for
  a failed job, a last `"failure_report"` (`failed_tasks`, `more_failed_tasks`,
  as in `wait --json`).

Each line is flushed as it is written, so `sqi job watch … | some-notifier`
sees events as they happen; if the reader of the pipe exits, `watch` stops
quietly with exit 0.

### Exit codes

Both commands exit with:

| Code | Meaning |
|---|---|
| 0 | The job completed. |
| 1 | The job failed (the failure summary follows the status line). |
| 2 | Usage error. |
| 3 | The job was canceled. |
| 4 | The job was not found, was deleted while waiting, or is not visible to this credential. |
| 5 | `--timeout` elapsed before the job ended. |
| 6 | Cannot start: the `ws` extra is missing, the server refused the credential, or the server could not be reached at the start. |
| 130 | Interrupted (Ctrl-C); prints `sqi: interrupted` on stderr. |

`--timeout SECONDS` (any positive number) bounds the whole wait; without it
both commands wait until the job ends. `paused` and `blocked` are not ends, so
a paused job is waited on until it is resumed or `--timeout` elapses.

### Reconnecting

Once the job has been read, `wait` and `watch` ride out a server restart, an
upgrade, an HA leader change or a network blip: the event stream reconnects
with capped backoff, and if the watch itself breaks (a network error, a 5xx
or 429 response, a request timeout) it starts again after 1 second, doubling
to at most 30 seconds, for as long as the wait lasts. After each reconnect, and
after the server reports events it dropped because the command fell behind,
the job is read again, so its end is never missed; `watch` does not reprint a
line it already printed, and task changes made while it was disconnected or
dropped are not recovered. A refused credential (exit 6), an `error` frame from the server
(exit 6) or a job that has disappeared (exit 4) ends the wait at any time, and
a wrong `--server` exits 6 rather than retrying.

### Labels: `sqi label` and `set-labels`

```
sqi label list [--server URL] [--json]
sqi label show <label> [--server URL] [--json]
sqi label create <name> --color COLOR [--description TEXT] [--server URL] [--json]
sqi label update <label> [--name NAME] [--color COLOR] [--description TEXT] [--server URL] [--json]
sqi label delete <label> [--server URL]
sqi job set-labels <job-id> [NAME ...] [--server URL] [--json]
sqi product set-labels <product> [NAME ...] [--server URL] [--json]
```

`show`, `update` and `delete` take the label's ID or its name. A name matches
ignoring case, as the server matches label names; an argument that is some
label's ID picks that label even when another label has it as its name.

`list` and `show` print one line per label, `<id>  <name>  <color>
<description>`, followed by `jobs=N products=N` when the server returns the
usage counts (to a credential holding `labels.manage`, or with auth off).
`--json` prints the label, or the list, as JSON instead. `create` and `update`
print the label as stored; `update` needs at least one of `--name`, `--color`
and `--description`, and `--description ""` clears the description. `--color`
is checked against the palette before anything is sent.

`set-labels` replaces a job's labels, or a product's default labels, with
exactly the names given, and prints the result, such as
`job <id> labels: lighting, maya`, or with `--json` the labels as a JSON list;
with no names it removes them all. Creating,
changing and deleting labels needs `labels.manage`, a product's defaults
`products.manage`, and a job's labels `jobs.write` on that job.

These commands exit with:

| Code | Meaning |
|---|---|
| 0 | Done. |
| 1 | The server refused or failed the request, for example an unknown label name or a missing permission; its detail is printed on stderr. |
| 2 | Usage error. |
| 4 | The label, job or product was not found, or no label has the ID or name given. |
| 6 | Cannot start: the server refused the credential or could not be reached. |
