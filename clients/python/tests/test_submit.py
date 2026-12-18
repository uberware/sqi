# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for raw OpenJD job submission.

HTTP is mocked at the transport layer with respx; no server runs.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import httpx
import pytest
import respx

from sqi_client.errors import ValidationError
from sqi_client.models import Job, JobStatus
from tests.conftest import BASE_URL, ClientFactory

_JOBS_URL = f"{BASE_URL}/api/v1/jobs"

_JOB_RESPONSE: dict[str, Any] = {
    "id": "018f1a2b-3c4d-7e5f-a6b7-c8d9e0f12345",
    "farm_id": "farm-1",
    "queue_id": "queue-1",
    "name": "My Render Job",
    "owner": "alice",
    "submitter": "",
    "priority": 50,
    "status": "pending",
    "template_format": "yaml",
    "created_at": "2026-01-15T10:00:00Z",
    "updated_at": "2026-01-15T10:00:00Z",
}

_YAML_TEMPLATE = (
    "specificationVersion: jobtemplate-2025-09\n"
    "name: My Render Job\n"
    "steps:\n"
    "  - name: Render\n"
    "    script:\n"
    "      actions:\n"
    "        onRun:\n"
    "          command: echo\n"
)

_DICT_TEMPLATE: dict[str, Any] = {
    "specificationVersion": "jobtemplate-2025-09",
    "name": "My Render Job",
    "steps": [{"name": "Render"}],
}


def _created() -> httpx.Response:
    return httpx.Response(201, json=_JOB_RESPONSE)


# ── Return value ────────────────────────────────────────────────────


@respx.mock
def test_submit_returns_parsed_job(make_client: ClientFactory) -> None:
    respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    job = client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    assert isinstance(job, Job)
    assert job.id == "018f1a2b-3c4d-7e5f-a6b7-c8d9e0f12345"
    assert job.status is JobStatus.PENDING


# ── Template input types + content-type selection ──────────────


@respx.mock
def test_dict_template_is_json(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    request = route.calls.last.request
    assert request.headers["Content-Type"] == "application/json"
    # Body is the dict serialized to JSON and round-trips back to it.
    assert json.loads(request.content) == _DICT_TEMPLATE


@respx.mock
def test_json_string_template_is_json(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()
    payload = json.dumps(_DICT_TEMPLATE)

    client.submit_job(payload, farm_id="farm-1", queue_id="queue-1")

    request = route.calls.last.request
    assert request.headers["Content-Type"] == "application/json"
    # A string is sent verbatim, not re-serialized.
    assert request.content.decode() == payload


@respx.mock
def test_yaml_string_template_is_yaml(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_YAML_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    request = route.calls.last.request
    assert request.headers["Content-Type"] == "application/x-yaml"
    assert request.content.decode() == _YAML_TEMPLATE


@respx.mock
def test_yaml_path_template_is_yaml(make_client: ClientFactory, tmp_path: Path) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()
    template_file = tmp_path / "job.yaml"
    template_file.write_text(_YAML_TEMPLATE)

    client.submit_job(template_file, farm_id="farm-1", queue_id="queue-1")

    request = route.calls.last.request
    assert request.headers["Content-Type"] == "application/x-yaml"
    assert request.content.decode() == _YAML_TEMPLATE


@respx.mock
def test_yml_path_with_json_content_still_yaml(make_client: ClientFactory, tmp_path: Path) -> None:
    # A .yml path is always treated as YAML, even if its bytes happen to parse as
    # JSON (JSON is a subset of YAML).
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()
    template_file = tmp_path / "job.yml"
    template_file.write_text(json.dumps(_DICT_TEMPLATE))

    client.submit_job(template_file, farm_id="farm-1", queue_id="queue-1")

    assert route.calls.last.request.headers["Content-Type"] == "application/x-yaml"


@respx.mock
def test_json_path_template_is_json(make_client: ClientFactory, tmp_path: Path) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()
    template_file = tmp_path / "job.json"
    template_file.write_text(json.dumps(_DICT_TEMPLATE))

    client.submit_job(template_file, farm_id="farm-1", queue_id="queue-1")

    request = route.calls.last.request
    assert request.headers["Content-Type"] == "application/json"
    assert json.loads(request.content) == _DICT_TEMPLATE


def test_unsupported_template_type_raises(make_client: ClientFactory) -> None:
    client = make_client()
    with pytest.raises(TypeError):
        client.submit_job(12345, farm_id="farm-1", queue_id="queue-1")  # type: ignore[arg-type]


def test_unserializable_dict_raises_value_error(make_client: ClientFactory) -> None:
    # A dict carrying a non-JSON-serializable value must surface as ValueError,
    # not collide with the wrong-type TypeError.
    client = make_client()
    with pytest.raises(ValueError, match="not JSON-serializable"):
        client.submit_job(
            {"name": "bad", "extra": {1, 2, 3}},  # a set is not JSON-serializable
            farm_id="farm-1",
            queue_id="queue-1",
        )


@respx.mock
def test_empty_string_template_sent_as_yaml(make_client: ClientFactory) -> None:
    # An empty template is not parseable as JSON, so it sniffs to YAML and is
    # sent verbatim; the server is left to reject the empty body.
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job("", farm_id="farm-1", queue_id="queue-1")

    request = route.calls.last.request
    assert request.headers["Content-Type"] == "application/x-yaml"
    assert request.content == b""


@respx.mock
def test_unsuffixed_path_is_sniffed_by_content(make_client: ClientFactory, tmp_path: Path) -> None:
    # A path whose suffix is neither .yaml/.yml nor .json falls back to sniffing
    # the file's bytes: YAML content -> application/x-yaml.
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()
    template_file = tmp_path / "job.openjd"
    template_file.write_text(_YAML_TEMPLATE)

    client.submit_job(template_file, farm_id="farm-1", queue_id="queue-1")

    assert route.calls.last.request.headers["Content-Type"] == "application/x-yaml"


# ── Query parameter encoding ────────────────────────────────────────


@respx.mock
def test_required_params_only_omits_optionals(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    params = route.calls.last.request.url.params
    assert params["farm_id"] == "farm-1"
    assert params["queue_id"] == "queue-1"
    # None-valued optionals never appear in the URL.
    assert "owner" not in params
    assert "priority" not in params
    assert "project" not in params


@respx.mock
def test_optional_params_encoded_when_set(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(
        _DICT_TEMPLATE,
        farm_id="farm-1",
        queue_id="queue-1",
        owner="alice",
        priority=90,
        project="my-film",
    )

    params = route.calls.last.request.url.params
    assert params["owner"] == "alice"
    assert params["priority"] == "90"
    assert params["project"] == "my-film"


# ── Validation failures ─────────────────────────────────────────────


@respx.mock
def test_422_becomes_validation_error(make_client: ClientFactory) -> None:
    detail = "step 'Render' references undefined parameter 'Frames'"
    respx.post(_JOBS_URL).mock(
        return_value=httpx.Response(
            422,
            json={
                "type": "about:blank",
                "title": "Unprocessable Entity",
                "status": 422,
                "detail": detail,
                "instance": "a1b2c3d4e5f60708",
            },
            headers={"Content-Type": "application/problem+json"},
        )
    )
    client = make_client()

    with pytest.raises(ValidationError) as excinfo:
        client.submit_job(_YAML_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    err = excinfo.value
    assert err.status == 422
    assert err.detail == detail
    # The detail is surfaced verbatim so a submitter can show it to the artist.
    assert detail in str(err)


# ── Retry policy overrides ──────────────────────────────────────────


@respx.mock
def test_submit_retry_policy_params_omitted_by_default(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    params = route.calls.last.request.url.params
    assert "max_attempts" not in params
    assert "retry_delay_seconds" not in params
    assert "failure_limit" not in params


@respx.mock
def test_submit_sends_retry_query_params(make_client: ClientFactory) -> None:
    response = dict(_JOB_RESPONSE, max_attempts=5, retry_delay_seconds=30, failure_limit=25)
    route = respx.post(_JOBS_URL).mock(return_value=httpx.Response(201, json=response))
    client = make_client()

    job = client.submit_job(
        _DICT_TEMPLATE,
        farm_id="farm-1",
        queue_id="queue-1",
        max_attempts=5,
        retry_delay_seconds=30,
        failure_limit=25,
    )

    params = route.calls.last.request.url.params
    assert params["max_attempts"] == "5"
    assert params["retry_delay_seconds"] == "30"
    assert params["failure_limit"] == "25"
    assert job.max_attempts == 5
    assert job.retry_delay_seconds == 30
    assert job.failure_limit == 25


# ── Cross-job dependencies ───────────────────────────────────────────


@respx.mock
def test_submit_depends_on_omitted_by_default(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    params = route.calls.last.request.url.params
    assert "depends_on" not in params


@respx.mock
def test_submit_sends_depends_on_as_repeated_query_params(make_client: ClientFactory) -> None:
    response = dict(_JOB_RESPONSE, status="blocked", depends_on=["a", "b"])
    route = respx.post(_JOBS_URL).mock(return_value=httpx.Response(201, json=response))
    client = make_client()

    job = client.submit_job(
        _DICT_TEMPLATE,
        farm_id="farm-1",
        queue_id="queue-1",
        depends_on=["a", "b"],
    )

    # httpx encodes a list-valued param as repeated query keys.
    assert route.calls.last.request.url.params.get_list("depends_on") == ["a", "b"]
    assert job.depends_on == ["a", "b"]


def test_job_from_dict_depends_on_defaults_to_empty_list() -> None:
    job = Job.from_dict(_JOB_RESPONSE)
    assert job.depends_on == []


@respx.mock
def test_submit_is_not_retried(make_client: ClientFactory) -> None:
    # POST is non-idempotent: a transient 500 must surface immediately, not retry.
    route = respx.post(_JOBS_URL).mock(return_value=httpx.Response(500))
    client = make_client(max_attempts=3, retry_backoff=0.0, retry_jitter=False)

    from sqi_client.errors import ServerError

    with pytest.raises(ServerError):
        client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    assert route.call_count == 1


# ── estimated_seconds ───────────────────────────────────────────────


@respx.mock
def test_submit_sends_estimated_seconds_query(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="f", queue_id="q", estimated_seconds=3600)

    assert route.calls.last.request.url.params["estimated_seconds"] == "3600"


@respx.mock
def test_submit_omits_estimated_seconds_when_none(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="f", queue_id="q")

    assert "estimated_seconds" not in route.calls.last.request.url.params


@respx.mock
def test_submit_rejects_out_of_range_estimate(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    for bad in (0, -1, 2147483648):
        with pytest.raises(ValueError, match="estimated_seconds"):
            client.submit_job(_DICT_TEMPLATE, farm_id="f", queue_id="q", estimated_seconds=bad)
    assert not route.called


@respx.mock
@pytest.mark.parametrize("bad", [True, 1.5, 3600.0])
def test_submit_rejects_non_integer_estimate(make_client: ClientFactory, bad: Any) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    with pytest.raises(ValueError, match="estimated_seconds"):
        client.submit_job(_DICT_TEMPLATE, farm_id="f", queue_id="q", estimated_seconds=bad)
    assert not route.called


# ── Submitting paused ────────────────────────────────────────────────


@respx.mock
def test_submit_paused_omitted_by_default(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    assert "paused" not in route.calls.last.request.url.params


@respx.mock
def test_submit_paused_sends_paused_true(make_client: ClientFactory) -> None:
    response = dict(_JOB_RESPONSE, status="paused")
    route = respx.post(_JOBS_URL).mock(return_value=httpx.Response(201, json=response))
    client = make_client()

    job = client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1", paused=True)

    assert route.calls.last.request.url.params.get("paused") == "true"
    assert job.status == "paused"


@respx.mock
def test_note_sent_as_query_param(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1", note="v3 lighting")
    assert route.calls.last.request.url.params["note"] == "v3 lighting"

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")
    assert "note" not in route.calls.last.request.url.params


@respx.mock
def test_submit_job_sends_worker_failure_policy(make_client: ClientFactory) -> None:
    response = dict(_JOB_RESPONSE, worker_failure_limit=0, worker_failure_cooldown_seconds=120)
    route = respx.post(f"{BASE_URL}/api/v1/jobs").mock(
        return_value=httpx.Response(201, json=response)
    )
    job = make_client().submit_job(
        {"name": "x"},
        farm_id="f",
        queue_id="q",
        worker_failure_limit=0,
        worker_failure_cooldown_seconds=120,
    )
    params = route.calls.last.request.url.params
    assert params["worker_failure_limit"] == "0"
    assert params["worker_failure_cooldown_seconds"] == "120"
    assert job.worker_failure_limit == 0


# ── Job parameters ──────────────────────────────────────────────────


@respx.mock
def test_submit_job_sends_parameters_object(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(
        _DICT_TEMPLATE,
        farm_id="farm-1",
        queue_id="queue-1",
        parameters={"F": 3.0, "I": 4, "S": "x", "L": [2, 1e20]},
    )

    params = route.calls.last.request.url.params
    assert json.loads(params["parameters"]) == {"F": 3.0, "I": 4, "S": "x", "L": [2, 1e20]}
    assert not [key for key in params if key.startswith("param.")]


@respx.mock
def test_submit_job_omits_parameters_when_none(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(_DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1")

    assert "parameters" not in route.calls.last.request.url.params


@pytest.mark.parametrize("parameters", [{"F": True}, {"F": None}, {"L": [None]}, {"L": [{}]}])
@respx.mock
def test_submit_job_refuses_parameter_kinds(
    make_client: ClientFactory, parameters: dict[str, Any]
) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    with pytest.raises(TypeError):
        client.submit_job(
            _DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1", parameters=parameters
        )
    assert not route.called


@pytest.mark.parametrize("value", [float("nan"), float("inf"), [float("-inf")]])
@respx.mock
def test_submit_job_refuses_non_finite_parameter(make_client: ClientFactory, value: Any) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    with pytest.raises(ValueError):
        client.submit_job(
            _DICT_TEMPLATE, farm_id="farm-1", queue_id="queue-1", parameters={"F": value}
        )
    assert not route.called


@respx.mock
def test_submit_job_sends_bool_and_nested_list_items(make_client: ClientFactory) -> None:
    # LIST[BOOL] takes JSON booleans and LIST[LIST[INT]] nested arrays, so a
    # bool or a list is a valid item even though a bool is refused on its own.
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    client.submit_job(
        _DICT_TEMPLATE,
        farm_id="farm-1",
        queue_id="queue-1",
        parameters={"Flags": [True, False], "Tiles": [[1, 2], (3,)], "R": range(2)},
    )

    sent = json.loads(route.calls.last.request.url.params["parameters"])
    assert sent == {"Flags": [True, False], "Tiles": [[1, 2], [3]], "R": [0, 1]}


@respx.mock
def test_submit_job_refuses_non_finite_nested_item(make_client: ClientFactory) -> None:
    route = respx.post(_JOBS_URL).mock(return_value=_created())
    client = make_client()

    with pytest.raises(ValueError):
        client.submit_job(
            _DICT_TEMPLATE,
            farm_id="farm-1",
            queue_id="queue-1",
            parameters={"Tiles": [[1.0, float("nan")]]},
        )
    assert not route.called
