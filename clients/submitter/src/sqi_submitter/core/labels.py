# SPDX-License-Identifier: AGPL-3.0-or-later
"""Job labels: which ones the artist may add, and which names a submission sends.

The server puts a product's default labels on every job submitted from it, so a
submission sends only the labels the artist added on top of those.
"""

from __future__ import annotations

from collections.abc import Sequence

from sqi_client.models import Label


def _name_key(label: Label) -> str:
    return label.name.casefold()


def addable_labels(all_labels: Sequence[Label], defaults: Sequence[Label]) -> list[Label]:
    """Every label except the product's defaults (by id), each once, ordered by name.

    The order ignores case, as the server's does.
    """
    default_ids = {label.id for label in defaults}
    seen: set[str] = set()
    addable: list[Label] = []
    for label in all_labels:
        if label.id in default_ids or label.id in seen:
            continue
        seen.add(label.id)
        addable.append(label)
    return sorted(addable, key=_name_key)


def without_defaults(chosen: Sequence[Label], defaults: Sequence[Label]) -> list[Label]:
    """``chosen`` minus any label that is one of ``defaults``, order kept.

    A label counts as a default when its id matches, or its name matches
    ignoring case (the server matches names that way).
    """
    default_ids = {label.id for label in defaults}
    default_names = {_name_key(label) for label in defaults}
    return [
        label
        for label in chosen
        if label.id not in default_ids and _name_key(label) not in default_names
    ]


def chosen_label_names(defaults: Sequence[Label], chosen: Sequence[Label]) -> list[str]:
    """The label names to send: the chosen labels that are not defaults, each once.

    Duplicates are dropped ignoring case, keeping the first spelling.
    """
    names: list[str] = []
    seen: set[str] = set()
    for label in without_defaults(chosen, defaults):
        key = _name_key(label)
        if key not in seen:
            seen.add(key)
            names.append(label.name)
    return names
