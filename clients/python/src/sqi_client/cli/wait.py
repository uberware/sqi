# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""``sqi job wait``: block until a job ends, then report how it ended."""

from __future__ import annotations

import json
import sys
import time
from typing import TYPE_CHECKING, TextIO

from ..errors import (
    NotFoundError,
    RateLimitError,
    ServerError,
    SqiAuthError,
    SqiConnectionError,
    SqiError,
    SqiSubscriptionError,
    SqiTimeoutError,
)
from ..watch import JobStatusEvent
from . import ExitCode
from .summary import FailureReport, build_failure_report, failure_report_json, format_failure_report

if TYPE_CHECKING:
    from ..client import SqiClient

__all__ = ["run_wait"]

# Exit code for each terminal job status.
_STATUS_CODES = {
    "completed": ExitCode.COMPLETED,
    "failed": ExitCode.FAILED,
    "canceled": ExitCode.CANCELED,
}

# Backoff, in seconds, before watching again after the watch broke mid-wait.
_RETRY_FIRST = 1.0
_RETRY_MAX = 30.0

# Failures a restarted watch can get past once the job has been read: the
# server or the network is briefly unavailable (a restart, an HA leader
# change). A request timeout is one of these; the --timeout deadline is not.
_TRANSIENT = (SqiConnectionError, SqiTimeoutError, ServerError, RateLimitError)


class _Exit(Exception):
    """Ends the wait with ``code``, after printing ``message`` to stderr."""

    def __init__(self, code: ExitCode, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


def run_wait(
    client: SqiClient,
    job_id: str,
    *,
    timeout: float | None,
    as_json: bool,
    out: TextIO,
    err: TextIO | None = None,
    server: str = "the server",
) -> ExitCode:
    """Wait for ``job_id`` to end and print the outcome.

    Prints nothing while waiting. At the end, writes the job's final status to
    ``out`` (followed, for a failed job, by the failure summary), or a one-line
    reason to ``err`` when the wait cannot end with the job's status.

    Args:
        client: The client to watch the job with.
        job_id: The job to wait for.
        timeout: Seconds to wait before giving up; ``None`` waits until the job
            ends.
        as_json: Write one JSON object instead of text lines.
        out: Where the result goes.
        err: Where error messages go (default :data:`sys.stderr`).
        server: The server's URL, used in error messages.

    Returns:
        The exit code for the outcome.
    """
    errors = sys.stderr if err is None else err
    try:
        final = _wait(client, job_id, timeout=timeout, server=server)
    except _Exit as exc:
        print(f"sqi: {exc.message}", file=errors)
        return exc.code

    code = _STATUS_CODES[final.status]
    report = FailureReport(failed=[], more=0)
    if code is ExitCode.FAILED:
        try:
            report = build_failure_report(client, job_id)
        except SqiError as exc:
            print(f"sqi: cannot read the failed tasks of job {job_id}: {exc}", file=errors)

    if as_json:
        body = {"job": {"id": final.job_id, "name": final.name, "status": final.status}}
        body.update(failure_report_json(report))
        print(json.dumps(body), file=out)
    else:
        print(f"job {final.job_id} {final.status} ({final.name})", file=out)
        for line in format_failure_report(report):
            print(line, file=out)
    out.flush()
    return code


def _wait(client: SqiClient, job_id: str, *, timeout: float | None, server: str) -> JobStatusEvent:
    """Return the job's terminal status, watching again after a transient failure.

    Raises:
        _Exit: The wait ends without a terminal status.
    """
    deadline = None if timeout is None else time.monotonic() + timeout
    started = False
    delay = _RETRY_FIRST
    while True:
        remaining = None if deadline is None else deadline - time.monotonic()
        if remaining is not None and remaining <= 0:
            raise _timed_out(job_id, timeout)
        last: JobStatusEvent | None = None
        try:
            for event in client.watch_job(job_id, timeout=remaining):
                if isinstance(event, JobStatusEvent):
                    last = event
                    started = True
                    delay = _RETRY_FIRST
        except SqiError as exc:
            # watch_job's own deadline; a request timeout is told apart by the clock.
            expired = deadline is not None and time.monotonic() >= deadline
            if isinstance(exc, SqiTimeoutError) and expired:
                raise _timed_out(job_id, timeout) from None
            fatal = _classify(exc, job_id, server=server, started=started)
            if fatal is not None:
                raise fatal from None
        except ImportError as exc:
            raise _Exit(ExitCode.CANNOT_START, str(exc)) from None
        else:
            if last is not None and last.status in _STATUS_CODES:
                return last
        # The watch broke after the job was read: back off and watch again.
        wait = delay if deadline is None else min(delay, max(0.0, deadline - time.monotonic()))
        time.sleep(wait)
        delay = min(delay * 2, _RETRY_MAX)


def _classify(exc: SqiError, job_id: str, *, server: str, started: bool) -> _Exit | None:
    """Map a watch failure to how the wait ends, or ``None`` to watch again."""
    if isinstance(exc, NotFoundError):
        return _Exit(ExitCode.NOT_FOUND, f"job {job_id} not found: {exc.detail or exc.title}")
    if isinstance(exc, SqiAuthError):
        return _Exit(ExitCode.CANNOT_START, f"{server} refused the credential: {exc}")
    if isinstance(exc, SqiSubscriptionError):
        if exc.reason.startswith("forbidden"):
            return _Exit(ExitCode.NOT_FOUND, f"job {job_id} not found or not visible: {exc.reason}")
        if started:
            return None
        return _Exit(ExitCode.CANNOT_START, f"cannot watch job {job_id}: {exc.reason}")
    if isinstance(exc, _TRANSIENT):
        if started:
            return None
        if isinstance(exc, (SqiConnectionError, SqiTimeoutError)):
            return _Exit(ExitCode.CANNOT_START, f"cannot connect to {server}: {exc}")
    return _Exit(ExitCode.CANNOT_START, f"cannot watch job {job_id}: {exc}")


def _timed_out(job_id: str, timeout: float | None) -> _Exit:
    within = f" within {timeout:g}s" if timeout is not None else ""
    return _Exit(ExitCode.TIMEOUT, f"job {job_id} did not end{within}")
