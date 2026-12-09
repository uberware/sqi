# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Server and credential resolution for the ``sqi`` command.

Reads the same settings file as the DCC submitters (``~/.sqi/submitter.json``,
or the path in ``$SQI_SUBMITTER_SETTINGS``), so a machine set up through a
submitter needs no further configuration. Every function takes the environment
as a mapping rather than reading :data:`os.environ`.
"""

from __future__ import annotations

import json
import os
from collections.abc import Mapping
from pathlib import Path
from typing import Any

__all__ = [
    "DEFAULT_SERVER_URL",
    "load_settings",
    "resolve_server_url",
    "resolve_token",
    "settings_path",
]

DEFAULT_SERVER_URL = "http://localhost:8080"


def settings_path(environ: Mapping[str, str]) -> Path:
    """Return the settings file: ``$SQI_SUBMITTER_SETTINGS``, else ``~/.sqi/submitter.json``."""
    override = environ.get("SQI_SUBMITTER_SETTINGS")
    if override:
        return Path(override)
    home = environ.get("USERPROFILE" if os.name == "nt" else "HOME")
    return (Path(home) if home else Path.home()) / ".sqi" / "submitter.json"


def load_settings(path: Path) -> dict[str, Any]:
    """Read the settings file as a JSON object.

    A UTF-8 byte-order mark is accepted (PowerShell 5 writes one). A missing or
    unreadable file, or one that does not hold a JSON object, reads as ``{}``.
    """
    try:
        data = json.loads(path.read_text(encoding="utf-8-sig"))
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def resolve_server_url(
    explicit: str | None, environ: Mapping[str, str], settings: Mapping[str, Any]
) -> str:
    """Pick the server: ``--server``, ``$SQI_SERVER_URL``, ``server_url``, then the default."""
    for candidate in (explicit, environ.get("SQI_SERVER_URL"), settings.get("server_url")):
        if isinstance(candidate, str) and candidate:
            return candidate
    return DEFAULT_SERVER_URL


def resolve_token(environ: Mapping[str, str], settings: Mapping[str, Any]) -> str | None:
    """Pick the credential: ``$SQI_TOKEN``, ``$SQI_API_KEY``, then ``api_key``, else ``None``."""
    for candidate in (
        environ.get("SQI_TOKEN"),
        environ.get("SQI_API_KEY"),
        settings.get("api_key"),
    ):
        if isinstance(candidate, str) and candidate:
            return candidate
    return None
