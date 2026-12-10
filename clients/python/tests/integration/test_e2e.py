# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""End-to-end integration tests against real sqi-server / sqi-worker binaries.

Run with ``pytest -m integration`` (deselected from the default unit run). The
harness fixtures (``server``, ``client``, ``worker_farm``) live in conftest.py
and skip cleanly when the binaries are unavailable.
"""

from __future__ import annotations

import json
import re
import time
import uuid
from pathlib import Path

import pytest

from sqi_client import JobStatus, NotFoundError, SqiClient, TaskStatus, WorkerStatus
from sqi_client.cli import ExitCode, main
from tests.integration.conftest import Server, WorkerFarm

# These boot real binaries and run real jobs, so they need a wall-clock budget
# well above the unit suite's global timeout (and above the tests' own internal
# poll timeouts) to avoid the harness timeout pre-empting a clean failure.
pytestmark = [pytest.mark.integration, pytest.mark.timeout(180)]

# A single-step OpenJD job whose echo output we can assert on in the logs.
_ECHO_JOB = """specificationVersion: "jobtemplate-2023-09"
name: sqi-sdk integration echo
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: echo
          args:
            - "hello from sqi-sdk integration"
"""

# A job whose command exits non-zero, so its task ends in the failed state.
_FAILING_JOB = """specificationVersion: "jobtemplate-2023-09"
name: sqi-sdk integration fail
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: sh
          args:
            - "-c"
            - "exit 7"
"""

# A parameter-space job that expands to several sleeping tasks, each requiring a
# seat in a named usage pool. "POOL_NAME" is replaced with the test's unique
# pool name before submission. The worker has 4 concurrency slots, so absent
# usage gating these tasks would run in parallel — the pool's max_concurrent
# is the only thing that can hold them to a lower concurrency.
_USAGE_POOL_SLEEP_JOB = """specificationVersion: "jobtemplate-2023-09"
name: sqi-sdk integration usage pool sleep
steps:
  - name: Run
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "1-3"
    hostRequirements:
      amounts:
        - name: amount.worker.usagepool.POOL_NAME
          min: 1
    script:
      actions:
        onRun:
          command: sh
          args:
            - "-c"
            - "sleep 2"
"""

_ECHO_TEXT = "hello from sqi-sdk integration"


def _poll_task_logs(client: SqiClient, task_id: str, needle: str, timeout: float) -> str:
    """Poll get_task_logs until ``needle`` appears, returning the full log text."""
    deadline = time.monotonic() + timeout
    text = ""
    while time.monotonic() < deadline:
        page = client.get_task_logs(task_id)
        text = "".join(chunk.data for chunk in page.items)
        if needle in text:
            return text
        time.sleep(0.5)
    return text


def _first_task_id(client: SqiClient, job_id: str, timeout: float) -> str:
    """Poll list_job_tasks until the job has at least one task; return its id."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        page = client.list_job_tasks(job_id)
        if page.items:
            return page.items[0].id
        time.sleep(0.3)
    raise AssertionError(f"job {job_id} produced no tasks within {timeout}s")


# ── Submit, execute, query logs ──────────────────────────────────────


def test_submit_execute_and_fetch_logs(client: SqiClient, worker_farm: WorkerFarm) -> None:
    job = client.submit_and_wait(
        _ECHO_JOB,
        farm_id=worker_farm.farm_id,
        queue_id=worker_farm.queue_id,
        owner="integration",
        poll_interval=0.5,
        timeout=60.0,
    )
    assert job.status is JobStatus.COMPLETED

    task = client.list_job_tasks(job.id).items[0]
    logs = _poll_task_logs(client, task.id, _ECHO_TEXT, timeout=15.0)
    assert _ECHO_TEXT in logs


# ── Every mutating endpoint ──────────────────────────────────────────


def test_management_endpoints(client: SqiClient, worker_farm: WorkerFarm) -> None:
    # Pause/resume/priority/cancel need a job that stays pending, so use a fresh
    # farm/queue with no worker bound to it.
    idle_farm = client.create_farm(name="sqi-sdk mgmt farm")
    idle_queue = client.create_queue(farm_id=idle_farm.id, name="sqi-sdk mgmt queue")

    job = client.submit_job(_ECHO_JOB, farm_id=idle_farm.id, queue_id=idle_queue.id)
    assert client.get_job(job.id).status is JobStatus.PENDING

    assert client.pause_job(job.id).status is JobStatus.PAUSED
    assert client.resume_job(job.id).status is JobStatus.PENDING
    assert client.set_job_priority(job.id, 90).priority == 90
    client.cancel_job(job.id)
    assert client.get_job(job.id).status is JobStatus.CANCELED

    # Retry needs a genuinely failed task, so run a failing job on the worker.
    # Pin max_attempts=1 so the task goes terminal-failed on its first attempt
    # rather than exhausting the default auto-retry policy (3 attempts, 30s
    # backoff), which would blow past the wait timeout below.
    failed = client.submit_and_wait(
        _FAILING_JOB,
        farm_id=worker_farm.farm_id,
        queue_id=worker_farm.queue_id,
        max_attempts=1,
        poll_interval=0.5,
        timeout=60.0,
    )
    assert failed.status is JobStatus.FAILED
    failed_task = next(
        t for t in client.list_job_tasks(failed.id).items if t.status is TaskStatus.FAILED
    )
    retry = client.retry_task(failed_task.id)
    assert retry.task_id == failed_task.id

    # Disable then re-enable the worker. The worker is session-scoped and shared
    # with the other tests, so always restore it — even if the disabled-state
    # assertion fails — to avoid cascading a hang into the next test.
    disabled = client.disable_worker(worker_farm.worker_id)
    restored = None
    try:
        assert disabled is not None
        assert disabled.status is WorkerStatus.DISABLED
    finally:
        restored = client.enable_worker(worker_farm.worker_id)
    assert restored is not None
    assert restored.status is not WorkerStatus.DISABLED


# ── Live WebSocket log tailing ───────────────────────────────────────


def test_websocket_live_log_tail(client: SqiClient, worker_farm: WorkerFarm) -> None:
    pytest.importorskip("websockets")

    job = client.submit_job(_ECHO_JOB, farm_id=worker_farm.farm_id, queue_id=worker_farm.queue_id)
    # The task exists at submit time, before the worker picks it up. Subscribing
    # with since_seq=0 replays anything already buffered, so the echo output
    # arrives whether it was written before or after the subscription.
    task_id = _first_task_id(client, job.id, timeout=30.0)

    # Live-tail over WebSocket until the echoed line arrives.
    live_text = ""
    for chunk in client.tail_task_logs_live(task_id, from_seq=0):
        live_text += chunk.data
        if _ECHO_TEXT in chunk.data:
            break
    assert _ECHO_TEXT in live_text

    # What arrived live matches what polling returns after the job finishes.
    client.wait_for_job(job.id, poll_interval=0.5, timeout=60.0)
    polled = _poll_task_logs(client, task_id, _ECHO_TEXT, timeout=15.0)
    assert _ECHO_TEXT in polled


# ── Usage-pool concurrency gating ────────────────────────────────────


def test_usage_pool_caps_concurrent_tasks(client: SqiClient, worker_farm: WorkerFarm) -> None:
    # A pool with a single seat: at most one task holding it may run at a time,
    # globally across the farm.
    pool_name = f"it-pool-{uuid.uuid4().hex[:8]}"
    pool = client.create_usage_pool(name=pool_name, max_concurrent=1)

    template = _USAGE_POOL_SLEEP_JOB.replace("POOL_NAME", pool_name)
    job = client.submit_job(template, farm_id=worker_farm.farm_id, queue_id=worker_farm.queue_id)

    # Sample live utilization while the job runs. Each task sleeps ~2s and the
    # worker has 4 free slots, so without gating the in-use count would climb
    # above 1; gating must hold it at or below the pool's max_concurrent.
    terminal = {JobStatus.COMPLETED, JobStatus.FAILED, JobStatus.CANCELED}
    max_seen = 0
    deadline = time.monotonic() + 120.0
    while time.monotonic() < deadline:
        max_seen = max(max_seen, client.get_usage_pool(pool.id).in_use)
        if client.get_job(job.id).status in terminal:
            break
        time.sleep(0.2)

    job = client.wait_for_job(job.id, poll_interval=0.5, timeout=30.0)
    assert job.status is JobStatus.COMPLETED
    # The pool was genuinely exercised (a seat was held at least once)...
    assert max_seen >= 1, "expected at least one active usage claim during the run"
    # ...and never exceeded its single seat.
    assert max_seen <= 1, f"usage pool exceeded its cap: saw {max_seen} concurrent claims"

    # Every seat is released once the job reaches a terminal state — no leak.
    assert client.get_usage_pool(pool.id).in_use == 0


# A product template with a parameter that carries a userInterface hint, plus a
# static template name we expect the submit-time override to beat.
_PRODUCT_TEMPLATE = """specificationVersion: "jobtemplate-2023-09"
name: sdk-int-template-name
parameterDefinitions:
  - name: Message
    type: STRING
    default: hi
    userInterface:
      control: LINE_EDIT
      label: Message to echo
      groupLabel: Input
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: echo
          args:
            - "{{Param.Message}}"
"""


def test_product_create_parameters_and_submit(client: SqiClient) -> None:
    """create_product → get_product_parameters → submit_product_job (name override).

    A single depth test for the three product endpoints plus the job-name
    override, run against the real server and OpenJD parser — the cross-wire
    contract the respx-mocked unit tests cannot verify. No worker is needed: the
    job is asserted at creation (PENDING), not execution.
    """
    farm = client.create_farm(name=f"sdk-prod-farm-{uuid.uuid4().hex[:8]}")
    queue = client.create_queue(farm_id=farm.id, name="default")
    product_name = f"sdk-int-product-{uuid.uuid4().hex[:8]}"

    created = client.create_product(
        name=product_name,
        title="SDK Integration Product",
        template=_PRODUCT_TEMPLATE,
        format="yaml",
    )
    assert created.name == product_name
    assert created.source == "custom"

    # get_product_parameters: the parsed parameter and its userInterface hint must
    # round-trip through the real OpenJD parser (Go → wire → Python model).
    params = client.get_product_parameters(product_name)
    by_name = {p.name: p for p in params}
    assert "Message" in by_name
    message = by_name["Message"]
    assert message.type == "STRING"
    assert message.default == "hi"
    assert message.user_interface is not None
    assert message.user_interface.control == "LINE_EDIT"
    assert message.user_interface.label == "Message to echo"
    assert message.user_interface.group_label == "Input"

    # submit_product_job with a job-name override: the persisted job name must be
    # the override, not the template's static name, and the parameter must bind.
    override = "SDK Override Job"
    job = client.submit_product_job(
        product_name,
        farm_id=farm.id,
        queue_id=queue.id,
        job_name=override,
        parameters={"Message": "from-integration"},
    )
    assert job.name == override
    assert job.name != "sdk-int-template-name"
    # No worker is running, so the job sits PENDING — creation is the assertion.
    assert client.get_job(job.id).status is JobStatus.PENDING

    # Custom products are deletable, and the delete removes the product.
    client.delete_product(product_name)
    with pytest.raises(NotFoundError):
        client.get_product(product_name)


# ── The sqi command ──────────────────────────────────────────────────

# A job that runs long enough for `sqi job watch` to be following it before its
# task ends, so the task's end arrives as a live push. The sleep leaves several
# seconds of margin over subscribing on a loaded CI runner.
_SLOW_ECHO_JOB = """specificationVersion: "jobtemplate-2023-09"
name: sqi-sdk integration cli slow echo
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: sh
          args:
            - "-c"
            - "sleep 8; echo done"
"""

# A job whose task writes a known line and then fails, for the failure summary.
_CLI_FAILING_JOB = """specificationVersion: "jobtemplate-2023-09"
name: sqi-sdk integration cli fail
steps:
  - name: Run
    script:
      actions:
        onRun:
          command: sh
          args:
            - "-c"
            - "echo LOG_TAIL_MARKER_7f3a; exit 1"
"""

_LOG_MARKER = "LOG_TAIL_MARKER_7f3a"

# `sqi job watch` text lines start with the event's UTC time to the second.
_WATCH_LINE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z (job|task|progress) ")


def _cli_env(tmp_path: Path) -> dict[str, str]:
    """An environment for ``main`` that names no credential and no real settings file."""
    return {"SQI_SUBMITTER_SETTINGS": str(tmp_path / "no-settings.json")}


@pytest.fixture
def _no_ambient_credential(monkeypatch: pytest.MonkeyPatch) -> None:
    # SqiClient falls back to these when given no token; keep the caller's out.
    monkeypatch.delenv("SQI_TOKEN", raising=False)
    monkeypatch.delenv("SQI_API_KEY", raising=False)


@pytest.mark.usefixtures("_no_ambient_credential")
def test_cli_wait_completed_job(
    client: SqiClient,
    server: Server,
    worker_farm: WorkerFarm,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    pytest.importorskip("websockets")
    job = client.submit_job(_ECHO_JOB, farm_id=worker_farm.farm_id, queue_id=worker_farm.queue_id)

    code = main(
        ["job", "wait", job.id, "--server", server.base_url, "--timeout", "60"],
        environ=_cli_env(tmp_path),
    )

    out, err = capsys.readouterr()
    assert code == ExitCode.COMPLETED, err
    assert out == f"job {job.id} completed ({job.name})\n"
    assert err == ""
    assert client.get_job(job.id).status is JobStatus.COMPLETED


@pytest.mark.usefixtures("_no_ambient_credential")
def test_cli_wait_failed_job_prints_log_tail(
    client: SqiClient,
    server: Server,
    worker_farm: WorkerFarm,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    pytest.importorskip("websockets")
    # One attempt, so the task fails for good on its first run.
    job = client.submit_job(
        _CLI_FAILING_JOB,
        farm_id=worker_farm.farm_id,
        queue_id=worker_farm.queue_id,
        max_attempts=1,
    )

    code = main(
        ["job", "wait", job.id, "--server", server.base_url, "--timeout", "60"],
        environ=_cli_env(tmp_path),
    )

    out, err = capsys.readouterr()
    assert code == ExitCode.FAILED, err
    lines = out.splitlines()
    assert lines[0] == f"job {job.id} failed ({job.name})"
    task = client.list_job_tasks(job.id).items[0]
    assert lines[1].startswith(f"task {task.name} ({task.id}) attempt 1 on ")
    assert re.search(r"last \d+ log lines? of attempt 1:", out)
    assert f"    {_LOG_MARKER}" in lines


@pytest.mark.usefixtures("_no_ambient_credential")
def test_cli_wait_failed_job_json(
    client: SqiClient,
    server: Server,
    worker_farm: WorkerFarm,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    pytest.importorskip("websockets")
    job = client.submit_job(
        _CLI_FAILING_JOB,
        farm_id=worker_farm.farm_id,
        queue_id=worker_farm.queue_id,
        max_attempts=1,
    )

    code = main(
        ["job", "wait", job.id, "--server", server.base_url, "--timeout", "60", "--json"],
        environ=_cli_env(tmp_path),
    )

    out, err = capsys.readouterr()
    assert code == ExitCode.FAILED, err
    body = json.loads(out)
    assert body["job"] == {"id": job.id, "name": job.name, "status": "failed"}
    assert body["more_failed_tasks"] == 0
    [failed] = body["failed_tasks"]
    assert failed["attempt"] == 1
    assert failed["worker_id"] == worker_farm.worker_id
    assert _LOG_MARKER in failed["log_tail"]


@pytest.mark.usefixtures("_no_ambient_credential")
def test_cli_wait_unknown_job_exits_4(
    server: Server, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    pytest.importorskip("websockets")
    missing = str(uuid.uuid4())

    code = main(
        ["job", "wait", missing, "--server", server.base_url, "--timeout", "30"],
        environ=_cli_env(tmp_path),
    )

    out, err = capsys.readouterr()
    assert code == ExitCode.NOT_FOUND
    assert out == ""
    assert err.startswith(f"sqi: job {missing} not found")


@pytest.mark.usefixtures("_no_ambient_credential")
def test_cli_watch_ends_with_job_line(
    client: SqiClient,
    server: Server,
    worker_farm: WorkerFarm,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    pytest.importorskip("websockets")
    job = client.submit_job(
        _SLOW_ECHO_JOB, farm_id=worker_farm.farm_id, queue_id=worker_farm.queue_id
    )

    code = main(
        ["job", "watch", job.id, "--server", server.base_url, "--timeout", "60"],
        environ=_cli_env(tmp_path),
    )

    out, err = capsys.readouterr()
    assert code == ExitCode.COMPLETED, err
    lines = out.splitlines()
    assert lines, "watch printed nothing"
    assert all(_WATCH_LINE.match(line) for line in lines), out
    assert lines[-1].endswith(" job completed")
    # The task ran after the watch began, so its end arrived as a live push.
    task = client.list_job_tasks(job.id).items[0]
    assert any(
        line.endswith(f" task {task.name} succeeded on {worker_farm.worker_id}") for line in lines
    ), out
