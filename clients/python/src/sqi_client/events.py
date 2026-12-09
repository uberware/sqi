# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Optional WebSocket live-event stream (requires the ``ws`` extra).

This module is importable without ``websockets`` installed — the dependency is
imported lazily inside the entry points (:meth:`SqiEventStream.connect`), which
raise an actionable :class:`ImportError` when it is missing. So the core client
stays dependency-light while ``pip install "sqi-sdk[ws]"`` unlocks live
streaming.

The protocol matches the server's WebSocket contract (``internal/ws`` /
``docs/api.md``): every frame is a JSON envelope ``{type, subject, payload,
seq}``. The client sends ``subscribe`` (with ``since_seq`` inside ``payload``)
and ``unsubscribe`` frames; the server replies with an ``ack`` and then streams
``push`` frames, plus ``error`` frames for protocol failures. Each ``push``
carries a per-subject ``seq`` the client tracks so it can resume — passing the
last seen ``seq`` as ``since_seq`` — across a reconnect, replaying the events the
server still buffers.

The client keeps an otherwise quiet connection alive by sending a protocol
``ping`` frame (answered with ``pong``) whenever ``ping_interval`` passes without
it sending anything: the server closes a connection that sends it no frame for
five minutes, and its own WebSocket ping control frames do not count.
"""

from __future__ import annotations

import contextlib
import json
import time
from collections import deque
from collections.abc import Callable, Iterator, Mapping
from dataclasses import dataclass
from types import TracebackType
from typing import Any

from .errors import SqiConnectionError, SqiError, SqiSubscriptionError

__all__ = ["Event", "SqiEventStream"]

# Exact remedy surfaced when the optional dependency is missing.
_WS_EXTRA_HINT = (
    "the sqi-sdk WebSocket features require the 'ws' extra; "
    'install it with: pip install "sqi-sdk[ws]"'
)


@dataclass(frozen=True)
class Event:
    """One server push event, parsed from a ``push`` envelope.

    Attributes:
        subject: The subscription subject that generated the event (e.g.
            ``jobs``, ``jobs/{id}/tasks``, ``tasks/{id}/logs``, ``workers``).
        seq: The per-subject sequence number; pass the last seen value as
            ``since_seq`` to resume after a reconnect.
        payload: The decoded event payload. Its shape depends on ``subject``
            (see ``docs/api.md`` for the documented push payloads).
    """

    subject: str
    seq: int
    payload: dict[str, Any]


def _load_ws_connect() -> Any:
    """Import the synchronous ``websockets`` connect function, or raise.

    Raises:
        ImportError: ``websockets`` is not installed, with the exact pip remedy.
    """
    try:
        from websockets.sync.client import connect
    except ImportError as exc:  # pragma: no cover - exercised via monkeypatch in tests
        raise ImportError(_WS_EXTRA_HINT) from exc
    return connect


# Returned by _recv_frame when its deadline passes with no frame.
_TIMEOUT = object()


class _StreamClosed(Exception):
    """The connection closed and ``reconnect`` is off."""


class SqiEventStream:
    """A synchronous WebSocket subscription to a server's live event feed.

    Construct directly with a WebSocket URL, or via
    :meth:`~sqi_client.client.SqiClient.events`. Use as a context manager (which
    opens the connection on entry and closes it on exit) or manage the lifecycle
    explicitly with :meth:`connect` / :meth:`close`.

    Subscribe to one or more subjects, then iterate the stream to receive
    :class:`Event` objects::

        with client.events() as stream:
            stream.subscribe("workers")
            for event in stream:
                print(event.subject, event.payload)

    Or read with a timeout, which also lets the caller do other work between
    events::

        with client.events() as stream:
            stream.subscribe_and_wait("jobs/" + job_id)
            while True:
                event = stream.next_event(timeout=1.0)
                if event is None:
                    continue  # nothing arrived within the second
                ...

    The stream tracks the last ``seq`` seen per subject and, when ``reconnect``
    is true (the default), automatically reconnects and re-subscribes with
    ``since_seq`` set to that value after an idle disconnect or server restart,
    so the server replays the events it still buffers. Events can still be
    missed across the gap: the server keeps only a subject's last 256 events,
    keeps none for most subjects while nobody is subscribed, and loses its
    buffer on a restart. Refetch current state over REST after a reconnect (see
    ``on_reconnect``) if you need every event.

    Args:
        ws_url: Full WebSocket endpoint URL, e.g.
            ``ws://localhost:8080/api/v1/ws``.
        headers: Extra headers to send on the upgrade request (e.g. auth
            headers). A ``User-Agent`` here overrides the websockets default.
        reconnect: Auto-reconnect and resubscribe on disconnect (default true).
        open_timeout: Seconds to wait for the connection to open (default 10).
        reconnect_attempts: Connection attempts per reconnect before giving up
            with :class:`~sqi_client.errors.SqiConnectionError` (default 5);
            ``None`` keeps trying forever.
        reconnect_backoff: Base backoff delay in seconds between reconnect
            attempts (doubles each try, default 0.5).
        reconnect_backoff_max: Cap on the reconnect backoff delay (default 30).
        ping_interval: Send a protocol ``ping`` whenever this many seconds pass
            without the client sending a frame, while a read is waiting
            (default 60); ``None`` sends none.
        on_reconnect: Called with no arguments after each successful reconnect
            and resubscribe, before any further event is returned.
    """

    def __init__(
        self,
        ws_url: str,
        *,
        headers: Mapping[str, str] | None = None,
        reconnect: bool = True,
        open_timeout: float = 10.0,
        reconnect_attempts: int | None = 5,
        reconnect_backoff: float = 0.5,
        reconnect_backoff_max: float = 30.0,
        ping_interval: float | None = 60.0,
        on_reconnect: Callable[[], None] | None = None,
    ) -> None:
        if ping_interval is not None and ping_interval <= 0:
            raise ValueError("ping_interval must be positive or None")
        self._ws_url = ws_url
        self._headers = dict(headers) if headers else {}
        self._reconnect = reconnect
        self._open_timeout = open_timeout
        self._reconnect_attempts = (
            None if reconnect_attempts is None else max(1, reconnect_attempts)
        )
        self._reconnect_backoff = reconnect_backoff
        self._reconnect_backoff_max = reconnect_backoff_max
        self._ping_interval = ping_interval
        self._on_reconnect = on_reconnect

        self._conn: Any = None
        # subject → last seen seq (the resume cursor). Seeded with the caller's
        # since_seq at subscribe time, then advanced to each push's seq.
        self._subscriptions: dict[str, int] = {}
        # Client-chosen seq echoed by the server's ack, for correlation.
        self._client_seq = 0
        # client_seq → subject of each subscribe sent on this connection and
        # not yet acknowledged, so a refused ack can name its subject.
        self._unacked: dict[int, str] = {}
        # Pushes read while waiting for an ack, returned by later reads.
        self._pending: deque[Event] = deque()
        # When the current connection opened, and when a frame was last sent.
        self._connected_at = 0.0
        self._last_send = 0.0
        # Reconnect state, kept across reads so a timed read can give up
        # waiting for a reconnect and a later read can carry on with it.
        self._reconnecting = False
        self._reconnect_failures = 0
        self._reconnect_wait = 0.0
        self._failure_backoff = reconnect_backoff
        # Grows when connections close almost immediately (a flapping server or
        # proxy), to throttle a reconnect storm; resets after a healthy run.
        self._storm_delay = 0.0
        # Exception types learned from websockets once connected (kept off the
        # module top level so importing this module needs no websockets).
        self._closed_excs: tuple[type[BaseException], ...] = ()
        self._ws_base_exc: type[BaseException] = Exception

    # ── Lifecycle ─────────────────────────────────────────────────────────────

    def __enter__(self) -> SqiEventStream:
        self.connect()
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        self.close()

    def connect(self) -> None:
        """Open the WebSocket connection and (re-)send any active subscriptions.

        Raises:
            ImportError: The ``ws`` extra (``websockets``) is not installed.
        """
        connect_fn = _load_ws_connect()
        from websockets.exceptions import ConnectionClosed, WebSocketException

        self._closed_excs = (ConnectionClosed,)
        self._ws_base_exc = WebSocketException

        # Send our User-Agent via the dedicated parameter so it isn't duplicated
        # alongside the websockets default header.
        user_agent = self._headers.get("User-Agent")
        extra = {k: v for k, v in self._headers.items() if k.lower() != "user-agent"}
        kwargs: dict[str, Any] = {"open_timeout": self._open_timeout}
        if user_agent:
            kwargs["user_agent_header"] = user_agent

        self._conn = connect_fn(self._ws_url, additional_headers=extra or None, **kwargs)
        self._connected_at = self._last_send = time.monotonic()
        self._unacked.clear()

        # Re-establish existing subscriptions (also used on reconnect), resuming
        # from each subject's last seen seq.
        for subject, since_seq in self._subscriptions.items():
            self._send_subscribe(subject, since_seq)

    def close(self) -> None:
        """Close the underlying WebSocket connection (idempotent)."""
        self._close_conn()
        self._reconnecting = False
        self._pending.clear()

    # ── Subscriptions ─────────────────────────────────────────────────────────

    def subscribe(self, subject: str, since_seq: int = 0) -> None:
        """Subscribe to ``subject``, replaying buffered events after ``since_seq``.

        Returns at once; a refusal surfaces as a
        :class:`~sqi_client.errors.SqiSubscriptionError` from a later read. Use
        :meth:`subscribe_and_wait` to learn the outcome before reading.

        Args:
            subject: The subscription subject (``jobs``, ``jobs/{id}``,
                ``jobs/{id}/tasks``, ``tasks/{id}/logs``, or ``workers``).
            since_seq: Replay buffered events with ``seq`` greater than this
                before streaming live ones (default 0 — live only).
        """
        self._subscriptions[subject] = since_seq
        if self._conn is not None:
            self._send_subscribe(subject, since_seq)

    def subscribe_and_wait(self, subject: str, since_seq: int = 0, timeout: float = 10.0) -> None:
        """Subscribe to ``subject`` and block until the server acknowledges it.

        Pushes that arrive before the acknowledgement are kept and returned, in
        order, by later reads.

        Args:
            subject: The subscription subject, as for :meth:`subscribe`.
            since_seq: Replay buffered events after this seq, as for
                :meth:`subscribe`.
            timeout: Seconds to wait for the acknowledgement (default 10).

        Raises:
            SqiSubscriptionError: The server refused the subscription.
            SqiConnectionError: No acknowledgement arrived within ``timeout``,
                or the connection closed first.
            SqiError: The stream is not connected, or the server sent an
                ``error`` frame.
        """
        self._subscriptions[subject] = since_seq
        if self._conn is None:
            raise SqiError("event stream is not connected; call connect() first")
        client_seq = self._send_subscribe(subject, since_seq)
        deadline = time.monotonic() + timeout
        try:
            # _handle drops a client_seq from _unacked when its ack arrives (and
            # raises if the ack refused it), so leaving the set means accepted.
            while client_seq in self._unacked:
                message = self._recv_frame(deadline)
                if message is _TIMEOUT:
                    raise SqiConnectionError(
                        f"server did not acknowledge the subscription to {subject!r} "
                        f"within {timeout:g}s"
                    )
                event = self._handle(message)
                if event is not None:
                    self._pending.append(event)
        except self._closed_excs as exc:
            raise SqiConnectionError(
                f"event stream closed before the subscription to {subject!r} was acknowledged"
            ) from exc

    def unsubscribe(self, subject: str) -> None:
        """Cancel a subscription and stop receiving its events."""
        self._subscriptions.pop(subject, None)
        if self._conn is not None:
            self._client_seq += 1
            self._send({"type": "unsubscribe", "subject": subject, "seq": self._client_seq})

    def _send_subscribe(self, subject: str, since_seq: int) -> int:
        self._client_seq += 1
        self._unacked[self._client_seq] = subject
        self._send(
            {
                "type": "subscribe",
                "subject": subject,
                "payload": {"since_seq": since_seq},
                "seq": self._client_seq,
            }
        )
        return self._client_seq

    def _send(self, frame: Mapping[str, Any]) -> None:
        if self._conn is None:
            raise SqiError("event stream is not connected; call connect() first")
        self._conn.send(json.dumps(frame))
        self._last_send = time.monotonic()

    # ── Reading ───────────────────────────────────────────────────────────────

    def __iter__(self) -> Iterator[Event]:
        return self._events()

    def _events(self) -> Iterator[Event]:
        while True:
            try:
                event = self._next(None)
            except _StreamClosed:
                return
            if event is not None:
                yield event

    def next_event(self, timeout: float | None = None) -> Event | None:
        """Return the next pushed event, or ``None`` if ``timeout`` passes first.

        While waiting it sends keep-alive pings and, when ``reconnect`` is on,
        reconnects and resubscribes after a disconnect exactly as iterating
        does. A reconnect still waiting out its backoff when ``timeout`` passes
        is resumed by the next call.

        Args:
            timeout: Seconds to wait; ``None`` waits until an event arrives.

        Raises:
            SqiConnectionError: The connection closed and ``reconnect`` is off,
                or reconnecting used up ``reconnect_attempts``.
            SqiSubscriptionError: The server refused a subscription.
            SqiError: The stream is not connected, or the server sent an
                ``error`` frame.
        """
        try:
            return self._next(timeout)
        except _StreamClosed:
            raise SqiConnectionError(
                f"event stream to {self._ws_url} closed and reconnect is off"
            ) from None

    def _next(self, timeout: float | None) -> Event | None:
        """Read the next event; raise :class:`_StreamClosed` on a final close."""
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            if self._pending:
                return self._pending.popleft()
            if self._reconnecting:
                if not self._continue_reconnect(deadline):
                    return None
                if self._on_reconnect is not None:
                    self._on_reconnect()
                continue
            if self._conn is None:
                raise SqiError(
                    "event stream is not connected; use it as a context manager "
                    "or call connect() first"
                )
            try:
                return self._read_event(deadline)
            except self._closed_excs:
                self._connection_lost()

    def _read_event(self, deadline: float | None) -> Event | None:
        while True:
            message = self._recv_frame(deadline)
            if message is _TIMEOUT:
                return None
            event = self._handle(message)
            if event is not None:
                return event

    def _recv_frame(self, deadline: float | None) -> Any:
        """Receive one raw frame, sending keep-alive pings while waiting.

        Returns ``_TIMEOUT`` once ``deadline`` (a ``time.monotonic`` value)
        passes; ``None`` waits indefinitely. A closed connection raises the
        websockets close error.
        """
        while True:
            now = time.monotonic()
            wait = None if deadline is None else max(0.0, deadline - now)
            if self._ping_interval is not None:
                until_ping = self._last_send + self._ping_interval - now
                if until_ping <= 0:
                    self._client_seq += 1
                    self._send({"type": "ping", "seq": self._client_seq})
                    continue
                wait = until_ping if wait is None else min(wait, until_ping)
            try:
                return self._conn.recv(timeout=wait)
            except TimeoutError:
                if deadline is not None and time.monotonic() >= deadline:
                    return _TIMEOUT

    def _handle(self, message: Any) -> Event | None:
        """Decode one frame, returning an :class:`Event` for pushes else ``None``.

        Raises:
            SqiSubscriptionError: An ``ack`` reported a refused subscription.
            SqiError: The server sent an ``error`` frame.
        """
        env = json.loads(message)
        if not isinstance(env, dict):
            return None
        frame_type = env.get("type")

        if frame_type == "push":
            subject = env.get("subject")
            subject = subject if isinstance(subject, str) else ""
            seq_raw = env.get("seq")
            seq = seq_raw if isinstance(seq_raw, int) and not isinstance(seq_raw, bool) else 0
            payload_raw = env.get("payload")
            payload = payload_raw if isinstance(payload_raw, dict) else {}
            if subject in self._subscriptions:
                # Advance the resume cursor so a reconnect replays from here.
                self._subscriptions[subject] = seq
            return Event(subject=subject, seq=seq, payload=payload)

        if frame_type == "error":
            payload_raw = env.get("payload")
            payload = payload_raw if isinstance(payload_raw, dict) else {}
            raise SqiError(
                f"server error [{payload.get('code', 'unknown')}]: "
                f"{payload.get('message', '')}".rstrip(": ")
            )

        if frame_type == "ack":
            payload_raw = env.get("payload")
            payload = payload_raw if isinstance(payload_raw, dict) else {}
            client_seq = payload.get("client_seq")
            subject = self._unacked.pop(client_seq, "") if isinstance(client_seq, int) else ""
            err = payload.get("error")
            if err:
                # The server holds no subscription for a refused subject, so do
                # not resend it on a reconnect.
                self._subscriptions.pop(subject, None)
                raise SqiSubscriptionError(subject, str(err))
            return None

        # pong, or any frame we do not model — ignore.
        return None

    # ── Reconnect ─────────────────────────────────────────────────────────────

    def _connection_lost(self) -> None:
        """Start a reconnect after a close, or raise :class:`_StreamClosed`."""
        lived = time.monotonic() - self._connected_at
        self._close_conn()
        if not self._reconnect:
            raise _StreamClosed
        # A connection that lasted less than the base backoff is treated as a
        # flap: back off (growing, capped) before retrying so a server that
        # accepts then immediately drops the connection cannot spin the loop.
        # A connection that ran longer resets the delay.
        if lived < self._reconnect_backoff:
            self._storm_delay = min(
                max(self._reconnect_backoff, self._storm_delay * 2),
                self._reconnect_backoff_max,
            )
        else:
            self._storm_delay = 0.0
        self._reconnecting = True
        self._reconnect_failures = 0
        self._reconnect_wait = self._storm_delay
        self._failure_backoff = self._reconnect_backoff

    def _continue_reconnect(self, deadline: float | None) -> bool:
        """Try to reconnect until connected (``True``) or ``deadline`` passes.

        Raises:
            SqiConnectionError: ``reconnect_attempts`` connection attempts in a
                row failed.
        """
        excs = (OSError, self._ws_base_exc)
        while True:
            if self._reconnect_wait > 0:
                if deadline is not None:
                    remaining = deadline - time.monotonic()
                    if remaining < self._reconnect_wait:
                        # Wait out what is left of this read, keep the rest.
                        remaining = max(0.0, remaining)
                        if remaining > 0:
                            time.sleep(remaining)
                        self._reconnect_wait -= remaining
                        return False
                time.sleep(self._reconnect_wait)
                self._reconnect_wait = 0.0
            try:
                self.connect()
            except excs as exc:
                self._close_conn()
                self._reconnect_failures += 1
                if (
                    self._reconnect_attempts is not None
                    and self._reconnect_failures >= self._reconnect_attempts
                ):
                    self._reconnecting = False
                    raise SqiConnectionError(
                        f"failed to reconnect event stream to {self._ws_url}: {exc}"
                    ) from exc
                self._reconnect_wait = min(self._failure_backoff, self._reconnect_backoff_max)
                self._failure_backoff *= 2
                if deadline is not None and time.monotonic() >= deadline:
                    return False
                continue
            self._reconnecting = False
            return True

    def _close_conn(self) -> None:
        if self._conn is not None:
            with contextlib.suppress(Exception):
                self._conn.close()
            self._conn = None
