# sqi-server REST API

This document describes how to use the `sqi-server` REST API, with worked
examples for the most common operations. The machine-readable contract is the
OpenAPI 3.1 specification served by a running server at:

```
GET /api/v1/openapi.yaml
```

You can browse it with any OpenAPI viewer (e.g. Swagger UI, Redoc, or
[`scalar`](https://scalar.com/)).

---

## Base URL

All REST endpoints share the prefix `/api/v1`. A locally running server
listens on `http://localhost:8080` by default.

```
BASE=http://localhost:8080/api/v1
```

---

## Conventions

### Content-Type

Submit requests as `application/json` or `application/x-yaml` (for OpenJD
templates). Responses are always `application/json`.

### Error responses

All errors use the [RFC 7807](https://www.rfc-editor.org/rfc/rfc7807)
problem-details format with `Content-Type: application/problem+json`:

```json
{
  "type": "about:blank",
  "title": "Not Found",
  "status": 404,
  "detail": "job not found",
  "instance": "a1b2c3d4e5f60708"
}
```

The `instance` field contains the request ID, which also appears in the
`X-Request-ID` response header — useful when correlating with server logs.

### Rate limiting

`/api/v1` requests are rate-limited per client IP (default token bucket: 20
requests per second sustained, burst of 40), unless
[`http.rate_limit.enabled`](configuration.md#httprate_limitenabled) is `false`. Exceeding the limit returns a
`429 Too Many Requests` problem-details body and a delta-seconds
`Retry-After` header indicating when the next request will be accepted:

```
HTTP/1.1 429 Too Many Requests
Content-Type: application/problem+json
Retry-After: 1
```

Clients should back off for at least the advertised duration before retrying.

### Pagination

Jobs, tasks, queues, and workers are paginated: those list endpoints accept
`limit` (default 50, max 1000) and `offset` (zero-based) query parameters and
return a wrapper object:

```json
{
  "items": [ ... ],
  "total": 1234,
  "limit": 50,
  "offset": 0
}
```

Other list endpoints are not paginated — including farms, storage
locations, compute locations, usage pools, products, presets, users, and API
keys. Those ignore `limit`/`offset` and return a bare JSON array.

### Versioning

The URL prefix is the API contract version, and every response under
`/api/v1` carries a matching `X-API-Version: 1` header. This contract major
is decoupled from the product release version (e.g. sqi 0.1,
0.2, … all serve contract `1`). Additive changes — new endpoints, new
optional fields, new enum values — do not change it; clients must tolerate
unknown fields and values.

A breaking change ships as a new URL prefix (`/api/v2/…`) with
`X-API-Version: 2`. During the migration window the old prefix keeps working
and its responses carry the [RFC 8594](https://www.rfc-editor.org/rfc/rfc8594)
deprecation headers:

| Header | Value |
|---|---|
| `Deprecation` | HTTP-date the deprecation was declared, or `true` |
| `Sunset` | HTTP-date the endpoint will be removed (optional) |
| `Link` | `<url>; rel="deprecation"` — migration documentation (optional) |

Clients should warn when they see a `Deprecation` header or an
`X-API-Version` major newer than the one they were written against.

---

## Authentication

Authentication is off by default (`auth.enabled=false`), in which case every
request is an anonymous superuser and no credential is needed — every example
below works as written. See [`docs/auth.md`](auth.md) for the full model.

When `auth.enabled=true`, send an API key as a bearer token:

```sh
curl -s -H "Authorization: Bearer $SQI_API_KEY" "$BASE/jobs" | jq .
```

Browser clients use the session cookie minted by `POST /api/v1/auth/login`
instead. Three endpoints are always public because gating them would be
circular: `GET /api/v1/openapi.yaml`, `POST /api/v1/auth/login`, and
`GET /api/v1/auth/providers` (plus `GET /api/v1/auth/oidc/login` and
`GET /api/v1/auth/oidc/callback` when SSO is configured). A fourth,
`POST /api/v1/workers/enroll`, is unauthenticated for the same reason — the
join token in its body is itself the credential — but it is not always
present: it is mounted only when the server's `nats.auth.enabled` and
`nats.auth.enrollment_endpoint_enabled` are both true. See
[Broker authentication](auth.md#broker-authentication-transport) for that
model in full.

Every other `/api/v1` REST endpoint requires a permission, with the one
exception of `POST /api/v1/workers/enroll` noted above (`/healthz`,
`/readyz` and `/metrics` sit outside the API prefix and are never gated; the
`/ws` upgrade authenticates the same way but gates per-subject — see
[WebSocket subscriptions](#websocket-subscriptions)):

| Endpoint group | Permission |
|---|---|
| `GET /jobs`, `GET /jobs/{id}`, `GET /jobs/{id}/tasks`, `GET /tasks/{id}`, `GET /tasks/{id}/logs`, `GET /tasks/{id}/attempts`, `GET /labels`, `GET /labels/{id}` | `jobs.read` |
| `POST /jobs`, `POST /products/{name}/jobs`, `PATCH/DELETE /jobs/{id}`, `PUT /jobs/{id}/note`, `PUT /jobs/{id}/labels`, `POST /jobs/{id}/cancel`, `POST /jobs/{id}/retry`, `POST /tasks/{id}/retry`, `POST /tasks/{id}/cancel` | `jobs.write` |
| `GET /workers`, `GET /workers/{id}` | `workers.read` |
| `POST /workers/{id}/disable`, `POST /workers/{id}/enable`, `POST /workers/{id}/retry-failed-tasks`, `DELETE /workers/{id}` | `workers.manage` |
| `POST /workers/join-tokens`, `DELETE /workers/{id}/credential` | `workers.enroll` |
| `GET` on farms, queues, storage-locations, compute-locations, usage-pools, capacity-groups (including a group's members), capacity-providers | `infra.read` |
| `POST`/`PUT`/`DELETE` on farms, queues, storage-locations, compute-locations, usage-pools, capacity-groups; adding and removing a capacity group's members; listing, minting and revoking its tokens | `infra.manage` |
| `GET /products`, `GET /products/{name}`, `GET /products/{name}/parameters`, `GET /presets`, `GET /presets/{name}` | `products.read` |
| `POST /products`, `PUT /products/{name}`, `DELETE /products/{name}`, `PUT /products/{name}/labels`, `POST /presets/{name}/install` | `products.manage` |
| `POST /labels`, `PATCH /labels/{id}`, `DELETE /labels/{id}` | `labels.manage` |
| `GET /diagnostics/logs`, `GET /servers`, WebSocket subject `diagnostics` | `diagnostics.read` |
| `GET /users`, `GET /users/{id}` | `users.read` |
| `POST /users`, `PATCH /users/{id}`, `PUT /users/{id}/password`, `DELETE /users/{id}` | `users.manage` |
| `POST/GET /api-keys`, `DELETE /api-keys/{id}` | `apikeys.self` |
| `GET /users/{id}/api-keys`, `DELETE /users/{id}/api-keys/{keyId}` | `apikeys.admin` |
| `POST /auth/logout`, `GET/PATCH /auth/me`, `PUT /auth/password`, `GET /version` | any authenticated principal |

`workers.enroll` is separate from `workers.manage`: minting a
join token or revoking a broker credential attaches or detaches arbitrary
compute, a different privilege in kind from enabling, disabling or deleting
a worker record. `POST /workers/join-tokens` is additionally mounted only
when `auth.enabled` — with authentication off there is no RBAC in front of
it to gate. `DELETE /workers/{id}` — removing the worker record itself —
also cascades a credential revoke through the same synchronous path as
`DELETE /workers/{id}/credential`, before deleting the worker row, so that
deleting a worker never leaves its broker access live with no permission
able to cut it. Minting a capacity-group token (`POST /capacity-groups/{id}/tokens`)
attaches compute in the same way and is likewise mounted only when `auth.enabled`
(a `POST` is otherwise answered `405`), but it is gated on `infra.manage`; see
[Capacity groups](capacity.md#sized-groups-with-broker-authentication-on).

Object routes (`/jobs/{id}…`, `/tasks/{id}…`) are additionally owner-scoped: a
principal without `jobs.read.all` sees and acts on only its own jobs — the one
permission governs both read and write scoping. A missing or rejected
credential returns `401`; a valid credential without the permission returns
`403`, as does an owner-scoped principal reaching another user's job.

---

## Worked examples

The examples below use `curl`. Replace `$BASE` with `http://localhost:8080/api/v1`
or export it:

```sh
export BASE=http://localhost:8080/api/v1
```

---

### Submit a job

`POST /api/v1/jobs`

The body is a raw OpenJD template in YAML or JSON. Required query parameters:

| Parameter | Description |
|---|---|
| `farm_id` | UUID of the target farm |
| `queue_id` | UUID of the target queue |

Optional query parameters: `owner`, `submitter`, `priority` (higher = sooner; when omitted, the queue's priority, or 50 if the queue sets none),
`project`, and `estimated_seconds` (integer 1 to 2147483647: the job's total
task run time summed over all tasks, not wall-clock; it feeds `remaining_seconds`,
see [`docs/observability.md`](observability.md#remaining-time-and-eta)). Also the per-job retry-policy overrides `max_attempts` (≥ 1),
`retry_delay_seconds` (≥ 0), and `failure_limit` (≥ 0; the job-level failure
ceiling that auto-parks the job, 0 disables an inherited limit) — each omitted
means inherit the queue → farm → server default, and an out-of-range value is
rejected with 400. Finally, `depends_on` (repeatable) — IDs of upstream jobs, in
the same farm, this job must wait for; if any is not yet `completed` the job is created
`blocked` instead of `pending` and its tasks are held until every dependency
completes (see [`docs/architecture.md`](architecture.md#job-lifecycle-data-flow)).
The same `depends_on` field is accepted in the JSON body when submitting from
a product (below).

`priority` sets the order in which the job's tasks are dispatched. When a
worker asks for work, the scheduler walks the ready tasks by highest job
priority first, then the oldest job, then the earliest step, and leases each
task the worker can run whose cores fit what is free and whose queue, farm and
usage-pool limits have room. A job submitted while a queue, farm or pool limit
is full therefore waits behind the older jobs of its priority that are waiting
on the same limit. A task that does not fit is skipped,
so a newer job's smaller task, or one that needs no full pool, can be leased
first. To run a job ahead of older work, raise its priority (`PATCH /jobs/{id}`
with `{"priority": N}`; see [Pause and resume a job](#pause-and-resume-a-job)).
While smaller tasks keep arriving, a task that needs more room can wait
indefinitely. The server setting
[`scheduler.hold_worker_after`](configuration.md#schedulerhold_worker_after)
holds a worker for a task that has been passed over for the time it sets.

`note` sets the job's note: free text for keeping track of a submission, shown
in the web UI's job list and job page and editable later with
[`PUT /jobs/{id}/note`](#edit-a-jobs-note). Line endings become newlines and
surrounding whitespace is trimmed; the result must be at most 1000 characters
(code points), valid UTF-8, with no control characters other than newline and
tab, or the submission is rejected with 400. The note travels in the URL here,
so a reverse proxy with a small URL limit can refuse a long one; the product
route below takes it in the JSON body.

`label` (repeatable) puts [labels](#labels) on the job, by name:
`?label=maya&label=lighting`. Names match ignoring case, and a name given twice
counts once. A name that matches no label is rejected with 400 naming every
such name (`unknown label(s): a, b`), and more than 16 labels is rejected with
400 (`a job may carry at most 16 labels`); either way no job is created. The
labels are written in the same transaction as the job, so a label deleted
while the job is being submitted is never left attached to it.

`paused=true` creates the job in status `paused`, in the same write as the rest
of the submission, so no task is leased until someone resumes it (see
[Pause and resume a job](#pause-and-resume-a-job)). It combines with
`depends_on`: a paused job that is still waiting on an upstream resumes to
`blocked`, and is then released or canceled like any other blocked job. The
value is any of `true`/`false`, `1`/`0` or `t`/`f`; anything else is rejected
with 400.

```sh
curl -s -X POST "$BASE/jobs?farm_id=$FARM&queue_id=$QUEUE&paused=true" \
  -H "Content-Type: application/yaml" --data-binary @job.yaml
```

**Job parameter values.** Values for the template's own job parameters (its
`parameterDefinitions`) are supplied as `param.<Name>=<value>` query parameters —
one per parameter. Each `param.<Name>` key must match a declared parameter; a
parameter with no default must be supplied this way or submission is rejected.

```sh
curl -s -X POST "$BASE/jobs?farm_id=FARM_ID&queue_id=QUEUE_ID&owner=alice&param.FrameStart=1&param.FrameEnd=100" \
  -H "Content-Type: application/x-yaml" \
  --data-binary @job.yaml | jq .
```

Values may also be given in one `parameters` query parameter holding a
URL-encoded JSON object, alongside `param.*` keys or instead of them. A value in
it is a JSON string, a number, or an array for a `LIST[*]` parameter:

```sh
# parameters={"Scale":3,"Shots":["main"]}, URL-encoded
curl -s -X POST "$BASE/jobs?farm_id=FARM_ID&queue_id=QUEUE_ID&parameters=%7B%22Scale%22%3A3%2C%22Shots%22%3A%5B%22main%22%5D%7D" \
  -H "Content-Type: application/x-yaml" \
  --data-binary @job.yaml | jq .
```

A `FLOAT` value given as a JSON number has no text of its own and binds as
Python's `repr(float)` writes it (`3` binds as `3.0`, `0.00001` as `1e-05`),
while a value given as text keeps its text (`param.Scale=3` and `"Scale":"3"`
bind as `3`). A number for any other type binds as its text, and an array as
its JSON text. A name given both as `param.<Name>` and in `parameters`
(whatever its value), a repeated `parameters` key, or a value that is not a
JSON object is a 400; a boolean, null or object as a value is a 422. When
several names in `parameters` are wrong in one of these ways, the error names
the first in name order.

Successful response — `201 Created`:

```json
{
  "id": "018f1a2b-3c4d-7e5f-a6b7-c8d9e0f12345",
  "farm_id": "...",
  "queue_id": "...",
  "name": "My Render Job",
  "owner": "alice",
  "submitter": "",
  "priority": 50,
  "status": "pending",
  "template_format": "yaml",
  "created_at": "2026-01-15T10:00:00Z",
  "updated_at": "2026-01-15T10:00:00Z",
  "failed_attempts": 0,
  "labels": []
}
```

Validation failure — `422 Unprocessable Entity`:

```json
{
  "type": "about:blank",
  "title": "Unprocessable Entity",
  "status": 422,
  "detail": "step 'Render' references undefined parameter 'Frames'",
  "instance": "a1b2c3d4e5f60708"
}
```

Server gave up evaluating the template's expressions — `503 Service Unavailable`:

```json
{
  "type": "about:blank",
  "title": "Service Unavailable",
  "status": 503,
  "detail": "template validation exceeded its time budget on this server; retry, or ask the operator about openjd.expr_submission_deadline",
  "instance": "a1b2c3d4e5f60708"
}
```

This is not a verdict on the template: the deterministic expression budgets
report an invalid template as `422`, while this outcome depends on server load,
so the same body may be accepted on a retry.

---

### Submit a job from a product

```sh
# 1. Inspect the product's parameters
curl -s http://localhost:8080/api/v1/products/python/parameters | jq

# 2. Submit, naming the job and supplying parameter values
curl -s -X POST http://localhost:8080/api/v1/products/python/jobs \
  -H 'Content-Type: application/json' \
  -d '{"name":"My Python Job","farm_id":"<farm>","queue_id":"<queue>","parameters":{"Script":"print(1)"}}'
```

The `name` field overrides the template's job name, verbatim; when omitted the
template's own name is used, its format string resolved with the job's
parameters. Either way the name must be 1 to 128 characters with no control
characters (a 422 otherwise), and it is what `Job.Name` reads in an `EXPR`
template. The optional integer `estimated_seconds` (1 to 2147483647,
total task run time summed over all tasks, not wall-clock) is accepted here too. `farm_id` and `queue_id` are required. `parameters` is a flat
object matching the template's `parameterDefinitions`, whose values are JSON
strings, numbers or arrays, bound as described for `parameters` on raw submit
(a FLOAT number binds as Python's `repr`). `depends_on`
is an optional array of upstream job IDs, same semantics as the raw-submit
query parameter above, `"paused": true` creates the job paused, as
`paused=true` does there, and `note` sets the job's note under the same rules
as the `note` query parameter. `labels` is an optional array of label names
the job carries in addition to the product's
[default labels](products.md#default-labels); the job gets the union of the
two, each label once, under the same rules as the `label` query parameter
above (the limit of 16 counts the defaults). The `/parameters` endpoint returns each parameter's
type, default, allowed values, and `user_interface` hints.

---

### List jobs

`GET /api/v1/jobs`

Filter parameters (all optional):

| Parameter | Values | Description |
|---|---|---|
| `status` | `pending`, `blocked`, `paused`, `running`, `completed`, `failed`, `canceled` | Filter by job status |
| `queue_id` | UUID | Filter by queue |
| `farm_id` | UUID | Filter by farm |
| `owner` | string | Filter by owner |
| `project` | string | Filter by project |
| `label` | label name, repeatable (at most 16) | Keep the jobs carrying every named label (`?label=maya&label=lighting`), or with `label_match=any` at least one of them. Names match ignoring case. Blank values and a name given twice are ignored. No job carries a name no label has, so such a name gives an empty page under `all` and is passed over under `any`, not an error, and a saved URL keeps working after a label is deleted. More than 16 names is a `400` |
| `label_match` | `all`, `any` | Whether a job must carry every `label` or at least one (default: `all`). Any other value is a `400` |
| `search` | string | Case-insensitive substring over name, id, owner, project, note. Whitespace-separated words are matched as independent terms, ANDed and order-independent (e.g. `night alice` matches a job named "Nightly" owned by "alice") |
| `sort_by` | `created_at`, `priority`, `status`, `updated_at`, `name` | Sort field (default: `created_at`) |
| `sort_dir` | `asc`, `desc` | Sort direction (default: `asc`) |
| `limit` | 1–1000 | Page size (default: 50) |
| `offset` | ≥0 | Page offset (default: 0) |
| `include` | `timing` | Add each job's `remaining_seconds`, `remaining_basis` and `as_of` (comma-separated or repeated; empty values ignored; anything else is a `400`) |

```sh
# List running jobs, newest first
curl -s "$BASE/jobs?status=running&sort_by=created_at&sort_dir=desc" | jq .

# Page through all failed jobs
curl -s "$BASE/jobs?status=failed&limit=10&offset=0" | jq .items[].id
```

---

### Get job detail

`GET /api/v1/jobs/{id}`

Returns the job with its steps and per-status task counts. The response also
carries `effective_retry` — the resolved retry policy for this job
(`max_attempts`, `retry_delay_seconds`, `failure_limit`) after the
server → farm → queue → job cascade — plus `failed_attempts` and, when the job
has been auto-parked, a `park_reason`. Job detail also carries
`remaining_seconds`, `remaining_basis` and `as_of`. Job list items carry those three, and
queue list and get responses carry `unfinished_jobs`, `work_remaining_seconds`,
`jobs_without_estimate`, `running_tasks` and `as_of`, only when requested with
`?include=timing`; see
[`docs/observability.md`](observability.md#remaining-time-and-eta).

`task_counts.unschedulable` counts `ready` tasks that currently carry a
non-empty unschedulable reason — a subset of `ready`, not an additional status,
so it is not included in `total` a second time.

Each entry in `steps` also carries `task_counts` (the same counts, without
`unschedulable`) and `progress_percent` (0-100, counting running tasks by their
reported progress; `null` when the step has no non-canceled tasks). Both are
omitted if the server could not read them.

Every job response, in the list and in detail, carries `peak_memory_bytes`, the
highest peak memory any attempt of the job's tasks reported, and
`peak_memory_task_id`, the task whose attempt reached it first; both are omitted
until an attempt reports one (see
[`docs/observability.md`](observability.md#task-memory)).

Every job response, in the list and in detail, carries `labels`: the
[labels](#labels) the job carries, each `{id, name, color, description}`,
ordered by name ignoring case, and `[]` when it carries none.

```sh
JOB_ID=018f1a2b-3c4d-7e5f-a6b7-c8d9e0f12345

curl -s "$BASE/jobs/$JOB_ID" | jq '{name, status, task_counts}'
```

```json
{
  "name": "My Render Job",
  "status": "running",
  "task_counts": {
    "total": 100,
    "pending": 0,
    "ready": 10,
    "assigned": 5,
    "running": 5,
    "succeeded": 80,
    "failed": 0,
    "canceled": 0,
    "unschedulable": 0
  }
}
```

---

### List tasks for a job

`GET /api/v1/jobs/{id}/tasks`

Accepts `status` (`pending`, `ready`, `assigned`, `running`, `succeeded`, `failed`, `canceled`),
`limit`, `offset`, `sort_by` (`created_at`, `status`, `updated_at`, `name`), and `sort_dir` filters.

```sh
# Show failed tasks for a job
curl -s "$BASE/jobs/$JOB_ID/tasks?status=failed" | jq .items[]
```

---

### Get a task

`GET /api/v1/tasks/{id}`

Returns a single task. Returns `404` if no task with that ID exists.

```sh
TASK_ID=<task-uuid>

curl -s "$BASE/tasks/$TASK_ID" | jq .
```

```json
{
  "id": "...",
  "job_id": "...",
  "step_id": "...",
  "name": "Render-1",
  "parameters": { "Frame": "1" },
  "status": "failed",
  "assigned_worker_id": "worker-abc",
  "assigned_at": "2026-01-15T10:05:40.000Z",
  "created_at": "2026-01-15T10:00:00Z",
  "updated_at": "2026-01-15T10:05:45.000Z",
  "failure_reason": "openjd_fail: step action returned non-zero",
  "failed_attempts": 1
}
```

The worker that took the task is `assigned_worker_id`. The bare name
`worker_id` means the same thing elsewhere — on the WebSocket
`jobs/{job-id}/tasks` push payload and on each entry of
`GET /tasks/{id}/attempts` — but never on this response.
`unschedulable_reason` is non-empty only while a `ready` task cannot be
satisfied by any online worker or, when the server sets
`scheduler.hold_worker_after`, is waiting for room on one (see
[Unschedulable tasks](observability.md#why-isnt-my-job-running--unschedulable-tasks)).
`failure_reason` is the task-level reason for a
terminal non-success and is cleared on retry — the per-attempt `message`
from `GET /tasks/{id}/attempts` is the durable record. `retry_after`, when set
and in the future, holds a `ready` task as a retry backoff. `parameters`,
`assigned_worker_id`, `assigned_at`, `unschedulable_reason`, `failure_reason`,
and `retry_after` are omitted when empty. `peak_memory_bytes` is the peak memory
of the task's latest attempt, omitted until its worker reports one and for a
`pending` or `ready` task.

---

### Cancel a job

`POST /api/v1/jobs/{id}/cancel`

Cancels the job and propagates cancel signals to all assigned workers.
Idempotent: an already-canceled job returns `204`. Returns `404` if the job
does not exist, and `409` if the job has already reached `completed` or
`failed`.

```sh
curl -s -X POST "$BASE/jobs/$JOB_ID/cancel"
# Returns 204 No Content on success
```

---

### Retry a job's failed and canceled tasks

`POST /api/v1/jobs/{id}/retry`

Revives every `failed` or `canceled` task in the job — resetting those tasks,
their steps, and the job back to `pending` so the scheduler re-runs them in
dependency order. Idempotent: a job with no eligible tasks returns `retried: 0`.

```sh
curl -s -X POST "$BASE/jobs/$JOB_ID/retry" | jq .
```

Returns `200` with `{ "job_id": "...", "retried": N }`. Returns `404` if the job
does not exist.

---

### Delete a job

`DELETE /api/v1/jobs/{id}`

Permanently deletes the job and all of its data (steps, tasks, attempts, logs).
Active tasks are canceled first. Returns `204` on success, `404` if the job does
not exist.

```sh
curl -s -X DELETE "$BASE/jobs/$JOB_ID"
# Returns 204 No Content on success
```

---

### Edit a job's note

`PUT /api/v1/jobs/{id}/note`

Sets or clears a job's note, in any status. Unlike `PATCH /jobs/{id}`, it
accepts a finished job. It changes nothing else about the job, `updated_at`
included. The body must carry `note`; an empty string clears it, and a body
without the key, or with `null`, is rejected with 400. The note is normalized
and checked as at [submission](#submit-a-job). It needs
`jobs.write`, and with auth on a `user` may edit only their own jobs' notes.

```sh
curl -s -X PUT "$BASE/jobs/$JOB_ID/note" \
  -H "Content-Type: application/json" \
  -d '{"note":"v3, lighting approved"}'
```

The response is the job, with `note` omitted once it is cleared. Clients
subscribed to the `jobs` or `jobs/{job-id}` WebSocket subject receive an event with
`change: "note"`, carrying the job's `status` and `updated_at` from one read of
the job made after the note was saved.

---

### Edit a job's labels

`PUT /api/v1/jobs/{id}/labels`

Replaces the [labels](#labels) a job carries with exactly the names sent, in
any job status, finished jobs included. Like a note edit, it changes nothing
else about the job, `updated_at` included. The labels a job got from its
product's defaults are replaced like any other, so every label on a job can be
removed. The body must carry `labels`; `[]` clears them, and a body without
the key, or with `null`, is rejected with 400 (`missing required field:
labels`). Names match ignoring case, and a name given twice counts once. A name
that matches no label is rejected with 400 naming every such name
(`unknown label(s): a, b`), and more than 16 is rejected with 400
(`a job may carry at most 16 labels`); either way the job's labels are left as
they were. It needs `jobs.write`, and with auth on a `user` may relabel only
their own jobs.

```sh
curl -s -X PUT "$BASE/jobs/$JOB_ID/labels" \
  -H "Content-Type: application/json" \
  -d '{"labels":["maya","lighting"]}'
```

The response is the job with its new `labels`. Clients subscribed to the
`jobs` or `jobs/{job-id}` WebSocket subject receive an event with
`change: "labels"`, carrying the job's `status` and `updated_at` from one read
of the job made after the labels were saved.

---

### Labels

Labels are named, colored tags that an admin defines once and jobs then
carry, for finding work in the job list at a glance (`maya` teal, `nuke`
yellow, `urgent` red). A job gets its labels at submission, from the `label`
query parameter or the product route's `labels` field plus the product's
[default labels](products.md#default-labels), and they can be replaced later
with [`PUT /jobs/{id}/labels`](#edit-a-jobs-labels). The job list filters by
them with `?label=`, keeping the jobs that carry every named label or, with
`label_match=any`, at least one.

| Method and path | Permission | |
|---|---|---|
| `GET /api/v1/labels` | `jobs.read` | Every label, ordered by name ignoring case |
| `GET /api/v1/labels/{id}` | `jobs.read` | One label |
| `POST /api/v1/labels` | `labels.manage` | Create: `{name, color, description?}`; `201` |
| `PATCH /api/v1/labels/{id}` | `labels.manage` | Change any of `name`, `color`, `description`; an absent field is left as it is |
| `DELETE /api/v1/labels/{id}` | `labels.manage` | Delete; `204` |
| `PUT /api/v1/products/{name}/labels` | `products.manage` | Replace a product's default labels; see [`docs/products.md`](products.md#default-labels) |

A label is `{id, name, color, description}`:

- **`name`** is 1 to 32 ASCII letters, digits, `.`, `_` or `-`, starting with a
  letter or digit, so it is safe in a query string and on a command line. It is
  unique ignoring ASCII case and keeps the case it was typed in; wherever a
  request names a label, the name matches ignoring ASCII case. A name another
  label has, in any case, is a `409` (`a label with that name already exists`).
- **`color`** is a key of the palette: `red`, `orange`, `amber`, `yellow`,
  `lime`, `green`, `teal`, `cyan`, `blue`, `indigo`, `purple`, `pink`, `gray`.
  Anything else is a `400` whose detail lists the palette. There are no
  arbitrary colors: each key has a light and a dark rendering that stays
  readable in both web themes.
- **`description`** is optional, `""` when none: at most 200 characters (code
  points), valid UTF-8, with no control characters.

The `id` is generated by the server. A renamed or recolored label shows its new
name and color on every job and product at once, since they hold its ID.
Deleting a label removes it from every job and every product's defaults.

`GET /labels` and `GET /labels/{id}` also return `job_count` (how many jobs
carry the label) and `product_count` (how many products, built-in or stored,
apply it by default; defaults kept for a deleted product are not counted), but
only to a caller holding `labels.manage`, and always with auth off. For
anyone else the two fields are omitted, because a farm-wide count would tell a
`user`, who sees only their own jobs, how many of other people's jobs carry a
label.

```sh
curl -s -X POST "$BASE/labels" \
  -H "Content-Type: application/json" \
  -d '{"name":"maya","color":"teal","description":"Maya renders"}'
```

```json
{
  "id": "6f0d2c1e-8b4a-4d7e-9c3b-2a1f0e9d8c7b",
  "name": "maya",
  "color": "teal",
  "description": "Maya renders"
}
```

Every create, change and delete, and every change to a product's defaults,
sends a push on the `labels` WebSocket subject (see
[Available subjects](#available-subjects)).

---

### Pause and resume a job

`PATCH /api/v1/jobs/{id}`

```sh
# Pause
curl -s -X PATCH "$BASE/jobs/$JOB_ID" \
  -H "Content-Type: application/json" \
  -d '{"action": "pause"}'

# Resume
curl -s -X PATCH "$BASE/jobs/$JOB_ID" \
  -H "Content-Type: application/json" \
  -d '{"action": "resume"}'

# Raise priority
curl -s -X PATCH "$BASE/jobs/$JOB_ID" \
  -H "Content-Type: application/json" \
  -d '{"priority": 90}'

# Update per-job retry-policy overrides
curl -s -X PATCH "$BASE/jobs/$JOB_ID" \
  -H "Content-Type: application/json" \
  -d '{"max_attempts": 5, "retry_delay_seconds": 60, "failure_limit": 10}'

# Move the job to a different queue
curl -s -X PATCH "$BASE/jobs/$JOB_ID" \
  -H "Content-Type: application/json" \
  -d '{"queue_id": "<other-queue-uuid>"}'
```

The same endpoint moves a job between queues (`queue_id`; a queue that does not
exist is rejected with `400`) and sets the per-job retry-policy overrides
(`max_attempts`, `retry_delay_seconds`, `failure_limit`); omitting a field (or
sending `null`) leaves it unchanged — a job-level override cannot be cleared
back to "inherit" this way. `estimated_seconds` (integer 1 to 2147483647, total
task run time rather than wall-clock) is also settable here, and unlike the
retry overrides an explicit `null` clears it. Resuming an auto-parked job (`action: resume`) also
clears `park_reason` and resets `failed_attempts` to zero, re-arming its failure
limit.

A `pending`, `running` or `blocked` job can be paused; any other status answers
`409`. Tasks already running finish; nothing new is leased. Resuming returns the
job to `pending`, except a job that is still waiting on a `depends_on`
upstream, which returns to `blocked`: one paused while `blocked`, or submitted
with `paused=true` before its upstreams completed. Such a job is reconciled at
once, so the response may already show it `pending` (every upstream completed
while it was paused) or `canceled` (one failed, was canceled or was deleted).
A paused job is never canceled for a failed upstream while it stays paused; that
happens when it is resumed.

---

### Tail task logs (polling)

`GET /api/v1/tasks/{id}/logs`

Logs are returned as a paginated list of timestamped chunks. Advance the
cursor using `after_nats_seq` from each response.

After a restore that replaced the JetStream directory, late chunks of an
attempt the restore closed can carry lower values than chunks already read; a
full read (`after_nats_seq=0`) shows them (see
[What runs again](operations.md#what-runs-again)).

| Parameter | Default | Description |
|---|---|---|
| `limit` | 100 | Chunks per page (1–1000) |
| `after_nats_seq` | 0 | Return only chunks with NATS sequence > this value |
| `last` | none | Return only the last N chunks (1–1000) in ascending order, ignoring `after_nats_seq` and `limit`; `after_nats_seq` in the response is the last chunk's value. Out-of-range values and `last` with `tail=true` are 400. |
| `tail` | `false` | When `true`, stream chunks live as newline-delimited JSON (`Content-Type: application/x-ndjson`) instead of returning a page. Streaming stops when the task reaches a terminal state and all buffered chunks have been delivered, or when the client disconnects. |

```sh
TASK_ID=<task-uuid>
CURSOR=0

# Poll loop
while true; do
  RESP=$(curl -s "$BASE/tasks/$TASK_ID/logs?limit=100&after_nats_seq=$CURSOR")
  echo "$RESP" | jq -r '.items[].data'
  CURSOR=$(echo "$RESP" | jq -r '.after_nats_seq')
  sleep 1
done
```

Each item in `.items[]` has:

```json
{
  "id": "...",
  "task_id": "...",
  "attempt_id": "...",
  "seq_num": 42,
  "nats_seq": 1001,
  "stream": "stdout",
  "data": "Frame 0042 rendered in 3.2s\n",
  "at": "2026-01-15T10:05:42.123Z",
  "received_at": "2026-01-15T10:05:42.130Z"
}
```

---

### Tail task logs (WebSocket)

For live streaming, use the WebSocket endpoint instead of polling:

```
GET /api/v1/ws   (Upgrade: websocket)
```

See the [WebSocket subscription protocol](#websocket-subscriptions) section
below for message format details.

Quick example using [`websocat`](https://github.com/vi/websocat):

```sh
TASK_ID=<task-uuid>

websocat ws://localhost:8080/api/v1/ws <<EOF
{"type":"subscribe","subject":"tasks/$TASK_ID/logs","payload":{"since_seq":0},"seq":1}
EOF
```

---

### Retry a failed task

`POST /api/v1/tasks/{id}/retry`

Revives a `failed` or `canceled` task, resetting it and its step and the job
(when terminal) back to `pending`, then re-gates `pending`→`ready` in dependency
order. Only tasks in `failed` or `canceled` state may be retried.

```sh
curl -s -X POST "$BASE/tasks/$TASK_ID/retry" | jq .
```

Returns `202` with `{ "task_id": "...", "status": "ready" }` when the task's
step dependencies are satisfied, or `{ ..., "status": "pending" }` when they are
not yet met. Returns `404` if the task does not exist, or `409` if the task is
not in `failed` or `canceled` state.

---

### Cancel a task

`POST /api/v1/tasks/{id}/cancel`

Cancels a single non-terminal task: closes its running attempt, signals the
assigned worker to stop, and releases any held usage-pool slots. Only
non-terminal tasks (`pending`, `ready`, `assigned`, `running`) may be canceled.

```sh
curl -s -X POST "$BASE/tasks/$TASK_ID/cancel" | jq .
```

Returns `202` with `{ "task_id": "...", "status": "canceled" }`. Returns `404`
if no task with that ID exists, or `409` if the task is already terminal
(`succeeded`, `failed`, `canceled`).

---

### Get task attempt history

`GET /api/v1/tasks/{id}/attempts`

Returns the task's execution attempts, oldest first. Each retry adds a new
attempt, so this is the record of every time the task ran.

```sh
curl -s "$BASE/tasks/$TASK_ID/attempts" | jq .
```

Response shape:

```json
{
  "items": [
    {
      "attempt_number": 1,
      "status": "failed",
      "worker_id": "worker-abc",
      "exit_code": 1,
      "message": "openjd_fail: step action returned non-zero",
      "started_at": "2026-01-15T10:05:40.000Z",
      "ended_at": "2026-01-15T10:05:45.000Z",
      "peak_memory_bytes": 13314398618
    }
  ]
}
```

`status` is the attempt's own state (`running`, `succeeded`, `failed`, or
`canceled`), independent of the task's current status. `worker_id`,
`exit_code`, `message`, and `ended_at` are omitted when they do not apply (an
in-flight attempt has no `exit_code`/`ended_at`). `peak_memory_bytes` is the
attempt's peak memory in bytes, as its worker measured it, sent with the
terminal status; it is omitted while the attempt runs and when the worker
reported none (see [`docs/observability.md`](observability.md#task-memory)). Returns `404` if no task with
that ID exists; a task that has not yet run returns `200` with an empty list
(`{ "items": [] }`), not `404`.

Use this to see why each attempt failed via its per-attempt `message` —
including for a mid-retry task, whose task-level `failure_reason` is cleared on
retry even though the earlier attempt's `message` is preserved here.

---

### Worker endpoints

```sh
# List workers
curl -s "$BASE/workers" | jq '.items[] | {id, hostname, status}'

# Disable a worker (drains current task, stops new assignments); the body is optional
curl -s -X POST "$BASE/workers/$WORKER_ID/disable" \
  -H "Content-Type: application/json" -d '{"reason": "bad mount, fixing"}'

# Re-enable
curl -s -X POST "$BASE/workers/$WORKER_ID/enable"

# Remove a worker (offline, disabled or not)
curl -s -X DELETE "$BASE/workers/$WORKER_ID"

# Workers that serve a queue (their queue_ids contain it)
curl -s "$BASE/workers?queue_id=$QUEUE" | jq '.items[] | {id, hostname, queue_ids}'
```

`POST /workers/{id}/disable` takes an optional JSON body `{"reason": string}`;
the reason, at most 1000 bytes of UTF-8 (a longer one is a 400), is stored and
shown on the worker page. Re-enabling a worker clears
its reason and every job exclusion recorded against it.

A worker (`GET /workers`, `GET /workers/{id}`) also carries, when set:

- `health_reason`: what the worker reports as wrong with itself, cut to 1000
  bytes: `<path>: <error>` for a required path that fails, or `<n> worker
  faults in a row`, which names no fault's message (the last one is in the
  worker's diagnostic log, which needs `diagnostics.read`). The server leases
  it no work while this is set; it is left out while the worker is healthy.
- `disabled_reason`, `disabled_auto` and `disabled_at`: why and when the worker
  was disabled, and whether the server did it (`disabled_auto: true`, from
  quarantine) rather than an operator. The server's reason reads `failed tasks
  of <n> jobs in <window>`; it names no job, since every caller who may read
  workers sees it. The jobs are in `excluded_jobs` (below), and the server log
  line names them.

Every worker also carries its OpenJD EXPR limits and extensions, here and in
the capacity-group routes that return workers (a group's
`GET /capacity-groups/{id}/members` and the worker
`PUT /capacity-groups/{id}/members/{workerID}` answers with):

- `expr_limits`: the five limits the worker enforces when it runs a task
  (`operation_limit`, `memory_limit`, `assignment_positions`,
  `assignment_retained_bytes`, `let_retained_bytes`), as the scheduler judges
  them. A limit the worker did not advertise is filled in with the worker
  default.
- `expr_limits_reported`: `true` when the worker advertised its own limits,
  `false` when `expr_limits` is all defaults.
- `expr_withheld_reason`, when set: why the scheduler offers the worker no EXPR
  work, naming each limit that is lower than this server's `openjd.expr_*`
  counterpart. It is the text the unschedulable sweep writes on a task the
  worker could otherwise run. Left out when the worker can take EXPR work.
- `extensions`: the worker-enforced OpenJD extensions it advertised, such as
  `SQI_LOG_CHECKS`; `[]` when none. A job declaring one the worker lacks is not
  offered to it.

`GET /workers/{id}` alone also carries `excluded_jobs`: the unfinished jobs
that have excluded this worker after its repeated failures, each with `job_id`,
`job_name`, `failures`, `excluded_until`, `first_excluded_at` (when the job
first excluded the worker) and `first_failed_at` (when the worker's current run
of failures at the job began: the first failure since its last success there,
before the exclusion). Only rows that reached an exclusion are listed, and an
entry whose `excluded_until` has passed is probing: the worker may take one task
of that job. An exclusion a changed `worker_failure_limit` ended is not listed
but still counts toward quarantine, so a worker disabled by the server can
list fewer jobs here than its `disabled_reason` counts. For a caller limited to its own jobs, other owners' jobs are left
out. The earliest `first_failed_at` is the `since` that retries every failure
that led to the exclusions (see [Retry a worker's failed
tasks](#retry-a-workers-failed-tasks)).

Each entry of `current_tasks` carries `memory_bytes`, the memory the task holds
now, as of the worker's last heartbeat (see [Task memory](observability.md#task-memory)).
It is left out when the worker reported none.

A worker also carries `scratch_gb`, the size in GiB of the volume holding its
session directories, matched against `amount.worker.disk.scratch`; it is left
out when the worker reported none.

`GET /workers/{id}` alone also carries `reserved`, what the worker's assigned and
running tasks hold together against its `cpu_count`, `ram_mb` and `gpu.count`:

```json
"reserved": { "cpu_count": 12, "memory_mb": 49152, "gpu_count": 1 }
```

A task that declares no cores counts as the whole machine, and one that states no
memory or GPUs counts as 0 of them (see [CPU, memory and GPU
reservations](openjd-submission.md#5-cpu-memory-and-gpu-reservations)). It covers
every task on the worker, including those of jobs a caller limited to its own jobs
cannot see, and names none of them. It is left out when the server could not read
it.

A farm carries `failure_alert_reason` and `failure_alert_at` while the farm
failure alert is raised, and is left without them otherwise (see [What the
server does by itself](operations.md#what-the-server-does-by-itself)).
`failure_alert_at` is when the alert was last raised or refreshed.

`worker_failure_limit` (integer, `>= 0`, `0` = off) and
`worker_failure_cooldown_seconds` (60–86400) are nullable overrides on farms,
queues and jobs, like `max_attempts`: `null` or omitted inherits the next tier
up. They are accepted on create and update of farms and queues, and for a job
as query parameters of `POST /jobs` (and fields of `POST /products/{name}/jobs`).
`GET /jobs/{id}` returns the resolved pair in `effective_retry` as
`worker_failure_limit` and `worker_failure_cooldown_seconds`, and
`excluded_workers`: the workers the job has excluded, each with `worker_id`,
`worker_name`, `failures` and `excluded_until` (past `excluded_until` the worker
is probing). An exclusion a changed `worker_failure_limit` ended is not listed
there either.

`stall_timeout_seconds` is a nullable override on farms and queues only: how
long, in seconds, a running task may use no CPU time and write no output
before its worker kills it and fails it with the reason `stalled: no CPU time
or output for <timeout>`. `0` turns stall detection off for the farm's or
queue's tasks, `60`–`86400` sets the timeout, and anything else is a `400`.
`null` or omitted inherits: a queue its farm's value, a farm the server's
`scheduler.default_stall_timeout` (15 minutes unless configured). It is
accepted on create and update of farms and queues, and returned by their `GET`
when set; since `PUT` replaces the whole resource, a `PUT` that leaves it out
returns the farm or queue to inheriting. Jobs have no stall setting. See [When
a task hangs](operations.md#when-a-task-hangs).

```sh
# A queue for work that may legitimately sit idle and silent: no stall detection
curl -s -X POST "$BASE/queues" \
  -H "Content-Type: application/json" \
  -d "{\"farm_id\":\"$FARM_ID\",\"name\":\"sims\",\"stall_timeout_seconds\":0}"
```

A worker's `queue_ids` are the queues from its `worker.queue_ids`
configuration, and the only queues it is leased work from. An empty list means
every queue in its farm. The `queue_id` filter returns the workers whose list
contains that queue; workers with an empty list are not included.

What disabling a worker does:

- **It is a flag, separate from liveness.** Disabled is an operator's decision, kept
  apart from whether the worker is online or offline. The API reports a
  disabled worker's `status` as `disabled` whatever its liveness, and the
  `status` filter and the worker gauge count it as disabled only.
- **It drains.** The worker finishes the tasks it already holds and is leased
  nothing new. Its lease requests are held for up to 30 seconds and answered
  with an empty batch, as an idle worker's are, so a worker left disabled
  for days does not keep polling the server. Enabling it ends the hold, so it
  is leased work at once. A disable that lands while a lease is in flight can
  still let that one batch through.
- **It survives the worker coming and going.** A disabled worker stays
  `disabled` when it reconnects, when its process restarts and when it
  deregisters gracefully; only `enable` brings it back. `enable` clears the
  flag and nothing else, so a disabled worker that has gone away comes back
  as `offline` until it registers again.
- **A dead disabled worker is still cleaned up.** If it stops heartbeating, the
  heartbeat sweep takes it offline like any other worker and reclaims the
  tasks it held (they return to `ready`, and no retry attempt is consumed); it
  stays `disabled`. Offline-worker retention never deletes a disabled worker.
- **It cannot be removed while it is online or holds work.**
  `DELETE /workers/{id}` answers `409` for a worker that is online (disabled or
  not) and for any worker that still has a task assigned or running. A dead
  disabled worker becomes removable once the sweep has taken it offline.

#### Retry a worker's failed tasks

Retries every task a worker failed since a point in time, for a worker that
turned out to be broken. Requires `workers.manage`.

```sh
# Preview: nothing is changed
curl -s -X POST "$BASE/workers/$WORKER_ID/retry-failed-tasks" \
  -H 'Content-Type: application/json' \
  -d '{"since": "2026-11-28T09:00:00Z", "dry_run": true}'

# Retry
curl -s -X POST "$BASE/workers/$WORKER_ID/retry-failed-tasks" \
  -H 'Content-Type: application/json' \
  -d '{"since": "2026-11-28T09:00:00Z"}'
```

`since` is an RFC 3339 timestamp and is required; `dry_run` defaults to
`false`. The response is the same for a dry run and a real one (a dry run
changes nothing):

```json
{
  "tasks": 3,
  "jobs": 2,
  "resumed_jobs": 1,
  "skipped_jobs": [
    {"id": "…", "reason": "parked: most failures were on other workers"}
  ],
  "failed_jobs": []
}
```

`skipped_jobs` and `failed_jobs` are always arrays. `tasks` counts the tasks
this worker failed that were retried, the same in the preview and the real
run.

- **Tasks selected.** A task with status `failed` (not `canceled`) whose
  latest attempt failed on this worker and ended at or after `since`. A task
  whose latest failure was on another worker is left alone. Each task is
  retried as `POST /tasks/{id}/retry` does.
- **Downstream steps.** When the worker's failure failed a step, the steps
  that depend on it were canceled. Retrying a job's tasks also revives that
  job's tasks canceled because an upstream step failed
  (`canceled: upstream step failed`), so the downstream steps run once the
  upstream succeeds. They are not counted in `tasks`. If their upstream is
  still failed for another reason, they are canceled again.
- **Parked jobs.** A job parked automatically by its failure limit (not paused
  by hand) is resumed when this worker's failed attempts are more than half of
  the job's failed attempts that ended at or after `since`. Resuming clears
  the park reason and the failure count. A manually paused job is never
  resumed.
- **Skipped jobs.** A parked job where this worker's share is half or less is
  skipped whole, with no resume and no task retries, because retrying its
  tasks would un-park it. Its reason is
  `parked: most failures were on other workers`. A canceled job is skipped whole
  with reason `job is canceled`, so a retry never revives it. A job the
  caller cannot write is skipped with reason `no access`, which takes
  precedence over both. That skip is defense in depth: no built-in role that
  holds `workers.manage` lacks write access to a job, so it is not
  expected.
- **Failed jobs.** `failed_jobs` lists the IDs of the jobs whose retry or
  resume hit an error, and the other jobs are still processed: the response
  is `200` and its counts say what was done. Tasks such a job's retry had
  already revived are counted in `tasks`; repeating the call retries the
  tasks still failed. Revived tasks left waiting by the error are released at
  the next server start.
- **Every matching task** is selected, with no page limit, before anything is
  written. The call is safe to repeat. It does not refund attempts on tasks
  that are still retrying.

Errors are problem JSON: `400` (`since is required (RFC 3339)`, `since must not
be in the future`, or `invalid JSON body` for bad JSON or an unknown field),
`403`, `404` (`worker not found`), `500` (`failed to retry the worker's
tasks`: the call failed before any job was touched) and `503`
(`scheduler unavailable`).

---

### Farm, queue, and resource CRUD

Each resource supports `GET /` (list), `POST /` (create), `GET /{id}`,
`PUT /{id}` (full replace), and `DELETE /{id}`.

```
/api/v1/farms
/api/v1/queues
/api/v1/storage-locations
/api/v1/compute-locations
/api/v1/usage-pools
```

#### Storage locations: `type` is derived, not supplied

The `type` field (`filesystem` / `s3` / `mixed`) is computed from the location's
roots and appears only in responses. Supplying `type` in a `POST` or `PUT`
body returns `400 Bad Request`. Set the roots; sqi infers the type.

Each `s3://` root is validated as a well-formed `s3://bucket[/prefix]` URI.
See [`docs/storage-s3.md`](storage-s3.md) for the full S3 setup guide.

Compute locations name the physical/logical sites workers run in (`on-prem`,
`aws-us-east-1`, …) and are the keys a storage location's `roots` map is keyed
on. See [`docs/compute-locations.md`](compute-locations.md).

Example — create a farm, then a queue inside it:

```sh
FARM=$(curl -s -X POST "$BASE/farms" \
  -H "Content-Type: application/json" \
  -d '{"name":"studio-a","description":"Studio A render farm"}')
FARM_ID=$(echo $FARM | jq -r .id)

curl -s -X POST "$BASE/queues" \
  -H "Content-Type: application/json" \
  -d "{\"farm_id\":\"$FARM_ID\",\"name\":\"renders\",\"priority\":50,\"max_concurrent_tasks\":200}"
```

#### Pausing and resuming a queue

`POST /api/v1/queues/{id}/pause` stops the scheduler leasing a queue's work, and
`POST /api/v1/queues/{id}/resume` lets it lease again, waking workers waiting
on the queue. Each changes only `paused` and returns the queue, and repeating
one is accepted. Prefer them to a `PUT` that flips `paused`: a `PUT` replaces
every field, so one built from an earlier read overwrites any edit made since.

```sh
curl -s -X POST "$BASE/queues/$QUEUE_ID/pause"
```

### Capacity groups

Capacity groups are the exception to the resource pattern above: they take a
few more routes. See [Capacity groups](capacity.md) for what the figures mean.

```
GET    /api/v1/capacity-groups                          # every group, with its last evaluation as "status"
POST   /api/v1/capacity-groups                          # create
GET    /api/v1/capacity-groups/{id}                     # one group; "status" is null until evaluated and while disabled
PUT    /api/v1/capacity-groups/{id}                     # replace the settings
DELETE /api/v1/capacity-groups/{id}                     # 409 while any worker is a member
GET    /api/v1/capacity-groups/{id}/members             # the group's workers, as GET /workers returns them
PUT    /api/v1/capacity-groups/{id}/members/{workerID}  # add a worker to a named group
DELETE /api/v1/capacity-groups/{id}/members/{workerID}  # remove a worker (409 for an ephemeral member)
GET    /api/v1/capacity-groups/{id}/tokens              # the group's tokens (never the secret)
POST   /api/v1/capacity-groups/{id}/tokens              # mint a reusable token for a sized group
DELETE /api/v1/capacity-groups/{id}/tokens/{tokenID}    # revoke a token
GET    /api/v1/capacity-providers                       # the providers a group may name, with the kinds each serves
```

Durations are in seconds (`scale_up_cooldown_seconds`, `idle_timeout_seconds`,
`boot_timeout_seconds`), and unknown request fields are refused with `400`.
`provider` is `external`, `wake_on_lan` (a named group only) or
`script:<name>`, where the name is defined under `capacity.providers` in the
server's configuration; anything else is a `400`.
`GET /capacity-providers` (`infra.read`) lists exactly those, by name and kinds
only, never a script's command or environment. A `PUT` that keeps the group's
stored provider is accepted even when that script is no longer in
the configuration, so such a group can still be disabled or renamed; switching
a group to an unconfigured provider is refused.

A group's `status` carries `demand_cores`, `desired_machines` (the total the
group should have, retire candidates included), `online_members`,
`offline_members`, the members by power state (`waking`, `retiring`, `asleep`,
`wake_failed`), `wake_candidates`, `retire_candidates`, `mismatches`,
`requested_machines` (the size a sized script group last asked its provider
for; `null` for any other group), `degraded` (`null`, or `reason`, `since` and
`backoff_until`), `last_action` (`null`, or the latest provider action's
`action`, `result`, `message` and `at`) and `evaluated_at`. Workers, in
`GET /workers` and a group's members, carry `power_state` (always present;
`awake`, `waking`, `retiring`, `asleep` or `wake_failed`), `power_state_at`,
`power_reason`, `cloud_instance_id` and `has_wake_address` (whether the worker
reported an interface with a 6-byte MAC and an IPv4 address); `GET /workers/{id}` alone also carries the
`interfaces` (each `name`, `mac` and `addrs`). Under high availability only the leader
evaluates groups: a standby answers `503` on these routes, as on every route
other than the probes and `/metrics`, and exports no `sqi_capacity_*` series, so
an autoscaler reads the leader.

```sh
# What does the farm want from group "cloud-spot"?
curl -s "$BASE/capacity-groups"   | jq '.[] | select(.name == "cloud-spot") | .status | {desired_machines, online_members, retire_candidates}'

# Mint a group token (auth.enabled and nats.auth.enabled); the secret is shown once
curl -s -X POST "$BASE/capacity-groups/$GROUP_ID/tokens" -d '{"expires_in":"720h"}' | jq -r .token
```

---

## WebSocket subscriptions

### Upgrade

```
GET /api/v1/ws
Upgrade: websocket
```

### Message envelope

All frames, in both directions, are JSON objects with this shape:

```json
{
  "type": "subscribe | unsubscribe | ping | push | ack | error | pong | overflow",
  "subject": "<subject-string>",
  "payload": { ... },
  "seq": 42
}
```

Message types by direction:

| Type | Direction | Purpose |
|---|---|---|
| `subscribe` | client → server | Register for a subject's pushes (payload = `{since_seq, live}`) |
| `unsubscribe` | client → server | Cancel a subscription |
| `ping` | client → server | Application-level keep-alive (server replies `pong`) |
| `ack` | server → client | Confirms a `subscribe`/`unsubscribe` (payload = `{client_seq, error, replay_gap}`; `error` is omitted on success, `replay_gap` when false) |
| `push` | server → client | A subscribed event (payload shape varies by subject) |
| `error` | server → client | Protocol-level error (payload = `{code, message}`) |
| `pong` | server → client | Reply to a client `ping` |
| `overflow` | server → client | Pushes for `subject` were dropped because this connection fell behind, or a job push could not be built (no payload; `seq` is 0) |

`seq` on a server `push` is the subject's sequence number. While the server
keeps a subject's replay buffer, consecutive pushes on that subject get
consecutive values. A new buffer starts at the server clock in Unix
microseconds, above the values before it unless the clock stepped back (or,
after an HA leader change, the new leader's clock is behind the old one's).
A new buffer is started after a server restart, after an HA leader change, and
after a buffer with no subscriber sat idle for 5 minutes and was dropped. Store
the last value you received and pass it as `since_seq` when reconnecting. On
client messages `seq` is a
client-chosen value the server echoes back in the `ack`'s `client_seq` so you
can correlate replies.

### Subscribe

Send a `subscribe` frame with the resume cursor inside `payload` as `since_seq`.
The server replies with an `ack`, then immediately replays buffered events with
`seq` greater than `since_seq`, then streams new events live. The buffer holds
the subject's last 256 pushes:

```json
{"type": "subscribe", "subject": "tasks/{task-id}/logs", "payload": {"since_seq": 0}, "seq": 1}
```

The acknowledgement (sent before any replayed pushes):

```json
{"type": "ack", "payload": {"client_seq": 1, "error": ""}}
```

A non-empty `ack.error` (e.g. an unknown subject) means the subscription was
rejected; treat it like an `error` frame.

`"live": true` in the payload subscribes without any replay: only events pushed
after the subscription arrive. Use it when you read the subject's current state
over REST right after subscribing and need no catch-up. A subscribe carrying
both `live` and a non-zero `since_seq` is refused with an `ack.error`.

```json
{"type": "subscribe", "subject": "jobs/{job-id}", "payload": {"live": true}, "seq": 2}
```

One connection may hold at most
[`http.websocket.max_subscriptions`](configuration.md#httpwebsocketmax_subscriptions)
subjects at once (default 64). A `subscribe` to one more is refused with an
`ack.error` that names the limit, and the connection stays open. Unsubscribe from
a subject to free a slot; subscribing again to a subject the connection already
holds does not count.

`"replay_gap": true` on the ack of a subscribe with a non-zero `since_seq`
means the server cannot replay every event after it. Either those events have
left the buffer, or they happened while the subject had no subscriber and were
never buffered, or `since_seq` is from before a restart, a leader change or an
eviction. While a subject has no subscriber, the server buffers only
`tasks/{task-id}/logs` events, and `jobs` events when auth is enabled. The
replay that follows has whatever is still buffered. If you need every event,
refetch the current state over REST.

### Overflow

Each connection has a send queue of 64 frames. When it is full, because the
client reads more slowly than events arrive, the server drops further pushes
for that connection rather than wait. It then sends one `overflow` frame for
each subject that lost a push, after every push already queued for the
connection, once the queue has drained:

```json
{"type": "overflow", "subject": "jobs/{job-id}", "seq": 0}
```

The dropped pushes never arrive, and the `seq` of the next push on the subject
skips their numbers. A client that needs every event should refetch the
subject's state over REST when it receives `overflow`. One `overflow` covers
every push dropped for that subject before it was sent. The web UI refetches
every query on screen when it receives one.

The server also sends `overflow` on `jobs/{job-id}` and `jobs` when it changed a
job but could not read the job back to build its push. No push for that change
arrives, and the frame is the same. On `jobs` with auth enabled, this can reach
a client that cannot see the job; it carries no job data.

### Available subjects

| Subject | Description | `push` payload fields |
|---|---|---|
| `jobs` | Aggregate job summary changes | `job_id, task_id, name, owner, queue_id, status, progress, status_text, change, kind, updated_at` |
| `jobs/{job-id}` | One job's own status, estimate, note and label changes, with no task updates (those are on `jobs/{job-id}/tasks`). Authorized like `jobs/{job-id}/tasks`. Buffered only while watched, so read `GET /jobs/{id}` after subscribing | `job_id, name, owner, queue_id, status, change, updated_at` |
| `jobs/{job-id}/tasks` | Task-level state transitions and progress for the given job | `job_id, task_id, name, status, worker_id, unschedulable_reason, progress, status_text, kind, updated_at` |
| `tasks/{task-id}/logs` | Live log chunks for the given task attempt | `task_id, attempt_id, seq_num, stream, data, at` |
| `workers` | Worker registration and heartbeat events, and farm failure alert changes (two payload shapes, below) | worker status: `kind, worker_id, name, hostname, farm_id, status`; farm alert: `kind, farm_id, reason` |
| `diagnostics` | Diagnostic (operational) log records from the server and every worker | `component, level, msg, attrs, at` |
| `labels` | A label created, changed or deleted, or a product's default labels set | none: the payload is `{}` |

A `tasks/{task-id}/logs` push carries a `seq_num` and the chunk content but —
unlike the REST `GET /tasks/{id}/logs` chunks — omits `id`, `nats_seq`, and
`received_at`.

Subscribing to `diagnostics` requires the `diagnostics.read` permission; a
principal without it gets a rejected `ack` carrying
`forbidden: diagnostics requires diagnostics.read`. `component` is `server` or
`worker:<worker-id>`, and `attrs` is omitted when the record carries no
structured attributes.

Subscribing to `labels` requires `jobs.read`, as `GET /labels` does; a
principal without it gets a rejected `ack` carrying
`forbidden: labels requires jobs.read`. A push on it names no job, so every
subscriber receives it, with auth on too: re-read the labels, and the jobs and
products that show them. A job's own label change is a job event with
`change: "labels"` on `jobs` and `jobs/{job-id}` instead.

A `workers` push is one of two shapes, told apart by `kind`. `status` is a
worker's status change. `farm_alert` reports that a farm's failure alert was
raised, changed its reason or cleared: it carries `farm_id` and `reason`, and
`reason` is empty when the alert was cleared (the reason is also on
`GET /farms` as `failure_alert_reason`). A payload with no `kind` is a worker
status push. Ignore a `kind` you do not know. Anyone who may subscribe to
`workers` sees the alert reason, which names workers.

On the `jobs`, `jobs/{job-id}` and `workers` subjects a `status` of `removed` is a
synthetic value (not a persisted job/worker status) meaning the row was
hard-deleted — drop it from your view rather than updating it in place.

On `jobs` and `jobs/{job-id}`, `change` is `estimate`, `note` or `labels` on an
event sent because the job's estimate, note or labels changed. It is omitted for a status
change. Every job event but `removed` takes its `status` and `updated_at`
from one committed job row, read after the write it announces, so an event
with a `change` still carries the job's status as of its `updated_at`.

A job event's `updated_at` (on `jobs/{job-id}`, and on `jobs` when it carries
no `task_id`; not on `removed`) is the job row's `updated_at`, the same value
`GET /jobs/{id}` returns. It moves strictly later, by at least a nanosecond, on
every write to the job except a note edit and a label edit
(`PUT /jobs/{id}/labels`), which leave it unchanged. So a client can drop a job
event without a `change: "note"` or `change: "labels"` whose `updated_at` is
not later than the newest it has seen for that job, from an event or a read,
without reading the job. A `change: "note"` or `change: "labels"` event carries
the `updated_at` of the job's last other write, so it cannot be dropped by its
stamp. Compare the
full nanosecond value: two writes can be less than a microsecond apart.

A task event (on `jobs/{job-id}/tasks`, and on `jobs`, where it carries a
`task_id`) has a `kind`: `progress` when it only carries a progress snapshot
(`progress`, `status_text`) of a task already running, `status` otherwise. A
job event on `jobs` has no `kind`.

Example `push` frame:

```json
{
  "type": "push",
  "subject": "tasks/{task-id}/logs",
  "payload": {
    "task_id": "...",
    "attempt_id": "...",
    "seq_num": 42,
    "stream": "stdout",
    "data": "Frame 0042 rendered in 3.2s\n",
    "at": "2026-01-15T10:05:42.123Z"
  },
  "seq": 42
}
```

### Unsubscribe

```json
{"type": "unsubscribe", "subject": "tasks/{task-id}/logs"}
```

### Keep-alive

The server sends a WebSocket-level ping every 30 seconds (handled transparently
by any compliant WebSocket client). Connections idle for more than 5 minutes
without any frame are closed with status 1001 (Going Away). Reconnect, re-send
your `subscribe` frames, and pass the last received `seq` as `since_seq` to
resume; the ack's `replay_gap` says when events were missed. (A client may
also send an application-level
`ping` frame at any time; the server replies with `pong`.)

---

## Health and observability endpoints

| Endpoint | Description |
|---|---|
| `GET /healthz` | Liveness — returns `200 OK` if the process is alive |
| `GET /readyz` | Readiness — returns `200 OK` only when the store (`sqlite` or `postgres`, the check named after `store.driver`) and the NATS broker (`nats`) pass their checks; see [Readiness](observability.md#readiness-get-readyz) |
| `GET /leaderz` | High availability only: `200 OK` on the group's leader, `503` on a standby, `404` on a server without `ha.enabled`; what a load balancer health-checks. See [Running more than one server](operations.md#running-more-than-one-server-high-availability) |
| `GET /metrics` | Prometheus metrics (text format) |
| `GET /api/v1/openapi.yaml` | OpenAPI 3.1 specification |

```sh
curl -sf http://localhost:8080/healthz && echo "alive"
curl -sf http://localhost:8080/readyz  && echo "ready"
```
