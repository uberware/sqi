# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for the product CRUD, parameters, and product-submit SDK methods."""

from __future__ import annotations

import json
from typing import Any

import httpx
import pytest
import respx

from tests.conftest import BASE_URL, ClientFactory

API = f"{BASE_URL}/api/v1"


@respx.mock
def test_list_products(make_client: ClientFactory) -> None:
    respx.get(f"{API}/products").mock(
        return_value=httpx.Response(200, json=[{"name": "blender", "title": "Blender"}])
    )
    client = make_client()
    products = client.list_products()
    assert [p.name for p in products] == ["blender"]


@respx.mock
def test_get_product(make_client: ClientFactory) -> None:
    respx.get(f"{API}/products/blender").mock(
        return_value=httpx.Response(200, json={"name": "blender", "title": "Blender"})
    )
    client = make_client()
    assert client.get_product("blender").title == "Blender"


@respx.mock
def test_create_product(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products").mock(
        return_value=httpx.Response(201, json={"name": "custom", "source": "custom"})
    )
    client = make_client()
    p = client.create_product(name="custom", title="Custom", template="tmpl", format="yaml")
    assert p.name == "custom"
    sent = json.loads(route.calls.last.request.content)
    assert sent["name"] == "custom"
    assert sent["template"] == "tmpl"


@respx.mock
def test_create_product_sends_readme(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products").mock(
        return_value=httpx.Response(201, json={"name": "custom", "source": "custom"})
    )
    client = make_client()
    client.create_product(name="custom", template="t", format="yaml", readme="# Docs")
    sent = json.loads(route.calls.last.request.content)
    assert sent["readme"] == "# Docs"


@respx.mock
def test_create_product_omits_readme_when_unset(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products").mock(
        return_value=httpx.Response(201, json={"name": "custom", "source": "custom"})
    )
    client = make_client()
    client.create_product(name="custom", template="t", format="yaml")
    sent = json.loads(route.calls.last.request.content)
    assert "readme" not in sent


@respx.mock
def test_update_product(make_client: ClientFactory) -> None:
    respx.put(f"{API}/products/custom").mock(
        return_value=httpx.Response(200, json={"name": "custom", "title": "New"})
    )
    client = make_client()
    assert client.update_product("custom", title="New", template="t", format="yaml").title == "New"


@respx.mock
def test_delete_product(make_client: ClientFactory) -> None:
    route = respx.delete(f"{API}/products/custom").mock(return_value=httpx.Response(204))
    client = make_client()
    client.delete_product("custom")
    assert route.called


@respx.mock
def test_get_product_parameters(make_client: ClientFactory) -> None:
    respx.get(f"{API}/products/blender/parameters").mock(
        return_value=httpx.Response(
            200,
            json=[
                {
                    "name": "Quality",
                    "type": "STRING",
                    "default": "final",
                    "user_interface": {"control": "DROPDOWN_LIST", "label": "Quality"},
                },
                {
                    "name": "SceneFile",
                    "type": "PATH",
                    "file_filters": [{"label": "Blender Scene", "patterns": ["*.blend"]}],
                    "file_filter_default": {"label": "Blender Scene", "patterns": ["*.blend"]},
                },
            ],
        )
    )
    client = make_client()
    params = client.get_product_parameters("blender")
    assert params[0].name == "Quality"
    assert params[0].user_interface is not None
    assert params[0].user_interface.control == "DROPDOWN_LIST"
    assert params[1].file_filters is not None
    assert params[1].file_filters[0].label == "Blender Scene"
    assert params[1].file_filter_default is not None
    assert params[1].file_filter_default.patterns == ["*.blend"]


@respx.mock
def test_submit_product_job_includes_name(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "Shot010"})
    )
    client = make_client()
    job = client.submit_product_job(
        "blender",
        job_name="Shot010",
        farm_id="f1",
        queue_id="q1",
        parameters={"Scene": "/proj/a.blend"},
    )
    assert job.id == "job-1"
    sent = json.loads(route.calls.last.request.content)
    assert sent["name"] == "Shot010"
    assert sent["farm_id"] == "f1"
    assert sent["parameters"] == {"Scene": "/proj/a.blend"}


@respx.mock
def test_submit_product_job_includes_retry_overrides(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job(
        "blender",
        farm_id="f1",
        queue_id="q1",
        parameters={"Scene": "/a.blend"},
        max_attempts=5,
        retry_delay_seconds=30,
        failure_limit=7,
    )
    sent = json.loads(route.calls.last.request.content)
    assert sent["max_attempts"] == 5
    assert sent["retry_delay_seconds"] == 30
    assert sent["failure_limit"] == 7


@respx.mock
def test_submit_product_job_omits_unset_retry_overrides(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job("blender", farm_id="f1", queue_id="q1")
    sent = json.loads(route.calls.last.request.content)
    assert "max_attempts" not in sent
    assert "retry_delay_seconds" not in sent
    assert "failure_limit" not in sent


@respx.mock
def test_submit_product_job_includes_depends_on(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job(
        "blender",
        farm_id="f1",
        queue_id="q1",
        depends_on=["a", "b"],
    )
    sent = json.loads(route.calls.last.request.content)
    assert sent["depends_on"] == ["a", "b"]


@respx.mock
def test_submit_product_job_omits_unset_depends_on(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job("blender", farm_id="f1", queue_id="q1")
    sent = json.loads(route.calls.last.request.content)
    assert "depends_on" not in sent


@respx.mock
def test_submit_product_job_estimate_sent_and_omitted(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1"})
    )
    client = make_client()

    client.submit_product_job("blender", farm_id="f1", queue_id="q1", estimated_seconds=90)
    assert json.loads(route.calls.last.request.content)["estimated_seconds"] == 90

    client.submit_product_job("blender", farm_id="f1", queue_id="q1")
    assert "estimated_seconds" not in json.loads(route.calls.last.request.content)


@respx.mock
def test_submit_product_job_rejects_out_of_range_estimate(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1"})
    )
    client = make_client()

    with pytest.raises(ValueError, match="estimated_seconds"):
        client.submit_product_job("blender", farm_id="f1", queue_id="q1", estimated_seconds=0)
    assert not route.called


@respx.mock
@pytest.mark.parametrize("bad", [True, 1.5, 3600.0])
def test_submit_product_job_rejects_non_integer_estimate(
    make_client: ClientFactory, bad: Any
) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1"})
    )
    client = make_client()

    with pytest.raises(ValueError, match="estimated_seconds"):
        client.submit_product_job("blender", farm_id="f1", queue_id="q1", estimated_seconds=bad)
    assert not route.called


@respx.mock
def test_submit_product_job_paused_sent_and_omitted(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job("blender", farm_id="f1", queue_id="q1", paused=True)
    assert json.loads(route.calls.last.request.content)["paused"] is True
    client.submit_product_job("blender", farm_id="f1", queue_id="q1")
    assert "paused" not in json.loads(route.calls.last.request.content)


@respx.mock
def test_submit_product_job_includes_note(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job(
        "blender", farm_id="f1", queue_id="q1", parameters={"Scene": "/a.blend"}, note="v3"
    )
    assert json.loads(route.calls.last.request.content)["note"] == "v3"

    client.submit_product_job(
        "blender", farm_id="f1", queue_id="q1", parameters={"Scene": "/a.blend"}
    )
    assert "note" not in json.loads(route.calls.last.request.content)


@respx.mock
def test_submit_product_job_includes_worker_failure_policy(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    make_client().submit_product_job(
        "blender",
        farm_id="f1",
        queue_id="q1",
        worker_failure_limit=0,
        worker_failure_cooldown_seconds=120,
    )
    sent = json.loads(route.calls.last.request.content)
    assert sent["worker_failure_limit"] == 0
    assert sent["worker_failure_cooldown_seconds"] == 120


@respx.mock
def test_submit_product_job_sends_number_parameters(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    client.submit_product_job("blender", farm_id="f1", queue_id="q1", parameters={"F": 3, "S": "x"})
    sent = json.loads(route.calls.last.request.content)
    assert sent["parameters"] == {"F": 3, "S": "x"}


@respx.mock
def test_submit_product_job_refuses_bool_parameter(make_client: ClientFactory) -> None:
    route = respx.post(f"{API}/products/blender/jobs").mock(
        return_value=httpx.Response(201, json={"id": "job-1", "name": "x"})
    )
    client = make_client()
    with pytest.raises(TypeError):
        client.submit_product_job("blender", farm_id="f1", queue_id="q1", parameters={"F": True})
    assert not route.called
