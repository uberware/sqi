# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""``sqi job watch``: print a job's events as they happen, then end like ``wait``.

One line per job status change, per task status change, and per step progress
milestone, each starting with its UTC time. Task updates that only report
progress print nothing themselves, but they move their step's progress, which
is read from ``GET /jobs/{id}`` at most once every 2 s, plus once more 2 s
after the last task update of a burst so its final milestone is not lost.
"""

from __future__ import annotations

import json
import sys
import time
from collections.abc import Callable
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any, TextIO

from ..errors import SqiError
from ..watch import JobStatusEvent, JobWatchEvent, TaskStatusEvent
from . import ExitCode
from .progress import StepMilestones
from .summary import FailureReport, build_failure_report, failure_report_json, format_failure_report
from .wait import STATUS_CODES, JobEnded, Stop, follow_job, silence_stdout

if TYPE_CHECKING:
    from ..client import SqiClient
    from ..models import Job, Step

__all__ = ["run_watch"]

# Seconds between the watch's idle callbacks, so a trailing progress read runs
# close to when it is due.
_IDLE_INTERVAL = 0.5

# The least time, in seconds, between two progress reads, and from a burst's
# last task update to the trailing read.
_READ_INTERVAL = 2.0

# A task status not worth a line: the worker has the task but has not started it.
_ASSIGNED = "assigned"

_RUNNING = "running"


def _utcnow() -> datetime:
    return datetime.now(timezone.utc)


def run_watch(
    client: SqiClient,
    job_id: str,
    *,
    timeout: float | None,
    as_json: bool,
    progress_every: int,
    out: TextIO,
    clock: Callable[[], float] = time.monotonic,
    err: TextIO | None = None,
    server: str = "the server",
    now: Callable[[], datetime] = _utcnow,
) -> ExitCode:
    """Print ``job_id``'s events to ``out`` until it ends.

    Each line is flushed as it is written. When the job ends, a failed job's
    failure summary follows its status line, exactly as ``sqi job wait``
    prints it. A watch that breaks after the job was read is restarted (see
    :func:`~sqi_client.cli.wait.follow_job`) without printing anything twice.

    Args:
        client: The client to watch the job with.
        job_id: The job to watch.
        timeout: Seconds to watch before giving up; ``None`` watches until the
            job ends.
        as_json: Write one JSON object per line instead of text.
        progress_every: Print a step's progress each time it reaches a new
            multiple of this many percent; 0 prints none.
        out: Where the event lines go.
        clock: The monotonic clock the progress reads are timed with.
        err: Where error messages go (default :data:`sys.stderr`).
        server: The server's URL, used in error messages.
        now: The current UTC time, stamped on progress lines.

    Returns:
        The exit code for the outcome; 0 if ``out``'s reader went away.
    """
    errors = sys.stderr if err is None else err
    printer = _Printer(
        client,
        job_id,
        as_json=as_json,
        progress_every=progress_every,
        out=out,
        clock=clock,
        now=now,
    )
    try:
        final = follow_job(
            client,
            job_id,
            timeout=timeout,
            server=server,
            tasks=True,
            on_event=printer.on_event,
            on_idle=printer.on_idle if progress_every > 0 else None,
            idle_interval=_IDLE_INTERVAL,
        )
        code = STATUS_CODES[final.status]
        if code is ExitCode.FAILED:
            printer.failure_report(final, errors)
    except Stop as exc:
        print(f"sqi: {exc.message}", file=errors)
        return exc.code
    except BrokenPipeError:
        silence_stdout()
        return ExitCode.COMPLETED
    return code


class _Printer:
    """Turns watch events into lines, printing each job, task and milestone once."""

    def __init__(
        self,
        client: SqiClient,
        job_id: str,
        *,
        as_json: bool,
        progress_every: int,
        out: TextIO,
        clock: Callable[[], float],
        now: Callable[[], datetime],
    ) -> None:
        self._client = client
        self._job_id = job_id
        self._as_json = as_json
        self._tracking = progress_every > 0
        self._milestones = StepMilestones(progress_every)
        self._out = out
        self._clock = clock
        self._now = now
        # The last status printed for the job and for each task. A restarted
        # watch yields the current state again; these keep it from reprinting.
        self._job_status: str | None = None
        self._task_status: dict[str, str] = {}
        # Each task's name, for an update that carries none (a progress snapshot).
        self._task_names: dict[str, str] = {}
        # Clock times of the last progress read and the last task update, and
        # whether a task update since the last read still needs one.
        self._read_at: float | None = None
        self._task_at = 0.0
        self._pending = False

    def on_event(self, event: JobWatchEvent) -> None:
        """Print what ``event`` changed and read progress when it is due."""
        if isinstance(event, JobStatusEvent):
            self._on_job(event)
        else:
            self._on_task(event)

    def on_idle(self) -> None:
        """Make the trailing progress read once a burst of task updates is over."""
        now = self._clock()
        if (
            self._pending
            and now - self._task_at >= _READ_INTERVAL
            and (self._read_at is None or now - self._read_at >= _READ_INTERVAL)
        ):
            self._end_if_ended(self._read_progress())

    def failure_report(self, final: JobStatusEvent, errors: TextIO) -> None:
        """Print the failed job's failure summary."""
        report = FailureReport(failed=[], more=0)
        try:
            report = build_failure_report(self._client, self._job_id)
        except SqiError as exc:
            print(f"sqi: cannot read the failed tasks of job {self._job_id}: {exc}", file=errors)
        if self._as_json:
            self._emit_json("failure_report", final.at, failure_report_json(report))
        else:
            for line in format_failure_report(report):
                self._emit(line)

    def _on_job(self, event: JobStatusEvent) -> None:
        ended = event.status in STATUS_CODES
        if ended and self._pending:
            self._read_progress()  # a burst's last milestone, before the final line
        if event.status != self._job_status:
            self._job_status = event.status
            if self._as_json:
                self._emit_json(
                    "job",
                    event.at,
                    {"job_id": event.job_id, "status": event.status, "name": event.name},
                )
            else:
                self._emit(f"{_stamp(event.at)} job {event.status}")
        if self._tracking and not ended and self._read_at is None:
            # Where each step stands when the watch starts.
            self._end_if_ended(self._read_progress())

    def _on_task(self, event: TaskStatusEvent) -> None:
        if event.name:
            self._task_names[event.task_id] = event.name
        previous = self._task_status.get(event.task_id)
        if previous is None and _is_snapshot(event):
            # A task already running when the watch started: where it stands,
            # not a change.
            self._task_status[event.task_id] = event.status
        elif event.status != _ASSIGNED and event.status != previous:
            self._task_status[event.task_id] = event.status
            self._print_task(event)
        if not self._tracking:
            return
        self._task_at = self._clock()
        if self._read_at is None or self._task_at - self._read_at >= _READ_INTERVAL:
            self._end_if_ended(self._read_progress())
        else:
            self._pending = True

    def _print_task(self, event: TaskStatusEvent) -> None:
        reason = self._failure_reason(event.task_id) if event.status == "failed" else None
        name = event.name or self._task_names.get(event.task_id) or event.task_id
        if self._as_json:
            fields = {
                "task_id": event.task_id,
                "name": name,
                "status": event.status,
                "worker_id": event.worker_id,
                "reason": reason,
            }
            self._emit_json("task", event.at, fields)
            return
        line = f"{_stamp(event.at)} task {name} {event.status}"
        if event.worker_id:
            line += f" on {event.worker_id}"
        if reason:
            line += f": {reason}"
        self._emit(line)

    def _failure_reason(self, task_id: str) -> str | None:
        try:
            return self._client.get_task(task_id).failure_reason or None
        except SqiError:
            return None  # the line is still worth printing without it

    def _read_progress(self) -> Job:
        """Read the job, print the milestones it reached, and return it.

        A read that fails leaves a read due, so the restarted watch makes it
        (no sooner than the throttle allows) and a burst's last milestone is
        not lost.
        """
        self._pending = False
        self._read_at = self._clock()
        try:
            job = self._client.get_job(self._job_id)
        except Exception:
            self._pending = True
            raise
        for step, percent in self._milestones.update(job.steps or []):
            self._print_progress(step, percent)
        return job

    def _end_if_ended(self, job: Job) -> None:
        """End the watch when a progress read finds the job ended.

        The job's own push can be lost (the server drops pushes to a client
        that falls behind); the read is as good a word on it.
        """
        status = job.status.value
        if status in STATUS_CODES:
            raise JobEnded(
                JobStatusEvent(job_id=job.id, name=job.name, status=status, at=job.updated_at)
            )

    def _print_progress(self, step: Step, percent: int) -> None:
        at = self._now()
        if self._as_json:
            fields = {"step_id": step.id, "step": step.name, "percent": percent}
            self._emit_json("progress", at, fields)
        else:
            self._emit(f"{_stamp(at)} progress {step.name} {percent}%")

    def _emit_json(self, kind: str, at: datetime, fields: dict[str, Any]) -> None:
        self._emit(json.dumps({"kind": kind, "at": _stamp(at), **fields}))

    def _emit(self, line: str) -> None:
        print(line, file=self._out)
        self._out.flush()


def _is_snapshot(event: TaskStatusEvent) -> bool:
    """Whether ``event`` is a progress snapshot: ``running`` with no name.

    A snapshot may carry no progress (a task that reported only a status
    text). A task's start can carry progress too, but it names the task.
    """
    return event.status == _RUNNING and not event.name


def _stamp(at: datetime) -> str:
    """Format ``at`` in UTC to the second, e.g. ``2026-12-09T14:02:11Z``."""
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
