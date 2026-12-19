# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for worker operations.

HTTP is mocked at the transport layer with respx; no server runs.
"""

from __future__ import annotations

import json
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import httpx
import pytest
import respx

from sqi_client import WorkerExprLimits, WorkerPowerState
from sqi_client.errors import ConflictError, NotFoundError
from sqi_client.models import (
    Page,
    SkippedJob,
    Worker,
    WorkerAction,
    WorkerRetryResult,
    WorkerStatus,
)
from tests.conftest import BASE_URL, ClientFactory

_WORKERS_URL = f"{BASE_URL}/api/v1/workers"
_FIXTURES = Path(__file__).parent / "fixtures"


def _load(name: str) -> dict[str, Any]:
    data: dict[str, Any] = json.loads((_FIXTURES / f"{name}.json").read_text())
    return data


def _worker(worker_id: str, **overrides: Any) -> dict[str, Any]:
    data = _load("worker")
    data["id"] = worker_id
    data.update(overrides)
    return data


def _page(items: list[dict[str, Any]], *, total: int, limit: int, offset: int) -> httpx.Response:
    return httpx.Response(
        200,
        json={"items": items, "total": total, "limit": limit, "offset": offset},
    )


# ── list_workers / iter_workers ─────────────────────────────────────


@respx.mock
def test_list_workers_returns_page(make_client: ClientFactory) -> None:
    route = respx.get(_WORKERS_URL).mock(
        return_value=_page([_worker("a"), _worker("b")], total=2, limit=50, offset=0)
    )
    client = make_client()

    page = client.list_workers()

    assert isinstance(page, Page)
    assert [w.id for w in page.items] == ["a", "b"]
    assert all(isinstance(w, Worker) for w in page.items)
    assert route.called


@respx.mock
def test_list_workers_encodes_all_filters(make_client: ClientFactory) -> None:
    route = respx.get(_WORKERS_URL).mock(return_value=_page([], total=0, limit=10, offset=5))
    client = make_client()

    client.list_workers(
        farm_id="farm-1",
        queue_id="queue-1",
        compute_location="on-prem",
        status=WorkerStatus.DISABLED,
        sort_by="hostname",
        sort_dir="desc",
        limit=10,
        offset=5,
    )

    params = route.calls.last.request.url.params
    assert params["farm_id"] == "farm-1"
    assert params["queue_id"] == "queue-1"
    assert params["compute_location"] == "on-prem"
    assert params["status"] == "disabled"
    assert params["sort_by"] == "hostname"
    assert params["sort_dir"] == "desc"
    assert params["limit"] == "10"
    assert params["offset"] == "5"


@respx.mock
def test_list_workers_omits_none_filters(make_client: ClientFactory) -> None:
    route = respx.get(_WORKERS_URL).mock(return_value=_page([], total=0, limit=50, offset=0))
    client = make_client()

    client.list_workers()

    params = route.calls.last.request.url.params
    for absent in ("farm_id", "queue_id", "compute_location", "status", "sort_by", "sort_dir"):
        assert absent not in params


@respx.mock
def test_iter_workers_walks_all_pages(make_client: ClientFactory) -> None:
    ids = ["a", "b", "c", "d", "e"]

    def handler(request: httpx.Request) -> httpx.Response:
        offset = int(request.url.params.get("offset", "0"))
        limit = int(request.url.params.get("limit", "2"))
        window = ids[offset : offset + limit]
        return _page([_worker(i) for i in window], total=len(ids), limit=limit, offset=offset)

    respx.get(_WORKERS_URL).mock(side_effect=handler)
    client = make_client()

    collected = [w.id for w in client.iter_workers(limit=2)]

    assert collected == ids


@respx.mock
def test_iter_workers_passes_filters_on_every_page(make_client: ClientFactory) -> None:
    ids = ["a", "b", "c"]
    seen_params: list[dict[str, str]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen_params.append(dict(request.url.params))
        offset = int(request.url.params.get("offset", "0"))
        limit = int(request.url.params.get("limit", "2"))
        window = ids[offset : offset + limit]
        return _page([_worker(i) for i in window], total=len(ids), limit=limit, offset=offset)

    respx.get(_WORKERS_URL).mock(side_effect=handler)
    client = make_client()

    list(client.iter_workers(farm_id="farm-1", status=WorkerStatus.ONLINE, limit=2))

    assert len(seen_params) >= 2
    for params in seen_params:
        assert params["farm_id"] == "farm-1"
        assert params["status"] == "online"


# ── get_worker ──────────────────────────────────────────────────────


@respx.mock
def test_get_worker_returns_detail(make_client: ClientFactory) -> None:
    detail = _load("worker_detail")
    respx.get(f"{_WORKERS_URL}/{detail['id']}").mock(return_value=httpx.Response(200, json=detail))
    client = make_client()

    worker = client.get_worker(detail["id"])

    assert isinstance(worker, Worker)
    assert worker.id == detail["id"]
    assert worker.status is WorkerStatus.ONLINE
    # Detail includes the currently-executing tasks.
    assert len(worker.current_tasks) == 1
    assert worker.current_tasks[0].id == detail["current_tasks"][0]["id"]


@respx.mock
def test_get_worker_missing_raises_not_found(make_client: ClientFactory) -> None:
    respx.get(f"{_WORKERS_URL}/nope").mock(
        return_value=httpx.Response(
            404,
            json={
                "type": "about:blank",
                "title": "Not Found",
                "status": 404,
                "detail": "worker not found",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(NotFoundError):
        client.get_worker("nope")


# ── enable / disable ────────────────────────────────────────────────


@respx.mock
def test_disable_worker_posts_and_returns_action(make_client: ClientFactory) -> None:
    route = respx.post(f"{_WORKERS_URL}/w1/disable").mock(
        return_value=httpx.Response(200, json={"id": "w1", "status": "disabled"})
    )
    client = make_client()

    action = client.disable_worker("w1")

    assert route.calls.last.request.method == "POST"
    assert isinstance(action, WorkerAction)
    assert action.id == "w1"
    assert action.status is WorkerStatus.DISABLED


@respx.mock
def test_enable_worker_posts_and_returns_action(make_client: ClientFactory) -> None:
    route = respx.post(f"{_WORKERS_URL}/w1/enable").mock(
        return_value=httpx.Response(200, json={"id": "w1", "status": "online"})
    )
    client = make_client()

    action = client.enable_worker("w1")

    assert route.calls.last.request.url.path.endswith("/workers/w1/enable")
    assert isinstance(action, WorkerAction)
    assert action.status is WorkerStatus.ONLINE


@respx.mock
def test_enable_worker_none_on_bare_success(make_client: ClientFactory) -> None:
    # A bare 204 (no body) yields None rather than an empty model.
    respx.post(f"{_WORKERS_URL}/w1/enable").mock(return_value=httpx.Response(204))
    client = make_client()

    assert client.enable_worker("w1") is None


@respx.mock
def test_enable_worker_missing_raises_not_found(make_client: ClientFactory) -> None:
    respx.post(f"{_WORKERS_URL}/nope/enable").mock(
        return_value=httpx.Response(
            404,
            json={
                "type": "about:blank",
                "title": "Not Found",
                "status": 404,
                "detail": "worker not found",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(NotFoundError):
        client.enable_worker("nope")


@respx.mock
def test_disable_worker_missing_raises_not_found(make_client: ClientFactory) -> None:
    respx.post(f"{_WORKERS_URL}/nope/disable").mock(
        return_value=httpx.Response(
            404,
            json={
                "type": "about:blank",
                "title": "Not Found",
                "status": 404,
                "detail": "worker not found",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(NotFoundError):
        client.disable_worker("nope")


# ── retry_worker_failed_tasks ───────────────────────────────────────


@respx.mock
def test_retry_worker_failed_tasks_posts_since_and_dry_run(make_client: ClientFactory) -> None:
    route = respx.post(f"{_WORKERS_URL}/w1/retry-failed-tasks").mock(
        return_value=httpx.Response(
            200,
            json={
                "tasks": 3,
                "jobs": 2,
                "resumed_jobs": 1,
                "skipped_jobs": [{"id": "job-9", "reason": "job is canceled"}],
                "failed_jobs": ["job-4"],
            },
        )
    )
    client = make_client()

    result = client.retry_worker_failed_tasks(
        "w1", datetime(2026, 11, 28, 9, 0, tzinfo=timezone.utc), dry_run=True
    )

    assert route.calls.last.request.method == "POST"
    assert json.loads(route.calls.last.request.content) == {
        "since": "2026-11-28T09:00:00+00:00",
        "dry_run": True,
    }
    assert result == WorkerRetryResult(
        tasks=3,
        jobs=2,
        resumed_jobs=1,
        skipped_jobs=[SkippedJob(id="job-9", reason="job is canceled")],
        failed_jobs=["job-4"],
    )


@respx.mock
def test_retry_worker_failed_tasks_mistyped_failed_jobs_is_empty(
    make_client: ClientFactory,
) -> None:
    respx.post(f"{_WORKERS_URL}/w1/retry-failed-tasks").mock(
        return_value=httpx.Response(
            200,
            json={"tasks": 0, "jobs": 0, "resumed_jobs": 0, "failed_jobs": "job-1"},
        )
    )
    client = make_client()

    result = client.retry_worker_failed_tasks("w1", datetime(2026, 11, 28, tzinfo=timezone.utc))

    assert result.failed_jobs == []


@respx.mock
def test_retry_worker_failed_tasks_missing_skipped_jobs_is_empty(
    make_client: ClientFactory,
) -> None:
    respx.post(f"{_WORKERS_URL}/w1/retry-failed-tasks").mock(
        return_value=httpx.Response(200, json={"tasks": 0, "jobs": 0, "resumed_jobs": 0})
    )
    client = make_client()

    result = client.retry_worker_failed_tasks("w1", datetime(2026, 11, 28, tzinfo=timezone.utc))

    assert result.skipped_jobs == []
    assert result.failed_jobs == []


@respx.mock
def test_retry_worker_failed_tasks_rejects_naive_since(make_client: ClientFactory) -> None:
    route = respx.post(f"{_WORKERS_URL}/w1/retry-failed-tasks")
    client = make_client()

    with pytest.raises(ValueError, match="since must be timezone-aware"):
        client.retry_worker_failed_tasks("w1", datetime(2026, 11, 28, 9, 0))

    assert not route.called


@respx.mock
def test_retry_worker_failed_tasks_not_found(make_client: ClientFactory) -> None:
    respx.post(f"{_WORKERS_URL}/nope/retry-failed-tasks").mock(
        return_value=httpx.Response(
            404,
            json={
                "type": "about:blank",
                "title": "Not Found",
                "status": 404,
                "detail": "worker not found",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(NotFoundError):
        client.retry_worker_failed_tasks("nope", datetime(2026, 11, 28, tzinfo=timezone.utc))


# ── remove_worker ───────────────────────────────────────────────────


@respx.mock
def test_remove_worker_deletes(make_client: ClientFactory) -> None:
    route = respx.delete(f"{_WORKERS_URL}/w1").mock(return_value=httpx.Response(204))
    client = make_client()

    client.remove_worker("w1")

    assert route.calls.last.request.method == "DELETE"
    assert route.calls.last.request.url.path.endswith("/workers/w1")


@respx.mock
def test_remove_worker_not_removable_raises_conflict(make_client: ClientFactory) -> None:
    respx.delete(f"{_WORKERS_URL}/w1").mock(
        return_value=httpx.Response(
            409,
            json={
                "type": "about:blank",
                "title": "Conflict",
                "status": 409,
                "detail": "worker is not removable",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(ConflictError):
        client.remove_worker("w1")


@respx.mock
def test_remove_worker_missing_raises_not_found(make_client: ClientFactory) -> None:
    respx.delete(f"{_WORKERS_URL}/nope").mock(
        return_value=httpx.Response(
            404,
            json={
                "type": "about:blank",
                "title": "Not Found",
                "status": 404,
                "detail": "worker not found",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(NotFoundError):
        client.remove_worker("nope")


# ── health, auto-disable and exclusions ─────────────────────────────


def test_worker_health_and_disable_fields_parse() -> None:
    worker = Worker.from_dict(
        _worker(
            "w1",
            status="disabled",
            health_reason="scratch disk full",
            disabled_reason="failed tasks of 3 jobs in 1h",
            disabled_auto=True,
            disabled_at="2026-11-28T09:30:00Z",
        )
    )
    assert worker.health_reason == "scratch disk full"
    assert worker.disabled_reason == "failed tasks of 3 jobs in 1h"
    assert worker.disabled_auto is True
    assert worker.disabled_at == datetime(2026, 11, 28, 9, 30, tzinfo=timezone.utc)


def test_worker_older_payload_without_health_fields_parses() -> None:
    worker = Worker.from_dict(_worker("w1"))
    assert worker.health_reason is None
    assert worker.disabled_reason is None
    assert worker.disabled_auto is False
    assert worker.disabled_at is None
    assert worker.excluded_jobs == []


def test_worker_detail_excluded_jobs_parse() -> None:
    worker = Worker.from_dict(
        _worker(
            "w1",
            excluded_jobs=[
                {
                    "job_id": "j1",
                    "job_name": "Shot 010",
                    "failures": 3,
                    "excluded_until": "2026-11-28T11:00:00Z",
                    "first_excluded_at": "2026-11-28T09:00:00Z",
                    "first_failed_at": "2026-11-28T08:40:00Z",
                },
                "not-an-object",
            ],
        )
    )
    assert len(worker.excluded_jobs) == 1
    job = worker.excluded_jobs[0]
    assert (job.job_id, job.job_name, job.failures) == ("j1", "Shot 010", 3)
    assert job.excluded_until == datetime(2026, 11, 28, 11, 0, tzinfo=timezone.utc)
    assert job.first_excluded_at == datetime(2026, 11, 28, 9, 0, tzinfo=timezone.utc)
    assert job.first_failed_at == datetime(2026, 11, 28, 8, 40, tzinfo=timezone.utc)


# ── identity, power, EXPR limits and extensions ─────────────────────


def test_worker_identity_power_and_expr_fields_parse() -> None:
    reason = (
        "worker EXPR limits are tighter than this server's: it allows 1000000 "
        "operations per expression evaluation but this server accepts expressions "
        "costing up to 2000000 (expr.operation_limit vs openjd.expr_operation_limit)"
    )
    worker = Worker.from_dict(
        _worker(
            "w1",
            name="node-01-gpu",
            arch="arm64",
            cloud_instance_id="i-0abc123",
            has_wake_address=True,
            power_state="wake_failed",
            power_reason="no heartbeat within 10m",
            power_state_at="2026-12-18T09:30:00Z",
            expr_limits={
                "operation_limit": 1_000_000,
                "memory_limit": 20_000_000,
                "assignment_positions": 10_000,
                "assignment_retained_bytes": 20_000_000,
                "let_retained_bytes": 10_000_000,
            },
            expr_limits_reported=True,
            expr_withheld_reason=reason,
            extensions=["SQI_LOG_CHECKS"],
        )
    )
    assert worker.name == "node-01-gpu"
    assert worker.arch == "arm64"
    assert worker.cloud_instance_id == "i-0abc123"
    assert worker.has_wake_address is True
    assert worker.power_state == WorkerPowerState.WAKE_FAILED
    assert worker.power_reason == "no heartbeat within 10m"
    assert worker.power_state_at == datetime(2026, 12, 18, 9, 30, tzinfo=timezone.utc)
    assert worker.expr_limits == WorkerExprLimits(
        operation_limit=1_000_000,
        memory_limit=20_000_000,
        assignment_positions=10_000,
        assignment_retained_bytes=20_000_000,
        let_retained_bytes=10_000_000,
    )
    assert worker.expr_limits_reported is True
    assert worker.expr_withheld_reason == reason
    assert worker.extensions == ["SQI_LOG_CHECKS"]


def test_worker_older_payload_without_identity_power_or_expr_fields_parses() -> None:
    worker = Worker.from_dict(_worker("w1"))
    assert worker.name is None
    assert worker.arch is None
    assert worker.cloud_instance_id is None
    assert worker.has_wake_address is False
    assert worker.power_state == WorkerPowerState.AWAKE
    assert worker.power_reason is None
    assert worker.power_state_at is None
    assert worker.expr_limits is None
    assert worker.expr_limits_reported is False
    assert worker.expr_withheld_reason is None
    assert worker.extensions == []


def test_worker_unknown_power_state_is_preserved() -> None:
    worker = Worker.from_dict(_worker("w1", power_state="hibernating"))
    assert worker.power_state == "hibernating"


def test_worker_mistyped_expr_fields_fall_back() -> None:
    worker = Worker.from_dict(
        _worker("w1", expr_limits="lots", extensions="SQI_LOG_CHECKS", power_state=7)
    )
    assert worker.expr_limits is None
    assert worker.extensions == []
    assert worker.power_state == WorkerPowerState.AWAKE


def test_worker_expr_limits_mistyped_member_falls_back_to_zero() -> None:
    worker = Worker.from_dict(
        _worker("w1", expr_limits={"operation_limit": "1e6", "memory_limit": True})
    )
    assert worker.expr_limits == WorkerExprLimits(
        operation_limit=0,
        memory_limit=0,
        assignment_positions=0,
        assignment_retained_bytes=0,
        let_retained_bytes=0,
    )


@respx.mock
def test_disable_worker_sends_the_reason(make_client: ClientFactory) -> None:
    route = respx.post(f"{_WORKERS_URL}/w1/disable").mock(
        return_value=httpx.Response(200, json={"id": "w1", "status": "disabled"})
    )
    make_client().disable_worker("w1", reason="GPU swap")
    assert json.loads(route.calls.last.request.content) == {"reason": "GPU swap"}


@respx.mock
def test_disable_worker_without_a_reason_sends_no_body(make_client: ClientFactory) -> None:
    route = respx.post(f"{_WORKERS_URL}/w1/disable").mock(
        return_value=httpx.Response(200, json={"id": "w1", "status": "disabled"})
    )
    make_client().disable_worker("w1")
    assert route.calls.last.request.content == b""
