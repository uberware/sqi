# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for ``sqi job wait``, driven through :func:`sqi_client.cli.main`.

REST is mocked with ``respx`` and the WebSocket side is the in-process server
from ``test_events``. Each test passes ``main`` its own environment, whose
``SQI_SUBMITTER_SETTINGS`` points into ``tmp_path``, so nothing reads the real
home directory or environment.
"""

from __future__ import annotations

import io
import json
from collections.abc import Iterator
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import httpx
import pytest
import respx
from websockets.http11 import Request, Response
from websockets.sync.server import ServerConnection

from sqi_client.cli import ExitCode, main
from sqi_client.client import SqiClient
from sqi_client.errors import ServerError, SqiConnectionError
from sqi_client.events import _WS_EXTRA_HINT
from sqi_client.watch import JobStatusEvent, JobWatchEvent
from tests.conftest import problem_response
from tests.test_events import run_ws_server
from tests.test_watch import _closed_port_base, _job, _job_push, _overflow, _serve

_AT = datetime(2026, 12, 9, 14, 5, tzinfo=timezone.utc)


def _environ(tmp_path: Path, **extra: str) -> dict[str, str]:
    return {"SQI_SUBMITTER_SETTINGS": str(tmp_path / "submitter.json"), **extra}


def _run(
    capsys: pytest.CaptureFixture[str], argv: list[str], environ: dict[str, str]
) -> tuple[int, list[str], str]:
    code = main(argv, environ=environ)
    captured = capsys.readouterr()
    return code, captured.out.splitlines(), captured.err


def _job_ok(base: str, router: respx.MockRouter, *statuses: str) -> respx.Route:
    queue = [httpx.Response(200, json=_job(s)) for s in statuses]

    def respond(request: httpx.Request) -> httpx.Response:
        return queue.pop(0) if len(queue) > 1 else queue[0]

    return router.get(f"{base}/api/v1/jobs/j1").mock(side_effect=respond)


def _mock_failure(
    base: str, router: respx.MockRouter, log: str = "rendering\nError: out of memory"
) -> None:
    task = {
        "id": "t1",
        "job_id": "j1",
        "step_id": "s1",
        "name": "Render[Frame=1]",
        "status": "failed",
        "created_at": "2026-12-09T14:00:00Z",
        "updated_at": "2026-12-09T14:05:00Z",
        "failure_reason": "exit status 1",
    }
    router.get(f"{base}/api/v1/jobs/j1/tasks").mock(
        return_value=httpx.Response(
            200, json={"items": [task], "total": 1, "limit": 10, "offset": 0}
        )
    )
    router.get(f"{base}/api/v1/tasks/t1/attempts").mock(
        return_value=httpx.Response(
            200,
            json={
                "items": [
                    {
                        "attempt_number": 1,
                        "status": "failed",
                        "started_at": "2026-12-09T14:01:00Z",
                        "worker_id": "render-03",
                    }
                ]
            },
        )
    )
    router.get(f"{base}/api/v1/tasks/t1/logs").mock(
        return_value=httpx.Response(
            200,
            json={
                "items": [
                    {
                        "id": "c1",
                        "task_id": "t1",
                        "attempt_id": "a1",
                        "seq_num": 1,
                        "nats_seq": 1,
                        "stream": "stdout",
                        "data": log,
                        "at": "2026-12-09T14:04:00Z",
                        "received_at": "2026-12-09T14:04:00Z",
                    }
                ],
                "after_nats_seq": 1,
                "limit": 200,
            },
        )
    )


def test_wait_completed_exits_0(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("completed", 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router:
        _job_ok(base, router, "running")
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.COMPLETED
    assert int(ExitCode.COMPLETED) == 0
    assert out == ["job j1 completed (My Job)"]
    assert err == ""


def test_wait_failed_exits_1_with_summary(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "failed")
        _mock_failure(base, router)
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.FAILED
    assert int(ExitCode.FAILED) == 1
    assert out == [
        "job j1 failed (My Job)",
        "task Render[Frame=1] (t1) attempt 1 on render-03 failed: exit status 1",
        "  last 2 log lines of attempt 1:",
        "    rendering",
        "    Error: out of memory",
    ]
    assert err == ""


def test_wait_failed_summary_error_still_exits_1(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "failed")
        router.get(f"{base}/api/v1/jobs/j1/tasks").mock(
            return_value=problem_response(500, detail="store unavailable")
        )
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.FAILED
    assert out == ["job j1 failed (My Job)"]
    assert err.startswith("sqi: cannot read the failed tasks of job j1:")
    assert err.count("\n") == 1


def test_wait_canceled_exits_3(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("canceled", 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router:
        _job_ok(base, router, "pending")
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.CANCELED
    assert int(ExitCode.CANCELED) == 3
    assert out == ["job j1 canceled (My Job)"]
    assert err == ""


def test_wait_ends_on_the_read_after_an_overflow(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    def after(ws: ServerConnection) -> None:
        # The job's end was among the pushes the server dropped.
        ws.send(_overflow("jobs/j1"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router:
        route = _job_ok(base, router, "running", "completed")
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.COMPLETED
    assert out == ["job j1 completed (My Job)"]
    assert err == ""
    assert route.call_count == 2


def test_wait_unknown_job_exits_4(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        router.get(f"{base}/api/v1/jobs/j1").mock(
            return_value=problem_response(404, detail="job not found")
        )
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.NOT_FOUND
    assert int(ExitCode.NOT_FOUND) == 4
    assert out == []
    assert err == "sqi: job j1 not found: job not found\n"


def test_wait_deleted_job_exits_4(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("removed", 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router:
        _job_ok(base, router, "running")
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.NOT_FOUND
    assert out == []
    assert err == "sqi: job j1 not found: job j1 was deleted\n"


def test_wait_forbidden_job_exits_4(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve(refuse="forbidden: not your job")) as base:
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.NOT_FOUND
    assert out == []
    assert err == "sqi: job j1 not found or not visible: forbidden: not your job\n"


def test_wait_other_subscription_refusal_exits_6(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    with run_ws_server(_serve(refuse="failed to resolve job")) as base:
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.CANNOT_START
    assert int(ExitCode.CANNOT_START) == 6
    assert out == []
    assert err == "sqi: cannot watch job j1: failed to resolve job\n"


def test_wait_timeout_exits_5(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "running")
        code, out, err = _run(
            capsys,
            ["job", "wait", "--server", base, "--timeout", "0.3", "j1"],
            _environ(tmp_path),
        )

    assert code == ExitCode.TIMEOUT
    assert int(ExitCode.TIMEOUT) == 5
    assert out == []
    assert err == "sqi: job j1 did not end within 0.3s\n"


def test_wait_first_connection_fails_exits_6(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    base = _closed_port_base()
    code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err.startswith(f"sqi: cannot connect to {base}: ")
    assert err.count("\n") == 1


@pytest.mark.parametrize("status", [401, 403])
def test_wait_auth_refused_exits_6(
    status: int, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        return ws.respond(status, "credential refused\n")

    with run_ws_server(_serve(), process_request) as base:
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err.startswith(f"sqi: {base} refused the credential: [HTTP {status}]")
    assert err.count("\n") == 1


def test_wait_rest_auth_refused_exits_6(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        router.get(f"{base}/api/v1/jobs/j1").mock(
            return_value=problem_response(401, detail="invalid API key")
        )
        code, out, err = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err == f"sqi: {base} refused the credential: [HTTP 401] invalid API key\n"


@pytest.mark.usefixtures("no_websockets")
def test_wait_without_websockets_exits_6_with_hint(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    code, out, err = _run(
        capsys, ["job", "wait", "--server", "http://sqi.test", "j1"], _environ(tmp_path)
    )

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err == f"sqi: {_WS_EXTRA_HINT}\n"


def test_wait_json_shape(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "failed")
        _mock_failure(base, router)
        code, out, err = _run(
            capsys, ["job", "wait", "--server", base, "--json", "j1"], _environ(tmp_path)
        )

    assert code == ExitCode.FAILED
    assert len(out) == 1
    assert json.loads(out[0]) == {
        "job": {"id": "j1", "name": "My Job", "status": "failed"},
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
    }
    assert err == ""


def test_wait_json_completed_has_no_failed_tasks(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "completed")
        code, out, _ = _run(
            capsys, ["job", "wait", "--server", base, "--json", "j1"], _environ(tmp_path)
        )

    assert code == ExitCode.COMPLETED
    assert [json.loads(line) for line in out] == [
        {
            "job": {"id": "j1", "name": "My Job", "status": "completed"},
            "failed_tasks": [],
            "more_failed_tasks": 0,
        }
    ]


def test_wait_sends_the_settings_credential(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    settings = tmp_path / "submitter.json"
    settings.write_text('{"api_key": "from-file"}', encoding="utf-8")
    upgrades: list[str | None] = []

    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        upgrades.append(request.headers.get("Authorization"))
        return None

    with run_ws_server(_serve(), process_request) as base, respx.mock() as router:
        route = _job_ok(base, router, "completed")
        code, _, _ = _run(capsys, ["job", "wait", "--server", base, "j1"], _environ(tmp_path))

    assert code == ExitCode.COMPLETED
    assert route.calls.last.request.headers["Authorization"] == "Bearer from-file"
    assert upgrades == ["Bearer from-file"]


def test_wait_server_from_environment(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "completed")
        code, out, _ = _run(capsys, ["job", "wait", "j1"], _environ(tmp_path, SQI_SERVER_URL=base))

    assert code == ExitCode.COMPLETED
    assert out == ["job j1 completed (My Job)"]


def test_wait_keeps_waiting_after_a_rest_failure_mid_wait(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    calls: list[float | None] = []
    sleeps: list[float] = []

    def watch_job(
        self: SqiClient, job_id: str, *, timeout: float | None = None, **_: Any
    ) -> Iterator[JobWatchEvent]:
        calls.append(timeout)
        if len(calls) == 1:
            yield JobStatusEvent(job_id=job_id, name="My Job", status="running", at=_AT)
            raise SqiConnectionError("connection reset")
        if len(calls) == 2:
            yield JobStatusEvent(job_id=job_id, name="My Job", status="running", at=_AT)
            raise ServerError(status=503, detail="not the leader")
        yield JobStatusEvent(job_id=job_id, name="My Job", status="completed", at=_AT)

    monkeypatch.setattr(SqiClient, "watch_job", watch_job)
    monkeypatch.setattr("sqi_client.cli.wait.time.sleep", sleeps.append)

    code, out, err = _run(
        capsys, ["job", "wait", "--server", "http://sqi.test", "j1"], _environ(tmp_path)
    )

    assert code == ExitCode.COMPLETED
    assert out == ["job j1 completed (My Job)"]
    assert err == ""
    assert calls == [None, None, None]
    assert len(sleeps) == 2


def test_wait_connection_failure_before_any_event_exits_6(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    def watch_job(self: SqiClient, job_id: str, **_: Any) -> Iterator[JobWatchEvent]:
        raise SqiConnectionError("connection refused")
        yield  # pragma: no cover - makes this a generator

    monkeypatch.setattr(SqiClient, "watch_job", watch_job)
    code, out, err = _run(
        capsys, ["job", "wait", "--server", "http://sqi.test", "j1"], _environ(tmp_path)
    )

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err == "sqi: cannot connect to http://sqi.test: connection refused\n"


def test_keyboard_interrupt_exits_130_quietly(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    def watch_job(self: SqiClient, job_id: str, **_: Any) -> Iterator[JobWatchEvent]:
        raise KeyboardInterrupt
        yield  # pragma: no cover - makes this a generator

    monkeypatch.setattr(SqiClient, "watch_job", watch_job)
    code, out, err = _run(
        capsys, ["job", "wait", "--server", "http://sqi.test", "j1"], _environ(tmp_path)
    )

    assert code == 130
    assert out == []
    assert "Traceback" not in err
    assert err == "sqi: interrupted\n"


@pytest.mark.parametrize(
    "argv",
    [
        [],
        ["job"],
        ["job", "wait"],
        ["job", "wait", "--timeout", "0", "j1"],
        ["job", "wait", "--timeout", "-1", "j1"],
        ["job", "wait", "--timeout", "soon", "j1"],
        ["job", "wait", "--timeout", "nan", "j1"],
        ["job", "wait", "--timeout", "inf", "j1"],
        ["job", "wait", "--bogus", "j1"],
    ],
    ids=["none", "job-only", "no-id", "zero", "negative", "word", "nan", "inf", "unknown-flag"],
)
def test_usage_error_exits_2(
    argv: list[str], tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    code, out, err = _run(capsys, argv, _environ(tmp_path))

    assert code == ExitCode.USAGE
    assert int(ExitCode.USAGE) == 2
    assert out == []
    assert "usage:" in err


def test_help_exits_0(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    code, out, _ = _run(capsys, ["job", "wait", "--help"], _environ(tmp_path))

    assert code == 0
    text = "\n".join(out)
    for option in ("--server", "--timeout", "--json", "job_id"):
        assert option in text


# ── failures outside the watch ──────────────────────────────────────


@pytest.mark.parametrize("command", ["wait", "watch"])
def test_malformed_server_url_exits_6(
    command: str, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    code, out, err = _run(
        capsys, ["job", command, "--server", "http://[::1", "j1"], _environ(tmp_path)
    )

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err.startswith("sqi: invalid server URL 'http://[::1': ")
    assert err.count("\n") == 1


def test_malformed_server_url_from_the_environment_exits_6(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    environ = _environ(tmp_path, SQI_SERVER_URL="http://[::1")
    code, out, err = _run(capsys, ["job", "wait", "j1"], environ)

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err.startswith("sqi: invalid server URL 'http://[::1': ")


def test_unexpected_error_exits_6_with_one_line(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    def explode(*args: Any, **kwargs: Any) -> ExitCode:
        raise RuntimeError("boom")

    monkeypatch.setattr("sqi_client.cli.wait.run_wait", explode)
    code, out, err = _run(
        capsys, ["job", "wait", "--server", "http://sqi.test", "j1"], _environ(tmp_path)
    )

    assert code == ExitCode.CANNOT_START
    assert out == []
    assert err == "sqi: unexpected error: RuntimeError: boom\n"


def test_text_outside_the_output_encoding_is_replaced(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # Windows with stdout piped: the locale code page, strictly.
    stdout_bytes, stderr_bytes = io.BytesIO(), io.BytesIO()
    stdout = io.TextIOWrapper(stdout_bytes, encoding="cp1252", errors="strict")
    stderr = io.TextIOWrapper(stderr_bytes, encoding="cp1252", errors="strict")
    monkeypatch.setattr("sys.stdout", stdout)
    monkeypatch.setattr("sys.stderr", stderr)
    with run_ws_server(_serve()) as base, respx.mock() as router:
        _job_ok(base, router, "failed")
        _mock_failure(base, router, log="progress \u2588\u2588\u2588\n\u6e32\u67d3 failed")
        code = main(["job", "wait", "--server", base, "j1"], environ=_environ(tmp_path))
    stdout.flush()
    stderr.flush()

    assert code == ExitCode.FAILED
    lines = stdout_bytes.getvalue().decode("cp1252").splitlines()
    assert lines[0] == "job j1 failed (My Job)"
    assert lines[-2:] == ["    progress ???", "    ?? failed"]
    assert stdout.encoding == "cp1252"
    assert (stdout.errors, stderr.errors) == ("replace", "replace")
    assert stderr_bytes.getvalue() == b""
