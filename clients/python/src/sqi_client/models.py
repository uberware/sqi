# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Typed models for the sqi client.

This module holds the pagination primitives (:class:`Page`, :func:`iter_pages`)
plus the resource dataclasses (:class:`Job`, :class:`Task`, :class:`Worker`,
:class:`Farm`, :class:`Queue`, :class:`StorageLocation`, :class:`UsagePool`,
and the log types) that mirror the server's OpenAPI component schemas
field-for-field.

Every model exposes a ``from_dict`` classmethod that parses a decoded JSON
response object. Parsing is tolerant for forward compatibility
with newer servers: RFC 3339 timestamps become timezone-aware
:class:`~datetime.datetime` values, nested objects are constructed recursively,
unknown JSON fields are ignored rather than raising, and unknown status enum
values are preserved verbatim instead of failing. This mirrors the Go server's
zero-value JSON semantics — a field the client does not recognize never crashes
a pipeline (or an artist's DCC session).
"""

from __future__ import annotations

import re
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass, field
from datetime import datetime, timezone
from enum import Enum
from typing import Any, Generic, TypeVar, cast

__all__ = [
    "CancelResult",
    "ComputeLocation",
    "CurrentTask",
    "EffectiveRetryPolicy",
    "FailureSummary",
    "Farm",
    "GPUInfo",
    "Job",
    "JobStatus",
    "Label",
    "LogChunk",
    "LogPage",
    "Page",
    "ParameterUserInterface",
    "PathFileFilter",
    "Principal",
    "Product",
    "ProductParameter",
    "Queue",
    "RetryJobResult",
    "RetryResult",
    "ServerVersion",
    "SkippedJob",
    "Step",
    "StorageLocation",
    "Task",
    "TaskAttempt",
    "TaskCounts",
    "TaskStatus",
    "UsagePool",
    "Worker",
    "WorkerAction",
    "WorkerRetryResult",
    "WorkerStatus",
    "iter_pages",
    "parse_page",
]

T = TypeVar("T")


@dataclass(frozen=True)
class Page(Generic[T]):
    """One page of a list response, mirroring the server's wrapper object.

    Attributes:
        items: The items on this page.
        total: Total number of items across all pages matching the query.
        limit: The page size the server applied.
        offset: The zero-based offset of this page.
    """

    items: list[T]
    total: int
    limit: int
    offset: int


def iter_pages(
    fetch_page: Callable[[int, int], Page[T]],
    *,
    limit: int,
    offset: int = 0,
) -> Iterator[T]:
    """Yield every item across pages, fetching lazily as the caller consumes.

    ``fetch_page`` is called as ``fetch_page(offset, limit)`` and must return the
    corresponding :class:`Page`. Iteration advances ``offset`` by the number of
    items received and stops as soon as the result set is exhausted — when a page
    comes back empty, when the server's ``total`` has been reached, or when a
    short page signals the end. "Short" is judged against the page size the
    server applied (``Page.limit``), not the requested ``limit``:
    sqi-server clamps oversized limits (max 1000) rather than rejecting them, and
    a clamped full page must not end the iteration early.

    Args:
        fetch_page: Callable returning the page at a given ``(offset, limit)``.
        limit: Page size to request.
        offset: Starting offset (defaults to the beginning of the result set).

    Yields:
        Each item, in the server's order, across page boundaries.
    """
    current = offset
    while True:
        page = fetch_page(current, limit)
        yield from page.items
        count = len(page.items)
        # The server may clamp the requested page size (sqi-server caps limit
        # at 1000), so a page is "short" only relative to the size the server
        # applied, not the requested limit.
        applied_limit = page.limit if 0 < page.limit < limit else limit
        # Stop on an empty page, once the absolute position reaches the server's
        # reported total, or on a short page. The absolute position keeps
        # termination correct when `offset > 0`.
        if count == 0 or current + count >= page.total or count < applied_limit:
            return
        current += count


def parse_page(
    data: Mapping[str, Any],
    parse_item: Callable[[Mapping[str, Any]], T],
) -> Page[T]:
    """Build a :class:`Page` from the server's ``{items, total, limit, offset}``.

    ``parse_item`` constructs each item from its JSON object (typically a model's
    ``from_dict``). Non-object entries in ``items`` are skipped, and a missing or
    malformed wrapper degrades to an empty page rather than raising — consistent
    with the tolerant parsing the models use.
    """
    if not isinstance(data, Mapping):
        # A pathological 200 body (null, a bare array, empty) must degrade to an
        # empty page rather than raising on the .get() calls below.
        return Page(items=[], total=0, limit=0, offset=0)
    raw_items = data.get("items")
    items = (
        [parse_item(item) for item in raw_items if isinstance(item, dict)]
        if isinstance(raw_items, list)
        else []
    )
    return Page(
        items=items,
        total=_as_int(data.get("total")),
        limit=_as_int(data.get("limit")),
        offset=_as_int(data.get("offset")),
    )


# ── Tolerant field parsers ────────────────────────────────────────────────────
#
# Each helper takes the raw JSON value (which the decoder types as ``Any``) and
# coerces it to the declared field type, falling back to a type-appropriate
# zero value rather than raising on an absent or mistyped field. The optional
# variants return ``None`` for absent/``null``/mistyped values so nullable spec
# fields round-trip faithfully. Timestamps follow the same rule: a required
# timestamp that is absent or unparseable falls back to the zero-time sentinel
# (matching the Go server's zero ``time.Time`` wire form, ``0001-01-01T00:00:00Z``)
# and an optional one to ``None`` — parsing never raises, so a malformed field
# from a server or proxy cannot crash a pipeline.

_FRACTION_RE = re.compile(r"\.(\d+)")

# Tolerant fallback for a required timestamp that cannot be parsed. Mirrors the
# Go server's zero time.Time so an unset/garbled value reads as an obvious
# sentinel rather than raising mid-pipeline.
_ZERO_TIME = datetime.min.replace(tzinfo=timezone.utc)


def _normalize_fraction(match: re.Match[str]) -> str:
    """Pad or truncate a fractional-seconds run to exactly six digits.

    Python's ``datetime.fromisoformat`` before 3.11 accepts only 3- or 6-digit
    fractions, while Go's RFC 3339 output trims trailing zeros and can emit
    nanosecond precision. Normalizing to microseconds keeps a perfectly valid
    timestamp from raising on a 3.9 interpreter.
    """
    return "." + match.group(1)[:6].ljust(6, "0")


def _parse_datetime(value: str) -> datetime:
    """Parse an RFC 3339 timestamp string into a timezone-aware datetime."""
    text = value.strip()
    if text and text[-1] in ("Z", "z"):
        # 'Z' (the Zulu/UTC designator) is rejected by fromisoformat before
        # 3.11; swap it for an explicit zero offset.
        text = text[:-1] + "+00:00"
    text = _FRACTION_RE.sub(_normalize_fraction, text)
    parsed = datetime.fromisoformat(text)
    if parsed.tzinfo is None:
        # RFC 3339 always carries an offset; treat a stray naive value as UTC so
        # callers are guaranteed an aware datetime.
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed


def _as_str(value: Any) -> str:
    return value if isinstance(value, str) else ""


def _opt_str(value: Any) -> str | None:
    return value if isinstance(value, str) else None


def _as_int(value: Any) -> int:
    # bool is a subclass of int in Python; never let True/False masquerade as 1/0.
    if isinstance(value, bool):
        return 0
    return value if isinstance(value, int) else 0


def _opt_int(value: Any) -> int | None:
    if isinstance(value, bool):
        return None
    return value if isinstance(value, int) else None


def _opt_float(value: Any) -> float | None:
    # bool is a subclass of int in Python; never let True/False masquerade as 1.0/0.0.
    if isinstance(value, bool):
        return None
    return float(value) if isinstance(value, (int, float)) else None


def _as_bool(value: Any) -> bool:
    return value if isinstance(value, bool) else False


def _str_dict(value: Any) -> dict[str, str]:
    if not isinstance(value, dict):
        return {}
    return {str(k): str(v) for k, v in value.items()}


def _str_list(value: Any) -> list[str]:
    if not isinstance(value, list):
        return []
    return [str(item) for item in value]


def _opt_str_list(value: Any) -> list[str] | None:
    """A list of strings, or ``None`` when ``value`` is not a list (absent stays absent)."""
    if not isinstance(value, list):
        return None
    return [_as_str(item) for item in value]


def _as_datetime(value: Any) -> datetime:
    if isinstance(value, str):
        try:
            return _parse_datetime(value)
        except ValueError:
            pass
    return _ZERO_TIME


def _opt_datetime(value: Any) -> datetime | None:
    if not isinstance(value, str):
        return None
    try:
        return _parse_datetime(value)
    except ValueError:
        return None


def _as_list(value: Any) -> list[Any]:
    """Return ``value`` if it is a JSON array, else an empty list."""
    return value if isinstance(value, list) else []


def _as_mapping(value: Any) -> Mapping[str, Any]:
    """Return ``value`` if it is a JSON object, else an empty mapping.

    Used for required nested objects (e.g. a worker's ``gpu``) so a missing or
    mistyped sub-object yields an all-default model rather than raising.
    """
    return value if isinstance(value, dict) else {}


# ── Status enums (tolerant) ───────────────────────────────────────────────────

_E = TypeVar("_E", bound="_OpenStrEnum")


class _OpenStrEnum(str, Enum):
    """A string enum that tolerates values newer servers may introduce.

    Subclasses declare the members this client version knows. An unrecognized
    value is *preserved* — wrapped in a pseudo-member that compares equal to its
    wire string — rather than raising, so a status added in a future server
    release never breaks parsing. Unknown values are not registered in the
    canonical member map; iterating the enum still yields only the declared
    members.

    Compare statuses by value (``status == JobStatus.RUNNING`` or
    ``status == "running"``), not identity: declared members are singletons, but
    each unknown value yields a fresh pseudo-member, so ``is`` is unreliable for
    a status that might be one a newer server introduced.
    """

    @classmethod
    def _missing_(cls, value: object) -> _OpenStrEnum | None:
        if not isinstance(value, str):
            return None
        pseudo: Any = str.__new__(cls, value)
        pseudo._name_ = value
        pseudo._value_ = value
        return cast("_OpenStrEnum", pseudo)

    @classmethod
    def parse(cls: type[_E], value: str) -> _E:
        """Return the member for ``value``, preserving unknown values verbatim."""
        return cls(value)


class JobStatus(_OpenStrEnum):
    """Lifecycle status of a job (OpenAPI ``Job.status``)."""

    PENDING = "pending"
    RUNNING = "running"
    COMPLETED = "completed"
    FAILED = "failed"
    CANCELED = "canceled"
    PAUSED = "paused"


# Job statuses past which no further transitions occur.
_TERMINAL_JOB_STATUSES = frozenset({JobStatus.COMPLETED, JobStatus.FAILED, JobStatus.CANCELED})


class TaskStatus(_OpenStrEnum):
    """Lifecycle status of a task (OpenAPI ``Task.status``)."""

    PENDING = "pending"
    READY = "ready"
    ASSIGNED = "assigned"
    RUNNING = "running"
    SUCCEEDED = "succeeded"
    FAILED = "failed"
    CANCELED = "canceled"


class WorkerStatus(_OpenStrEnum):
    """Connectivity/availability status of a worker (OpenAPI ``Worker.status``)."""

    ONLINE = "online"
    OFFLINE = "offline"
    DISABLED = "disabled"


class WorkerPowerState(_OpenStrEnum):
    """Where a worker is in its capacity group's power cycle (OpenAPI ``Worker.power_state``).

    Separate from its liveness (:class:`WorkerStatus`) and from the disabled
    flag. ``AWAKE`` for every worker no capacity group has moved.
    """

    AWAKE = "awake"
    WAKING = "waking"
    RETIRING = "retiring"
    ASLEEP = "asleep"
    WAKE_FAILED = "wake_failed"


# ── Job, Step, TaskCounts ─────────────────────────────────────────────────────


@dataclass(frozen=True)
class Step:
    """A single step within a job's OpenJD template."""

    id: str
    name: str
    step_order: int
    status: str
    created_at: datetime
    updated_at: datetime
    depends_on: list[str] = field(default_factory=list)
    task_counts: TaskCounts | None = None
    progress_percent: float | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Step:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        raw_counts = data.get("task_counts")
        return cls(
            id=_as_str(data.get("id")),
            name=_as_str(data.get("name")),
            step_order=_as_int(data.get("step_order")),
            status=_as_str(data.get("status")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            depends_on=_str_list(data.get("depends_on")),
            task_counts=(
                TaskCounts.from_dict(raw_counts) if isinstance(raw_counts, dict) else None
            ),
            progress_percent=_opt_float(data.get("progress_percent")),
        )


@dataclass(frozen=True)
class TaskCounts:
    """Per-status task tallies for a job (OpenAPI ``TaskCounts``)."""

    total: int
    pending: int
    ready: int
    assigned: int
    running: int
    succeeded: int
    failed: int
    canceled: int

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> TaskCounts:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            total=_as_int(data.get("total")),
            pending=_as_int(data.get("pending")),
            ready=_as_int(data.get("ready")),
            assigned=_as_int(data.get("assigned")),
            running=_as_int(data.get("running")),
            succeeded=_as_int(data.get("succeeded")),
            failed=_as_int(data.get("failed")),
            canceled=_as_int(data.get("canceled")),
        )


@dataclass(frozen=True)
class FailureSummary:
    """Aggregate of a job's failed-task reasons (OpenAPI ``failure_summary``).

    Populated only on the ``JobDetail`` response (see :class:`Job`); ``None``
    on a list-level job or when a task failed without a rich reason.
    """

    failed_count: int
    dominant_reason: str | None
    distinct_reasons: int

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> FailureSummary:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            failed_count=_as_int(data.get("failed_count")),
            dominant_reason=_opt_str(data.get("dominant_reason")),
            distinct_reasons=_as_int(data.get("distinct_reasons")),
        )


@dataclass(frozen=True)
class EffectiveRetryPolicy:
    """The resolved retry policy in force for a job (OpenAPI ``effective_retry``).

    The values after job -> queue -> farm -> server-default inheritance; always
    concrete ints when the object is present. A ``failure_limit`` of ``0`` means
    auto-park is off. Populated only on the ``JobDetail`` response (see
    :class:`Job`); ``None`` on a list-level job or when the server omits it.
    """

    max_attempts: int
    retry_delay_seconds: int
    failure_limit: int
    worker_failure_limit: int = 0
    """How many failures one worker may cause on the job before it is excluded
    from it; ``0`` means exclusion is off (also the value when the server
    omits the field)."""
    worker_failure_cooldown_seconds: int = 0
    """How long an excluded worker stays excluded from the job, in seconds."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> EffectiveRetryPolicy:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            max_attempts=_as_int(data.get("max_attempts")),
            retry_delay_seconds=_as_int(data.get("retry_delay_seconds")),
            failure_limit=_as_int(data.get("failure_limit")),
            worker_failure_limit=_as_int(data.get("worker_failure_limit")),
            worker_failure_cooldown_seconds=_as_int(data.get("worker_failure_cooldown_seconds")),
        )


@dataclass(frozen=True)
class ExcludedWorker:
    """A worker a job has excluded after its repeated failures (OpenAPI ``ExcludedWorker``).

    Until ``excluded_until`` the job's tasks are not leased to the worker; once
    it has passed the worker is probing: it may take one task of the job to
    show it is healthy again.
    """

    worker_id: str
    worker_name: str
    failures: int
    excluded_until: datetime

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ExcludedWorker:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            worker_id=_as_str(data.get("worker_id")),
            worker_name=_as_str(data.get("worker_name")),
            failures=_as_int(data.get("failures")),
            excluded_until=_as_datetime(data.get("excluded_until")),
        )


@dataclass(frozen=True)
class Label:
    """An admin-defined colored label that can be put on jobs and products."""

    id: str
    name: str
    color: str
    """Palette key: one of ``red``, ``orange``, ``amber``, ``yellow``, ``lime``,
    ``green``, ``teal``, ``cyan``, ``blue``, ``indigo``, ``purple``, ``pink``,
    ``gray``."""
    description: str = ""
    job_count: int | None = None
    """Number of jobs carrying the label. ``None`` unless the caller may manage
    labels (always present when the server has auth off)."""
    product_count: int | None = None
    """Number of products defaulting to the label; ``None`` as ``job_count``."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Label:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            name=_as_str(data.get("name")),
            color=_as_str(data.get("color")),
            description=_as_str(data.get("description")),
            job_count=_opt_int(data.get("job_count")),
            product_count=_opt_int(data.get("product_count")),
        )


@dataclass(frozen=True)
class Job:
    """A submitted job.

    The ``steps`` and ``task_counts`` fields are populated only by
    :meth:`~sqi_client.client.SqiClient.get_job` (the ``JobDetail`` response);
    on a list-level job they are ``None``.
    """

    id: str
    farm_id: str
    queue_id: str
    name: str
    owner: str
    submitter: str
    priority: int
    status: JobStatus
    template_format: str
    created_at: datetime
    updated_at: datetime
    project: str | None = None
    note: str | None = None
    """Free-text note kept on the job; ``None`` when it has none."""
    started_at: datetime | None = None
    completed_at: datetime | None = None
    steps: list[Step] | None = None
    task_counts: TaskCounts | None = None
    max_attempts: int | None = None
    """Per-job override for the maximum attempts per task. ``None`` means
    inherit (queue -> farm -> server default)."""
    retry_delay_seconds: int | None = None
    """Per-job override for the delay before retrying a failed task. ``None``
    means inherit (queue -> farm -> server default)."""
    failure_limit: int | None = None
    """Per-job override for the number of task failures that auto-parks the
    job. ``None`` means inherit (queue -> farm -> server default)."""
    worker_failure_limit: int | None = None
    """Per-job override for how many failures one worker may cause on the job
    before it is excluded from it; ``0`` turns exclusion off. ``None`` means
    inherit (queue -> farm -> server default)."""
    worker_failure_cooldown_seconds: int | None = None
    """Per-job override for how long an excluded worker stays excluded from the
    job, in seconds. ``None`` means inherit."""
    failed_attempts: int = 0
    """Cumulative count of genuine task failures for this job."""
    peak_memory_bytes: int | None = None
    """Highest peak memory, in bytes, any attempt of the job's tasks reported.
    ``None`` until one does."""
    peak_memory_task_id: str | None = None
    """The task whose attempt first reached :attr:`peak_memory_bytes`."""
    park_reason: str | None = None
    """Set when the failure-limit sweep auto-parked the job. Empty/``None``
    for a manual pause."""
    failure_summary: FailureSummary | None = None
    """Aggregate of this job's failed-task reasons. Populated only by
    :meth:`~sqi_client.client.SqiClient.get_job` (the ``JobDetail`` response);
    ``None`` on a list-level job."""
    effective_retry: EffectiveRetryPolicy | None = None
    """The resolved retry policy in force for this job after job -> queue ->
    farm -> server-default inheritance. Populated only by
    :meth:`~sqi_client.client.SqiClient.get_job` (the ``JobDetail`` response);
    ``None`` on a list-level job or when the server omits it."""
    excluded_workers: list[ExcludedWorker] = field(default_factory=list)
    """The workers this job has excluded after their repeated failures.
    Populated only by :meth:`~sqi_client.client.SqiClient.get_job` (the
    ``JobDetail`` response); empty on a list-level job."""
    depends_on: list[str] = field(default_factory=list)
    """IDs of upstream jobs this job waits for (whole-job cross-job
    dependencies). Populated only by :meth:`~sqi_client.client.SqiClient.get_job`
    (the ``JobDetail`` response); empty on a list-level job."""
    progress_percent: float | None = None
    """Overall completion of the job, 0-100. ``None`` when the server reports
    no progress (``null``) or omits the field."""
    estimated_seconds: int | None = None
    """The submitter's estimate of the job's total task run time, in seconds.
    ``None`` when none was given."""
    remaining_seconds: int | None = None
    """Estimated seconds of work left. ``None`` when the server cannot estimate
    (``null``) or omits the field, as a job list does unless asked with
    ``include_timing=True``."""
    remaining_basis: str | None = None
    """How ``remaining_seconds`` was derived. ``None`` when unknown or omitted."""
    as_of: datetime | None = None
    """When the remaining-time figures were computed. ``None`` when absent."""
    product_name: str | None = None
    """Name of the product the job was submitted from, if any."""
    product_version: str | None = None
    """Version of the product the job was submitted from, if any."""
    labels: list[Label] = field(default_factory=list)
    """Labels on the job, ordered by name; empty when it carries none."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Job:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        raw_steps = data.get("steps")
        raw_counts = data.get("task_counts")
        steps = (
            [Step.from_dict(s) for s in raw_steps if isinstance(s, dict)]
            if isinstance(raw_steps, list)
            else None
        )
        return cls(
            id=_as_str(data.get("id")),
            farm_id=_as_str(data.get("farm_id")),
            queue_id=_as_str(data.get("queue_id")),
            name=_as_str(data.get("name")),
            owner=_as_str(data.get("owner")),
            submitter=_as_str(data.get("submitter")),
            priority=_as_int(data.get("priority")),
            status=JobStatus.parse(_as_str(data.get("status"))),
            template_format=_as_str(data.get("template_format")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            project=_opt_str(data.get("project")),
            note=_opt_str(data.get("note")),
            started_at=_opt_datetime(data.get("started_at")),
            completed_at=_opt_datetime(data.get("completed_at")),
            steps=steps,
            task_counts=(
                TaskCounts.from_dict(raw_counts) if isinstance(raw_counts, dict) else None
            ),
            max_attempts=_opt_int(data.get("max_attempts")),
            retry_delay_seconds=_opt_int(data.get("retry_delay_seconds")),
            failure_limit=_opt_int(data.get("failure_limit")),
            worker_failure_limit=_opt_int(data.get("worker_failure_limit")),
            worker_failure_cooldown_seconds=_opt_int(data.get("worker_failure_cooldown_seconds")),
            failed_attempts=_as_int(data.get("failed_attempts")),
            peak_memory_bytes=_opt_int(data.get("peak_memory_bytes")),
            peak_memory_task_id=_opt_str(data.get("peak_memory_task_id")),
            park_reason=_opt_str(data.get("park_reason")),
            failure_summary=(
                FailureSummary.from_dict(fs)
                if isinstance(fs := data.get("failure_summary"), dict)
                else None
            ),
            effective_retry=(
                EffectiveRetryPolicy.from_dict(er)
                if isinstance(er := data.get("effective_retry"), dict)
                else None
            ),
            excluded_workers=[
                ExcludedWorker.from_dict(w)
                for w in _as_list(data.get("excluded_workers"))
                if isinstance(w, dict)
            ],
            depends_on=_str_list(data.get("depends_on")),
            progress_percent=_opt_float(data.get("progress_percent")),
            estimated_seconds=_opt_int(data.get("estimated_seconds")),
            remaining_seconds=_opt_int(data.get("remaining_seconds")),
            remaining_basis=_opt_str(data.get("remaining_basis")),
            as_of=_opt_datetime(data.get("as_of")),
            product_name=_opt_str(data.get("product_name")),
            product_version=_opt_str(data.get("product_version")),
            labels=[
                Label.from_dict(x) for x in _as_list(data.get("labels")) if isinstance(x, dict)
            ],
        )


# ── Tasks ─────────────────────────────────────────────────────────────────────


@dataclass(frozen=True)
class Task:
    """A single unit of work within a job."""

    id: str
    job_id: str
    step_id: str
    name: str
    status: TaskStatus
    created_at: datetime
    updated_at: datetime
    parameters: dict[str, str] = field(default_factory=dict)
    assigned_worker_id: str | None = None
    assigned_at: datetime | None = None
    failure_reason: str | None = None
    """Human-readable reason the task's most recent attempt failed. ``None``
    when the task has not failed or the server omits the field."""
    progress: int | None = None
    """Completion of the running attempt, 0-100. ``None`` when the task has
    reported no progress or the server omits the field."""
    status_text: str | None = None
    """Free-form status line the task last reported. ``None`` when absent."""
    progress_at: datetime | None = None
    """When the task last reported progress. ``None`` when absent."""
    peak_memory_bytes: int | None = None
    """Peak memory, in bytes, of the task's latest attempt. ``None`` until its
    worker reports one."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Task:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            job_id=_as_str(data.get("job_id")),
            step_id=_as_str(data.get("step_id")),
            name=_as_str(data.get("name")),
            status=TaskStatus.parse(_as_str(data.get("status"))),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            parameters=_str_dict(data.get("parameters")),
            assigned_worker_id=_opt_str(data.get("assigned_worker_id")),
            assigned_at=_opt_datetime(data.get("assigned_at")),
            failure_reason=_opt_str(data.get("failure_reason")),
            progress=_opt_int(data.get("progress")),
            status_text=_opt_str(data.get("status_text")),
            progress_at=_opt_datetime(data.get("progress_at")),
            peak_memory_bytes=_opt_int(data.get("peak_memory_bytes")),
        )


@dataclass(frozen=True)
class RetryResult:
    """Outcome of retrying a task (OpenAPI ``RetryResponse``).

    Returned by :meth:`~sqi_client.client.SqiClient.retry_task`: the task that
    was retried and the status it was reset to (typically ``ready``).
    """

    task_id: str
    status: TaskStatus

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> RetryResult:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            task_id=_as_str(data.get("task_id")),
            status=TaskStatus.parse(_as_str(data.get("status"))),
        )


@dataclass(frozen=True)
class CancelResult:
    """Outcome of canceling a task (OpenAPI ``CancelResponse``).

    Returned by :meth:`~sqi_client.client.SqiClient.cancel_task`: the task that
    was canceled and the status it was set to (``canceled``).
    """

    task_id: str
    status: TaskStatus

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> CancelResult:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            task_id=_as_str(data.get("task_id")),
            status=TaskStatus.parse(_as_str(data.get("status"))),
        )


@dataclass(frozen=True)
class RetryJobResult:
    """Outcome of retrying a job's failed/canceled tasks (OpenAPI ``RetryJobResponse``).

    Returned by :meth:`~sqi_client.client.SqiClient.retry_job`: the job and the
    number of tasks revived (``0`` when none were eligible).
    """

    job_id: str
    retried: int

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> RetryJobResult:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            job_id=_as_str(data.get("job_id")),
            retried=_as_int(data.get("retried")),
        )


@dataclass(frozen=True)
class TaskAttempt:
    """One execution attempt of a task (OpenAPI ``TaskAttempt``).

    Returned, oldest first, by
    :meth:`~sqi_client.client.SqiClient.list_task_attempts`. ``worker_id``,
    ``exit_code``, ``message``, and ``ended_at`` are ``None`` while the attempt
    is still running (or for a worker-less/message-less terminal attempt).
    """

    attempt_number: int
    status: str
    started_at: datetime
    worker_id: str | None = None
    exit_code: int | None = None
    message: str | None = None
    ended_at: datetime | None = None
    progress: int | None = None
    """Completion the attempt last reported, 0-100. ``None`` when absent."""
    status_text: str | None = None
    """Free-form status line the attempt last reported. ``None`` when absent."""
    progress_at: datetime | None = None
    """When the attempt last reported progress. ``None`` when absent."""
    peak_memory_bytes: int | None = None
    """The attempt's peak memory in bytes, as its worker measured it. ``None``
    when the worker reported none."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> TaskAttempt:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            attempt_number=_as_int(data.get("attempt_number")),
            status=_as_str(data.get("status")),
            started_at=_as_datetime(data.get("started_at")),
            worker_id=_opt_str(data.get("worker_id")),
            exit_code=_opt_int(data.get("exit_code")),
            message=_opt_str(data.get("message")),
            ended_at=_opt_datetime(data.get("ended_at")),
            progress=_opt_int(data.get("progress")),
            status_text=_opt_str(data.get("status_text")),
            progress_at=_opt_datetime(data.get("progress_at")),
            peak_memory_bytes=_opt_int(data.get("peak_memory_bytes")),
        )


# ── Workers ───────────────────────────────────────────────────────────────────


@dataclass(frozen=True)
class GPUInfo:
    """GPU hardware description reported by a worker (all fields optional)."""

    vendor: str | None = None
    model: str | None = None
    vram_mb: int | None = None
    count: int | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> GPUInfo:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            vendor=_opt_str(data.get("vendor")),
            model=_opt_str(data.get("model")),
            vram_mb=_opt_int(data.get("vram_mb")),
            count=_opt_int(data.get("count")),
        )


@dataclass(frozen=True)
class CurrentTask:
    """A task a worker is currently executing (an entry in
    ``WorkerDetail.current_tasks``)."""

    id: str
    job_id: str
    name: str
    status: TaskStatus
    assigned_at: datetime | None = None
    memory_bytes: int | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> CurrentTask:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            job_id=_as_str(data.get("job_id")),
            name=_as_str(data.get("name")),
            status=TaskStatus.parse(_as_str(data.get("status"))),
            assigned_at=_opt_datetime(data.get("assigned_at")),
            memory_bytes=_opt_int(data.get("memory_bytes")),
        )


@dataclass(frozen=True)
class WorkerReserved:
    """What a worker's assigned and running tasks hold together (OpenAPI ``WorkerReserved``).

    The scheduler leases the worker no task that would take a sum past what it
    reports. A task that declares no cores counts as the whole machine; one
    that states no memory or GPUs counts as 0 of them.
    """

    cpu_count: int
    memory_mb: int
    """Memory in MiB."""
    gpu_count: int

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> WorkerReserved:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            cpu_count=_as_int(data.get("cpu_count")),
            memory_mb=_as_int(data.get("memory_mb")),
            gpu_count=_as_int(data.get("gpu_count")),
        )


@dataclass(frozen=True)
class ExcludedJob:
    """A job that has excluded a worker after its repeated failures (OpenAPI ``ExcludedJob``).

    Until ``excluded_until`` the job's tasks are not leased to the worker; once
    it has passed the worker is probing: it may take one task of the job to
    show it is healthy again. ``first_excluded_at`` is when the job first
    excluded the worker, and ``first_failed_at`` when the worker's current run
    of failures at the job began (its first failure there since its last
    success), before the exclusion.
    """

    job_id: str
    job_name: str
    failures: int
    excluded_until: datetime
    first_excluded_at: datetime
    first_failed_at: datetime

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ExcludedJob:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            job_id=_as_str(data.get("job_id")),
            job_name=_as_str(data.get("job_name")),
            failures=_as_int(data.get("failures")),
            excluded_until=_as_datetime(data.get("excluded_until")),
            first_excluded_at=_as_datetime(data.get("first_excluded_at")),
            first_failed_at=_as_datetime(data.get("first_failed_at")),
        )


@dataclass(frozen=True)
class WorkerExprLimits:
    """The EXPR limits a worker is judged by (OpenAPI ``WorkerExprLimits``).

    Each is the worker's own ``expr.*`` setting, or the worker default for one
    it did not report (see :attr:`Worker.expr_limits_reported`).
    """

    operation_limit: int
    """Operations one expression evaluation may cost (``expr.operation_limit``)."""
    memory_limit: int
    """Live bytes one expression evaluation may hold (``expr.memory_limit``)."""
    assignment_positions: int
    """Expression positions resolved for one task assignment
    (``expr.assignment_positions``)."""
    assignment_retained_bytes: int
    """Bytes ``let:`` bindings may retain across one assignment
    (``expr.assignment_retained_bytes``)."""
    let_retained_bytes: int
    """Bytes one task-time symbol table may hold, parameters included
    (``expr.let_retained_bytes``)."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> WorkerExprLimits:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            operation_limit=_as_int(data.get("operation_limit")),
            memory_limit=_as_int(data.get("memory_limit")),
            assignment_positions=_as_int(data.get("assignment_positions")),
            assignment_retained_bytes=_as_int(data.get("assignment_retained_bytes")),
            let_retained_bytes=_as_int(data.get("let_retained_bytes")),
        )


@dataclass(frozen=True)
class Worker:
    """A registered worker node.

    The ``current_tasks`` field is populated only by
    :meth:`~sqi_client.client.SqiClient.get_worker` (the ``WorkerDetail``
    response); on a list-level worker it is an empty list.
    """

    id: str
    farm_id: str
    hostname: str
    gpu: GPUInfo
    status: WorkerStatus
    registered_at: datetime
    updated_at: datetime
    queue_ids: list[str] = field(default_factory=list)
    """The queues the worker serves; empty means every queue in its farm."""
    ip_address: str | None = None
    compute_location: str | None = None
    os: str | None = None
    os_version: str | None = None
    version: str | None = None
    """The sqi-worker build version the worker self-reports at registration;
    ``None`` if the worker did not report one."""
    cpu_count: int | None = None
    ram_mb: int | None = None
    scratch_gb: int | None = None
    """Size in GiB of the volume holding the worker's session directories;
    ``None`` if the worker reported none."""
    tags: dict[str, str] = field(default_factory=dict)
    last_heartbeat_at: datetime | None = None
    started_at: datetime | None = None
    """When the worker's current process started: a restart resets it, a
    reconnect of the same process keeps it, unlike ``registered_at``, which is
    the worker's first registration. ``None`` until the server has recorded
    it from a registration or heartbeat."""
    current_tasks: list[CurrentTask] = field(default_factory=list)
    removable: bool = False
    """Whether the worker may be removed via
    :meth:`~sqi_client.client.SqiClient.remove_worker`. Server-authoritative:
    true for offline workers, disabled or not (a disabled worker counts as
    offline once the heartbeat sweep finds it gone); online workers, disabled
    or not, are never removable."""
    health_reason: str | None = None
    """What the worker reports as wrong with itself; it is leased no new work
    while this is set. ``None`` while it reports itself healthy."""
    disabled_reason: str | None = None
    """Why the worker is disabled: the operator's reason, or the server's when
    it quarantined the worker. ``None`` when not disabled or none was recorded."""
    disabled_auto: bool = False
    """True when the server disabled the worker itself (quarantine) rather
    than an operator."""
    disabled_at: datetime | None = None
    """When the worker was disabled; ``None`` when it is not."""
    excluded_jobs: list[ExcludedJob] = field(default_factory=list)
    """The jobs that have excluded this worker after its repeated failures.
    Populated only by :meth:`~sqi_client.client.SqiClient.get_worker` (the
    ``WorkerDetail`` response); empty on a list-level worker."""
    name: str | None = None
    """The worker's display label (its ``worker.name`` setting, by default the
    hostname). May be empty; fall back to ``hostname``."""
    arch: str | None = None
    """CPU architecture as the worker reports it (Go's ``runtime.GOARCH``:
    ``"amd64"``, ``"arm64"``). An OpenJD ``attr.worker.cpu.arch`` host
    requirement spells it ``"x86_64"`` instead; the scheduler translates."""
    cloud_instance_id: str | None = None
    """The cloud provider's identifier for the worker's machine, as it reported
    it at registration; ``None`` when it reported none."""
    has_wake_address: bool = False
    """Whether a wake-on-LAN packet can be addressed to the worker."""
    power_state: WorkerPowerState = WorkerPowerState.AWAKE
    """Where the worker is in its capacity group's power cycle. A server too
    old to report it gives ``AWAKE``."""
    power_reason: str | None = None
    """Why the power state is what it is (why a wake failed, what idle period
    retired the worker); ``None`` when there is nothing to say."""
    power_state_at: datetime | None = None
    """When ``power_state`` last changed; ``None`` if it has not changed since
    the worker was created."""
    expr_limits: WorkerExprLimits | None = None
    """The EXPR limits the scheduler judges the worker by. ``None`` only from a
    server too old to report them."""
    expr_limits_reported: bool = False
    """True when the worker reported its own EXPR limits at registration; False
    means ``expr_limits`` holds the worker defaults the scheduler assumes."""
    expr_withheld_reason: str | None = None
    """Why the scheduler offers this worker no EXPR work: its EXPR limits are
    tighter than the ones the server accepts templates under. ``None`` when it
    is offered EXPR work."""
    extensions: list[str] = field(default_factory=list)
    """The worker-enforced OpenJD extensions it advertised (such as
    ``SQI_LOG_CHECKS``). A job declaring one it lacks is not offered to it."""
    reserved: WorkerReserved | None = None
    """What the worker's tasks hold of its ``cpu_count``, ``ram_mb`` and
    ``gpu.count``. Populated only by
    :meth:`~sqi_client.client.SqiClient.get_worker` (the ``WorkerDetail``
    response); ``None`` on a list-level worker, from a server too old to report
    it, and when the server could not read it."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Worker:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        raw_current = data.get("current_tasks")
        current_tasks = (
            [CurrentTask.from_dict(t) for t in raw_current if isinstance(t, dict)]
            if isinstance(raw_current, list)
            else []
        )
        power_state = data.get("power_state")
        raw_expr = data.get("expr_limits")
        raw_reserved = data.get("reserved")
        return cls(
            id=_as_str(data.get("id")),
            farm_id=_as_str(data.get("farm_id")),
            hostname=_as_str(data.get("hostname")),
            gpu=GPUInfo.from_dict(_as_mapping(data.get("gpu"))),
            status=WorkerStatus.parse(_as_str(data.get("status"))),
            registered_at=_as_datetime(data.get("registered_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            queue_ids=_str_list(data.get("queue_ids")),
            ip_address=_opt_str(data.get("ip_address")),
            compute_location=_opt_str(data.get("compute_location")),
            os=_opt_str(data.get("os")),
            os_version=_opt_str(data.get("os_version")),
            version=_opt_str(data.get("version")),
            cpu_count=_opt_int(data.get("cpu_count")),
            ram_mb=_opt_int(data.get("ram_mb")),
            scratch_gb=_opt_int(data.get("scratch_gb")),
            tags=_str_dict(data.get("tags")),
            last_heartbeat_at=_opt_datetime(data.get("last_heartbeat_at")),
            started_at=_opt_datetime(data.get("started_at")),
            current_tasks=current_tasks,
            removable=_as_bool(data.get("removable")),
            health_reason=_opt_str(data.get("health_reason")),
            disabled_reason=_opt_str(data.get("disabled_reason")),
            disabled_auto=_as_bool(data.get("disabled_auto")),
            disabled_at=_opt_datetime(data.get("disabled_at")),
            excluded_jobs=[
                ExcludedJob.from_dict(j)
                for j in _as_list(data.get("excluded_jobs"))
                if isinstance(j, dict)
            ],
            name=_opt_str(data.get("name")),
            arch=_opt_str(data.get("arch")),
            cloud_instance_id=_opt_str(data.get("cloud_instance_id")),
            has_wake_address=_as_bool(data.get("has_wake_address")),
            power_state=(
                WorkerPowerState.parse(power_state)
                if isinstance(power_state, str) and power_state
                else WorkerPowerState.AWAKE
            ),
            power_reason=_opt_str(data.get("power_reason")),
            power_state_at=_opt_datetime(data.get("power_state_at")),
            expr_limits=(
                WorkerExprLimits.from_dict(raw_expr) if isinstance(raw_expr, dict) else None
            ),
            expr_limits_reported=_as_bool(data.get("expr_limits_reported")),
            expr_withheld_reason=_opt_str(data.get("expr_withheld_reason")),
            extensions=_str_list(data.get("extensions")),
            reserved=(
                WorkerReserved.from_dict(raw_reserved) if isinstance(raw_reserved, dict) else None
            ),
        )


@dataclass(frozen=True)
class WorkerAction:
    """Outcome of an enable/disable worker call (OpenAPI ``WorkerActionResponse``).

    Returned by :meth:`~sqi_client.client.SqiClient.enable_worker` and
    :meth:`~sqi_client.client.SqiClient.disable_worker`: the worker's ID and its
    status after the operation. This is the lightweight body those endpoints
    return — not a full :class:`Worker`.
    """

    id: str
    status: WorkerStatus

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> WorkerAction:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            status=WorkerStatus.parse(_as_str(data.get("status"))),
        )


@dataclass(frozen=True)
class SkippedJob:
    """A job a worker retry left alone, and why.

    An item of ``skipped_jobs`` in OpenAPI ``WorkerRetryFailedTasksResponse``.
    """

    id: str
    reason: str

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> SkippedJob:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(id=_as_str(data.get("id")), reason=_as_str(data.get("reason")))


@dataclass(frozen=True)
class WorkerRetryResult:
    """Outcome of retrying a worker's failed tasks (OpenAPI ``WorkerRetryFailedTasksResponse``).

    Returned by :meth:`~sqi_client.client.SqiClient.retry_worker_failed_tasks`.
    With ``dry_run`` the counts are what a real call would change; nothing was
    changed.

    A job whose retry or resume hit an error on the server is listed in
    ``failed_jobs`` while the others are still retried.

    Attributes:
        tasks: Tasks this worker failed that were retried. Tasks of the same
            jobs that a failed upstream step had canceled are revived too and
            are not counted.
        jobs: Jobs those tasks belong to.
        resumed_jobs: Jobs resumed because the failures had parked them.
        skipped_jobs: Jobs left alone, each with the reason.
        failed_jobs: IDs of the jobs whose retry or resume hit an error.
            Tasks such a job's retry had already revived are counted in
            ``tasks``; repeating the call retries the tasks still failed.
            Revived tasks left waiting by the error are released at the next
            server start.
    """

    tasks: int
    jobs: int
    resumed_jobs: int
    skipped_jobs: list[SkippedJob]
    failed_jobs: list[str]

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> WorkerRetryResult:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        raw = data.get("skipped_jobs")
        items = raw if isinstance(raw, list) else []
        return cls(
            tasks=_as_int(data.get("tasks")),
            jobs=_as_int(data.get("jobs")),
            resumed_jobs=_as_int(data.get("resumed_jobs")),
            skipped_jobs=[SkippedJob.from_dict(_as_mapping(item)) for item in items],
            failed_jobs=_str_list(data.get("failed_jobs")),
        )


# ── Farms, queues, and resources ──────────────────────────────────────────────


@dataclass(frozen=True)
class Farm:
    """A render farm — the top-level grouping of queues and workers."""

    id: str
    name: str
    max_concurrent_tasks: int
    created_at: datetime
    updated_at: datetime
    description: str | None = None
    max_attempts: int | None = None
    """Farm-level override for the maximum attempts per task. ``None`` means
    inherit (server default)."""
    retry_delay_seconds: int | None = None
    """Farm-level override for the delay before retrying a failed task.
    ``None`` means inherit (server default)."""
    failure_limit: int | None = None
    """Farm-level override for the number of task failures that auto-parks a
    job. ``None`` means inherit (server default)."""
    worker_failure_limit: int | None = None
    """Farm-level override for how many failures one worker may cause on a job
    before it is excluded from it; ``0`` turns exclusion off. ``None`` means
    inherit (server default)."""
    worker_failure_cooldown_seconds: int | None = None
    """Farm-level override for how long an excluded worker stays excluded from
    a job, in seconds. ``None`` means inherit."""
    stall_timeout_seconds: int | None = None
    """Farm-level override for how long a running task may use under 1% of a core
    and emit no output before it is failed as stalled, in seconds: ``0`` turns
    detection off, otherwise 60-86400. ``None`` means inherit (server default)."""
    failure_alert_reason: str | None = None
    """Set while more of the farm's workers meet the auto-disable threshold than
    the cap lets the server disable, which points at the jobs or the farm
    rather than the workers. ``None`` when there is no alert."""
    failure_alert_at: datetime | None = None
    """When the alert was raised; ``None`` with no alert."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Farm:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            name=_as_str(data.get("name")),
            max_concurrent_tasks=_as_int(data.get("max_concurrent_tasks")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            description=_opt_str(data.get("description")),
            max_attempts=_opt_int(data.get("max_attempts")),
            retry_delay_seconds=_opt_int(data.get("retry_delay_seconds")),
            failure_limit=_opt_int(data.get("failure_limit")),
            worker_failure_limit=_opt_int(data.get("worker_failure_limit")),
            worker_failure_cooldown_seconds=_opt_int(data.get("worker_failure_cooldown_seconds")),
            stall_timeout_seconds=_opt_int(data.get("stall_timeout_seconds")),
            failure_alert_reason=_opt_str(data.get("failure_alert_reason")),
            failure_alert_at=_opt_datetime(data.get("failure_alert_at")),
        )


@dataclass(frozen=True)
class Queue:
    """A scheduling queue within a farm."""

    id: str
    farm_id: str
    name: str
    priority: int
    max_concurrent_tasks: int
    paused: bool
    created_at: datetime
    updated_at: datetime
    description: str | None = None
    max_attempts: int | None = None
    """Queue-level override for the maximum attempts per task. ``None`` means
    inherit (farm -> server default)."""
    retry_delay_seconds: int | None = None
    """Queue-level override for the delay before retrying a failed task.
    ``None`` means inherit (farm -> server default)."""
    failure_limit: int | None = None
    """Queue-level override for the number of task failures that auto-parks a
    job. ``None`` means inherit (farm -> server default)."""
    worker_failure_limit: int | None = None
    """Queue-level override for how many failures one worker may cause on a job
    before it is excluded from it; ``0`` turns exclusion off. ``None`` means
    inherit (farm -> server default)."""
    worker_failure_cooldown_seconds: int | None = None
    """Queue-level override for how long an excluded worker stays excluded from
    a job, in seconds. ``None`` means inherit."""
    stall_timeout_seconds: int | None = None
    """Queue-level override for how long a running task may use under 1% of a core
    and emit no output before it is failed as stalled, in seconds: ``0`` turns
    detection off, otherwise 60-86400. ``None`` means inherit (farm -> server default)."""
    unfinished_jobs: int | None = None
    """Number of unfinished jobs in the queue. ``None`` when the server omits
    the queue totals."""
    work_remaining_seconds: int | None = None
    """Estimated seconds of work left across the queue's unfinished jobs.
    ``None`` when omitted."""
    jobs_without_estimate: int | None = None
    """Unfinished jobs that contribute no estimate to
    ``work_remaining_seconds``. ``None`` when omitted."""
    running_tasks: int | None = None
    """Tasks currently running in the queue. ``None`` when omitted."""
    as_of: datetime | None = None
    """When the queue totals were computed. ``None`` when they were not
    requested (``include_timing``) or the server could not read them."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Queue:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            farm_id=_as_str(data.get("farm_id")),
            name=_as_str(data.get("name")),
            priority=_as_int(data.get("priority")),
            max_concurrent_tasks=_as_int(data.get("max_concurrent_tasks")),
            paused=_as_bool(data.get("paused")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            description=_opt_str(data.get("description")),
            max_attempts=_opt_int(data.get("max_attempts")),
            retry_delay_seconds=_opt_int(data.get("retry_delay_seconds")),
            failure_limit=_opt_int(data.get("failure_limit")),
            worker_failure_limit=_opt_int(data.get("worker_failure_limit")),
            worker_failure_cooldown_seconds=_opt_int(data.get("worker_failure_cooldown_seconds")),
            stall_timeout_seconds=_opt_int(data.get("stall_timeout_seconds")),
            unfinished_jobs=_opt_int(data.get("unfinished_jobs")),
            work_remaining_seconds=_opt_int(data.get("work_remaining_seconds")),
            jobs_without_estimate=_opt_int(data.get("jobs_without_estimate")),
            running_tasks=_opt_int(data.get("running_tasks")),
            as_of=_opt_datetime(data.get("as_of")),
        )


@dataclass(frozen=True)
class ComputeLocation:
    """A named, registered compute location."""

    id: str
    name: str
    created_at: datetime
    updated_at: datetime
    description: str | None = None
    worker_count: int = 0

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ComputeLocation:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            name=_as_str(data.get("name")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            description=_opt_str(data.get("description")),
            worker_count=_as_int(data.get("worker_count")),
        )


@dataclass(frozen=True)
class StorageLocation:
    """A named storage location with per-compute-location root paths."""

    id: str
    name: str
    type: str
    created_at: datetime
    updated_at: datetime
    description: str | None = None
    roots: dict[str, str] = field(default_factory=dict)

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> StorageLocation:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            name=_as_str(data.get("name")),
            type=_as_str(data.get("type")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            description=_opt_str(data.get("description")),
            roots=_str_dict(data.get("roots")),
        )


@dataclass(frozen=True)
class UsagePool:
    """A pool that caps the number of concurrent usage claims."""

    id: str
    name: str
    max_concurrent: int
    created_at: datetime
    updated_at: datetime
    server_hint: str | None = None
    #: Slots currently claimed (active, unreleased). Read-only; server-computed.
    in_use: int = 0
    #: Free slots: max(max_concurrent - in_use, 0). Read-only; server-computed.
    available: int = 0

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> UsagePool:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            name=_as_str(data.get("name")),
            max_concurrent=_as_int(data.get("max_concurrent")),
            created_at=_as_datetime(data.get("created_at")),
            updated_at=_as_datetime(data.get("updated_at")),
            server_hint=_opt_str(data.get("server_hint")),
            in_use=_as_int(data.get("in_use")),
            available=_as_int(data.get("available")),
        )


# ── Logs ──────────────────────────────────────────────────────────────────────


@dataclass(frozen=True)
class LogChunk:
    """One chunk of a task attempt's captured output (OpenAPI ``TaskLog``)."""

    id: str
    task_id: str
    attempt_id: str
    seq_num: int
    nats_seq: int
    stream: str
    data: str
    at: datetime
    received_at: datetime

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> LogChunk:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            id=_as_str(data.get("id")),
            task_id=_as_str(data.get("task_id")),
            attempt_id=_as_str(data.get("attempt_id")),
            seq_num=_as_int(data.get("seq_num")),
            nats_seq=_as_int(data.get("nats_seq")),
            stream=_as_str(data.get("stream")),
            data=_as_str(data.get("data")),
            at=_as_datetime(data.get("at")),
            received_at=_as_datetime(data.get("received_at")),
        )


@dataclass(frozen=True)
class LogPage:
    """A page of log chunks plus the cursor to resume from.

    ``after_nats_seq`` echoes the highest NATS sequence on this page; pass it as
    the ``after_nats_seq`` argument of the next ``get_task_logs`` call to fetch
    only newer chunks.
    """

    items: list[LogChunk]
    after_nats_seq: int
    limit: int

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> LogPage:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        raw_items = data.get("items")
        items = (
            [LogChunk.from_dict(c) for c in raw_items if isinstance(c, dict)]
            if isinstance(raw_items, list)
            else []
        )
        return cls(
            items=items,
            after_nats_seq=_as_int(data.get("after_nats_seq")),
            limit=_as_int(data.get("limit")),
        )


# ── Server metadata ───────────────────────────────────────────────────────────


@dataclass(frozen=True)
class ServerVersion:
    """The running sqi-server's build metadata (OpenAPI ``VersionInfo``).

    Returned by :meth:`~sqi_client.client.SqiClient.server_version`. Development
    builds report ``"dev"`` for :attr:`version` and ``"unknown"`` for the rest.
    """

    version: str
    """Semantic version tag, e.g. ``"v0.1.0"`` or ``"dev"``."""
    commit: str
    """Short git commit hash, or ``"unknown"``."""
    build_date: str
    """RFC 3339 build timestamp, or ``"unknown"``."""
    go_version: str
    """Go toolchain version, or ``"unknown"``."""
    protocol_version: str
    """Worker wire-protocol version the server speaks; ``""`` from a server
    that predates the field."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ServerVersion:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            version=_as_str(data.get("version")),
            commit=_as_str(data.get("commit")),
            build_date=_as_str(data.get("build_date")),
            go_version=_as_str(data.get("go_version")),
            protocol_version=_as_str(data.get("protocol_version")),
        )


# ── Auth ──────────────────────────────────────────────────────────────────────


@dataclass(frozen=True)
class Principal:
    """The authenticated identity behind the current credential.

    Returned by :meth:`~sqi_client.client.SqiClient.me`. Gate behaviour on
    ``permissions`` rather than ``roles``; the server derives permissions from
    its policy matrix, so an externally-mapped role from LDAP or OIDC needs no
    client-side change.
    """

    subject: str
    display_name: str
    roles: list[str]
    permissions: list[str]
    kind: str
    username: str | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Principal:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        username = data.get("username")
        return cls(
            subject=_as_str(data.get("subject")),
            display_name=_as_str(data.get("display_name")),
            roles=_str_list(data.get("roles")),
            permissions=_str_list(data.get("permissions")),
            kind=_as_str(data.get("kind")),
            username=str(username) if username else None,
        )


# ── Products ──────────────────────────────────────────────────────────────────


@dataclass(frozen=True)
class ParameterUserInterface:
    """OpenJD base-spec userInterface presentation hints on a job parameter."""

    control: str = ""
    label: str = ""
    group_label: str = ""
    decimals: int | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ParameterUserInterface:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            control=_as_str(data.get("control")),
            label=_as_str(data.get("label")),
            group_label=_as_str(data.get("group_label")),
            decimals=_opt_int(data.get("decimals")),
        )


@dataclass(frozen=True)
class PathFileFilter:
    """One named file type offered by a PATH parameter's chooser dialog."""

    label: str = ""
    patterns: list[str] = field(default_factory=list)

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> PathFileFilter:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            label=_as_str(data.get("label")),
            patterns=_str_list(data.get("patterns")),
        )


@dataclass(frozen=True)
class ProductParameterItem:
    """Per-element constraints of a ``LIST[*]`` parameter (RFC 0007's ``item:`` block).

    ``item`` is the inner level and is present only for ``LIST[LIST[INT]]``.
    """

    min_length: int | None = None
    max_length: int | None = None
    min_value: str | None = None
    max_value: str | None = None
    allowed_values: list[str] | None = None
    item: ProductParameterItem | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ProductParameterItem:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        inner = data.get("item")
        return cls(
            min_length=_opt_int(data.get("min_length")),
            max_length=_opt_int(data.get("max_length")),
            min_value=_opt_str(data.get("min_value")),
            max_value=_opt_str(data.get("max_value")),
            allowed_values=_opt_str_list(data.get("allowed_values")),
            item=ProductParameterItem.from_dict(inner) if isinstance(inner, Mapping) else None,
        )


@dataclass(frozen=True)
class ProductParameter:
    """A parsed job parameter from a product's template (with UI hints)."""

    name: str
    type: str
    description: str = ""
    default: str | None = None
    allowed_values: list[str] | None = None
    min_value: str | None = None
    max_value: str | None = None
    min_length: int | None = None
    max_length: int | None = None
    object_type: str = ""
    data_flow: str = ""
    user_interface: ParameterUserInterface | None = None
    file_filters: list[PathFileFilter] | None = None
    file_filter_default: PathFileFilter | None = None
    item: ProductParameterItem | None = None

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> ProductParameter:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        ui = data.get("user_interface")
        raw_filters = data.get("file_filters")
        default_filter = data.get("file_filter_default")
        item = data.get("item")
        return cls(
            name=_as_str(data.get("name")),
            type=_as_str(data.get("type")),
            description=_as_str(data.get("description")),
            default=_opt_str(data.get("default")),
            allowed_values=_opt_str_list(data.get("allowed_values")),
            min_value=_opt_str(data.get("min_value")),
            max_value=_opt_str(data.get("max_value")),
            min_length=_opt_int(data.get("min_length")),
            max_length=_opt_int(data.get("max_length")),
            object_type=_as_str(data.get("object_type")),
            data_flow=_as_str(data.get("data_flow")),
            user_interface=(
                ParameterUserInterface.from_dict(ui) if isinstance(ui, Mapping) else None
            ),
            file_filters=(
                [PathFileFilter.from_dict(f) for f in raw_filters if isinstance(f, dict)]
                if isinstance(raw_filters, list)
                else None
            ),
            file_filter_default=(
                PathFileFilter.from_dict(default_filter)
                if isinstance(default_filter, Mapping)
                else None
            ),
            item=ProductParameterItem.from_dict(item) if isinstance(item, Mapping) else None,
        )


@dataclass(frozen=True)
class Product:
    """A product: a thin, friendly catalog entry over an OpenJD template."""

    name: str
    title: str = ""
    description: str = ""
    """Short plain-text catalog blurb (max 500 characters). Not Markdown — it
    reaches consumers that cannot render markup, such as the Blender addon's
    tooltip. It is also the field product search matches on."""
    readme: str = ""
    """Long-form Markdown documentation (max 8000 characters), rendered on the
    product's detail page in the web UI. It is not searched."""
    category: str = ""
    version: str = ""
    source: str = ""
    template: str = ""
    format: str = ""
    default_labels: list[Label] = field(default_factory=list)
    """Labels every job submitted from the product receives; empty when it has
    none."""

    @classmethod
    def from_dict(cls, data: Mapping[str, Any]) -> Product:
        """Build an instance from a decoded JSON response object.

        Unknown fields are ignored and missing or mistyped fields fall back to
        type-appropriate defaults; see the module docstring for the full
        tolerant-parsing contract.
        """
        return cls(
            name=_as_str(data.get("name")),
            title=_as_str(data.get("title")),
            description=_as_str(data.get("description")),
            readme=_as_str(data.get("readme")),
            category=_as_str(data.get("category")),
            version=_as_str(data.get("version")),
            source=_as_str(data.get("source")),
            template=_as_str(data.get("template")),
            format=_as_str(data.get("format")),
            default_labels=[
                Label.from_dict(x)
                for x in _as_list(data.get("default_labels"))
                if isinstance(x, dict)
            ],
        )
