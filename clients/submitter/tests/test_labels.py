# SPDX-License-Identifier: AGPL-3.0-or-later
"""Job labels in the submitter core: which labels to offer, which names to send."""

import json

import httpx
import pytest
import respx

from sqi_client.models import Label
from sqi_submitter.core.errors import SubmitterError
from sqi_submitter.core.joboptions import JobOptions
from sqi_submitter.core.labels import addable_labels, chosen_label_names
from sqi_submitter.core.session import SubmitterSession

BASE = "http://test-server:8080"

pytestmark = pytest.mark.usefixtures("_clean_settings")


def _label(label_id: str, name: str, color: str = "blue") -> Label:
    return Label(id=label_id, name=name, color=color)


HERO = _label("l1", "hero", "red")
DAILIES = _label("l2", "Dailies", "green")
ALPHA = _label("l3", "alpha", "amber")
BETA = _label("l4", "Beta", "gray")


def test_addable_labels_leaves_out_defaults_by_id() -> None:
    # The default carries the same id under a different spelling: id decides.
    renamed_hero = _label("l1", "HERO-renamed", "red")
    assert addable_labels([HERO, DAILIES, ALPHA], [renamed_hero]) == [ALPHA, DAILIES]


def test_addable_labels_orders_by_name_ignoring_case() -> None:
    assert addable_labels([HERO, BETA, DAILIES, ALPHA], []) == [ALPHA, BETA, DAILIES, HERO]


def test_addable_labels_is_empty_when_every_label_is_a_default() -> None:
    assert addable_labels([HERO, DAILIES], [DAILIES, HERO]) == []


def test_addable_labels_lists_each_label_once() -> None:
    assert addable_labels([HERO, HERO, ALPHA], []) == [ALPHA, HERO]


def test_chosen_label_names_sends_only_the_chosen_labels() -> None:
    # The server adds the product's defaults itself, so they are not sent.
    assert chosen_label_names([HERO], [ALPHA, DAILIES]) == ["alpha", "Dailies"]


def test_chosen_label_names_drops_a_chosen_label_that_is_a_default() -> None:
    assert chosen_label_names([HERO], [HERO, ALPHA]) == ["alpha"]


def test_chosen_label_names_dedupes_ignoring_case() -> None:
    alpha_again = _label("l9", "ALPHA", "amber")
    assert chosen_label_names([], [ALPHA, alpha_again, ALPHA]) == ["alpha"]


def test_chosen_label_names_is_empty_with_nothing_chosen() -> None:
    assert chosen_label_names([HERO, DAILIES], []) == []


def test_chosen_label_names_drops_chosen_labels_that_became_defaults() -> None:
    # Switching product: a label the artist ticked that is one of the new
    # product's defaults is not the artist's to choose, so it is not sent.
    assert chosen_label_names([HERO], [ALPHA, HERO, DAILIES]) == ["alpha", "Dailies"]


def test_chosen_label_names_drops_a_default_matched_by_name_or_id() -> None:
    # The server matches names ignoring case; a renamed default keeps its id.
    hero_by_name = _label("l9", "HERO", "red")
    renamed_alpha = _label("l3", "alpha-renamed", "amber")
    assert chosen_label_names([HERO, renamed_alpha], [hero_by_name, ALPHA, DAILIES]) == ["Dailies"]


def test_job_options_with_labels_is_not_empty() -> None:
    assert JobOptions().labels is None
    assert not JobOptions(labels=["x"]).is_empty()


@respx.mock
def test_submit_sends_the_chosen_labels() -> None:
    route = respx.post(f"{BASE}/api/v1/products/p1/jobs").mock(
        return_value=httpx.Response(201, json={"id": "j1", "name": "My Job"})
    )
    SubmitterSession(server_url=BASE).submit(
        "p1",
        parameters={},
        farm_id="f1",
        queue_id="q1",
        job_options=JobOptions(labels=["alpha", "Dailies"]),
    )
    body = json.loads(route.calls.last.request.content)
    assert body["labels"] == ["alpha", "Dailies"]


@respx.mock
def test_submit_sends_no_labels_key_when_labels_is_none() -> None:
    route = respx.post(f"{BASE}/api/v1/products/p1/jobs").mock(
        return_value=httpx.Response(201, json={"id": "j1", "name": "My Job"})
    )
    SubmitterSession(server_url=BASE).submit(
        "p1", parameters={}, farm_id="f1", queue_id="q1", job_options=JobOptions(priority=5)
    )
    body = json.loads(route.calls.last.request.content)
    assert "labels" not in body


@respx.mock
def test_session_lists_labels() -> None:
    respx.get(f"{BASE}/api/v1/labels").mock(
        return_value=httpx.Response(
            200,
            json=[
                {"id": "l3", "name": "alpha", "color": "amber", "description": "first"},
                {"id": "l1", "name": "hero", "color": "red"},
            ],
        )
    )
    labels = SubmitterSession(server_url=BASE).list_labels()
    assert [(lb.id, lb.name, lb.color) for lb in labels] == [
        ("l3", "alpha", "amber"),
        ("l1", "hero", "red"),
    ]


@respx.mock
def test_session_list_labels_failure_is_a_submitter_error() -> None:
    respx.get(f"{BASE}/api/v1/labels").mock(side_effect=httpx.ConnectError("boom"))
    with pytest.raises(SubmitterError):
        SubmitterSession(server_url=BASE).list_labels()
