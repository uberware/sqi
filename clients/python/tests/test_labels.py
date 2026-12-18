# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for job and product labels.

HTTP is mocked at the transport layer with respx; no server runs.
"""

from __future__ import annotations

import json
from collections.abc import Callable
from typing import Any

import httpx
import pytest
import respx

import sqi_client
from sqi_client.errors import BadRequestError
from sqi_client.models import Job, Label, Product
from tests.conftest import BASE_URL, ClientFactory, problem_response

_API = f"{BASE_URL}/api/v1"

_LABEL: dict[str, Any] = {
    "id": "lbl-1",
    "name": "hero",
    "color": "red",
    "description": "Hero shots",
    "job_count": 3,
    "product_count": 1,
}

_JOB: dict[str, Any] = {
    "id": "job-1",
    "farm_id": "farm-1",
    "queue_id": "queue-1",
    "name": "Job",
    "owner": "alice",
    "submitter": "",
    "priority": 50,
    "status": "pending",
    "template_format": "yaml",
    "created_at": "2026-01-15T10:00:00Z",
    "updated_at": "2026-01-15T10:00:00Z",
    "labels": [{"id": "lbl-1", "name": "hero", "color": "red", "description": ""}],
}

_PRODUCT: dict[str, Any] = {
    "name": "script",
    "default_labels": [{"id": "lbl-1", "name": "hero", "color": "red", "description": ""}],
}


def test_label_exported() -> None:
    assert sqi_client.Label is Label


def test_label_from_dict_full() -> None:
    label = Label.from_dict(_LABEL)
    assert label == Label(
        id="lbl-1",
        name="hero",
        color="red",
        description="Hero shots",
        job_count=3,
        product_count=1,
    )


def test_label_from_dict_counts_absent() -> None:
    label = Label.from_dict({"id": "x", "name": "n", "color": "blue", "description": "d"})
    assert label.job_count is None
    assert label.product_count is None


def test_label_from_dict_tolerates_missing_fields() -> None:
    label = Label.from_dict({})
    assert label.id == ""
    assert label.description == ""


def test_job_labels_default_empty() -> None:
    job = Job.from_dict({k: v for k, v in _JOB.items() if k != "labels"})
    assert job.labels == []


def test_job_labels_parsed() -> None:
    job = Job.from_dict(_JOB)
    assert [lb.name for lb in job.labels] == ["hero"]


def test_product_default_labels_default_empty() -> None:
    assert Product.from_dict({"name": "p"}).default_labels == []


def test_product_default_labels_parsed() -> None:
    product = Product.from_dict(_PRODUCT)
    assert [lb.name for lb in product.default_labels] == ["hero"]


@respx.mock
def test_list_labels(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL]))
    labels = make_client().list_labels()
    assert route.called
    assert labels == [Label.from_dict(_LABEL)]


@respx.mock
def test_get_label(make_client: ClientFactory) -> None:
    respx.get(f"{_API}/labels/lbl-1").mock(return_value=httpx.Response(200, json=_LABEL))
    assert make_client().get_label("lbl-1").name == "hero"


@respx.mock
def test_create_label_body(make_client: ClientFactory) -> None:
    route = respx.post(f"{_API}/labels").mock(return_value=httpx.Response(201, json=_LABEL))
    label = make_client().create_label("hero", "red", description="Hero shots")
    assert json.loads(route.calls.last.request.content) == {
        "name": "hero",
        "color": "red",
        "description": "Hero shots",
    }
    assert label.id == "lbl-1"


@respx.mock
def test_create_label_default_description(make_client: ClientFactory) -> None:
    route = respx.post(f"{_API}/labels").mock(return_value=httpx.Response(201, json=_LABEL))
    make_client().create_label("hero", "red")
    assert json.loads(route.calls.last.request.content) == {
        "name": "hero",
        "color": "red",
        "description": "",
    }


@respx.mock
def test_update_label_sends_only_given_fields(make_client: ClientFactory) -> None:
    route = respx.patch(f"{_API}/labels/lbl-1").mock(return_value=httpx.Response(200, json=_LABEL))
    make_client().update_label("lbl-1", color="blue")
    assert json.loads(route.calls.last.request.content) == {"color": "blue"}


@respx.mock
def test_update_label_empty_description_is_sent(make_client: ClientFactory) -> None:
    route = respx.patch(f"{_API}/labels/lbl-1").mock(return_value=httpx.Response(200, json=_LABEL))
    make_client().update_label("lbl-1", name="new", description="")
    assert json.loads(route.calls.last.request.content) == {"name": "new", "description": ""}


@respx.mock
def test_delete_label(make_client: ClientFactory) -> None:
    route = respx.delete(f"{_API}/labels/lbl-1").mock(return_value=httpx.Response(204))
    make_client().delete_label("lbl-1")
    assert route.called


@respx.mock
def test_set_job_labels(make_client: ClientFactory) -> None:
    route = respx.put(f"{_API}/jobs/job-1/labels").mock(return_value=httpx.Response(200, json=_JOB))
    job = make_client().set_job_labels("job-1", ["hero", "wip"])
    assert json.loads(route.calls.last.request.content) == {"labels": ["hero", "wip"]}
    assert isinstance(job, Job)
    assert job.labels[0].name == "hero"


@respx.mock
def test_set_job_labels_empty_clears(make_client: ClientFactory) -> None:
    route = respx.put(f"{_API}/jobs/job-1/labels").mock(return_value=httpx.Response(200, json=_JOB))
    make_client().set_job_labels("job-1", [])
    assert json.loads(route.calls.last.request.content) == {"labels": []}


@respx.mock
def test_set_product_labels(make_client: ClientFactory) -> None:
    route = respx.put(f"{_API}/products/script/labels").mock(
        return_value=httpx.Response(200, json=_PRODUCT)
    )
    product = make_client().set_product_labels("script", ("hero",))
    assert json.loads(route.calls.last.request.content) == {"labels": ["hero"]}
    assert product.default_labels[0].name == "hero"


@respx.mock
def test_list_jobs_label_filter_repeated(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/jobs").mock(
        return_value=httpx.Response(200, json={"items": [], "total": 0, "limit": 50, "offset": 0})
    )
    make_client().list_jobs(labels=["a", "b"])
    assert route.calls.last.request.url.params.get_list("label") == ["a", "b"]


@respx.mock
def test_list_jobs_without_labels_sends_no_label(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/jobs").mock(
        return_value=httpx.Response(200, json={"items": [], "total": 0, "limit": 50, "offset": 0})
    )
    make_client().list_jobs()
    assert "label" not in route.calls.last.request.url.params


@respx.mock
def test_iter_jobs_passes_labels_on_every_page(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/jobs").mock(
        return_value=httpx.Response(200, json={"items": [], "total": 0, "limit": 50, "offset": 0})
    )
    list(make_client().iter_jobs(labels=["a"]))
    assert route.calls.last.request.url.params.get_list("label") == ["a"]


@respx.mock
def test_list_jobs_sends_label_match(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/jobs").mock(
        return_value=httpx.Response(200, json={"items": [], "total": 0, "limit": 50, "offset": 0})
    )
    make_client().list_jobs(labels=["a", "b"], label_match="any")
    params = route.calls.last.request.url.params
    assert params.get_list("label") == ["a", "b"]
    assert params.get("label_match") == "any"


@respx.mock
def test_list_jobs_without_label_match_sends_none(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/jobs").mock(
        return_value=httpx.Response(200, json={"items": [], "total": 0, "limit": 50, "offset": 0})
    )
    make_client().list_jobs(labels=["a"])
    assert "label_match" not in route.calls.last.request.url.params


@respx.mock
def test_iter_jobs_passes_label_match_on_every_page(make_client: ClientFactory) -> None:
    route = respx.get(f"{_API}/jobs").mock(
        return_value=httpx.Response(200, json={"items": [], "total": 0, "limit": 50, "offset": 0})
    )
    list(make_client().iter_jobs(labels=["a"], label_match="all"))
    assert route.calls.last.request.url.params.get("label_match") == "all"


@respx.mock
def test_submit_job_sends_label_params(make_client: ClientFactory) -> None:
    route = respx.post(f"{_API}/jobs").mock(return_value=httpx.Response(201, json=_JOB))
    make_client().submit_job(
        {"specificationVersion": "jobtemplate-2023-09"},
        farm_id="f",
        queue_id="q",
        labels=["a", "b"],
    )
    assert route.calls.last.request.url.params.get_list("label") == ["a", "b"]


@respx.mock
def test_submit_job_without_labels_sends_no_label(make_client: ClientFactory) -> None:
    route = respx.post(f"{_API}/jobs").mock(return_value=httpx.Response(201, json=_JOB))
    make_client().submit_job({"specificationVersion": "x"}, farm_id="f", queue_id="q")
    assert "label" not in route.calls.last.request.url.params


@respx.mock
def test_submit_product_job_sends_labels_key(make_client: ClientFactory) -> None:
    route = respx.post(f"{_API}/products/script/jobs").mock(
        return_value=httpx.Response(201, json=_JOB)
    )
    make_client().submit_product_job("script", farm_id="f", queue_id="q", labels=["a"])
    assert json.loads(route.calls.last.request.content)["labels"] == ["a"]


@respx.mock
def test_submit_product_job_without_labels_has_no_key(make_client: ClientFactory) -> None:
    route = respx.post(f"{_API}/products/script/jobs").mock(
        return_value=httpx.Response(201, json=_JOB)
    )
    make_client().submit_product_job("script", farm_id="f", queue_id="q")
    assert "labels" not in json.loads(route.calls.last.request.content)


@respx.mock
def test_unknown_label_is_bad_request(make_client: ClientFactory) -> None:
    respx.put(f"{_API}/jobs/job-1/labels").mock(
        return_value=problem_response(400, detail="unknown label: nope")
    )
    try:
        make_client().set_job_labels("job-1", ["nope"])
    except BadRequestError as exc:
        assert "nope" in str(exc)
    else:  # pragma: no cover
        raise AssertionError("expected BadRequestError")


_BARE_STR_CALLS: list[tuple[str, Callable[[sqi_client.SqiClient], object]]] = [
    ("set_job_labels", lambda c: c.set_job_labels("job-1", "hero")),
    ("set_product_labels", lambda c: c.set_product_labels("script", "hero")),
    ("list_jobs", lambda c: c.list_jobs(labels="hero")),
    ("iter_jobs", lambda c: list(c.iter_jobs(labels="hero"))),
    ("submit_job", lambda c: c.submit_job("x", farm_id="f", queue_id="q", labels="hero")),
    (
        "submit_product_job",
        lambda c: c.submit_product_job("script", farm_id="f", queue_id="q", labels="hero"),
    ),
]


@pytest.mark.parametrize(
    "call", [c for _, c in _BARE_STR_CALLS], ids=[name for name, _ in _BARE_STR_CALLS]
)
@respx.mock(assert_all_mocked=True)
def test_bare_str_labels_raise_type_error(
    make_client: ClientFactory, call: Callable[[sqi_client.SqiClient], object]
) -> None:
    # A bare str would otherwise be sent as its characters ("h", "e", ...).
    with pytest.raises(TypeError, match="labels"):
        call(make_client())
    assert respx.calls.call_count == 0


@respx.mock
def test_bytes_labels_raise_type_error(make_client: ClientFactory) -> None:
    with pytest.raises(TypeError, match="labels"):
        make_client().set_job_labels("job-1", b"hero")  # type: ignore[arg-type]
