# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for the failure summary ``sqi job wait`` prints for a failed job."""

from __future__ import annotations

import io
import re
from typing import Any

import httpx
import respx

from sqi_client.cli.summary import (
    FailedTask,
    FailureReport,
    build_failure_report,
    failure_report_json,
    format_failure_report,
    read_failure_report,
)
from tests.conftest import BASE_URL, ClientFactory, problem_response

_API = f"{BASE_URL}/api/v1"


def _task(index: int) -> dict[str, Any]:
    return {
        "id": f"t{index}",
        "job_id": "j1",
        "step_id": "s1",
        "name": f"Render[Frame={index}]",
        "status": "failed",
        "created_at": "2026-12-09T14:00:00Z",
        "updated_at": "2026-12-09T14:05:00Z",
        "assigned_worker_id": f"stale-{index}",
        "failure_reason": f"exit status {index}",
    }


def _attempts(index: int) -> dict[str, Any]:
    return {
        "items": [
            {
                "attempt_number": 1,
                "status": "failed",
                "started_at": "2026-12-09T14:01:00Z",
                "worker_id": "render-01",
                "message": "first try",
            },
            {
                "attempt_number": 2,
                "status": "failed",
                "started_at": "2026-12-09T14:03:00Z",
                "worker_id": f"render-0{index % 10}",
                "message": "second try",
            },
        ]
    }


def _chunk(seq: int, data: str) -> dict[str, Any]:
    return {
        "id": f"c{seq}",
        "task_id": "t1",
        "attempt_id": "a2",
        "seq_num": seq,
        "nats_seq": seq,
        "stream": "stdout",
        "data": data,
        "at": "2026-12-09T14:04:00Z",
        "received_at": "2026-12-09T14:04:00Z",
    }


def _mock(
    router: respx.MockRouter,
    *,
    failed: int,
    chunks: list[str],
) -> tuple[respx.Route, respx.Route]:
    """Mock a job with ``failed`` failed tasks; return the tasks and logs routes."""

    def tasks(request: httpx.Request) -> httpx.Response:
        limit = int(request.url.params["limit"])
        offset = int(request.url.params.get("offset", "0"))
        items = [_task(i) for i in range(1 + offset, min(failed, offset + limit) + 1)]
        return httpx.Response(
            200, json={"items": items, "total": failed, "limit": limit, "offset": offset}
        )

    def attempts(request: httpx.Request) -> httpx.Response:
        match = re.search(r"/tasks/t(\d+)/attempts", request.url.path)
        assert match is not None
        return httpx.Response(200, json=_attempts(int(match.group(1))))

    tasks_route = router.get(f"{_API}/jobs/j1/tasks").mock(side_effect=tasks)
    router.get(url__regex=rf"{re.escape(_API)}/tasks/t\d+/attempts").mock(side_effect=attempts)
    items = [_chunk(i + 1, data) for i, data in enumerate(chunks)]
    logs_route = router.get(url__regex=rf"{re.escape(_API)}/tasks/t\d+/logs").mock(
        return_value=httpx.Response(
            200, json={"items": items, "after_nats_seq": len(items), "limit": 200}
        )
    )
    return tasks_route, logs_route


def test_summary_lists_at_most_10_then_more_line(make_client: ClientFactory) -> None:
    with respx.mock() as router:
        tasks_route, _ = _mock(router, failed=12, chunks=["boom"])
        report = build_failure_report(make_client(), "j1")

    assert tasks_route.calls.last.request.url.params["status"] == "failed"
    assert len(report.failed) == 10
    assert report.more == 2
    lines = format_failure_report(report)
    task_lines = [line for line in lines if line.startswith("task ")]
    assert task_lines == [
        f"task Render[Frame={i}] (t{i}) attempt 2 on render-0{i % 10} failed: exit status {i}"
        for i in range(1, 11)
    ]
    assert lines[-1] == "… and 2 more failed tasks"
    assert lines == [
        task_lines[0],
        "  last 1 log line of attempt 2:",
        "    boom",
        *task_lines[1:],
        "… and 2 more failed tasks",
    ]


def test_summary_one_more_is_singular() -> None:
    report = FailureReport(failed=[], more=1)

    assert format_failure_report(report) == ["… and 1 more failed task"]


def test_summary_log_tail_only_for_first_task(make_client: ClientFactory) -> None:
    with respx.mock() as router:
        _, logs_route = _mock(router, failed=3, chunks=["line a\nline b"])
        report = build_failure_report(make_client(), "j1")

    assert logs_route.call_count == 1
    assert logs_route.calls.last.request.url.path == "/api/v1/tasks/t1/logs"
    assert report.failed[0].log_tail == ["line a", "line b"]
    assert [task.log_tail for task in report.failed[1:]] == [[], []]
    assert report.more == 0
    assert format_failure_report(report) == [
        "task Render[Frame=1] (t1) attempt 2 on render-01 failed: exit status 1",
        "  last 2 log lines of attempt 2:",
        "    line a",
        "    line b",
        "task Render[Frame=2] (t2) attempt 2 on render-02 failed: exit status 2",
        "task Render[Frame=3] (t3) attempt 2 on render-03 failed: exit status 3",
    ]


def test_summary_trims_to_50_lines_across_chunks(make_client: ClientFactory) -> None:
    # Ten chunks of seven lines: 70 lines, of which the last 50 are kept.
    chunks = ["\n".join(f"line {c * 7 + n}" for n in range(1, 8)) for c in range(10)]
    with respx.mock() as router:
        _mock(router, failed=1, chunks=chunks)
        report = build_failure_report(make_client(), "j1")

    assert report.failed[0].log_tail == [f"line {n}" for n in range(21, 71)]
    lines = format_failure_report(report)
    assert lines[1] == "  last 50 log lines of attempt 2:"
    assert lines[2] == "    line 21"
    assert lines[-1] == "    line 70"
    assert len(lines) == 52


def test_summary_tolerates_chunks_ending_in_newlines(make_client: ClientFactory) -> None:
    with respx.mock() as router:
        _mock(router, failed=1, chunks=["one\n", "two\r\nthree\n"])
        report = build_failure_report(make_client(), "j1")

    assert report.failed[0].log_tail == ["one", "two", "three"]


def test_summary_uses_last_not_full_download(make_client: ClientFactory) -> None:
    with respx.mock() as router:
        _, logs_route = _mock(router, failed=2, chunks=["x"])
        build_failure_report(make_client(), "j1")

    assert logs_route.call_count == 1
    for call in logs_route.calls:
        assert dict(call.request.url.params) == {"last": "200"}


def test_summary_falls_back_to_attempt_message_and_task_worker(
    make_client: ClientFactory,
) -> None:
    task = _task(1)
    del task["failure_reason"]
    with respx.mock() as router:
        router.get(f"{_API}/jobs/j1/tasks").mock(
            return_value=httpx.Response(
                200, json={"items": [task], "total": 1, "limit": 10, "offset": 0}
            )
        )
        router.get(f"{_API}/tasks/t1/attempts").mock(
            return_value=httpx.Response(
                200,
                json={
                    "items": [
                        {
                            "attempt_number": 3,
                            "status": "failed",
                            "started_at": "2026-12-09T14:01:00Z",
                            "message": "worker lost",
                        }
                    ]
                },
            )
        )
        router.get(f"{_API}/tasks/t1/logs").mock(
            return_value=httpx.Response(200, json={"items": [], "after_nats_seq": 0, "limit": 0})
        )
        report = build_failure_report(make_client(), "j1")

    assert report.failed == [
        FailedTask(
            task_id="t1",
            name="Render[Frame=1]",
            attempt=3,
            worker_id="stale-1",
            reason="worker lost",
            log_tail=[],
        )
    ]
    # No log lines: no log header.
    assert format_failure_report(report) == [
        "task Render[Frame=1] (t1) attempt 3 on stale-1 failed: worker lost"
    ]


def test_summary_tolerates_attempt_and_log_errors(make_client: ClientFactory) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/jobs/j1/tasks").mock(
            return_value=httpx.Response(
                200, json={"items": [_task(1)], "total": 1, "limit": 10, "offset": 0}
            )
        )
        router.get(f"{_API}/tasks/t1/attempts").mock(
            return_value=problem_response(500, detail="store unavailable")
        )
        router.get(f"{_API}/tasks/t1/logs").mock(
            return_value=problem_response(500, detail="store unavailable")
        )
        report = build_failure_report(make_client(), "j1")

    assert report.failed == [
        FailedTask(
            task_id="t1",
            name="Render[Frame=1]",
            attempt=None,
            worker_id="stale-1",
            reason="exit status 1",
            log_tail=[],
        )
    ]


def test_summary_line_without_attempt_worker_or_reason() -> None:
    report = FailureReport(
        failed=[
            FailedTask(
                task_id="t9", name="Solo", attempt=None, worker_id=None, reason=None, log_tail=[]
            )
        ],
        more=0,
    )

    assert format_failure_report(report) == ["task Solo (t9) failed"]


def test_summary_json() -> None:
    report = FailureReport(
        failed=[
            FailedTask(
                task_id="t1",
                name="Render[Frame=1]",
                attempt=2,
                worker_id="render-01",
                reason="exit status 1",
                log_tail=["boom"],
            )
        ],
        more=4,
    )

    assert failure_report_json(report) == {
        "failed_tasks": [
            {
                "task_id": "t1",
                "name": "Render[Frame=1]",
                "attempt": 2,
                "worker_id": "render-01",
                "reason": "exit status 1",
                "log_tail": ["boom"],
            }
        ],
        "more_failed_tasks": 4,
    }


def test_read_failure_report_returns_the_report(make_client: ClientFactory) -> None:
    errors = io.StringIO()
    with respx.mock() as router:
        _mock(router, failed=1, chunks=["boom"])
        report = read_failure_report(make_client(), "j1", errors)

    assert [task.task_id for task in report.failed] == ["t1"]
    assert errors.getvalue() == ""


def test_read_failure_report_unlistable_tasks_is_empty_with_reason(
    make_client: ClientFactory,
) -> None:
    errors = io.StringIO()
    with respx.mock() as router:
        router.get(f"{_API}/jobs/j1/tasks").mock(return_value=problem_response(500, detail="boom"))
        report = read_failure_report(make_client(), "j1", errors)

    assert report == FailureReport(failed=[], more=0)
    assert errors.getvalue().startswith("sqi: cannot read the failed tasks of job j1: ")
