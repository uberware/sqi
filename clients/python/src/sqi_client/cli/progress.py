# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Per-step progress milestones for ``sqi job watch``."""

from __future__ import annotations

from collections.abc import Sequence
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from ..models import Step

__all__ = ["StepMilestones"]


class StepMilestones:
    """Tracks, per step, the highest multiple of ``every`` percent reached.

    A step's progress counts its running tasks' partial progress, so it can
    fall (a failed task retried); only a new high is reported. When several
    multiples are crossed between two readings, only the highest is reported.
    ``every == 0`` reports nothing.
    """

    def __init__(self, every: int) -> None:
        self._every = every
        self._highs: dict[str, int] = {}

    def update(self, steps: Sequence[Step]) -> list[tuple[Step, int]]:
        """Return each step that reached a new milestone, with that milestone.

        Steps whose ``progress_percent`` is ``None`` are skipped, and 0 is
        never a milestone.
        """
        if self._every <= 0:
            return []
        reached: list[tuple[Step, int]] = []
        for step in steps:
            if step.progress_percent is None:
                continue
            # Rounded first: the server's (done / total) * 100 can land just
            # below a whole percent (29 of 100 is 28.999999999999996).
            percent = round(step.progress_percent, 6)
            milestone = int(percent // self._every) * self._every
            if milestone > self._highs.get(step.id, 0):
                self._highs[step.id] = milestone
                reached.append((step, milestone))
        return reached
