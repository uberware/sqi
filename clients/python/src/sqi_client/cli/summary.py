# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""The failure summary printed when a waited-on job fails.

Lists up to ``max_tasks`` failed tasks, each with its latest attempt, the
worker that ran it and the failure reason, and the end of the first failed
task's log. The log is read with one ``last=`` request, never a full download.
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, TextIO

from ..errors import SqiError

if TYPE_CHECKING:
    from ..client import SqiClient
    from ..models import Task, TaskAttempt

__all__ = [
    "FailedTask",
    "FailureReport",
    "build_failure_report",
    "failure_report_json",
    "format_failure_report",
    "read_failure_report",
]

# Log chunks requested for the first failed task. A chunk holds one or more
# lines, so this covers the lines kept with room to spare.
_LOG_CHUNKS = 200


@dataclass(frozen=True)
class FailedTask:
    """One failed task in a :class:`FailureReport`.

    Attributes:
        task_id: The task's ID.
        name: The task's name (e.g. ``Render[Frame=1]``).
        attempt: The latest attempt's number, when the task has one.
        worker_id: The worker that ran the latest attempt, when known.
        reason: Why the task failed, when the server recorded a reason.
        log_tail: The last lines of the latest attempt's log; empty for every
            task but the first.
    """

    task_id: str
    name: str
    attempt: int | None
    worker_id: str | None
    reason: str | None
    log_tail: list[str]


@dataclass(frozen=True)
class FailureReport:
    """The failed tasks of a job.

    Attributes:
        failed: Up to ``max_tasks`` failed tasks, in the server's order.
        more: How many failed tasks are not listed.
    """

    failed: list[FailedTask]
    more: int


def build_failure_report(
    client: SqiClient, job_id: str, *, max_tasks: int = 10, log_lines: int = 50
) -> FailureReport:
    """Read a job's failed tasks and the end of the first one's log.

    Reading a task's attempts or log is best effort: a failure there leaves
    that task's fields empty rather than losing the report.

    Raises:
        SqiError: The failed tasks could not be listed.
    """
    page = client.list_job_tasks(job_id, status="failed", limit=max_tasks)
    tasks = page.items[:max_tasks]
    failed = [
        _failed_task(client, task, log_lines=log_lines if index == 0 else 0)
        for index, task in enumerate(tasks)
    ]
    return FailureReport(failed=failed, more=max(0, page.total - len(tasks)))


def read_failure_report(client: SqiClient, job_id: str, errors: TextIO) -> FailureReport:
    """Like :func:`build_failure_report`, but an empty report when the failed
    tasks cannot be listed, with the reason written to ``errors``."""
    try:
        return build_failure_report(client, job_id)
    except SqiError as exc:
        print(f"sqi: cannot read the failed tasks of job {job_id}: {exc}", file=errors)
        return FailureReport(failed=[], more=0)


def _failed_task(client: SqiClient, task: Task, *, log_lines: int) -> FailedTask:
    latest = _latest_attempt(client, task.id)
    reason = task.failure_reason or (latest.message if latest is not None else None)
    worker = latest.worker_id if latest is not None and latest.worker_id else None
    return FailedTask(
        task_id=task.id,
        name=task.name,
        attempt=latest.attempt_number if latest is not None else None,
        worker_id=worker or task.assigned_worker_id,
        reason=reason or None,
        log_tail=_log_tail(client, task.id, log_lines) if log_lines > 0 else [],
    )


def _latest_attempt(client: SqiClient, task_id: str) -> TaskAttempt | None:
    try:
        attempts = client.list_task_attempts(task_id)
    except SqiError:
        return None
    return max(attempts, key=lambda a: a.attempt_number, default=None)


def _log_tail(client: SqiClient, task_id: str, log_lines: int) -> list[str]:
    try:
        page = client.get_task_logs(task_id, last=_LOG_CHUNKS)
    except SqiError:
        return []
    lines: list[str] = []
    for chunk in page.items:
        lines.extend(chunk.data.splitlines())
    return lines[-log_lines:]


def format_failure_report(report: FailureReport) -> list[str]:
    """Render the report as text lines (without trailing newlines)."""
    lines: list[str] = []
    for task in report.failed:
        lines.append(_task_line(task))
        if task.log_tail:
            count = len(task.log_tail)
            noun = "line" if count == 1 else "lines"
            attempt = f" of attempt {task.attempt}" if task.attempt is not None else ""
            lines.append(f"  last {count} log {noun}{attempt}:")
            lines.extend(f"    {line}" for line in task.log_tail)
    if report.more > 0:
        noun = "task" if report.more == 1 else "tasks"
        lines.append(f"… and {report.more} more failed {noun}")
    return lines


def _task_line(task: FailedTask) -> str:
    parts = [f"task {task.name} ({task.task_id})"]
    if task.attempt is not None:
        parts.append(f"attempt {task.attempt}")
    if task.worker_id:
        parts.append(f"on {task.worker_id}")
    parts.append(f"failed: {task.reason}" if task.reason else "failed")
    return " ".join(parts)


def failure_report_json(report: FailureReport) -> dict[str, Any]:
    """Return the report's ``failed_tasks`` and ``more_failed_tasks`` JSON fields."""
    return {
        "failed_tasks": [
            {
                "task_id": task.task_id,
                "name": task.name,
                "attempt": task.attempt,
                "worker_id": task.worker_id,
                "reason": task.reason,
                "log_tail": list(task.log_tail),
            }
            for task in report.failed
        ],
        "more_failed_tasks": report.more,
    }
