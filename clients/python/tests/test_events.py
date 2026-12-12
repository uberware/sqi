# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for the optional WebSocket event stream.

The lazy-import tests simulate the ``ws`` extra being absent by
nulling ``websockets`` in ``sys.modules``. The protocol tests run an
in-process ``websockets`` server in a background thread and drive the real
client against it.
"""

from __future__ import annotations

import contextlib
import json
import threading
import time
import types
from collections.abc import Callable, Iterator
from typing import Any, Optional

import pytest
from websockets.http11 import Request, Response
from websockets.sync.server import ServerConnection, serve

from sqi_client import events as events_module
from sqi_client.client import SqiClient
from sqi_client.errors import SqiAuthError, SqiConnectionError, SqiError, SqiSubscriptionError
from sqi_client.events import Event, SqiEventStream

# ── In-process fake WebSocket server ──────────────────────────────────────────

Handler = Callable[[ServerConnection], None]
ProcessRequest = Callable[[ServerConnection, Request], Optional[Response]]


@contextlib.contextmanager
def run_ws_server(handler: Handler, process_request: ProcessRequest | None = None) -> Iterator[str]:
    """Run ``handler`` as a websockets server, yielding the base http(s) URL.

    The yielded URL is the http base (e.g. ``http://localhost:54321``) so a
    SqiClient built from it derives the matching ``ws://…/api/v1/ws`` endpoint.
    ``process_request``, when given, can refuse an upgrade by returning a
    response.
    """
    server = serve(handler, "localhost", 0, process_request=process_request)
    host, port = server.socket.getsockname()[:2]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://{host}:{port}"
    finally:
        server.shutdown()
        thread.join(timeout=2)


@contextlib.contextmanager
def connected_stream(handler: Handler, **kwargs: Any) -> Iterator[SqiEventStream]:
    """Run ``handler`` and yield a connected :class:`SqiEventStream` to it."""
    with run_ws_server(handler) as base:
        stream = SqiEventStream(_ws_url(base), **kwargs)
        stream.connect()
        try:
            yield stream
        finally:
            stream.close()


def _ws_url(base: str) -> str:
    return base.replace("http://", "ws://") + "/api/v1/ws"


def _push(subject: str, seq: int, **payload: Any) -> str:
    return json.dumps({"type": "push", "subject": subject, "payload": payload, "seq": seq})


def _ack(client_seq: int, error: str = "") -> str:
    return json.dumps(
        {"type": "ack", "payload": {"client_seq": client_seq, "error": error}, "seq": 0}
    )


# ── Lazy import behavior ────────────────────────────────────────────


def test_core_client_constructs_without_websockets(no_websockets: None) -> None:
    # The core client never imports websockets; constructing it and building an
    # event stream object both work without the extra installed.
    client = SqiClient("http://sqi.test", max_attempts=1)
    stream = client.events()
    assert isinstance(stream, SqiEventStream)
    client.close()


def test_connect_without_websockets_raises_actionable_error(no_websockets: None) -> None:
    client = SqiClient("http://sqi.test", max_attempts=1)
    stream = client.events()
    with pytest.raises(ImportError, match=r"sqi-sdk\[ws\]"):
        stream.connect()
    client.close()


def test_tail_live_without_websockets_raises_actionable_error(no_websockets: None) -> None:
    client = SqiClient("http://sqi.test", max_attempts=1)
    with pytest.raises(ImportError, match=r"sqi-sdk\[ws\]"):
        next(client.tail_task_logs_live("t1"))
    client.close()


# ── Subscribe / ack / push sequencing + seq tracking ────────────────


def test_subscribe_sends_since_seq_in_payload_and_yields_pushes() -> None:
    received: list[dict[str, Any]] = []

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            received.append(frame)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                ws.send(_push(frame["subject"], 1, data="a"))
                ws.send(_push(frame["subject"], 2, data="b"))
                return

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("tasks/t1/logs", since_seq=5)
        events = list(stream)

    subscribe = next(f for f in received if f["type"] == "subscribe")
    # since_seq travels inside payload, per the real server protocol.
    assert subscribe["payload"]["since_seq"] == 5
    # The ack is consumed silently; only pushes are yielded, in order.
    assert [e.seq for e in events] == [1, 2]
    assert [e.payload["data"] for e in events] == ["a", "b"]
    assert all(isinstance(e, Event) for e in events)


def test_reconnect_resumes_from_last_seen_seq() -> None:
    since_seqs: list[int] = []
    connections = {"n": 0}

    def handler(ws: ServerConnection) -> None:
        connections["n"] += 1
        conn_num = connections["n"]
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                since_seqs.append(frame["payload"]["since_seq"])
                ws.send(_ack(frame["seq"]))
                if conn_num == 1:
                    ws.send(_push(frame["subject"], 1, data="a"))
                    ws.send(_push(frame["subject"], 2, data="b"))
                else:
                    ws.send(_push(frame["subject"], 3, data="c"))
                return  # close → client reconnects

    with connected_stream(
        handler, reconnect=True, reconnect_attempts=3, reconnect_backoff=0.0
    ) as stream:
        stream.subscribe("tasks/t1/logs")
        collected = []
        for event in stream:
            collected.append(event.seq)
            if event.seq == 3:
                break

    assert collected == [1, 2, 3]
    # First subscribe at 0; after the drop, resubscribe resumes from the last
    # seen seq (2), so no events are missed across the reconnect.
    assert since_seqs == [0, 2]


def test_workers_subject_yields_a_farm_alert_push() -> None:
    # A farm alert push shares the workers subject with worker status pushes;
    # the stream hands both over as plain payloads.
    alert = {"kind": "farm_alert", "farm_id": "f1", "reason": "r"}

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                ws.send(
                    json.dumps({"type": "push", "subject": "workers", "seq": 1, "payload": alert})
                )
                return

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("workers")
        events = list(stream)

    assert [e.payload for e in events] == [alert]


def test_subscribe_live_sends_live_flag() -> None:
    payloads: list[dict[str, Any]] = []

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                payloads.append(frame["payload"])
                ws.send(_ack(frame["seq"]))

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("jobs/j1", live=True)
        stream.subscribe_and_wait("jobs/j1/tasks", live=True, timeout=2.0)
        stream.subscribe_and_wait("workers", timeout=2.0)

    assert payloads == [{"live": True}, {"live": True}, {"since_seq": 0}]


@pytest.mark.parametrize("method", ["subscribe", "subscribe_and_wait"])
def test_subscribe_live_with_since_seq_raises(method: str) -> None:
    stream = SqiEventStream("ws://localhost:1/api/v1/ws")
    with pytest.raises(ValueError, match="live"):
        getattr(stream, method)("jobs/j1", 3, live=True)
    assert stream._subscriptions == {}


def _resubscribes(first: Callable[[ServerConnection, str], None]) -> list[dict[str, Any]]:
    """Subscribe ``jobs/j1`` live, drop the connection, return each subscribe payload.

    The first connection acks the subscribe, runs ``first`` and closes; the
    second acks the resubscribe and sends a push the client reads to finish.
    """
    payloads: list[dict[str, Any]] = []
    connections = {"n": 0}

    def handler(ws: ServerConnection) -> None:
        connections["n"] += 1
        conn_num = connections["n"]
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] != "subscribe":
                continue
            payloads.append(frame["payload"])
            ws.send(_ack(frame["seq"]))
            if conn_num == 1:
                first(ws, frame["subject"])
                return
            ws.send(_push(frame["subject"], 9, data="after"))

    with connected_stream(
        handler, reconnect=True, reconnect_attempts=3, reconnect_backoff=0.0
    ) as stream:
        stream.subscribe("jobs/j1", live=True)
        for event in stream:
            if event.seq == 9:
                break
    return payloads


def test_live_subscription_resubscribes_live_until_a_push() -> None:
    # No push before the drop: a replay would deliver history, so stay live.
    payloads = _resubscribes(lambda ws, subject: None)

    assert payloads == [{"live": True}, {"live": True}]


def test_live_subscription_resubscribes_since_seq_after_a_push() -> None:
    def first(ws: ServerConnection, subject: str) -> None:
        ws.send(_push(subject, 4, data="seen"))

    payloads = _resubscribes(first)

    # Pushes after the last one seen are wanted: resume from it.
    assert payloads == [{"live": True}, {"since_seq": 4}]


def test_next_event_returns_overflow() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                ws.send(_push(frame["subject"], 5, data="a"))
                ws.send(json.dumps({"type": "overflow", "subject": frame["subject"], "seq": 0}))

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe_and_wait("jobs/j1", timeout=2.0)
        push = stream.next_event(2.0)
        overflow = stream.next_event(2.0)
        # An overflow is no push: the resume cursor stays at the last push.
        cursor = stream._subscriptions["jobs/j1"]

    assert push == Event(subject="jobs/j1", seq=5, payload={"data": "a"})
    assert push is not None and push.type == "push"
    assert overflow == Event(subject="jobs/j1", seq=0, payload={}, type="overflow")
    assert cursor == 5


def test_unsubscribe_sends_frame() -> None:
    received: list[dict[str, Any]] = []
    got_unsubscribe = threading.Event()

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            received.append(frame)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
            elif frame["type"] == "unsubscribe":
                got_unsubscribe.set()
                return

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("workers")
        stream.unsubscribe("workers")
        assert got_unsubscribe.wait(timeout=2)

    unsubscribe = next(f for f in received if f["type"] == "unsubscribe")
    assert unsubscribe["subject"] == "workers"


def test_error_frame_raises_sqi_error() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(
                    json.dumps(
                        {
                            "type": "error",
                            "payload": {"code": "invalid_subject", "message": "bad subject"},
                            "seq": 0,
                        }
                    )
                )
                return

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("bogus")
        with pytest.raises(SqiError, match="invalid_subject"):
            list(stream)


def test_ack_error_raises_sqi_error() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"], error="subject is required"))
                return

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("")
        with pytest.raises(SqiError, match="subscription failed"):
            list(stream)


def test_reconnect_exhausted_raises_connection_error() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                ws.send(_push(frame["subject"], 1, data="a"))
                return  # closes this connection

    with run_ws_server(handler) as base:
        stream = SqiEventStream(
            _ws_url(base), reconnect=True, reconnect_attempts=2, reconnect_backoff=0.0
        )
        stream.connect()
        stream.subscribe("workers")
        events = iter(stream)
        assert next(events).seq == 1

    # The server is gone now (context exited); the next event triggers a
    # reconnect that exhausts its attempts and surfaces a connection error.
    with pytest.raises(SqiConnectionError):
        next(events)
    stream.close()


def test_reconnect_storm_is_throttled(monkeypatch: pytest.MonkeyPatch) -> None:
    # A server that accepts then immediately drops every connection must not spin
    # the reconnect loop: a flap shorter than the base backoff triggers a sleep.
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                return  # close immediately, no pushes

    sleeps: list[float] = []

    class _Stop(Exception):
        pass

    real_sleep = time.sleep

    def fake_sleep(seconds: float) -> None:
        # setattr on "sqi_client.events.time.sleep" patches the stdlib time
        # module object itself, so EVERY time.sleep in the process lands here --
        # including websockets' own server.shutdown(), which sleeps
        # SHUTDOWN_POLLING_INTERVAL while waiting for the serving thread to
        # stop. Raising on every call would throw _Stop out of the
        # run_ws_server teardown, outside the pytest.raises block (about 5 in
        # 60 runs), and append a stray 0.1 to sleeps.
        #
        # Hijack only the first call, which is the throttle this test is about,
        # and let every later sleep behave normally.
        if sleeps:
            real_sleep(seconds)
            return
        sleeps.append(seconds)
        raise _Stop  # break the otherwise-endless flap loop after one throttle

    monkeypatch.setattr("sqi_client.events.time.sleep", fake_sleep)

    with run_ws_server(handler) as base:
        stream = SqiEventStream(_ws_url(base), reconnect=True, reconnect_backoff=0.5)
        stream.connect()
        stream.subscribe("workers")
        with pytest.raises(_Stop):
            list(stream)
        stream.close()

    assert sleeps == [0.5]


def test_iterating_unconnected_stream_raises() -> None:
    stream = SqiEventStream("ws://localhost:1/api/v1/ws")
    with pytest.raises(SqiError, match="not connected"):
        next(iter(stream))


def test_subscribe_before_connect_is_queued() -> None:
    # Subscribing before connecting only records the resume cursor; the frame is
    # (re)sent when the connection opens.
    stream = SqiEventStream("ws://localhost:1/api/v1/ws")
    stream.subscribe("workers", since_seq=7)
    # White-box check that the resume cursor was recorded without a connection.
    assert stream._subscriptions == {"workers": 7}


# ── Live log tailing over WebSocket ─────────────────────────────────


def test_tail_task_logs_live_yields_log_chunks() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                for seq, data in [(1, "line one\n"), (2, "line two\n")]:
                    if seq == 2:
                        # Lost chunks are not recovered; the tail goes on.
                        overflow = {"type": "overflow", "subject": frame["subject"], "seq": 0}
                        ws.send(json.dumps(overflow))
                    ws.send(
                        _push(
                            frame["subject"],
                            seq,
                            task_id="t1",
                            attempt_id="a1",
                            seq_num=seq,
                            stream="stdout",
                            data=data,
                            at="2026-01-15T10:05:42.123Z",
                        )
                    )
                return

    with run_ws_server(handler) as base:
        client = SqiClient(base, max_attempts=1)
        chunks = []
        for chunk in client.tail_task_logs_live("t1"):
            chunks.append(chunk)
            if len(chunks) == 2:
                break
        client.close()

    assert [c.data for c in chunks] == ["line one\n", "line two\n"]
    assert [c.seq_num for c in chunks] == [1, 2]
    assert chunks[0].stream == "stdout"
    assert chunks[0].at.tzinfo is not None
    # The live payload omits these, so they are zero-valued.
    assert chunks[0].nats_seq == 0
    assert chunks[0].id == ""


# ── Timed reads, keep-alive, acknowledged subscribe, unbounded reconnect ──


def _fake_sleep_module(monkeypatch: pytest.MonkeyPatch) -> list[float]:
    """Replace the events module's ``time`` with one whose ``sleep`` only records.

    Patching the module reference (not ``time.sleep`` itself) leaves every other
    sleep in the process, websockets' server shutdown included, untouched.
    """
    sleeps: list[float] = []
    fake = types.SimpleNamespace(monotonic=time.monotonic, sleep=sleeps.append)
    monkeypatch.setattr(events_module, "time", fake)
    return sleeps


def _hold_open(ws: ServerConnection) -> None:
    for _ in ws:
        pass


def test_next_event_returns_none_on_timeout() -> None:
    with connected_stream(_hold_open, reconnect=False) as stream:
        started = time.monotonic()
        assert stream.next_event(0.2) is None
        elapsed = time.monotonic() - started

    assert 0.15 <= elapsed < 2.0


def test_next_event_raises_connection_error_when_closed_without_reconnect() -> None:
    def handler(ws: ServerConnection) -> None:
        return  # close at once

    with (
        connected_stream(handler, reconnect=False) as stream,
        pytest.raises(SqiConnectionError, match="closed"),
    ):
        stream.next_event(2.0)


def test_ping_sent_when_idle() -> None:
    pings: list[dict[str, Any]] = []
    got_ping = threading.Event()

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "ping":
                pings.append(frame)
                got_ping.set()
                ws.send(json.dumps({"type": "pong", "seq": 0}))

    with connected_stream(handler, reconnect=False, ping_interval=0.1) as stream:
        # The pong answering each ping is consumed silently.
        assert stream.next_event(0.5) is None
        assert got_ping.wait(timeout=0.5)

    assert isinstance(pings[0]["seq"], int)
    assert pings[0]["seq"] > 0


def test_no_ping_when_ping_interval_is_none() -> None:
    received: list[dict[str, Any]] = []

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            received.append(json.loads(raw))

    with connected_stream(handler, reconnect=False, ping_interval=None) as stream:
        assert stream.next_event(0.3) is None

    assert [f for f in received if f["type"] == "ping"] == []


def test_subscribe_and_wait_returns_after_ack_and_keeps_early_push() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_push(frame["subject"], 4, data="early"))
                ws.send(_ack(frame["seq"]))

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe_and_wait("jobs/j1", since_seq=3, timeout=2.0)
        event = stream.next_event(2.0)

    assert event is not None
    assert (event.subject, event.seq, event.payload) == ("jobs/j1", 4, {"data": "early"})


def test_subscribe_and_wait_refused_raises_subscription_error() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"], error="forbidden: not your job"))

    with (
        connected_stream(handler, reconnect=False) as stream,
        pytest.raises(SqiSubscriptionError) as info,
    ):
        stream.subscribe_and_wait("jobs/j1", timeout=2.0)

    assert isinstance(info.value, SqiError)
    assert info.value.reason == "forbidden: not your job"
    assert info.value.subject == "jobs/j1"
    # A refused subject is not resubscribed on a later reconnect.
    assert "jobs/j1" not in stream._subscriptions


def test_subscribe_and_wait_without_ack_raises_connection_error() -> None:
    with (
        connected_stream(_hold_open, reconnect=False) as stream,
        pytest.raises(SqiConnectionError, match="acknowledge"),
    ):
        stream.subscribe_and_wait("jobs/j1", timeout=0.2)


def test_ack_error_during_iteration_is_a_subscription_error() -> None:
    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"], error="forbidden: not your job"))
                return

    with connected_stream(handler, reconnect=False) as stream:
        stream.subscribe("jobs/j1")
        with pytest.raises(SqiSubscriptionError) as info:
            list(stream)

    assert info.value.subject == "jobs/j1"


def test_unbounded_reconnect_survives_many_drops(monkeypatch: pytest.MonkeyPatch) -> None:
    sleeps = _fake_sleep_module(monkeypatch)
    attempts = {"n": 0}
    lock = threading.Lock()

    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        with lock:
            attempts["n"] += 1
            n = attempts["n"]
        # The first connection is accepted, the next seven refused, then accepted.
        if 2 <= n <= 8:
            return ws.respond(503, "restarting\n")
        return None

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                ws.send(_push(frame["subject"], frame["payload"]["since_seq"] + 1))
                if frame["payload"]["since_seq"] == 0:
                    return  # drop the first connection

    with run_ws_server(handler, process_request) as base:
        stream = SqiEventStream(
            _ws_url(base), reconnect_attempts=None, reconnect_backoff=0.5, ping_interval=None
        )
        stream.connect()
        try:
            stream.subscribe("jobs/j1")
            first = stream.next_event(5.0)
            second = stream.next_event(None)
        finally:
            stream.close()

    assert first is not None and first.seq == 1
    assert second is not None and second.seq == 2
    assert attempts["n"] == 9
    # The flap throttle, then the doubling backoff capped at 30 s, one sleep
    # before each of the eight reconnect attempts.
    assert sleeps == [0.5, 0.5, 1.0, 2.0, 4.0, 8.0, 16.0, 30.0]


def test_bounded_reconnect_still_gives_up(monkeypatch: pytest.MonkeyPatch) -> None:
    sleeps = _fake_sleep_module(monkeypatch)
    attempts = {"n": 0}
    lock = threading.Lock()

    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        with lock:
            attempts["n"] += 1
            n = attempts["n"]
        return ws.respond(503, "restarting\n") if n >= 2 else None

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                return

    with run_ws_server(handler, process_request) as base:
        stream = SqiEventStream(_ws_url(base), reconnect_backoff=0.01, ping_interval=None)
        stream.connect()
        stream.subscribe("jobs/j1")
        with pytest.raises(SqiConnectionError, match="failed to reconnect"):
            stream.next_event(None)
        stream.close()

    # The default five attempts: the flap throttle, then a doubling backoff
    # between each pair of attempts.
    assert attempts["n"] == 6
    assert sleeps == pytest.approx([0.01, 0.01, 0.02, 0.04, 0.08])


def test_next_event_timeout_bounds_reconnect_wait() -> None:
    connections = {"n": 0}

    def handler(ws: ServerConnection) -> None:
        connections["n"] += 1
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                return  # drop at once: a flap, so the reconnect is throttled

    with connected_stream(
        handler, reconnect_attempts=None, reconnect_backoff=5.0, ping_interval=None
    ) as stream:
        stream.subscribe("jobs/j1")
        started = time.monotonic()
        assert stream.next_event(0.2) is None
        elapsed = time.monotonic() - started

    # The 5 s flap throttle did not hold the call past its own timeout.
    assert elapsed < 2.0
    assert connections["n"] == 1


def test_on_reconnect_called_after_resubscribe() -> None:
    server_log: list[str] = []
    seen_by_callback: list[list[str]] = []

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                since = frame["payload"]["since_seq"]
                server_log.append(f"subscribe since {since}")
                if since > 0:
                    # Delay the resubscribe's ack, so a callback fired before
                    # the ack arrives would see no "ack" entry.
                    time.sleep(0.2)
                server_log.append(f"ack since {since}")
                ws.send(_ack(frame["seq"]))
                ws.send(_push(frame["subject"], since + 1))
                if since == 0:
                    return  # drop the first connection

    def on_reconnect() -> None:
        seen_by_callback.append(list(server_log))

    events: list[int] = []
    with connected_stream(
        handler, reconnect_backoff=0.0, ping_interval=None, on_reconnect=on_reconnect
    ) as stream:
        stream.subscribe("jobs/j1")
        for _ in range(2):
            event = stream.next_event(5.0)
            assert event is not None
            events.append(event.seq)
            if event.seq == 1:
                assert seen_by_callback == []

    # The callback ran once, after the server received the resubscribe and
    # acknowledged it, and before the push that followed the ack was returned.
    assert seen_by_callback == [
        ["subscribe since 0", "ack since 0", "subscribe since 1", "ack since 1"]
    ]
    assert events == [1, 2]


def test_unacknowledged_resubscribe_is_a_failed_reconnect() -> None:
    connections = {"n": 0}
    reconnects: list[int] = []

    def handler(ws: ServerConnection) -> None:
        connections["n"] += 1
        n = connections["n"]
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] != "subscribe":
                continue
            if n == 2:
                continue  # never acknowledge on the second connection
            ws.send(_ack(frame["seq"]))
            ws.send(_push(frame["subject"], n))
            if n == 1:
                return

    with connected_stream(
        handler,
        reconnect_backoff=0.0,
        ping_interval=None,
        open_timeout=0.3,
        on_reconnect=lambda: reconnects.append(connections["n"]),
    ) as stream:
        stream.subscribe("jobs/j1")
        first = stream.next_event(5.0)
        second = stream.next_event(5.0)

    assert first is not None and first.seq == 1
    assert second is not None and second.seq == 3
    # The connection whose resubscribe went unacknowledged was abandoned and
    # did not count as a reconnect.
    assert reconnects == [3]


def test_refused_resubscribe_raises_subscription_error() -> None:
    connections = {"n": 0}
    reconnects: list[int] = []

    def handler(ws: ServerConnection) -> None:
        connections["n"] += 1
        n = connections["n"]
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                if n == 1:
                    ws.send(_ack(frame["seq"]))
                    return
                ws.send(_ack(frame["seq"], error="forbidden: not your job"))

    with connected_stream(
        handler,
        reconnect_backoff=0.0,
        ping_interval=None,
        on_reconnect=lambda: reconnects.append(1),
    ) as stream:
        stream.subscribe("jobs/j1")
        with pytest.raises(SqiSubscriptionError) as info:
            stream.next_event(5.0)

    assert info.value.reason == "forbidden: not your job"
    assert reconnects == []


def _refuse_with(status: int, from_attempt: int) -> tuple[ProcessRequest, dict[str, int]]:
    attempts = {"n": 0}
    lock = threading.Lock()

    def process_request(ws: ServerConnection, request: Request) -> Response | None:
        with lock:
            attempts["n"] += 1
            n = attempts["n"]
        return ws.respond(status, "credential refused\n") if n >= from_attempt else None

    return process_request, attempts


@pytest.mark.parametrize("status", [401, 403])
def test_upgrade_refused_on_first_connect_raises_auth_error(status: int) -> None:
    process_request, attempts = _refuse_with(status, from_attempt=1)
    with run_ws_server(_hold_open, process_request) as base:
        stream = SqiEventStream(_ws_url(base))
        with pytest.raises(SqiAuthError) as info:
            stream.connect()

    assert info.value.status == status
    assert attempts["n"] == 1


@pytest.mark.parametrize("status", [401, 403])
def test_upgrade_401_on_reconnect_raises_auth_error(
    status: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    sleeps = _fake_sleep_module(monkeypatch)
    process_request, attempts = _refuse_with(status, from_attempt=2)

    def handler(ws: ServerConnection) -> None:
        for raw in ws:
            frame = json.loads(raw)
            if frame["type"] == "subscribe":
                ws.send(_ack(frame["seq"]))
                return

    with run_ws_server(handler, process_request) as base:
        stream = SqiEventStream(
            _ws_url(base), reconnect_attempts=None, reconnect_backoff=0.0, ping_interval=None
        )
        stream.connect()
        stream.subscribe("jobs/j1")
        with pytest.raises(SqiAuthError) as info:
            stream.next_event(None)
        stream.close()

    # Not retried: the one refused reconnect attempt is final.
    assert info.value.status == status
    assert attempts["n"] == 2
    assert sleeps == []
