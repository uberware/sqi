# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for the ``sqi`` command's server and credential resolution.

Every test passes its own environment mapping and settings path, so none reads
the real home directory or environment.
"""

from __future__ import annotations

from pathlib import Path
from typing import Any

import pytest

from sqi_client.cli.config import (
    DEFAULT_SERVER_URL,
    load_settings,
    resolve_server_url,
    resolve_token,
    settings_path,
)


@pytest.mark.parametrize(
    ("explicit", "environ", "settings", "expected"),
    [
        (
            "http://flag:1",
            {"SQI_SERVER_URL": "http://env:2"},
            {"server_url": "http://file:3"},
            "http://flag:1",
        ),
        (None, {"SQI_SERVER_URL": "http://env:2"}, {"server_url": "http://file:3"}, "http://env:2"),
        (None, {}, {"server_url": "http://file:3"}, "http://file:3"),
        (None, {}, {}, "http://localhost:8080"),
        # Empty values fall through to the next source.
        ("", {"SQI_SERVER_URL": ""}, {"server_url": ""}, "http://localhost:8080"),
        # A non-string settings value is ignored.
        (None, {}, {"server_url": 42}, "http://localhost:8080"),
    ],
    ids=["flag", "env", "settings", "default", "empty-values", "non-string-setting"],
)
def test_server_url_order(
    explicit: str | None,
    environ: dict[str, str],
    settings: dict[str, Any],
    expected: str,
) -> None:
    assert resolve_server_url(explicit, environ, settings) == expected
    assert DEFAULT_SERVER_URL == "http://localhost:8080"


@pytest.mark.parametrize(
    ("environ", "settings", "expected"),
    [
        ({"SQI_TOKEN": "tok", "SQI_API_KEY": "key"}, {"api_key": "file"}, "tok"),
        ({"SQI_API_KEY": "key"}, {"api_key": "file"}, "key"),
        ({}, {"api_key": "file"}, "file"),
        ({}, {}, None),
        ({"SQI_TOKEN": "", "SQI_API_KEY": ""}, {"api_key": ""}, None),
        ({}, {"api_key": ["not", "a", "string"]}, None),
    ],
    ids=["token", "api-key-env", "settings", "none", "empty-values", "non-string-setting"],
)
def test_token_order(
    environ: dict[str, str], settings: dict[str, Any], expected: str | None
) -> None:
    assert resolve_token(environ, settings) == expected


def test_settings_bom_tolerated(tmp_path: Path) -> None:
    path = tmp_path / "submitter.json"
    path.write_bytes(b'\xef\xbb\xbf{"server_url": "http://bom:9", "api_key": "k"}')

    assert load_settings(path) == {"server_url": "http://bom:9", "api_key": "k"}


@pytest.mark.parametrize(
    "content",
    [b"{not json", b'["a", "list"]', b'"a string"', b"\xff\xfe\x00garbage"],
    ids=["invalid-json", "list", "string", "bad-encoding"],
)
def test_settings_invalid_json_ignored(tmp_path: Path, content: bytes) -> None:
    path = tmp_path / "submitter.json"
    path.write_bytes(content)

    assert load_settings(path) == {}


def test_settings_missing_or_unreadable_ignored(tmp_path: Path) -> None:
    assert load_settings(tmp_path / "absent.json") == {}
    assert load_settings(tmp_path) == {}  # a directory cannot be read as a file


def test_settings_path_env_override(tmp_path: Path) -> None:
    override = tmp_path / "elsewhere.json"

    assert settings_path({"SQI_SUBMITTER_SETTINGS": str(override)}) == override
    default = settings_path({"HOME": str(tmp_path), "USERPROFILE": str(tmp_path)})
    assert default == tmp_path / ".sqi" / "submitter.json"
    # An empty override falls back to the default path.
    empty = settings_path(
        {"SQI_SUBMITTER_SETTINGS": "", "HOME": str(tmp_path), "USERPROFILE": str(tmp_path)}
    )
    assert empty == tmp_path / ".sqi" / "submitter.json"
