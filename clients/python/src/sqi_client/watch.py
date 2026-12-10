# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Follow one job over the WebSocket event stream (requires the ``ws`` extra).

:func:`watch_job` backs :meth:`~sqi_client.client.SqiClient.watch_job` and the
event-based :meth:`~sqi_client.client.SqiClient.wait_for_job`. It subscribes to
the job's subject, reads the job over REST once the subscription is
acknowledged (so a job that ended before the subscription is seen at once), then
yields each status change the server pushes. After every reconnect it reads the
job again, since pushes sent while disconnected may be lost, and it reads it
again whenever no push for the job has arrived for ``confirm_interval`` seconds,
since the server drops pushes to a client that falls behind.

Every subscription replays what the server still buffers for its subject, and
those pushes arrive after the REST read. A job status push stamped later than
the job state already known (the last REST read or yielded status) is yielded
as it is. One stamped no later is either replayed history or a live change the
server stamped before a write that committed ahead of it (a cancel takes its
time before it locks the job), so the timestamp alone cannot tell; the job is
read over REST and the REST status is yielded if it differs from the last one.
A replay of N stale transitions can cost N reads. A push repeating the status
already yielded, or reporting an estimate or note change, costs nothing.

A task push is dropped when stamped no later than the last REST read of the job
(task and job pushes travel on different subjects, so their relative order is
not guaranteed). Task pushes from between the job's last change and the read
can still be replayed, and a task update stamped before a later job write can
be lost; the job's status is never affected.

Like :mod:`sqi_client.events`, this module imports without ``websockets``;
iterating :func:`watch_job` without it raises :class:`ImportError`.
"""

from __future__ import annotations

import time
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any, Union

from .errors import (
    NotFoundError,
    RateLimitError,
    ServerError,
    SqiConnectionError,
    SqiTimeoutError,
)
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

# Failures of a confirming read that the next interval can get past: the
# server or the network is briefly unavailable.
_TRANSIENT_READ_ERRORS = (SqiConnectionError, SqiTimeoutError, ServerError, RateLimitError)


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
    confirm_interval: float = 30.0,
) -> Iterator[JobWatchEvent]:
    """Yield a job's status, then each change to it, until it ends.

    See :meth:`~sqi_client.client.SqiClient.watch_job`, which delegates here.
    """
    if idle_interval <= 0:
        raise ValueError("idle_interval must be positive")
    if confirm_interval <= 0:
        raise ValueError("confirm_interval must be positive")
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
            confirm_interval=confirm_interval,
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
    confirm_interval: float,
) -> Iterator[JobWatchEvent]:
    """Yield pushes and confirming reads until the job ends."""
    # The server time of the job state last read over REST, and of the last
    # job state known (read or pushed). A job push not later than job_known_at
    # is confirmed over REST rather than trusted, so advancing it from pushed
    # times costs a backdated live push one read, never the push itself.
    read_at = current.at
    job_known_at = current.at
    job_id = current.job_id
    job_subject = f"jobs/{job_id}"
    tasks_subject = f"jobs/{job_id}/tasks"
    quiet_since = time.monotonic()
    # When the job was last heard of (a push on its subject or a REST read, or
    # a read attempt). A push the server dropped is never resent, so a quiet
    # job is read again.
    job_heard = quiet_since
    while True:
        now = time.monotonic()
        # Not while reconnecting: the read after the reconnect covers that
        # window, and the server may well be down.
        confirm_at = None if stream.reconnecting else job_heard + confirm_interval
        wake = quiet_since + idle_interval
        if confirm_at is not None:
            wake = min(wake, confirm_at)
        wait = max(0.0, wake - now)
        if deadline is not None:
            if now >= deadline:
                raise _timeout_error(job_id, timeout)
            wait = min(wait, deadline - now)

        confirming = confirm_at is not None and now >= confirm_at
        if confirming:
            # No word of the job for a while, however busy its tasks are: a
            # push for it may have been dropped, so let REST say where it is.
            event = None
            refetch = True
        else:
            try:
                event = stream.next_event(timeout=wait)
            except _Reconnected:
                # Pushes sent while disconnected may be lost; the job's state is not.
                event = None
                refetch = True
            else:
                refetch = False

        if event is not None and event.subject == job_subject:
            job_heard = time.monotonic()
            pushed = _job_push_event(event, current)
            if pushed is not None and pushed.at > job_known_at:
                current = pushed
                job_known_at = pushed.at
                yield current
                quiet_since = time.monotonic()
                if current.status in TERMINAL_JOB_STATUSES:
                    return
                continue
            # An untrusted status change: let REST say what the job is now.
            refetch = pushed is not None

        if refetch:
            try:
                job = client.get_job(job_id)
            except _TRANSIENT_READ_ERRORS:
                if not confirming:
                    raise
                job_heard = time.monotonic()  # try again next interval
                continue
            refetched = _job_event(job)
            job_heard = time.monotonic()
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

        if event.subject == tasks_subject:
            task = _task_event(event.payload, job_id)
            if task.at > read_at:
                yield task
                quiet_since = time.monotonic()


def _job_push_event(event: Event, current: JobStatusEvent) -> JobStatusEvent | None:
    """Turn a ``jobs/{id}`` push into a status change, or ``None`` if it is not one.

    An estimate or note change is not a transition, and a push repeating the
    status already yielded (a replay, or a change the REST read already saw)
    reports nothing new.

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
    return JobStatusEvent(
        job_id=current.job_id,
        name=_str(payload.get("name")) or current.name,
        status=status,
        at=_at(payload.get("updated_at")),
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
