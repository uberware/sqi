# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Fixtures shared by the ``sqi`` command's tests."""

from __future__ import annotations

import pytest


@pytest.fixture(autouse=True)
def _no_ambient_credential(monkeypatch: pytest.MonkeyPatch) -> None:
    # SqiClient falls back to these when given no token; keep them out.
    monkeypatch.delenv("SQI_TOKEN", raising=False)
    monkeypatch.delenv("SQI_API_KEY", raising=False)
