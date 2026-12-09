# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Follow one job over the WebSocket event stream (requires the ``ws`` extra).

:func:`watch_job` backs :meth:`~sqi_client.client.SqiClient.watch_job` and the
event-based :meth:`~sqi_client.client.SqiClient.wait_for_job`. It subscribes to
the job's subject, reads the job over REST once the subscription is
acknowledged (so a job that ended before the subscription is seen at once), then
yields each status change the server pushes. After every reconnect it reads the
job again, since pushes sent while disconnected may be lost.

Every subscription replays what the server still buffers for its subject, and
those pushes arrive after the REST read. A push timestamped no later than the
job state already known is therefore history and is dropped: a job push is
compared with the last REST read or yielded status, a task push with the last
REST read (task and job pushes travel on different subjects, so their order
relative to each other is not guaranteed). Task pushes from between the job's
last change and the read can still be replayed.

Like :mod:`sqi_client.events`, this module imports without ``websockets``;
iterating :func:`watch_job` without it raises :class:`ImportError`.
"""

from __future__ import annotations

import time
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any, Union

from .errors import NotFoundError, SqiConnectionError, SqiTimeoutError
from .events import Event, _load_ws_connect
from .models import Job, _parse_datetime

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
TERMINAL_JOB_STATUSES = frozenset({"completed", "failed", "canceled"})

# The status a ``jobs/{id}`` push carries when the job is deleted.
REMOVED = "removed"

# Seconds to wait for each subscription to be acknowledged.
_ACK_TIMEOUT = 10.0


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

    A status change and a progress snapshot both arrive as one of these; compare
    ``status`` with the task's previous one to tell them apart.

    Attributes:
        job_id: The job's ID.
        task_id: The task's ID.
        name: The task's name (e.g. ``Render[Frame=1]``).
        status: The task status.
        worker_id: The worker holding the task, when the server names one.
        progress: The task's reported progress percent, when it has one.
        at: When the server recorded the update.
    """

    job_id: str
    task_id: str
    name: str
    status: str
    worker_id: str | None
    progress: int | None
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
        job = client.get_job(job_id)
        current = _job_event(job)
        yield current
        if current.status in TERMINAL_JOB_STATUSES:
            return
        yield from _follow(
            client,
            stream,
            current,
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
            stream.subscribe_and_wait(subject, timeout=wait)
        except SqiConnectionError:
            if deadline is not None and time.monotonic() >= deadline:
                raise _timeout_error(job_id, timeout) from None
            raise


def _follow(
    client: SqiClient,
    stream: SqiEventStream,
    current: JobStatusEvent,
    *,
    deadline: float | None,
    timeout: float | None,
    on_idle: Callable[[], None] | None,
    idle_interval: float,
) -> Iterator[JobWatchEvent]:
    """Yield pushes and post-reconnect reads until the job ends."""
    # The server time of the job state last read over REST, and of the last
    # job state known (read or pushed). Pushes not later than these are
    # replayed history (see the module docstring).
    read_at = current.at
    job_known_at = current.at
    job_id = current.job_id
    job_subject = f"jobs/{job_id}"
    tasks_subject = f"jobs/{job_id}/tasks"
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
        except _Reconnected:
            # Pushes sent while disconnected may be lost; the job's state is not.
            refetched = _job_event(client.get_job(job_id))
            read_at = max(read_at, refetched.at)
            job_known_at = max(job_known_at, refetched.at)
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

        out: JobWatchEvent | None = None
        if event.subject == job_subject:
            out = _job_push_event(event, current, job_known_at)
            if out is not None:
                current = out
                job_known_at = max(job_known_at, out.at)
        elif event.subject == tasks_subject:
            task = _task_event(event.payload, job_id)
            out = task if task.at > read_at else None
        if out is None:
            continue
        yield out
        quiet_since = time.monotonic()
        if out is current and current.status in TERMINAL_JOB_STATUSES:
            return


def _job_push_event(
    event: Event, current: JobStatusEvent, known_at: datetime
) -> JobStatusEvent | None:
    """Turn a ``jobs/{id}`` push into the event to yield, or ``None`` to skip it.

    An estimate or note change is not a transition; a push timestamped no later
    than ``known_at`` (the job state already known) is replayed history; and a
    push repeating the status already yielded is dropped.

    Raises:
        NotFoundError: The push says the job was deleted.
    """
    payload = event.payload
    status = _str(payload.get("status"))
    if status == REMOVED:
        raise NotFoundError(
            status=404, title="Not Found", detail=f"job {current.job_id} was deleted"
        )
    if _str(payload.get("change")) or not status or status == current.status:
        return None
    at = _at(payload.get("updated_at"))
    if at <= known_at:
        return None
    return JobStatusEvent(
        job_id=current.job_id,
        name=_str(payload.get("name")) or current.name,
        status=status,
        at=at,
    )


def _task_event(payload: Mapping[str, Any], job_id: str) -> TaskStatusEvent:
    progress = payload.get("progress")
    return TaskStatusEvent(
        job_id=_str(payload.get("job_id")) or job_id,
        task_id=_str(payload.get("task_id")),
        name=_str(payload.get("name")),
        status=_str(payload.get("status")),
        worker_id=_str(payload.get("worker_id")) or None,
        progress=progress if isinstance(progress, int) and not isinstance(progress, bool) else None,
        at=_at(payload.get("updated_at")),
    )


def _job_event(job: Job) -> JobStatusEvent:
    return JobStatusEvent(job_id=job.id, name=job.name, status=job.status.value, at=job.updated_at)


def _str(value: Any) -> str:
    return value if isinstance(value, str) else ""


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
