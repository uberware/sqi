# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for the ``sqi label`` commands and ``set-labels``, driven through
:func:`sqi_client.cli.main` with REST mocked by ``respx``."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import httpx
import pytest
import respx

from sqi_client.cli import ExitCode, main
from tests.conftest import problem_response

_BASE = "http://farm.test"
_API = f"{_BASE}/api/v1"

_LABEL: dict[str, Any] = {
    "id": "lbl-1",
    "name": "hero",
    "color": "red",
    "description": "Hero shots",
    "job_count": 3,
    "product_count": 1,
}
_BARE: dict[str, Any] = {"id": "lbl-2", "name": "wip", "color": "gray", "description": ""}


def _run(capsys: pytest.CaptureFixture[str], tmp_path: Path, *argv: str) -> tuple[int, str, str]:
    environ = {"SQI_SUBMITTER_SETTINGS": str(tmp_path / "s.json"), "SQI_SERVER_URL": _BASE}
    code = main(list(argv), environ=environ)
    captured = capsys.readouterr()
    return code, captured.out, captured.err


def test_list_text(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock(assert_all_called=True) as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL, _BARE]))
        code, out, _ = _run(capsys, tmp_path, "label", "list")
    assert code == 0
    lines = out.splitlines()
    assert lines[0] == "lbl-1  hero  red  Hero shots  jobs=3 products=1"
    assert lines[1] == "lbl-2  wip  gray  "


def test_list_json(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL]))
        code, out, _ = _run(capsys, tmp_path, "label", "list", "--json")
    assert code == 0
    assert json.loads(out) == [_LABEL]


def test_show(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL, _BARE]))
        code, out, _ = _run(capsys, tmp_path, "label", "show", "lbl-1")
    assert code == 0
    assert out.startswith("lbl-1  hero  red  Hero shots")


def test_show_by_name_ignoring_case(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL, _BARE]))
        code, out, _ = _run(capsys, tmp_path, "label", "show", "HERO", "--json")
    assert code == 0
    assert json.loads(out) == _LABEL


def test_show_exact_id_beats_a_name(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    # A label named like another label's ID: the ID match wins.
    named_like_id = {**_BARE, "name": "LBL-1"}
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(
            return_value=httpx.Response(200, json=[named_like_id, _LABEL])
        )
        code, out, _ = _run(capsys, tmp_path, "label", "show", "lbl-1")
    assert code == 0
    assert out.startswith("lbl-1  hero")


def test_show_name_folds_ascii_only(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    # The server folds ASCII only, so KELVIN SIGN is not "k".
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(
            return_value=httpx.Response(200, json=[{**_LABEL, "name": "kaya"}])
        )
        code, _, err = _run(capsys, tmp_path, "label", "show", "\u212aaya")
    assert code == ExitCode.NOT_FOUND
    assert "\u212aaya" in err


def test_create(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        route = router.post(f"{_API}/labels").mock(return_value=httpx.Response(201, json=_LABEL))
        code, out, _ = _run(
            capsys, tmp_path, "label", "create", "hero", "--color", "red", "--description", "Hero"
        )
    assert code == 0
    assert json.loads(route.calls[0].request.content) == {
        "name": "hero",
        "color": "red",
        "description": "Hero",
    }
    assert "lbl-1" in out


def test_create_json(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.post(f"{_API}/labels").mock(return_value=httpx.Response(201, json=_LABEL))
        code, out, _ = _run(capsys, tmp_path, "label", "create", "hero", "--color", "red", "--json")
    assert code == 0
    assert json.loads(out) == _LABEL


def test_update_sends_only_given_fields(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL]))
        route = router.patch(f"{_API}/labels/lbl-1").mock(
            return_value=httpx.Response(200, json=_LABEL)
        )
        code, _, _ = _run(capsys, tmp_path, "label", "update", "lbl-1", "--color", "blue")
    assert code == 0
    assert json.loads(route.calls[0].request.content) == {"color": "blue"}


def test_update_by_name(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL, _BARE]))
        route = router.patch(f"{_API}/labels/lbl-1").mock(
            return_value=httpx.Response(200, json={**_LABEL, "name": "lead"})
        )
        code, out, _ = _run(capsys, tmp_path, "label", "update", "Hero", "--name", "lead")
    assert code == 0
    assert json.loads(route.calls[0].request.content) == {"name": "lead"}
    assert out.startswith("lbl-1  lead")


def test_update_without_changes_is_usage_error(
    capsys: pytest.CaptureFixture[str], tmp_path: Path
) -> None:
    code, _, err = _run(capsys, tmp_path, "label", "update", "lbl-1")
    assert code == ExitCode.USAGE
    assert "nothing to change" in err


def test_delete(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL, _BARE]))
        route = router.delete(f"{_API}/labels/lbl-1").mock(return_value=httpx.Response(204))
        code, out, _ = _run(capsys, tmp_path, "label", "delete", "lbl-1")
    assert code == 0
    assert route.called
    assert out.strip() == "deleted label hero (lbl-1)"


def test_delete_by_name(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL, _BARE]))
        route = router.delete(f"{_API}/labels/lbl-2").mock(return_value=httpx.Response(204))
        code, out, _ = _run(capsys, tmp_path, "label", "delete", "WIP")
    assert code == 0
    assert route.called
    assert out.strip() == "deleted label wip (lbl-2)"


def test_bad_color_is_usage_error(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    code, _, err = _run(capsys, tmp_path, "label", "create", "x", "--color", "magenta")
    assert code == ExitCode.USAGE
    assert "magenta" in err


@pytest.mark.parametrize("command", [["show"], ["update", "--color", "red"], ["delete"]])
def test_no_such_label_exits_4(
    capsys: pytest.CaptureFixture[str], tmp_path: Path, command: list[str]
) -> None:
    with respx.mock(assert_all_called=True) as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL]))
        code, out, err = _run(capsys, tmp_path, "label", command[0], "nope", *command[1:])
    assert code == ExitCode.NOT_FOUND
    assert out == ""
    assert "no label has the ID or name 'nope'" in err


def test_label_deleted_meanwhile_exits_4(
    capsys: pytest.CaptureFixture[str], tmp_path: Path
) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=httpx.Response(200, json=[_LABEL]))
        router.delete(f"{_API}/labels/lbl-1").mock(
            return_value=problem_response(404, detail="label not found")
        )
        code, _, err = _run(capsys, tmp_path, "label", "delete", "hero")
    assert code == ExitCode.NOT_FOUND
    assert "label not found" in err


@pytest.mark.parametrize("status", [400, 403, 409, 429, 500])
def test_refused_exits_1_with_detail(
    capsys: pytest.CaptureFixture[str], tmp_path: Path, status: int
) -> None:
    with respx.mock() as router:
        router.post(f"{_API}/labels").mock(
            return_value=problem_response(status, detail="label name already exists")
        )
        code, out, err = _run(capsys, tmp_path, "label", "create", "hero", "--color", "red")
    assert code == ExitCode.FAILED
    assert out == ""
    assert "label name already exists" in err


def test_credential_refused_exits_6(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(return_value=problem_response(401, detail="bad token"))
        code, _, err = _run(capsys, tmp_path, "label", "list")
    assert code == ExitCode.CANNOT_START
    assert "bad token" in err


def test_unreachable_exits_6(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.get(f"{_API}/labels").mock(side_effect=httpx.ConnectError("refused"))
        code, _, err = _run(capsys, tmp_path, "label", "list")
    assert code == ExitCode.CANNOT_START
    assert _BASE in err


_JOB: dict[str, Any] = {
    "id": "j1",
    "name": "Job",
    "status": "pending",
    "labels": [_LABEL, _BARE],
}


def test_job_set_labels(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        route = router.put(f"{_API}/jobs/j1/labels").mock(
            return_value=httpx.Response(200, json=_JOB)
        )
        code, out, _ = _run(capsys, tmp_path, "job", "set-labels", "j1", "hero", "wip")
    assert code == 0
    assert json.loads(route.calls[0].request.content) == {"labels": ["hero", "wip"]}
    assert out.strip() == "job j1 labels: hero, wip"


def test_job_set_labels_no_names_clears(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        route = router.put(f"{_API}/jobs/j1/labels").mock(
            return_value=httpx.Response(200, json={**_JOB, "labels": []})
        )
        code, out, _ = _run(capsys, tmp_path, "job", "set-labels", "j1")
    assert code == 0
    assert json.loads(route.calls[0].request.content) == {"labels": []}
    assert out.strip() == "job j1 labels: (none)"


def test_job_set_labels_unknown_name_exits_1(
    capsys: pytest.CaptureFixture[str], tmp_path: Path
) -> None:
    with respx.mock() as router:
        router.put(f"{_API}/jobs/j1/labels").mock(
            return_value=problem_response(400, detail="unknown labels: nope")
        )
        code, _, err = _run(capsys, tmp_path, "job", "set-labels", "j1", "nope")
    assert code == ExitCode.FAILED
    assert "unknown labels: nope" in err


def test_product_set_labels(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    product = {"name": "script", "default_labels": [_LABEL]}
    with respx.mock() as router:
        route = router.put(f"{_API}/products/script/labels").mock(
            return_value=httpx.Response(200, json=product)
        )
        code, out, _ = _run(capsys, tmp_path, "product", "set-labels", "script", "hero")
    assert code == 0
    assert json.loads(route.calls[0].request.content) == {"labels": ["hero"]}
    assert out.strip() == "product script labels: hero"


def test_job_set_labels_json(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    with respx.mock() as router:
        router.put(f"{_API}/jobs/j1/labels").mock(return_value=httpx.Response(200, json=_JOB))
        code, out, _ = _run(capsys, tmp_path, "job", "set-labels", "j1", "hero", "wip", "--json")
    assert code == 0
    assert json.loads(out) == [_LABEL, _BARE]


def test_product_set_labels_json(capsys: pytest.CaptureFixture[str], tmp_path: Path) -> None:
    product = {"name": "script", "default_labels": []}
    with respx.mock() as router:
        router.put(f"{_API}/products/script/labels").mock(
            return_value=httpx.Response(200, json=product)
        )
        code, out, _ = _run(capsys, tmp_path, "product", "set-labels", "script", "--json")
    assert code == 0
    assert json.loads(out) == []


@pytest.mark.parametrize(
    "command", [["label", "list"], ["job", "set-labels"], ["product", "set-labels"]]
)
def test_epilog_exit_1_covers_every_refusal(
    capsys: pytest.CaptureFixture[str], command: list[str]
) -> None:
    assert main([*command, "--help"], environ={}) == 0
    out = capsys.readouterr().out
    assert "1  the server refused or failed the request" in out
    assert "(400, 403 or 409)" not in out


def test_existing_job_commands_keep_their_epilog(capsys: pytest.CaptureFixture[str]) -> None:
    assert main(["job", "wait", "--help"], environ={}) == 0
    assert "exit codes:" in capsys.readouterr().out
