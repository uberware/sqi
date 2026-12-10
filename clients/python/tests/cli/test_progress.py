# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Tests for the per-step progress milestones ``sqi job watch`` prints."""

from __future__ import annotations

from datetime import datetime, timezone

from sqi_client.cli.progress import StepMilestones
from sqi_client.models import Step

_AT = datetime(2026, 12, 9, 14, 0, tzinfo=timezone.utc)


def _step(step_id: str, percent: float | None, name: str = "") -> Step:
    return Step(
        id=step_id,
        name=name or step_id,
        step_order=0,
        status="running",
        created_at=_AT,
        updated_at=_AT,
        progress_percent=percent,
    )


def _reached(milestones: StepMilestones, *steps: Step) -> list[tuple[str, int]]:
    return [(step.id, percent) for step, percent in milestones.update(list(steps))]


def test_milestones_new_high_only() -> None:
    milestones = StepMilestones(10)

    assert _reached(milestones, _step("render", 50.0)) == [("render", 50)]
    assert _reached(milestones, _step("render", 40.0)) == []
    assert _reached(milestones, _step("render", 55.0)) == []
    assert _reached(milestones, _step("render", 60.0)) == [("render", 60)]


def test_milestones_several_crossed_prints_highest() -> None:
    milestones = StepMilestones(10)

    assert _reached(milestones, _step("render", 0.0)) == []
    assert _reached(milestones, _step("render", 79.9)) == [("render", 70)]


def test_milestones_reports_the_step_object() -> None:
    milestones = StepMilestones(25)
    step = _step("s1", 100.0, name="Render")

    assert milestones.update([step]) == [(step, 100)]


def test_milestones_per_step_independent() -> None:
    milestones = StepMilestones(10)

    assert _reached(milestones, _step("a", 30.0), _step("b", 10.0)) == [("a", 30), ("b", 10)]
    assert _reached(milestones, _step("a", 30.0), _step("b", 20.0)) == [("b", 20)]
    assert _reached(milestones, _step("a", 45.0), _step("b", 25.0)) == [("a", 40)]


def test_milestones_every_zero_prints_none() -> None:
    milestones = StepMilestones(0)

    assert _reached(milestones, _step("render", 50.0)) == []
    assert _reached(milestones, _step("render", 100.0)) == []


def test_milestones_null_progress_ignored() -> None:
    milestones = StepMilestones(10)

    assert _reached(milestones, _step("render", None)) == []
    assert _reached(milestones, _step("render", 20.0)) == [("render", 20)]
    assert _reached(milestones, _step("render", None)) == []
    assert _reached(milestones, _step("render", 20.0)) == []


def test_milestones_below_first_multiple_reports_nothing() -> None:
    milestones = StepMilestones(50)

    assert _reached(milestones, _step("render", 49.9)) == []
    assert _reached(milestones, _step("render", 50.0)) == [("render", 50)]


def test_milestones_float_error_does_not_lose_a_percent() -> None:
    # The server computes (succeeded / total) * 100; 29 of 100 is 28.999999999999996.
    milestones = StepMilestones(1)
    percent = (29 / 100) * 100

    assert percent < 29
    assert _reached(milestones, _step("render", percent)) == [("render", 29)]
