# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for ``SqiClient.watch_job`` and the event-based ``wait_for_job``.

REST is mocked with ``respx``; the WebSocket side is an in-process
``websockets`` server (``run_ws_server`` from ``test_events``) whose handler
acknowledges subscriptions and pushes what each test needs.
"""

from __future__ import annotations

import contextlib
import json
import socket
import threading
import time
from collections.abc import Callable, Iterator
from datetime import datetime, timezone
from typing import Any

import httpx
import pytest
import respx
from websockets.http11 import Request, Response
from websockets.sync.server import ServerConnection

from sqi_client import JobStatusEvent, TaskStatusEvent
from sqi_client.client import SqiClient
from sqi_client.errors import (
    NotFoundError,
    SqiAuthError,
    SqiConnectionError,
    SqiSubscriptionError,
    SqiTimeoutError,
)
from sqi_client.events import Event
from sqi_client.models import JobStatus
from sqi_client.watch import REMOVED, TERMINAL_JOB_STATUSES
from tests.conftest import BASE_URL, ClientFactory, problem_response
from tests.test_events import Handler, _ack, _push, run_ws_server

_UPDATED = "2026-12-09T14:02:11Z"


def _job(status: str, job_id: str = "j1", updated_at: str = _UPDATED) -> dict[str, Any]:
    return {
        "id": job_id,
        "farm_id": "farm-1",
        "queue_id": "queue-1",
        "name": "My Job",
        "owner": "alice",
        "submitter": "",
        "priority": 50,
        "status": status,
        "template_format": "yaml",
        "created_at": "2026-12-09T14:00:00Z",
        "updated_at": updated_at,
    }


def _job_push(
    status: str,
    seq: int,
    change: str = "",
    job_id: str = "j1",
    at: str = "2026-12-09T14:05:00Z",
) -> str:
    payload: dict[str, Any] = {
        "job_id": job_id,
        "name": "My Job",
        "owner": "alice",
        "queue_id": "queue-1",
        "status": status,
        "updated_at": at,
    }
    if change:
        payload["change"] = change
    return _push(f"jobs/{job_id}", seq, **payload)


def _serve(
    after_subscribed: Callable[[ServerConnection], None] | None = None,
    *,
    subscriptions: int = 1,
    refuse: str = "",
    seen: list[str] | None = None,
) -> Handler:
    """A handler that acks each subscribe, then runs ``after_subscribed`` once.

    ``refuse`` makes every ack carry that error instead. The connection stays
    open until the client closes it.
    """

    def handler(ws: ServerConnection) -> None:
        acked = 0
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] != "subscribe":
                continue
            if seen is not None:
                seen.append(frame["subject"])
            ws.send(_ack(frame["seq"], refuse))
            acked += 1
            if acked == subscriptions and after_subscribed is not None:
                after_subscribed(ws)

    return handler


@contextlib.contextmanager
def _client(base: str) -> Iterator[SqiClient]:
    client = SqiClient(base, max_attempts=1, retry_backoff=0.0, retry_jitter=False)
    try:
        yield client
    finally:
        client.close()


def _rest(router: respx.MockRouter, base: str, *responses: httpx.Response) -> respx.Route:
    """Mock ``GET /jobs/j1`` to return ``responses`` in turn (the last repeats)."""
    queue = list(responses)

    def respond(request: httpx.Request) -> httpx.Response:
        return queue.pop(0) if len(queue) > 1 else queue[0]

    return router.get(f"{base}/api/v1/jobs/j1").mock(side_effect=respond)


def _ok(status: str, updated_at: str = _UPDATED) -> httpx.Response:
    return httpx.Response(200, json=_job(status, updated_at=updated_at))


def _closed_port_base() -> str:
    """An http base URL on a localhost port nothing listens on."""
    with socket.socket() as sock:
        sock.bind(("localhost", 0))
        port = sock.getsockname()[1]
    return f"http://localhost:{port}"


def _statuses(events: list[Any]) -> list[str]:
    return [e.status for e in events]


# ── watch_job ───────────────────────────────────────────────────────


def test_terminal_constants() -> None:
    assert frozenset({"completed", "failed", "canceled"}) == TERMINAL_JOB_STATUSES
    assert REMOVED == "removed"


def test_watch_job_already_terminal_returns_at_once() -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("failed"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert events == [
        JobStatusEvent(
            job_id="j1",
            name="My Job",
            status="failed",
            at=datetime(2026, 12, 9, 14, 2, 11, tzinfo=timezone.utc),
        )
    ]
    assert route.call_count == 1


def test_watch_job_terminal_via_push() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("completed", 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert all(isinstance(e, JobStatusEvent) for e in events)
    assert events[-1].at == datetime(2026, 12, 9, 14, 5, tzinfo=timezone.utc)


def test_watch_job_skips_estimate_and_note_changes() -> None:
    def after(ws: ServerConnection) -> None:
        # Not transitions: the status they carry must not be yielded.
        ws.send(_job_push("paused", 1, change="estimate"))
        ws.send(_job_push("paused", 2, change="note"))
        ws.send(_job_push("completed", 3))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]


def test_watch_job_refetches_after_reconnect() -> None:
    connections = {"n": 0}
    lock = threading.Lock()

    def handler(ws: ServerConnection) -> None:
        with lock:
            connections["n"] += 1
            n = connections["n"]
        if n == 1:
            # Ack, then drop the connection: the terminal push is never sent.
            for raw in ws:
                frame = json.loads(raw)
                if frame["type"] == "subscribe":
                    ws.send(_ack(frame["seq"]))
                    return
        _serve()(ws)

    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("completed"))
        events = list(client.watch_job("j1", timeout=10.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 2
    assert connections["n"] == 2


def test_watch_job_reconnect_with_unchanged_status_yields_nothing_new() -> None:
    connections = {"n": 0}
    lock = threading.Lock()

    def handler(ws: ServerConnection) -> None:
        with lock:
            connections["n"] += 1
            n = connections["n"]
        if n == 1:
            for raw in ws:
                frame = json.loads(raw)
                if frame["type"] == "subscribe":
                    ws.send(_ack(frame["seq"]))
                    return

        def after(conn: ServerConnection) -> None:
            conn.send(_job_push("completed", 1))

        _serve(after)(ws)

    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        # Still running when refetched after the reconnect: nothing to yield.
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=10.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 2


def test_watch_job_removed_raises_not_found() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push(REMOVED, 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        events: list[Any] = []
        with pytest.raises(NotFoundError) as info:
            events.extend(client.watch_job("j1", timeout=5.0))

    assert info.value.status == 404
    assert _statuses(events) == ["running"]


def test_watch_job_404_raises_not_found() -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, problem_response(404, detail="job not found"))
        with pytest.raises(NotFoundError):
            list(client.watch_job("j1", timeout=5.0))


def test_watch_job_timeout_raises() -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        started = time.monotonic()
        with pytest.raises(SqiTimeoutError):
            list(client.watch_job("j1", timeout=0.3))
        elapsed = time.monotonic() - started

    assert 0.25 <= elapsed < 3.0


def test_watch_job_confirms_over_rest_when_job_events_go_quiet() -> None:
    # The terminal push is lost (the server never sends it): REST ends the watch.
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("failed", "2026-12-09T14:09:58Z"))
        started = time.monotonic()
        events = list(client.watch_job("j1", timeout=10.0, confirm_interval=0.3))
        elapsed = time.monotonic() - started

    assert _statuses(events) == ["running", "failed"]
    assert route.call_count == 2
    assert 0.25 <= elapsed < 3.0


class _BusyTaskStream:
    """An event stream whose job's task pushes never stop: it is never quiet."""

    reconnecting = False

    def __init__(self) -> None:
        self.seq = 0

    def connect(self) -> None:
        pass

    def subscribe_and_wait(self, subject: str, *, timeout: float) -> None:
        pass

    def next_event(self, timeout: float | None = None) -> Event:
        self.seq += 1
        time.sleep(0.01)
        payload = {
            "job_id": "j1",
            "task_id": f"t{self.seq}",
            "name": f"Render[Frame={self.seq}]",
            "status": "failed",
            "updated_at": "2026-12-09T14:05:00Z",
        }
        return Event(subject="jobs/j1/tasks", seq=self.seq, payload=payload)

    def close(self) -> None:
        pass


def test_watch_job_confirms_while_task_pushes_keep_arriving(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    # A mass failure: task pushes stream in, and the job's own push was dropped.
    stream = _BusyTaskStream()
    with respx.mock() as router, _client(BASE_URL) as client:
        monkeypatch.setattr(client, "events", lambda **kwargs: stream)
        route = _rest(router, BASE_URL, _ok("running"), _ok("failed", "2026-12-09T14:09:58Z"))
        started = time.monotonic()
        events = list(client.watch_job("j1", tasks=True, timeout=10.0, confirm_interval=0.3))
        elapsed = time.monotonic() - started

    jobs = [e for e in events if isinstance(e, JobStatusEvent)]
    assert _statuses(jobs) == ["running", "failed"]
    assert any(isinstance(e, TaskStatusEvent) for e in events)
    assert route.call_count == 2
    assert elapsed < 3.0


def test_wait_for_job_confirms_a_lost_terminal_push() -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"), _ok("completed", "2026-12-09T14:09:58Z"))
        original = client.watch_job

        def watch_job(job_id: str, **kwargs: Any) -> Any:
            return original(job_id, **kwargs, confirm_interval=0.3)

        client.watch_job = watch_job  # type: ignore[method-assign]
        job = client.wait_for_job("j1", timeout=10.0)

    assert job.status is JobStatus.COMPLETED


def test_watch_job_idle_running_job_reads_once_per_confirm_interval() -> None:
    interval = 0.2
    reads: list[float] = []

    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:

        def respond(request: httpx.Request) -> httpx.Response:
            reads.append(time.monotonic())
            # Counted, not timed: the fourth read ends the watch.
            return _ok("completed" if len(reads) == 4 else "running")

        router.get(f"{base}/api/v1/jobs/j1").mock(side_effect=respond)
        events = list(client.watch_job("j1", timeout=30.0, confirm_interval=interval))

    assert _statuses(events) == ["running", "completed"]
    gaps = [b - a for a, b in zip(reads, reads[1:])]
    # One read per quiet interval, never more often (a little slack for the
    # time a read takes between the stamp here and the watch's own).
    assert len(gaps) == 3
    assert all(gap >= interval - 0.05 for gap in gaps), gaps


def _outage(
    up_after: float | None,
) -> tuple[Handler, Callable[[ServerConnection, Request], Response | None]]:
    """The first connection is acked, then dropped: the server goes down.

    Upgrades are refused with 503 until ``up_after`` seconds after the first
    connection (``None``: for good); after that, subscriptions are acked.
    """
    state: dict[str, float] = {}

    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        if "down_at" not in state:
            state["down_at"] = time.monotonic()
            return None
        if up_after is None or time.monotonic() < state["down_at"] + up_after:
            return ws.respond(503, "restarting\n")
        return None

    def handler(ws: ServerConnection) -> None:
        if state.get("served"):
            _serve()(ws)
            return
        state["served"] = 1.0
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                return

    return handler, process_request


def test_watch_job_rides_out_an_outage_longer_than_confirm_interval() -> None:
    handler, process_request = _outage(up_after=None)
    with (
        run_ws_server(handler, process_request) as base,
        respx.mock() as router,
        _client(base) as client,
    ):
        calls = {"n": 0}

        def respond(request: httpx.Request) -> httpx.Response:
            calls["n"] += 1
            if calls["n"] == 1:
                return _ok("running")
            raise httpx.ConnectError("connection refused")

        router.get(f"{base}/api/v1/jobs/j1").mock(side_effect=respond)
        started = time.monotonic()
        with pytest.raises(SqiTimeoutError):
            list(client.watch_job("j1", timeout=2.0, confirm_interval=0.3))
        elapsed = time.monotonic() - started

    assert elapsed >= 1.9
    # No confirmation read while the stream was reconnecting.
    assert calls["n"] == 1


def test_watch_job_outage_ends_once_the_server_is_back() -> None:
    handler, process_request = _outage(up_after=1.0)
    with (
        run_ws_server(handler, process_request) as base,
        respx.mock() as router,
        _client(base) as client,
    ):
        route = _rest(router, base, _ok("running"), _ok("failed", "2026-12-09T14:09:58Z"))
        events = list(client.watch_job("j1", timeout=20.0, confirm_interval=0.3))

    assert _statuses(events) == ["running", "failed"]
    # The first read, then the read after the reconnect.
    assert route.call_count == 2


def _connect_error(request: httpx.Request) -> httpx.Response:
    raise httpx.ConnectError("connection refused")


@pytest.mark.parametrize(
    "failure",
    [
        lambda request: problem_response(503, detail="leader changing"),
        lambda request: problem_response(429, detail="slow down"),
        _connect_error,
    ],
    ids=["503", "429", "connect-error"],
)
def test_watch_job_failed_confirmation_read_tries_again_next_interval(
    failure: Callable[[httpx.Request], httpx.Response],
) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        answers: list[Callable[[httpx.Request], httpx.Response]] = [
            lambda request: _ok("running"),
            failure,
            lambda request: _ok("completed", "2026-12-09T14:09:58Z"),
        ]
        reads: list[float] = []

        def respond(request: httpx.Request) -> httpx.Response:
            reads.append(time.monotonic())
            answer = answers.pop(0) if len(answers) > 1 else answers[0]
            return answer(request)

        router.get(f"{base}/api/v1/jobs/j1").mock(side_effect=respond)
        events = list(client.watch_job("j1", timeout=10.0, confirm_interval=0.3))

    assert _statuses(events) == ["running", "completed"]
    assert len(reads) == 3
    # The failed read is tried again an interval later, not at once.
    assert reads[2] - reads[1] >= 0.25


@pytest.mark.parametrize(
    ("status", "error"), [(404, NotFoundError), (401, SqiAuthError)], ids=["404", "401"]
)
def test_watch_job_confirmation_read_refusal_raises(status: int, error: type[Exception]) -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"), problem_response(status, detail="no"))
        with pytest.raises(error):
            list(client.watch_job("j1", timeout=10.0, confirm_interval=0.3))


def test_watch_job_job_events_postpone_the_confirmation() -> None:
    def after(ws: ServerConnection) -> None:
        for seq in range(1, 6):
            time.sleep(0.1)
            ws.send(_job_push("running", seq, change="estimate"))
        ws.send(_job_push("completed", 6))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=10.0, confirm_interval=0.3))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 1


@pytest.mark.parametrize("value", [0.0, -1.0])
def test_watch_job_confirm_interval_must_be_positive(value: float) -> None:
    with _client(BASE_URL) as client, pytest.raises(ValueError, match="confirm_interval"):
        list(client.watch_job("j1", confirm_interval=value))


def test_watch_job_tasks_yields_task_events() -> None:
    seen: list[str] = []

    def after(ws: ServerConnection) -> None:
        tasks = "jobs/j1/tasks"
        ws.send(
            _push(
                tasks,
                1,
                job_id="j1",
                task_id="t1",
                name="Render[Frame=1]",
                status="running",
                worker_id="w1",
                progress=40,
                updated_at="2026-12-09T14:02:12Z",
            )
        )
        ws.send(
            _push(
                tasks,
                2,
                job_id="j1",
                task_id="t1",
                name="Render[Frame=1]",
                status="succeeded",
                updated_at="2026-12-09T14:02:40Z",
            )
        )
        ws.send(_job_push("completed", 1))

    handler = _serve(after, subscriptions=2, seen=seen)
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", tasks=True, timeout=5.0))

    assert seen == ["jobs/j1", "jobs/j1/tasks"]
    assert [type(e) for e in events] == [
        JobStatusEvent,
        TaskStatusEvent,
        TaskStatusEvent,
        JobStatusEvent,
    ]
    assert events[1] == TaskStatusEvent(
        job_id="j1",
        task_id="t1",
        name="Render[Frame=1]",
        status="running",
        worker_id="w1",
        progress=40,
        at=datetime(2026, 12, 9, 14, 2, 12, tzinfo=timezone.utc),
    )
    assert events[2] == TaskStatusEvent(
        job_id="j1",
        task_id="t1",
        name="Render[Frame=1]",
        status="succeeded",
        worker_id=None,
        progress=None,
        at=datetime(2026, 12, 9, 14, 2, 40, tzinfo=timezone.utc),
    )
    assert events[3].status == "completed"


def test_watch_job_without_tasks_subscribes_to_job_only() -> None:
    seen: list[str] = []
    with run_ws_server(_serve(seen=seen)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("completed"))
        list(client.watch_job("j1", timeout=5.0))

    assert seen == ["jobs/j1"]


def test_watch_job_on_idle_called_when_quiet() -> None:
    calls: list[float] = []

    def after(ws: ServerConnection) -> None:
        time.sleep(0.35)
        ws.send(_job_push("completed", 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        events = list(
            client.watch_job(
                "j1",
                timeout=5.0,
                idle_interval=0.1,
                on_idle=lambda: calls.append(time.monotonic()),
            )
        )

    assert _statuses(events) == ["running", "completed"]
    assert len(calls) >= 2


def test_watch_job_refused_subscription_raises() -> None:
    handler = _serve(refuse="forbidden: not your job")
    with (
        run_ws_server(handler) as base,
        respx.mock(assert_all_called=False) as router,
        _client(base) as client,
    ):
        route = _rest(router, base, _ok("running"))
        with pytest.raises(SqiSubscriptionError) as info:
            list(client.watch_job("j1", timeout=5.0))

    assert info.value.reason == "forbidden: not your job"
    assert route.call_count == 0


def test_watch_job_first_connection_failure_raises_connection_error() -> None:
    with _client(_closed_port_base()) as client, pytest.raises(SqiConnectionError):
        list(client.watch_job("j1", timeout=5.0))


@pytest.mark.parametrize("status", [401, 403])
def test_watch_job_upgrade_refused_raises_auth_error(status: int) -> None:
    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        return ws.respond(status, "credential refused\n")

    server = run_ws_server(_serve(), process_request)
    with server as base, _client(base) as client, pytest.raises(SqiAuthError) as info:
        list(client.watch_job("j1", timeout=5.0))

    assert info.value.status == status


# ── wait_for_job ────────────────────────────────────────────────────


def test_wait_for_job_uses_events_when_available() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("completed", 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("completed"))
        # A long poll interval: a polling wait would take 60 s to see the end.
        job = client.wait_for_job("j1", poll_interval=60.0, timeout=10.0)

    assert job.status is JobStatus.COMPLETED
    # The read after subscribing, and the final one: no polling.
    assert route.call_count == 2


def test_wait_for_job_falls_back_to_polling_when_ws_refused() -> None:
    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        return ws.respond(502, "no upgrade here\n")

    server = run_ws_server(_serve(), process_request)
    with server as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("completed"))
        job = client.wait_for_job("j1", poll_interval=0.01, timeout=10.0)

    assert job.status is JobStatus.COMPLETED
    assert route.call_count == 2


def test_wait_for_job_falls_back_to_polling_when_first_connection_fails() -> None:
    base = _closed_port_base()
    with respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("completed"))
        job = client.wait_for_job("j1", poll_interval=0.01, timeout=10.0)

    assert job.status is JobStatus.COMPLETED


def test_wait_for_job_falls_back_to_polling_when_subscription_refused() -> None:
    # REST decides the outcome, exactly as a polling wait would.
    handler = _serve(refuse="forbidden: not your job")
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, problem_response(404, detail="job not found"))
        with pytest.raises(NotFoundError):
            client.wait_for_job("j1", poll_interval=0.01, timeout=10.0)


@pytest.mark.parametrize("status", [401, 403])
def test_wait_for_job_falls_back_when_upgrade_forbidden(status: int) -> None:
    # A proxy refusing WebSockets: REST still works, so polling decides.
    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        return ws.respond(status, "forbidden\n")

    server = run_ws_server(_serve(), process_request)
    with server as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("completed"))
        job = client.wait_for_job("j1", poll_interval=0.01, timeout=10.0)

    assert job.status is JobStatus.COMPLETED
    assert route.call_count == 2


def test_wait_for_job_credential_refused_by_rest_raises_auth_error() -> None:
    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        return ws.respond(401, "credential refused\n")

    server = run_ws_server(_serve(), process_request)
    with server as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, problem_response(401, detail="credential refused"))
        with pytest.raises(SqiAuthError) as info:
            client.wait_for_job("j1", poll_interval=0.01, timeout=10.0)

    assert info.value.status == 401


def test_wait_for_job_removed_raises_not_found() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push(REMOVED, 1))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        with pytest.raises(NotFoundError):
            client.wait_for_job("j1", timeout=5.0)


def test_wait_for_job_times_out_on_events() -> None:
    with run_ws_server(_serve()) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        with pytest.raises(SqiTimeoutError):
            client.wait_for_job("j1", poll_interval=0.01, timeout=0.3)

    # Waited on events, not polls.
    assert route.call_count == 1


# ── Replayed history ────────────────────────────────────────────────
#
# Subscribing with since_seq=0 replays what the server still buffers for the
# subject (a ring kept for a while after its last subscriber leaves), so pushes
# older than the REST read arrive after it. They must not be taken as news.


def _replay_then(live: list[str]) -> Callable[[ServerConnection], None]:
    """Replay a run that failed before the REST read, then send ``live``."""

    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("running", 1, at="2026-12-09T14:00:00Z"))
        ws.send(_job_push("failed", 2, at="2026-12-09T14:01:00Z"))
        for frame in live:
            ws.send(frame)

    return after


def test_watch_job_ignores_replayed_pushes_older_than_rest_read() -> None:
    # The job failed, was retried, and is running again when REST is read.
    live = [_job_push("completed", 3, at="2026-12-09T14:05:00Z")]
    handler = _serve(_replay_then(live))
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    # The replayed running repeats the known status (no read); the replayed
    # failed is older than the read, so REST is asked, and says running.
    assert route.call_count == 2


def test_wait_for_job_ignores_replayed_terminal_push() -> None:
    handler = _serve(_replay_then([]))
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        # Still running: the replayed failure must not end the wait.
        with pytest.raises(SqiTimeoutError):
            client.wait_for_job("j1", poll_interval=0.01, timeout=0.5)

    # The read after subscribing, and the one confirming the replayed failure.
    assert route.call_count == 2


def test_watch_job_ignores_replayed_task_pushes_older_than_rest_read() -> None:
    def task_push(seq: int, status: str, at: str) -> str:
        return _push(
            "jobs/j1/tasks",
            seq,
            job_id="j1",
            task_id="t1",
            name="Render[Frame=1]",
            status=status,
            updated_at=at,
        )

    def after(ws: ServerConnection) -> None:
        ws.send(task_push(1, "failed", "2026-12-09T14:01:00Z"))  # replayed
        ws.send(task_push(2, "running", "2026-12-09T14:03:00Z"))  # live
        ws.send(_job_push("completed", 1, at="2026-12-09T14:05:00Z"))

    handler = _serve(after, subscriptions=2)
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", tasks=True, timeout=5.0))

    assert [(type(e).__name__, e.status) for e in events] == [
        ("JobStatusEvent", "running"),
        ("TaskStatusEvent", "running"),
        ("JobStatusEvent", "completed"),
    ]


def test_watch_job_ignores_replayed_pushes_older_than_refetch() -> None:
    connections = {"n": 0}
    lock = threading.Lock()

    def handler(ws: ServerConnection) -> None:
        with lock:
            connections["n"] += 1
            n = connections["n"]
        if n == 1:
            for raw in ws:
                frame = json.loads(raw)
                if frame["type"] == "subscribe":
                    ws.send(_ack(frame["seq"]))
                    return

        def after(conn: ServerConnection) -> None:
            # Missed while disconnected, older than the refetch: replayed.
            conn.send(_job_push("failed", 1, at="2026-12-09T14:03:00Z"))
            conn.send(_job_push("completed", 2, at="2026-12-09T14:07:00Z"))

        _serve(after)(ws)

    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        # The job failed and was retried while disconnected; the refetch
        # sees it running again, with a later updated_at.
        route = _rest(
            router,
            base,
            _ok("running"),
            _ok("running", updated_at="2026-12-09T14:06:00Z"),
        )
        events = list(client.watch_job("j1", timeout=10.0))

    assert _statuses(events) == ["running", "completed"]
    # First read, refetch after the reconnect, and the confirming read for the
    # replayed failure (which REST shows as still running).
    assert route.call_count == 3


# ── Out-of-order live pushes ────────────────────────────────────────
#
# The server can stamp a push with a time taken before a later-committed write
# (a cancel takes its time before it locks the job), so a live status change
# can look older than the state already known. It is confirmed over REST, never
# dropped.


def test_watch_job_confirms_backdated_push_after_a_later_push() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("running", 1, at="2026-12-09T14:03:00Z"))
        ws.send(_job_push("canceled", 2, at="2026-12-09T14:02:30Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("pending"), _ok("canceled"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["pending", "running", "canceled"]
    assert route.call_count == 2


def test_wait_for_job_returns_backdated_cancel() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("running", 1, at="2026-12-09T14:03:00Z"))
        ws.send(_job_push("canceled", 2, at="2026-12-09T14:02:30Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("pending"), _ok("canceled"))
        job = client.wait_for_job("j1", poll_interval=60.0, timeout=5.0)

    assert job.status is JobStatus.CANCELED
    # First read, confirming read, final read.
    assert route.call_count == 3


def test_watch_job_confirms_push_older_than_rest_read() -> None:
    def after(ws: ServerConnection) -> None:
        # Stamped before a task failure that bumped the row the read saw.
        ws.send(_job_push("canceled", 1, at="2026-12-09T14:02:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("canceled"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "canceled"]
    assert route.call_count == 2


def test_watch_job_confirming_read_404_raises_not_found() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("canceled", 1, at="2026-12-09T14:02:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"), problem_response(404, detail="job not found"))
        with pytest.raises(NotFoundError):
            list(client.watch_job("j1", timeout=5.0))


def test_watch_job_backdated_estimate_change_costs_no_read() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("paused", 1, change="estimate", at="2026-12-09T14:00:00Z"))
        ws.send(_job_push("completed", 2, at="2026-12-09T14:05:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 1


@respx.mock
def test_wait_for_job_without_websockets_polls(
    make_client: ClientFactory, no_websockets: None
) -> None:
    responses = iter([_ok("running"), _ok("completed")])
    route = respx.get(f"{BASE_URL}/api/v1/jobs/j1").mock(
        side_effect=lambda request: next(responses)
    )

    job = make_client().wait_for_job("j1", poll_interval=0.01)

    assert job.status is JobStatus.COMPLETED
    assert route.call_count == 2
