# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for ``sqi job watch``.

Most tests replace ``SqiClient.watch_job`` with a script of events, run against
a fake clock that the script advances, so the refetch throttle and the
trailing refetch are exact. REST is mocked with ``respx``. One test drives the
command through the in-process WebSocket server from ``test_events``.
"""

from __future__ import annotations

import io
import json
import os
import time
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Union

import httpx
import pytest
import respx
from websockets.sync.server import ServerConnection

from sqi_client.cli import ExitCode, main
from sqi_client.cli.watch import run_watch
from sqi_client.client import SqiClient
from sqi_client.errors import SqiConnectionError, SqiError
from sqi_client.watch import JobStatusEvent, JobWatchEvent, TaskStatusEvent
from tests.cli.test_wait import _environ, _mock_failure
from tests.conftest import problem_response
from tests.test_events import _push, run_ws_server
from tests.test_watch import _job, _job_push, _serve

_BASE = "http://sqi.test"
_WALL = datetime(2026, 12, 9, 14, 2, 11, tzinfo=timezone.utc)


@pytest.fixture(autouse=True)
def _no_ambient_credential(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("SQI_TOKEN", raising=False)
    monkeypatch.delenv("SQI_API_KEY", raising=False)


# ── the scripted watch ──────────────────────────────────────────────


class _Clock:
    """A monotonic clock the script advances; ``wall`` is the matching UTC time."""

    def __init__(self) -> None:
        self.t = 0.0

    def __call__(self) -> float:
        return self.t

    def wall(self) -> datetime:
        return _WALL + timedelta(seconds=self.t)


@dataclass(frozen=True)
class _Advance:
    """Let ``seconds`` pass while events keep arriving (no idle callback)."""

    seconds: float


@dataclass(frozen=True)
class _Idle:
    """Let ``seconds`` pass with no event, calling ``on_idle`` each idle interval."""

    seconds: float


@dataclass(frozen=True)
class _Raise:
    """End the watch with ``error``."""

    error: Exception


_Step = Union[JobWatchEvent, _Advance, _Idle, _Raise, Callable[[], None]]


@dataclass
class _Watches:
    """The arguments of each ``watch_job`` call the command made."""

    tasks: list[bool] = field(default_factory=list)
    idle_intervals: list[float] = field(default_factory=list)


def _script(monkeypatch: pytest.MonkeyPatch, clock: _Clock, *scripts: list[_Step]) -> _Watches:
    """Replace ``watch_job``: its n-th call plays ``scripts[n]``."""
    remaining = list(scripts)
    calls = _Watches()

    def watch_job(
        self: SqiClient,
        job_id: str,
        *,
        tasks: bool = False,
        timeout: float | None = None,
        ping_interval: float = 60.0,
        on_idle: Callable[[], None] | None = None,
        idle_interval: float = 1.0,
    ) -> Iterator[JobWatchEvent]:
        calls.tasks.append(tasks)
        calls.idle_intervals.append(idle_interval)
        for step in remaining.pop(0):
            if isinstance(step, (JobStatusEvent, TaskStatusEvent)):
                yield step
            elif isinstance(step, _Advance):
                clock.t += step.seconds
            elif isinstance(step, _Idle):
                end = clock.t + step.seconds
                while clock.t + idle_interval <= end:
                    clock.t += idle_interval
                    if on_idle is not None:
                        on_idle()
                clock.t = end
            elif isinstance(step, _Raise):
                raise step.error
            else:
                step()

    monkeypatch.setattr(SqiClient, "watch_job", watch_job)
    monkeypatch.setattr("sqi_client.cli.wait.time.sleep", lambda seconds: None)
    return calls


def _job_event(status: str, at: str = "2026-12-09T14:02:11Z") -> JobStatusEvent:
    return JobStatusEvent(job_id="j1", name="My Job", status=status, at=_parse(at))


def _task(
    status: str,
    at: str,
    *,
    worker: str | None = "render-03",
    progress: int | None = None,
    task_id: str = "t1",
    name: str = "Render[Frame=1]",
) -> TaskStatusEvent:
    return TaskStatusEvent(
        job_id="j1",
        task_id=task_id,
        name=name,
        status=status,
        worker_id=worker,
        progress=progress,
        at=_parse(at),
    )


def _parse(text: str) -> datetime:
    return datetime.strptime(text, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)


# ── the mocked REST side ────────────────────────────────────────────


class _Farm:
    """``GET /jobs/j1``, answering with the job's current per-step progress."""

    def __init__(self, router: respx.MockRouter, clock: _Clock, **progress: float | None) -> None:
        self.progress: dict[str, float | None] = dict(progress)
        self.status = "running"
        self.fetched_at: list[float] = []
        self._clock = clock
        self._fail_next = False
        router.get(f"{_BASE}/api/v1/jobs/j1").mock(side_effect=self._respond)

    def set(self, **progress: float | None) -> Callable[[], None]:
        """A script step that changes the progress the next read returns."""
        return lambda: self.progress.update(progress)

    def end(self, status: str) -> Callable[[], None]:
        """A script step that changes the job status the next read returns."""
        return lambda: setattr(self, "status", status)

    def fail_next(self) -> Callable[[], None]:
        """A script step that makes the next read answer HTTP 500."""
        return lambda: setattr(self, "_fail_next", True)

    def _respond(self, request: httpx.Request) -> httpx.Response:
        self.fetched_at.append(self._clock.t)
        if self._fail_next:
            self._fail_next = False
            return problem_response(500, detail="store unavailable")
        body = _job(self.status, updated_at=self._clock.wall().strftime("%Y-%m-%dT%H:%M:%SZ"))
        body["steps"] = [
            {
                "id": f"s-{name.lower()}",
                "name": name,
                "step_order": order,
                "status": "running",
                "created_at": "2026-12-09T14:00:00Z",
                "updated_at": "2026-12-09T14:00:00Z",
                "progress_percent": percent,
            }
            for order, (name, percent) in enumerate(self.progress.items())
        ]
        return httpx.Response(200, json=body)


def _mock_task(router: respx.MockRouter, reason: str = "exit status 1") -> respx.Route:
    return router.get(f"{_BASE}/api/v1/tasks/t1").mock(
        return_value=httpx.Response(
            200,
            json={
                "id": "t1",
                "job_id": "j1",
                "step_id": "s-render",
                "name": "Render[Frame=1]",
                "status": "failed",
                "created_at": "2026-12-09T14:00:00Z",
                "updated_at": "2026-12-09T14:05:02Z",
                "failure_reason": reason,
            },
        )
    )


def _watch(
    clock: _Clock,
    *,
    progress_every: int = 10,
    as_json: bool = False,
    timeout: float | None = None,
) -> tuple[ExitCode, list[str], str]:
    out, err = io.StringIO(), io.StringIO()
    client = SqiClient(_BASE, max_attempts=1, retry_backoff=0.0, retry_jitter=False)
    try:
        code = run_watch(
            client,
            "j1",
            timeout=timeout,
            as_json=as_json,
            progress_every=progress_every,
            out=out,
            err=err,
            server=_BASE,
            clock=clock,
            now=clock.wall,
        )
    finally:
        client.close()
    return code, out.getvalue().splitlines(), err.getvalue()


# ── tests ───────────────────────────────────────────────────────────


def test_watch_prints_job_task_and_progress_lines(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock() as router:
        farm = _Farm(router, clock, Render=0.0)
        calls = _script(
            monkeypatch,
            clock,
            [
                _job_event("running", "2026-12-09T14:02:11Z"),
                _Advance(1.0),
                farm.set(Render=50.0),
                _task("assigned", "2026-12-09T14:02:12Z"),
                _task("running", "2026-12-09T14:02:12Z"),
                _Idle(2.5),
                farm.set(Render=100.0),
                _task("succeeded", "2026-12-09T14:02:14Z"),
                _Advance(0.5),
                _job_event("completed", "2026-12-09T14:02:15Z"),
            ],
        )
        code, out, err = _watch(clock)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:12Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:02:14Z progress Render 50%",
        "2026-12-09T14:02:14Z task Render[Frame=1] succeeded on render-03",
        "2026-12-09T14:02:15Z progress Render 100%",
        "2026-12-09T14:02:15Z job completed",
    ]
    assert err == ""
    # The first read; the trailing read 2 s after the running event (at 3 s);
    # and the read still pending from the succeeded event, made before the
    # job's final line so the step's last milestone is not lost.
    assert farm.fetched_at == [0.0, 3.0, 4.0]
    assert calls.tasks == [True]
    assert calls.idle_intervals == [0.5]


def test_watch_skips_assigned_and_progress_only_pushes(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock(assert_all_called=False) as router:
        farm = _Farm(router, clock, Render=50.0)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _task("assigned", "2026-12-09T14:02:12Z"),
                _task("running", "2026-12-09T14:02:13Z"),
                _task("running", "2026-12-09T14:02:15Z", progress=10),
                _task("running", "2026-12-09T14:02:17Z", progress=20),
                _task("succeeded", "2026-12-09T14:02:19Z"),
                _task("ready", "2026-12-09T14:02:20Z", worker=None, task_id="t2", name="Comp"),
                _job_event("completed", "2026-12-09T14:02:21Z"),
            ],
        )
        code, out, _ = _watch(clock, progress_every=0)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:13Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:02:19Z task Render[Frame=1] succeeded on render-03",
        "2026-12-09T14:02:20Z task Comp ready",
        "2026-12-09T14:02:21Z job completed",
    ]
    # --progress-every 0 never reads the job for progress.
    assert farm.fetched_at == []


def test_watch_failed_prints_reason_and_report_exits_1(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock() as router:
        _Farm(router, clock, Render=None)
        task_route = _mock_task(router)
        _mock_failure(_BASE, router)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _task("running", "2026-12-09T14:02:12Z"),
                _task("failed", "2026-12-09T14:05:02Z"),
                _job_event("failed", "2026-12-09T14:09:58Z"),
            ],
        )
        code, out, err = _watch(clock)

    assert code == ExitCode.FAILED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:12Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:05:02Z task Render[Frame=1] failed on render-03: exit status 1",
        "2026-12-09T14:09:58Z job failed",
        "task Render[Frame=1] (t1) attempt 1 on render-03 failed: exit status 1",
        "  last 2 log lines of attempt 1:",
        "    rendering",
        "    Error: out of memory",
    ]
    assert err == ""
    # The reason is read for the failed task only.
    assert task_route.call_count == 1


def test_watch_failed_summary_error_still_exits_1(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock() as router:
        router.get(f"{_BASE}/api/v1/jobs/j1/tasks").mock(
            return_value=problem_response(500, detail="store unavailable")
        )
        _script(monkeypatch, clock, [_job_event("failed", "2026-12-09T14:09:58Z")])
        code, out, err = _watch(clock, as_json=True)

    assert code == ExitCode.FAILED
    assert [json.loads(line)["kind"] for line in out] == ["job", "failure_report"]
    assert json.loads(out[1])["failed_tasks"] == []
    assert err.startswith("sqi: cannot read the failed tasks of job j1:")
    assert err.count("\n") == 1


def test_watch_failed_task_reason_unreadable_prints_the_line_without_it(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    with respx.mock() as router:
        _Farm(router, clock, Render=None)
        router.get(f"{_BASE}/api/v1/tasks/t1").mock(return_value=httpx.Response(404))
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _task("failed", "2026-12-09T14:05:02Z"),
                _job_event("canceled", "2026-12-09T14:09:58Z"),
            ],
        )
        code, out, _ = _watch(clock)

    assert code == ExitCode.CANCELED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:05:02Z task Render[Frame=1] failed on render-03",
        "2026-12-09T14:09:58Z job canceled",
    ]


def test_watch_refetch_throttled_to_2s(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    burst: list[_Step] = []
    for frame in range(10):  # ten task events within 1.125 s
        burst.append(_task("running", "2026-12-09T14:02:21Z", task_id=f"t{frame}"))
        burst.append(_Advance(0.125))
    with respx.mock() as router:
        farm = _Farm(router, clock, Render=None)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(10.0),
                *burst,
                _Idle(5.0),
                _job_event("completed", "2026-12-09T14:02:40Z"),
            ],
        )
        code, _, _ = _watch(clock)

    assert code == ExitCode.COMPLETED
    # The first read, one at the burst's first event, one 2 s after its last
    # (the last event at 11.125 s; idle calls every 0.5 s after it).
    assert farm.fetched_at == [0.0, 10.0, 13.25]


def test_watch_trailing_refetch_catches_last_milestone(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock() as router:
        farm = _Farm(router, clock, Render=0.0)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(5.0),
                farm.set(Render=40.0),
                _task("running", "2026-12-09T14:02:16Z"),
                farm.set(Render=60.0),
                _Advance(0.5),
                _task("succeeded", "2026-12-09T14:02:17Z"),
                _Idle(3.0),
                farm.set(Render=70.0),  # never read: no task event after it
                _Idle(10.0),
                _job_event("canceled", "2026-12-09T14:03:00Z"),
            ],
        )
        code, out, _ = _watch(clock)

    assert code == ExitCode.CANCELED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:16Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:02:16Z progress Render 40%",
        "2026-12-09T14:02:17Z task Render[Frame=1] succeeded on render-03",
        "2026-12-09T14:02:18Z progress Render 60%",
        "2026-12-09T14:03:00Z job canceled",
    ]
    assert farm.fetched_at == [0.0, 5.0, 7.5]


def test_watch_initial_reading_prints_where_each_step_stands(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    with respx.mock() as router:
        _Farm(router, clock, Sim=100.0, Render=47.5, Comp=None)
        _script(
            monkeypatch,
            clock,
            [_job_event("running"), _job_event("completed", "2026-12-09T14:30:00Z")],
        )
        code, out, _ = _watch(clock, progress_every=20)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:11Z progress Sim 100%",
        "2026-12-09T14:02:11Z progress Render 40%",
        "2026-12-09T14:30:00Z job completed",
    ]


def test_watch_already_ended_job_prints_only_its_status(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock(assert_all_called=False) as router:
        farm = _Farm(router, clock, Render=100.0)
        _script(monkeypatch, clock, [_job_event("completed")])
        code, out, _ = _watch(clock)

    assert code == ExitCode.COMPLETED
    assert out == ["2026-12-09T14:02:11Z job completed"]
    assert farm.fetched_at == []


def test_watch_restart_prints_nothing_twice(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock() as router:
        _Farm(router, clock, Render=30.0)
        calls = _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(3.0),
                _task("running", "2026-12-09T14:02:14Z"),
                _Raise(SqiConnectionError("connection reset")),
            ],
            [
                _job_event("running"),
                _Advance(3.0),
                _task("running", "2026-12-09T14:02:14Z"),
                _job_event("completed", "2026-12-09T14:02:30Z"),
            ],
        )
        code, out, err = _watch(clock)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:11Z progress Render 30%",
        "2026-12-09T14:02:14Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:02:30Z job completed",
    ]
    assert err == ""
    assert len(calls.tasks) == 2


def test_watch_refetch_not_found_exits_4(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    with respx.mock() as router:
        router.get(f"{_BASE}/api/v1/jobs/j1").mock(return_value=httpx.Response(404))
        _script(monkeypatch, clock, [_job_event("running")])
        code, out, err = _watch(clock)

    assert code == ExitCode.NOT_FOUND
    assert out == ["2026-12-09T14:02:11Z job running"]
    assert err.startswith("sqi: job j1 not found")


def test_watch_json_lines_shape(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock() as router:
        _Farm(router, clock, Render=25.0)
        _mock_task(router)
        _mock_failure(_BASE, router)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(3.0),
                _task("failed", "2026-12-09T14:05:02Z"),
                _job_event("failed", "2026-12-09T14:09:58Z"),
            ],
        )
        code, out, err = _watch(clock, as_json=True)

    assert code == ExitCode.FAILED
    assert err == ""
    assert [json.loads(line) for line in out] == [
        {
            "kind": "job",
            "at": "2026-12-09T14:02:11Z",
            "job_id": "j1",
            "status": "running",
            "name": "My Job",
        },
        {
            "kind": "progress",
            "at": "2026-12-09T14:02:11Z",
            "step_id": "s-render",
            "step": "Render",
            "percent": 20,
        },
        {
            "kind": "task",
            "at": "2026-12-09T14:05:02Z",
            "task_id": "t1",
            "name": "Render[Frame=1]",
            "status": "failed",
            "worker_id": "render-03",
            "reason": "exit status 1",
        },
        {
            "kind": "job",
            "at": "2026-12-09T14:09:58Z",
            "job_id": "j1",
            "status": "failed",
            "name": "My Job",
        },
        {
            "kind": "failure_report",
            "at": "2026-12-09T14:09:58Z",
            "failed_tasks": [
                {
                    "task_id": "t1",
                    "name": "Render[Frame=1]",
                    "attempt": 1,
                    "worker_id": "render-03",
                    "reason": "exit status 1",
                    "log_tail": ["rendering", "Error: out of memory"],
                }
            ],
            "more_failed_tasks": 0,
        },
    ]


def test_watch_json_task_without_worker_or_reason(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock():
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _task("ready", "2026-12-09T14:02:12Z", worker=None),
                _job_event("completed", "2026-12-09T14:02:13Z"),
            ],
        )
        _, out, _ = _watch(clock, as_json=True, progress_every=0)

    assert json.loads(out[1]) == {
        "kind": "task",
        "at": "2026-12-09T14:02:12Z",
        "task_id": "t1",
        "name": "Render[Frame=1]",
        "status": "ready",
        "worker_id": None,
        "reason": None,
    }


def test_watch_snapshot_of_a_task_already_running_prints_nothing(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    with respx.mock(assert_all_called=False):
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                # Progress snapshots carry no name: a baseline, not a change.
                _task("running", "2026-12-09T14:02:12Z", progress=40, name=""),
                _task("running", "2026-12-09T14:02:14Z", progress=60, name=""),
                _task("succeeded", "2026-12-09T14:02:16Z"),
                # A task that reported only a status text: no progress either.
                _task("running", "2026-12-09T14:02:16Z", name="", task_id="t2"),
                _job_event("completed", "2026-12-09T14:02:17Z"),
            ],
        )
        code, out, _ = _watch(clock, progress_every=0)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:16Z task Render[Frame=1] succeeded on render-03",
        "2026-12-09T14:02:17Z job completed",
    ]


def test_watch_start_carrying_progress_still_prints(monkeypatch: pytest.MonkeyPatch) -> None:
    # A task's start can carry the snapshot that arrived before it; it is named.
    clock = _Clock()
    with respx.mock(assert_all_called=False):
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _task("running", "2026-12-09T14:02:12Z", progress=5),
                _job_event("completed", "2026-12-09T14:02:17Z"),
            ],
        )
        _, out, _ = _watch(clock, progress_every=0)

    assert out[1] == "2026-12-09T14:02:12Z task Render[Frame=1] running on render-03"


@pytest.mark.parametrize("as_json", [False, True])
def test_watch_nameless_task_line_falls_back_to_a_known_name_or_the_id(
    as_json: bool, monkeypatch: pytest.MonkeyPatch
) -> None:
    clock = _Clock()
    with respx.mock(assert_all_called=False):
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _task("ready", "2026-12-09T14:02:12Z", worker=None),
                _task("running", "2026-12-09T14:02:13Z", name=""),
                _task("succeeded", "2026-12-09T14:02:14Z", name="", task_id="t9"),
                _job_event("completed", "2026-12-09T14:02:17Z"),
            ],
        )
        _, out, _ = _watch(clock, progress_every=0, as_json=as_json)

    if as_json:
        assert [json.loads(line).get("name") for line in out[1:4]] == [
            "Render[Frame=1]",
            "Render[Frame=1]",
            "t9",
        ]
    else:
        assert out[2:4] == [
            "2026-12-09T14:02:13Z task Render[Frame=1] running on render-03",
            "2026-12-09T14:02:14Z task t9 succeeded on render-03",
        ]


def test_watch_progress_read_of_an_ended_job_ends_the_watch(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    # The job's terminal push was lost; the progress read sees the end.
    clock = _Clock()
    with respx.mock() as router:
        farm = _Farm(router, clock, Render=0.0)
        _mock_task(router)
        _mock_failure(_BASE, router)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(5.0),
                farm.set(Render=100.0),
                farm.end("failed"),
                _task("failed", "2026-12-09T14:02:16Z"),
                _Raise(AssertionError("the watch should have ended")),
            ],
        )
        code, out, err = _watch(clock)

    assert code == ExitCode.FAILED
    assert out[:4] == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:16Z task Render[Frame=1] failed on render-03: exit status 1",
        "2026-12-09T14:02:16Z progress Render 100%",
        "2026-12-09T14:02:16Z job failed",
    ]
    assert out[4].startswith("task Render[Frame=1] (t1) attempt 1")
    assert err == ""
    assert farm.fetched_at == [0.0, 5.0]


def test_watch_trailing_read_of_an_ended_job_ends_the_watch(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    with respx.mock() as router:
        farm = _Farm(router, clock, Render=0.0)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(0.5),
                _task("running", "2026-12-09T14:02:12Z"),
                farm.end("canceled"),
                _Idle(5.0),
                _Raise(AssertionError("the watch should have ended")),
            ],
        )
        code, out, _ = _watch(clock)

    assert code == ExitCode.CANCELED
    assert out[-1] == "2026-12-09T14:02:13Z job canceled"
    assert farm.fetched_at == [0.0, 2.5]


def test_watch_failed_progress_read_keeps_the_trailing_read(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    with respx.mock() as router:
        farm = _Farm(router, clock, Render=0.0)
        _script(
            monkeypatch,
            clock,
            [
                _job_event("running"),
                _Advance(5.0),
                farm.set(Render=40.0),
                _task("running", "2026-12-09T14:02:16Z"),
                _Advance(0.5),
                farm.set(Render=60.0),
                _task("succeeded", "2026-12-09T14:02:17Z"),
                farm.fail_next(),
                _Idle(3.0),  # the trailing read fails: the watch restarts
            ],
            [
                _job_event("running"),
                _Idle(3.0),
                _job_event("completed", "2026-12-09T14:03:00Z"),
            ],
        )
        code, out, err = _watch(clock)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:02:16Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:02:16Z progress Render 40%",
        "2026-12-09T14:02:17Z task Render[Frame=1] succeeded on render-03",
        "2026-12-09T14:02:20Z progress Render 60%",
        "2026-12-09T14:03:00Z job completed",
    ]
    assert err == ""
    # The failed trailing read at 7.5 s is made again 2 s later, not sooner.
    assert farm.fetched_at == [0.0, 5.0, 7.5, 9.5]


# ── through main ────────────────────────────────────────────────────


def _main(
    capsys: pytest.CaptureFixture[str], argv: list[str], tmp_path: Path
) -> tuple[int, list[str], str]:
    code = main(argv, environ=_environ(tmp_path))
    captured = capsys.readouterr()
    return code, captured.out.splitlines(), captured.err


@pytest.mark.parametrize("value", ["-1", "51", "ten", "2.5"])
def test_watch_progress_every_validation(
    value: str, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    code, out, err = _main(
        capsys, ["job", "watch", "--server", _BASE, "--progress-every", value, "j1"], tmp_path
    )

    assert code == ExitCode.USAGE
    assert out == []
    assert "usage:" in err
    assert "--progress-every" in err


@pytest.mark.parametrize(("value", "progress_lines"), [("0", 0), ("1", 1), ("50", 1), (None, 1)])
def test_watch_progress_every_accepted(
    value: str | None,
    progress_lines: int,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    argv = ["job", "watch", "--server", _BASE, "j1"]
    if value is not None:
        argv[2:2] = ["--progress-every", value]
    with respx.mock(assert_all_called=False) as router:
        _Farm(router, clock, Render=50.0)
        _script(monkeypatch, clock, [_job_event("running"), _job_event("completed")])
        code, out, _ = _main(capsys, argv, tmp_path)

    assert code == ExitCode.COMPLETED
    assert sum(" progress Render 50%" in line for line in out) == progress_lines


def test_watch_help_lists_its_options(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    code, out, _ = _main(capsys, ["job", "watch", "--help"], tmp_path)

    assert code == 0
    text = "\n".join(out)
    for option in ("--server", "--timeout", "--json", "--progress-every", "job_id"):
        assert option in text


def test_watch_over_the_event_stream(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    seen: list[str] = []

    def after(ws: ServerConnection) -> None:
        ws.send(
            _push(
                "jobs/j1/tasks",
                1,
                job_id="j1",
                task_id="t1",
                name="Render[Frame=1]",
                status="running",
                worker_id="render-03",
                updated_at="2026-12-09T14:03:00Z",
            )
        )
        ws.send(_job_push("completed", 2, at="2026-12-09T14:04:00Z"))

    with run_ws_server(_serve(after, subscriptions=2, seen=seen)) as base, respx.mock() as router:
        router.get(f"{base}/api/v1/jobs/j1").mock(
            return_value=httpx.Response(200, json=_job("running"))
        )
        code, out, err = _main(capsys, ["job", "watch", "--server", base, "j1"], tmp_path)

    assert code == ExitCode.COMPLETED
    assert out == [
        "2026-12-09T14:02:11Z job running",
        "2026-12-09T14:03:00Z task Render[Frame=1] running on render-03",
        "2026-12-09T14:04:00Z job completed",
    ]
    assert err == ""
    assert seen == ["jobs/j1", "jobs/j1/tasks"]


def test_watch_forbidden_job_exits_4(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve(refuse="forbidden: not your job")) as base:
        code, out, err = _main(capsys, ["job", "watch", "--server", base, "j1"], tmp_path)

    assert code == ExitCode.NOT_FOUND
    assert out == []
    assert err == "sqi: job j1 not found or not visible: forbidden: not your job\n"


# ── a closed pipe ───────────────────────────────────────────────────


class _ClosedPipe(io.StringIO):
    """A stdout whose reader has gone away; ``fileno`` is a real file."""

    def __init__(self, fd: int) -> None:
        super().__init__()
        self._fd = fd

    def write(self, text: str) -> int:
        raise BrokenPipeError(32, "Broken pipe")

    def fileno(self) -> int:
        return self._fd


@pytest.mark.parametrize("command", ["watch", "wait"])
def test_watch_broken_pipe_is_quiet(
    command: str,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = _Clock()
    target = tmp_path / "stdout"
    fd = os.open(target, os.O_WRONLY | os.O_CREAT)
    try:
        with respx.mock():
            _script(monkeypatch, clock, [_job_event("completed")])
            monkeypatch.setattr("sys.stdout", _ClosedPipe(fd))
            code = main(["job", command, "--server", _BASE, "j1"], environ=_environ(tmp_path))
        # stdout now points at the null device, so the exit-time flush is silent.
        os.write(fd, b"lost")
    finally:
        os.close(fd)

    assert code == 0
    assert capsys.readouterr().err == ""
    assert target.read_bytes() == b""


class _BufferedClosedPipe(io.StringIO):
    """A buffered stdout whose reader has gone away: the flush fails, once."""

    def __init__(self, fd: int) -> None:
        super().__init__()
        self._fd = fd
        self._broken = True

    def flush(self) -> None:
        if self._broken:
            self._broken = False
            raise BrokenPipeError(32, "Broken pipe")

    def fileno(self) -> int:
        return self._fd


def test_broken_pipe_on_help_is_quiet(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    target = tmp_path / "stdout"
    fd = os.open(target, os.O_WRONLY | os.O_CREAT)
    try:
        monkeypatch.setattr("sys.stdout", _BufferedClosedPipe(fd))
        code = main(["job", "watch", "--help"], environ=_environ(tmp_path))
        os.write(fd, b"lost")
    finally:
        os.close(fd)

    assert code == 0
    assert capsys.readouterr().err == ""
    assert target.read_bytes() == b""


def test_watch_error_before_start_exits_6(monkeypatch: pytest.MonkeyPatch) -> None:
    clock = _Clock()
    with respx.mock():
        _script(monkeypatch, clock, [_Raise(SqiError("server error frame"))])
        code, out, err = _watch(clock)

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err == "sqi: cannot watch job j1: server error frame\n"


def test_watch_timeout_exits_5(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve(subscriptions=2)) as base, respx.mock() as router:
        router.get(f"{base}/api/v1/jobs/j1").mock(
            return_value=httpx.Response(200, json=_job("running"))
        )
        code, out, err = _main(
            capsys, ["job", "watch", "--server", base, "--timeout", "0.5", "j1"], tmp_path
        )

    assert code == ExitCode.TIMEOUT
    assert out == ["2026-12-09T14:02:11Z job running"]
    assert err == "sqi: job j1 did not end within 0.5s\n"


@pytest.mark.parametrize("progress", [40, None], ids=["progress", "status-text-only"])
def test_watch_snapshot_push_without_a_name_prints_nothing(
    progress: int | None, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    def after(ws: ServerConnection) -> None:
        # The server's snapshot: no name, and no progress when the task
        # reported only a status text.
        fields: dict[str, Any] = {"progress": progress} if progress is not None else {}
        ws.send(
            _push(
                "jobs/j1/tasks",
                1,
                job_id="j1",
                task_id="t1",
                status="running",
                worker_id="render-03",
                status_text="frame 3",
                updated_at="2026-12-09T14:03:00Z",
                **fields,
            )
        )
        ws.send(_job_push("completed", 2, at="2026-12-09T14:04:00Z"))

    with run_ws_server(_serve(after, subscriptions=2)) as base, respx.mock() as router:
        router.get(f"{base}/api/v1/jobs/j1").mock(
            return_value=httpx.Response(200, json=_job("running"))
        )
        code, out, err = _main(capsys, ["job", "watch", "--server", base, "j1"], tmp_path)

    assert code == ExitCode.COMPLETED
    assert out == ["2026-12-09T14:02:11Z job running", "2026-12-09T14:04:00Z job completed"]
    assert err == ""


@pytest.mark.parametrize("progress_every", ["0", "10"])
def test_watch_lost_terminal_push_ends_on_rest_confirmation(
    progress_every: str,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    confirm = 0.5
    original = SqiClient.watch_job

    def watch_job(self: SqiClient, job_id: str, **kwargs: Any) -> Iterator[JobWatchEvent]:
        return original(self, job_id, **kwargs, confirm_interval=confirm)

    monkeypatch.setattr(SqiClient, "watch_job", watch_job)
    # The server never pushes the job's end; REST has it after the first read.
    with run_ws_server(_serve(subscriptions=2)) as base, respx.mock() as router:
        responses = [httpx.Response(200, json=_job("running"))]

        def respond(request: httpx.Request) -> httpx.Response:
            if responses:
                return responses.pop(0)
            return httpx.Response(200, json=_job("failed", updated_at="2026-12-09T14:09:58Z"))

        router.get(f"{base}/api/v1/jobs/j1").mock(side_effect=respond)
        _mock_failure(base, router)
        started = time.monotonic()
        code, out, err = _main(
            capsys,
            ["job", "watch", "--server", base, "--progress-every", progress_every, "j1"],
            tmp_path,
        )
        elapsed = time.monotonic() - started

    assert code == ExitCode.FAILED, err
    assert out[:2] == ["2026-12-09T14:02:11Z job running", "2026-12-09T14:09:58Z job failed"]
    assert out[2].startswith("task Render[Frame=1] (t1) attempt 1")
    assert err == ""
    assert elapsed < confirm + 3.0
