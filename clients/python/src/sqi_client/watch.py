# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Follow one job over the WebSocket event stream (requires the ``ws`` extra).

:func:`watch_job` backs :meth:`~sqi_client.client.SqiClient.watch_job` and the
event-based :meth:`~sqi_client.client.SqiClient.wait_for_job`. It subscribes
live to the job's subject (and its tasks' subject), so the server replays no
history, reads the job over REST once the subscriptions are acknowledged (so a
job that ended before them is seen at once), then yields each status change
the server pushes.

Every job push carries the committed job row's ``updated_at``. It increases
with every write to the job except a note edit, by as little as a nanosecond,
so stamps are compared at full nanosecond precision, not as datetimes, which
keep microseconds. A job push stamped later than the job state already known
(the last REST read or job push) is news: it is yielded when it changes the
status, and ignored when it repeats the status, but either way it moves the
known time on. A push reporting an estimate or note change is judged the same
way, since its status and stamp come from the same committed row. A job push
stamped no later than the known time describes a write the known state already
includes, and is ignored without a REST read. A job push whose stamp cannot be
read cannot be placed against the known state, so the job is read over REST
instead.

Task pushes travel on their own subject, in no fixed order relative to the
job's, so they are yielded as they arrive, whatever their stamp.

Pushes can be lost in two ways: while the connection is down, and when the
server drops pushes to a client that falls behind, which it reports with an
``overflow`` message for the subject. After a reconnect, or an ``overflow`` for
either subject, the job is read over REST once, and its status yielded if it
changed. Task pushes lost either way are not recovered. On a reconnect each
subject resumes after the last push seen on it, or subscribes live again when
there has been none.

Like :mod:`sqi_client.events`, this module imports without ``websockets``;
iterating :func:`watch_job` without it raises :class:`ImportError`.
"""

from __future__ import annotations

import time
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any, Union
from urllib.parse import quote

from .errors import NotFoundError, SqiConnectionError, SqiTimeoutError
from .events import Event, _load_ws_connect
from .models import (
    _FRACTION_RE,
    _TERMINAL_JOB_STATUSES,
    Job,
    _as_str,
    _opt_int,
    _parse_datetime,
)

if TYPE_CHECKING:
    from .client import SqiClient
    from .events import SqiEventStream

__all__ = [
    "REMOVED",
    "TERMINAL_JOB_STATUSES",
    "JobStatusEvent",
    "JobWatchEvent",
    "TaskStatusEvent",
    "watch_job",
]

# Job statuses past which no further transitions occur.
TERMINAL_JOB_STATUSES = frozenset(status.value for status in _TERMINAL_JOB_STATUSES)

# The status a ``jobs/{id}`` push carries when the job is deleted.
REMOVED = "removed"

# Seconds to wait for each subscription to be acknowledged.
_ACK_TIMEOUT = 10.0

_EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)


@dataclass(frozen=True)
class JobStatusEvent:
    """The job's status: its state when the watch starts, then each change.

    Attributes:
        job_id: The job's ID.
        name: The job's name.
        status: The job status (``pending``, ``running``, ``paused``,
            ``completed``, ``failed`` or ``canceled``).
        at: When the job reached this status, as the server reports it.
    """

    job_id: str
    name: str
    status: str
    at: datetime


@dataclass(frozen=True)
class TaskStatusEvent:
    """One update to one of the job's tasks, as the server pushed it.

    Attributes:
        job_id: The job's ID.
        task_id: The task's ID.
        name: The task's name (e.g. ``Render[Frame=1]``).
        status: The task status.
        worker_id: The worker holding the task, when the server names one.
        progress: The task's reported progress percent, when it has one.
        kind: ``progress`` when the update only carries a progress snapshot of
            a task already running, ``status`` otherwise.
        at: When the server recorded the update.
    """

    job_id: str
    task_id: str
    name: str
    status: str
    worker_id: str | None
    progress: int | None
    kind: str
    at: datetime


JobWatchEvent = Union[JobStatusEvent, TaskStatusEvent]


class _Reconnected(Exception):
    """Raised out of a read by ``on_reconnect`` so the job is read again at once."""


def _raise_reconnected() -> None:
    raise _Reconnected


def watch_job(
    client: SqiClient,
    job_id: str,
    *,
    tasks: bool = False,
    timeout: float | None = None,
    ping_interval: float = 60.0,
    on_idle: Callable[[], None] | None = None,
    idle_interval: float = 1.0,
) -> Iterator[JobWatchEvent]:
    """Yield a job's status, then each change to it, until it ends.

    See :meth:`~sqi_client.client.SqiClient.watch_job`, which delegates here.
    """
    if idle_interval <= 0:
        raise ValueError("idle_interval must be positive")
    deadline = None if timeout is None else time.monotonic() + timeout
    stream = client.events(
        reconnect_attempts=None, ping_interval=ping_interval, on_reconnect=_raise_reconnected
    )
    try:
        _open(stream, job_id, tasks=tasks, deadline=deadline, timeout=timeout)
        current, known_ns = _read_job(client, job_id)
        yield current
        if current.status in TERMINAL_JOB_STATUSES:
            return
        yield from _follow(
            client,
            stream,
            current,
            known_ns,
            deadline=deadline,
            timeout=timeout,
            on_idle=on_idle,
            idle_interval=idle_interval,
        )
    finally:
        stream.close()


def _open(
    stream: SqiEventStream,
    job_id: str,
    *,
    tasks: bool,
    deadline: float | None,
    timeout: float | None,
) -> None:
    """Connect and subscribe, mapping any failure but a refused credential.

    Raises:
        ImportError: The ``ws`` extra is not installed.
        SqiAuthError: The server refused the upgrade with HTTP 401 or 403.
        SqiConnectionError: The connection could not be opened, or a
            subscription was not acknowledged.
        SqiSubscriptionError: The server refused a subscription.
        SqiTimeoutError: ``timeout`` elapsed while subscribing.
    """
    _load_ws_connect()  # raises the actionable ImportError before anything else
    from websockets.exceptions import WebSocketException

    try:
        stream.connect()
    except (OSError, WebSocketException) as exc:
        raise SqiConnectionError(f"cannot open the event stream: {exc}") from exc

    subjects = [f"jobs/{job_id}"]
    if tasks:
        subjects.append(f"jobs/{job_id}/tasks")
    for subject in subjects:
        wait = _ACK_TIMEOUT if deadline is None else min(_ACK_TIMEOUT, deadline - time.monotonic())
        if wait <= 0:
            raise _timeout_error(job_id, timeout)
        try:
            stream.subscribe_and_wait(subject, timeout=wait, live=True)
        except SqiConnectionError:
            if deadline is not None and time.monotonic() >= deadline:
                raise _timeout_error(job_id, timeout) from None
            raise


def _follow(
    client: SqiClient,
    stream: SqiEventStream,
    current: JobStatusEvent,
    known_ns: int,
    *,
    deadline: float | None,
    timeout: float | None,
    on_idle: Callable[[], None] | None,
    idle_interval: float,
) -> Iterator[JobWatchEvent]:
    """Yield pushes, and reads after a reconnect, an overflow or an unreadable stamp.

    ``known_ns`` is the stamp, in nanoseconds since the epoch, of the last job
    state known, read or pushed.
    """
    job_id = current.job_id
    job_subject = f"jobs/{job_id}"
    tasks_subject = f"jobs/{job_id}/tasks"
    subjects = (job_subject, tasks_subject)
    quiet_since = time.monotonic()
    while True:
        now = time.monotonic()
        wait = max(0.0, quiet_since + idle_interval - now)
        if deadline is not None:
            if now >= deadline:
                raise _timeout_error(job_id, timeout)
            wait = min(wait, deadline - now)

        try:
            event = stream.next_event(timeout=wait)
            # Pushes dropped because the client fell behind never arrive.
            reread = event is not None and event.type == "overflow" and event.subject in subjects
        except _Reconnected:
            # Pushes sent while disconnected may be lost.
            event, reread = None, True

        stamp: int | None = None
        if event is not None and event.subject == job_subject and event.type == "push":
            stamp = _job_push_stamp(event, job_id)
            # A push that cannot be placed against the known state.
            reread = stamp is None

        if reread:
            refetched, read_ns = _read_job(client, job_id)
            known_ns = max(known_ns, read_ns)
            if refetched.status != current.status:
                current = refetched
                yield current
                quiet_since = time.monotonic()
            if current.status in TERMINAL_JOB_STATUSES:
                return
            continue

        if event is None:
            if time.monotonic() >= quiet_since + idle_interval:
                if on_idle is not None:
                    on_idle()
                quiet_since = time.monotonic()
            continue

        if event.subject == tasks_subject and event.type == "push":
            yield _task_event(event.payload, job_id)
            quiet_since = time.monotonic()
            continue
        if stamp is None:
            continue  # not a job push

        if stamp <= known_ns:
            continue  # a write the known state already includes
        known_ns = stamp
        pushed = _job_push_event(event, current)
        if pushed is not None:
            current = pushed
            yield current
            quiet_since = time.monotonic()
            if current.status in TERMINAL_JOB_STATUSES:
                return


def _read_job(client: SqiClient, job_id: str) -> tuple[JobStatusEvent, int]:
    """Read the job over REST: its status, and its stamp in nanoseconds.

    The stamp comes from the raw ``updated_at``, since :class:`Job` keeps only
    microseconds. One that cannot be read counts as older than any push.
    """
    data = client._request_json("GET", f"/jobs/{quote(job_id, safe='')}")
    stamp = _stamp_ns(data.get("updated_at"))
    return _job_event(Job.from_dict(data)), 0 if stamp is None else stamp


def _job_push_stamp(event: Event, job_id: str) -> int | None:
    """Return a ``jobs/{id}`` push's stamp in nanoseconds since the epoch.

    ``None`` when it cannot be read.

    Raises:
        NotFoundError: The push says the job was deleted.
    """
    if _as_str(event.payload.get("status")) == REMOVED:
        raise NotFoundError(status=404, title="Not Found", detail=f"job {job_id} was deleted")
    return _stamp_ns(event.payload.get("updated_at"))


def _stamp_ns(value: Any) -> int | None:
    """Parse an RFC 3339 timestamp into nanoseconds since the epoch, or ``None``.

    Unlike :func:`~sqi_client.models._parse_datetime`, which keeps
    microseconds, this keeps every fractional digit up to nanoseconds.
    """
    if not isinstance(value, str):
        return None
    match = _FRACTION_RE.search(value)
    digits = match.group(1)[:9] if match else ""
    try:
        whole = _parse_datetime(_FRACTION_RE.sub("", value, count=1))
    except ValueError:
        return None
    delta = whole - _EPOCH
    return (delta.days * 86_400 + delta.seconds) * 1_000_000_000 + int(digits.ljust(9, "0"))


def _job_push_event(event: Event, current: JobStatusEvent) -> JobStatusEvent | None:
    """Turn a ``jobs/{id}`` push into a status change, or ``None`` if it is not one.

    A push repeating the status already yielded reports nothing new. One that
    reports an estimate or note change still carries the status of the row it
    was read from, so it is a status change when that status is new.
    """
    payload = event.payload
    status = _as_str(payload.get("status"))
    if not status or status == current.status:
        return None
    return JobStatusEvent(
        job_id=current.job_id,
        name=_as_str(payload.get("name")) or current.name,
        status=status,
        at=_at(payload.get("updated_at")),
    )


def _task_event(payload: Mapping[str, Any], job_id: str) -> TaskStatusEvent:
    return TaskStatusEvent(
        job_id=_as_str(payload.get("job_id")) or job_id,
        task_id=_as_str(payload.get("task_id")),
        name=_as_str(payload.get("name")),
        status=_as_str(payload.get("status")),
        worker_id=_as_str(payload.get("worker_id")) or None,
        progress=_opt_int(payload.get("progress")),
        kind=_as_str(payload.get("kind")) or "status",
        at=_at(payload.get("updated_at")),
    )


def _job_event(job: Job) -> JobStatusEvent:
    return JobStatusEvent(job_id=job.id, name=job.name, status=job.status.value, at=job.updated_at)


def _at(value: Any) -> datetime:
    """Parse a push's ``updated_at``, falling back to now when it is unusable."""
    if isinstance(value, str):
        try:
            return _parse_datetime(value)
        except ValueError:
            pass
    return datetime.now(timezone.utc)


def _timeout_error(job_id: str, timeout: float | None) -> SqiTimeoutError:
    return SqiTimeoutError(f"job {job_id} did not reach a terminal status within {timeout}s")
