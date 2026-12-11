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
from sqi_client.models import JobStatus
from sqi_client.watch import REMOVED, TERMINAL_JOB_STATUSES, _stamp_ns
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


def _task_push(
    seq: int,
    status: str,
    at: str,
    *,
    kind: str = "status",
    task_id: str = "t1",
    name: str = "Render[Frame=1]",
) -> str:
    return _push(
        "jobs/j1/tasks",
        seq,
        job_id="j1",
        task_id=task_id,
        name=name,
        status=status,
        kind=kind,
        updated_at=at,
    )


def _overflow(subject: str) -> str:
    return json.dumps({"type": "overflow", "subject": subject, "seq": 0})


def _serve(
    after_subscribed: Callable[[ServerConnection], None] | None = None,
    *,
    subscriptions: int = 1,
    refuse: str = "",
    seen: list[str] | None = None,
    payloads: list[dict[str, Any]] | None = None,
) -> Handler:
    """A handler that acks each subscribe, then runs ``after_subscribed`` once.

    ``refuse`` makes every ack carry that error instead. ``seen`` and
    ``payloads`` collect each subscribe's subject and payload. The connection
    stays open until the client closes it.
    """

    def handler(ws: ServerConnection) -> None:
        acked = 0
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] != "subscribe":
                continue
            if seen is not None:
                seen.append(frame["subject"])
            if payloads is not None:
                payloads.append(frame["payload"])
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


def test_watch_job_skips_estimate_and_note_changes_repeating_the_status() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("running", 1, change="estimate", at="2026-12-09T14:03:00Z"))
        ws.send(_job_push("running", 2, change="note", at="2026-12-09T14:04:00Z"))
        ws.send(_job_push("completed", 3, at="2026-12-09T14:05:00Z"))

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
        route = _rest(router, base, _ok("running"))
        started = time.monotonic()
        with pytest.raises(SqiTimeoutError):
            list(client.watch_job("j1", timeout=0.3))
        elapsed = time.monotonic() - started

    assert 0.25 <= elapsed < 3.0
    # A quiet job is not read again.
    assert route.call_count == 1


@pytest.mark.parametrize("tasks", [False, True])
def test_watch_job_subscribes_live(tasks: bool) -> None:
    payloads: list[dict[str, Any]] = []
    handler = _serve(subscriptions=2 if tasks else 1, payloads=payloads)
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("completed"))
        list(client.watch_job("j1", tasks=tasks, timeout=5.0))

    # The REST read gives the current state: no replayed history is wanted.
    assert payloads == [{"live": True}] * (2 if tasks else 1)


@pytest.mark.parametrize("subject", ["jobs/j1", "jobs/j1/tasks"])
def test_watch_job_reads_once_on_overflow(subject: str) -> None:
    # The job's end was among the dropped pushes: REST has it.
    def after(ws: ServerConnection) -> None:
        ws.send(_overflow(subject))

    handler = _serve(after, subscriptions=2)
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("failed", "2026-12-09T14:09:58Z"))
        events = list(client.watch_job("j1", tasks=True, timeout=5.0))

    assert _statuses(events) == ["running", "failed"]
    assert route.call_count == 2


def test_watch_job_overflow_read_advances_known_at() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_overflow("jobs/j1"))
        # Committed before the overflow read, which already saw it.
        ws.send(_job_push("failed", 3, at="2026-12-09T14:05:00Z"))
        ws.send(_job_push("completed", 4, at="2026-12-09T14:07:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("running", "2026-12-09T14:06:00Z"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 2


def test_wait_for_job_reads_on_overflow() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_overflow("jobs/j1"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"), _ok("completed", "2026-12-09T14:09:58Z"))
        job = client.wait_for_job("j1", poll_interval=60.0, timeout=10.0)

    assert job.status is JobStatus.COMPLETED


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


def test_watch_job_rides_out_an_outage() -> None:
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
            list(client.watch_job("j1", timeout=2.0))
        elapsed = time.monotonic() - started

    assert elapsed >= 1.9
    # No read while the stream was reconnecting.
    assert calls["n"] == 1


def test_watch_job_outage_ends_once_the_server_is_back() -> None:
    handler, process_request = _outage(up_after=1.0)
    with (
        run_ws_server(handler, process_request) as base,
        respx.mock() as router,
        _client(base) as client,
    ):
        route = _rest(router, base, _ok("running"), _ok("failed", "2026-12-09T14:09:58Z"))
        events = list(client.watch_job("j1", timeout=20.0))

    assert _statuses(events) == ["running", "failed"]
    # The first read, then the read after the reconnect.
    assert route.call_count == 2


@pytest.mark.parametrize(
    ("status", "error"), [(404, NotFoundError), (401, SqiAuthError)], ids=["404", "401"]
)
def test_watch_job_overflow_read_refusal_raises(status: int, error: type[Exception]) -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_overflow("jobs/j1"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        _rest(router, base, _ok("running"), problem_response(status, detail="no"))
        with pytest.raises(error):
            list(client.watch_job("j1", timeout=10.0))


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
                kind="progress",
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
                kind="status",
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
        kind="progress",
        at=datetime(2026, 12, 9, 14, 2, 12, tzinfo=timezone.utc),
    )
    assert events[2] == TaskStatusEvent(
        job_id="j1",
        task_id="t1",
        name="Render[Frame=1]",
        status="succeeded",
        worker_id=None,
        progress=None,
        kind="status",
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


# ── Push stamps ─────────────────────────────────────────────────────
#
# Every job push carries the committed job row's updated_at, which increases
# with each write except a note edit. A job push stamped no later than the state
# already known (the last REST read or job push) tells nothing new.


@pytest.mark.parametrize("at", ["2026-12-09T14:01:00Z", _UPDATED], ids=["older", "equal"])
def test_watch_job_ignores_older_job_push_without_reading(at: str) -> None:
    def after(ws: ServerConnection) -> None:
        # Committed before the REST read, which already saw it.
        ws.send(_job_push("failed", 1, at=at))
        ws.send(_job_push("completed", 2, at="2026-12-09T14:05:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 1


def test_watch_job_ignores_job_push_older_than_a_later_push() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("running", 1, at="2026-12-09T14:03:00Z"))
        ws.send(_job_push("paused", 2, at="2026-12-09T14:02:30Z"))
        ws.send(_job_push("completed", 3, at="2026-12-09T14:04:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("pending"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["pending", "running", "completed"]
    assert route.call_count == 1


@pytest.mark.parametrize("change", ["note", "estimate"])
def test_watch_job_yields_the_status_a_change_push_carries(change: str) -> None:
    # A change push reads the committed row back: the job finished in
    # between, and that push is published before the scheduler's own push of
    # the same row, which is then no newer than the known state.
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("completed", 1, change=change, at="2026-12-09T14:05:00Z"))
        ws.send(_job_push("completed", 2, at="2026-12-09T14:05:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert events[-1].at == datetime(2026, 12, 9, 14, 5, tzinfo=timezone.utc)
    assert route.call_count == 1


def test_wait_for_job_ends_on_a_change_push_that_carries_the_end() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("failed", 1, change="note", at="2026-12-09T14:05:00Z"))
        ws.send(_job_push("failed", 2, at="2026-12-09T14:05:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("failed", "2026-12-09T14:05:00Z"))
        job = client.wait_for_job("j1", poll_interval=60.0, timeout=5.0)

    assert job.status is JobStatus.FAILED
    # The read after subscribing, and the final one.
    assert route.call_count == 2


def test_watch_job_change_push_with_a_new_status_advances_known_at() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("paused", 1, change="estimate", at="2026-12-09T14:04:00Z"))
        # The scheduler's push of the row the estimate change read back.
        ws.send(_job_push("paused", 2, at="2026-12-09T14:04:00Z"))
        ws.send(_job_push("running", 3, at="2026-12-09T14:05:00Z"))
        ws.send(_job_push("running", 4, change="note", at="2026-12-09T14:06:00Z"))
        ws.send(_job_push("completed", 5, at="2026-12-09T14:07:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "paused", "running", "completed"]
    assert route.call_count == 1


def test_watch_job_change_push_repeating_the_status_advances_known_at() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("running", 1, change="note", at="2026-12-09T14:04:00Z"))
        # Stamped no later than the note change: the known state includes it.
        ws.send(_job_push("completed", 2, at="2026-12-09T14:04:00Z"))
        ws.send(_job_push("failed", 3, at="2026-12-09T14:05:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "failed"]
    assert route.call_count == 1


@pytest.mark.parametrize("at", ["yesterday", "", None], ids=["garbled", "empty", "missing"])
def test_watch_job_reads_once_on_an_unreadable_push_stamp(at: str | None) -> None:
    def after(ws: ServerConnection) -> None:
        payload: dict[str, Any] = {"job_id": "j1", "name": "My Job", "status": "running"}
        if at is not None:
            payload["updated_at"] = at
        ws.send(_push("jobs/j1", 1, **payload))
        # Later than the read the unreadable push caused, so news, however far
        # the client's clock runs ahead of the server's.
        ws.send(_job_push("completed", 2, at="2026-12-09T14:05:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("running", "2026-12-09T14:03:00Z"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 2


def test_watch_job_yields_the_status_read_after_an_unreadable_push_stamp() -> None:
    def after(ws: ServerConnection) -> None:
        # The push's status is not trusted without a stamp; the read's is.
        ws.send(_push("jobs/j1", 1, job_id="j1", status="failed", updated_at="soon"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"), _ok("completed", "2026-12-09T14:05:00Z"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert events[-1].at == datetime(2026, 12, 9, 14, 5, tzinfo=timezone.utc)
    assert route.call_count == 2


def test_watch_job_yields_push_one_nanosecond_newer() -> None:
    # The server bumps a write that would not be later by 1 ns; its wire form
    # trims trailing zeros, so the two stamps differ in length too.
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("completed", 1, at="2026-12-09T14:02:11.12345679Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running", "2026-12-09T14:02:11.123456789Z"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 1


def test_watch_job_ignores_push_equal_at_nanosecond_precision() -> None:
    def after(ws: ServerConnection) -> None:
        # The same instant as the read, written with its trailing zero.
        ws.send(_job_push("failed", 1, at="2026-12-09T14:02:11.123456780Z"))
        ws.send(_job_push("completed", 2, at="2026-12-09T14:02:11.123456781Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running", "2026-12-09T14:02:11.12345678Z"))
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 1


def test_watch_job_overflow_read_stamp_has_nanosecond_precision() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_overflow("jobs/j1"))
        ws.send(_job_push("failed", 1, at="2026-12-09T14:06:00.000000001Z"))
        ws.send(_job_push("completed", 2, at="2026-12-09T14:06:00.000000003Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(
            router, base, _ok("running"), _ok("running", "2026-12-09T14:06:00.000000002Z")
        )
        events = list(client.watch_job("j1", timeout=5.0))

    assert _statuses(events) == ["running", "completed"]
    assert route.call_count == 2


@pytest.mark.parametrize(
    ("text", "expected"),
    [
        ("1970-01-01T00:00:00Z", 0),
        ("1970-01-01T00:00:01.5Z", 1_500_000_000),
        ("1970-01-01T00:00:00.000000001Z", 1),
        ("1970-01-01T00:00:00.123456789z", 123_456_789),
        ("1970-01-01T01:00:00.000000007+01:00", 7),
        ("1969-12-31T23:59:59.999999999Z", -1),
    ],
)
def test_stamp_ns(text: str, expected: int) -> None:
    assert _stamp_ns(text) == expected


@pytest.mark.parametrize("value", [None, 5, "", "yesterday"])
def test_stamp_ns_unusable(value: Any) -> None:
    assert _stamp_ns(value) is None


def test_wait_for_job_ignores_older_terminal_push() -> None:
    def after(ws: ServerConnection) -> None:
        ws.send(_job_push("failed", 1, at="2026-12-09T14:01:00Z"))

    with run_ws_server(_serve(after)) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        # Still running: the older failure must not end the wait.
        with pytest.raises(SqiTimeoutError):
            client.wait_for_job("j1", poll_interval=0.01, timeout=0.5)

    assert route.call_count == 1


def test_watch_job_yields_task_push_stamped_before_read() -> None:
    def after(ws: ServerConnection) -> None:
        # Task and job pushes travel on different subjects: a task update
        # stamped before the job read can arrive after it, and is still news.
        ws.send(_task_push(1, "failed", "2026-12-09T14:01:00Z"))
        ws.send(_task_push(2, "running", "2026-12-09T14:03:00Z", task_id="t2"))
        ws.send(_job_push("completed", 1, at="2026-12-09T14:05:00Z"))

    handler = _serve(after, subscriptions=2)
    with run_ws_server(handler) as base, respx.mock() as router, _client(base) as client:
        route = _rest(router, base, _ok("running"))
        events = list(client.watch_job("j1", tasks=True, timeout=5.0))

    assert [(type(e).__name__, e.status) for e in events] == [
        ("JobStatusEvent", "running"),
        ("TaskStatusEvent", "failed"),
        ("TaskStatusEvent", "running"),
        ("JobStatusEvent", "completed"),
    ]
    assert route.call_count == 1


def test_watch_job_ignores_pushes_older_than_refetch() -> None:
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
            # Committed before the refetch, which already saw it.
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
    # The first read and the refetch after the reconnect.
    assert route.call_count == 2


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
