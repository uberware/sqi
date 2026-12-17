# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""``sqi label`` and the ``set-labels`` commands of ``sqi job`` and ``sqi product``."""

from __future__ import annotations

import argparse
import dataclasses
import json
import string
import sys
from collections.abc import Callable, Sequence
from typing import TYPE_CHECKING, Any

from ..errors import (
    APIError,
    NotFoundError,
    SqiAuthError,
    SqiConnectionError,
    SqiError,
    SqiTimeoutError,
)
from . import ExitCode

if TYPE_CHECKING:
    _Subparsers = argparse._SubParsersAction[argparse.ArgumentParser]

    from ..client import SqiClient
    from ..models import Label

__all__ = ["COLORS", "EXIT_CODES_HELP", "add_label_commands", "add_set_labels"]

COLORS = (
    "red",
    "orange",
    "amber",
    "yellow",
    "lime",
    "green",
    "teal",
    "cyan",
    "blue",
    "indigo",
    "purple",
    "pink",
    "gray",
)
"""The label palette keys, in palette order."""

EXIT_CODES_HELP = """\
exit codes:
  0  done
  1  the server refused or failed the request; its detail is on stderr
  2  usage error
  4  not found
  6  cannot start: the credential was refused or the server could not be reached
"""


def _label_line(label: Label) -> str:
    line = f"{label.id}  {label.name}  {label.color}  {label.description}"
    counts = []
    if label.job_count is not None:
        counts.append(f"jobs={label.job_count}")
    if label.product_count is not None:
        counts.append(f"products={label.product_count}")
    if counts:
        line += "  " + " ".join(counts)
    return line


def _label_json(label: Label) -> dict[str, Any]:
    return {k: v for k, v in dataclasses.asdict(label).items() if v is not None}


def _print_json(value: object) -> None:
    print(json.dumps(value))


def _guard(server: str, action: Callable[[], ExitCode]) -> ExitCode:
    """Run ``action``, mapping a failed request to the command's exit code."""
    try:
        return action()
    except NotFoundError as exc:
        print(f"sqi: not found: {exc.detail or exc.title}", file=sys.stderr)
        return ExitCode.NOT_FOUND
    except SqiAuthError as exc:
        if exc.status == 403:
            print(f"sqi: refused: {exc.detail or exc.title}", file=sys.stderr)
            return ExitCode.FAILED
        print(f"sqi: {server} refused the credential: {exc}", file=sys.stderr)
        return ExitCode.CANNOT_START
    except (SqiConnectionError, SqiTimeoutError) as exc:
        print(f"sqi: cannot connect to {server}: {exc}", file=sys.stderr)
        return ExitCode.CANNOT_START
    except APIError as exc:
        print(f"sqi: refused: {exc.detail or exc.title}", file=sys.stderr)
        return ExitCode.FAILED
    except SqiError as exc:
        print(f"sqi: {exc}", file=sys.stderr)
        return ExitCode.CANNOT_START


def _run_list(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    def action() -> ExitCode:
        labels = client.list_labels()
        if args.as_json:
            _print_json([_label_json(x) for x in labels])
        else:
            for label in labels:
                print(_label_line(label))
        return ExitCode.COMPLETED

    return _guard(server, action)


def _show(label: Label, as_json: bool) -> ExitCode:
    if as_json:
        _print_json(_label_json(label))
    else:
        print(_label_line(label))
    return ExitCode.COMPLETED


_ASCII_LOWER = str.maketrans(string.ascii_uppercase, string.ascii_lowercase)


def _find_label(client: SqiClient, ref: str) -> Label | None:
    """Return the label whose ID is ``ref``, else the one whose name is ``ref``
    ignoring ASCII case (as the server matches names), else ``None``."""
    labels = client.list_labels()
    by_id = next((x for x in labels if x.id == ref), None)
    if by_id is not None:
        return by_id
    folded = ref.translate(_ASCII_LOWER)
    return next((x for x in labels if x.name.translate(_ASCII_LOWER) == folded), None)


def _with_label(client: SqiClient, ref: str, use: Callable[[Label], ExitCode]) -> ExitCode:
    """Run ``use`` on the label ``ref`` names (an ID or a name), or report it
    not found."""
    label = _find_label(client, ref)
    if label is None:
        print(f"sqi: not found: no label has the ID or name {ref!r}", file=sys.stderr)
        return ExitCode.NOT_FOUND
    return use(label)


def _run_show(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    return _guard(
        server, lambda: _with_label(client, args.label, lambda label: _show(label, args.as_json))
    )


def _run_create(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    return _guard(
        server,
        lambda: _show(
            client.create_label(args.name, args.color, description=args.description or ""),
            args.as_json,
        ),
    )


def _run_update(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    if args.name is None and args.color is None and args.description is None:
        print("sqi: nothing to change: give --name, --color or --description", file=sys.stderr)
        return ExitCode.USAGE

    def update(label: Label) -> ExitCode:
        updated = client.update_label(
            label.id, name=args.name, color=args.color, description=args.description
        )
        return _show(updated, args.as_json)

    return _guard(server, lambda: _with_label(client, args.label, update))


def _run_delete(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    def delete(label: Label) -> ExitCode:
        client.delete_label(label.id)
        print(f"deleted label {label.name} ({label.id})")
        return ExitCode.COMPLETED

    return _guard(server, lambda: _with_label(client, args.label, delete))


def _names(labels: Sequence[Label]) -> str:
    return ", ".join(x.name for x in labels) or "(none)"


def _print_labels(what: str, labels: Sequence[Label], as_json: bool) -> None:
    if as_json:
        _print_json([_label_json(x) for x in labels])
    else:
        print(f"{what} labels: {_names(labels)}")


def _run_set_job_labels(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    def action() -> ExitCode:
        job = client.set_job_labels(args.job_id, args.names)
        _print_labels(f"job {args.job_id}", job.labels, args.as_json)
        return ExitCode.COMPLETED

    return _guard(server, action)


def _run_set_product_labels(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    def action() -> ExitCode:
        product = client.set_product_labels(args.product, args.names)
        _print_labels(f"product {args.product}", product.default_labels, args.as_json)
        return ExitCode.COMPLETED

    return _guard(server, action)


def _color(text: str) -> str:
    if text not in COLORS:
        raise argparse.ArgumentTypeError(f"invalid color {text!r}; choose from {', '.join(COLORS)}")
    return text


def add_label_commands(
    commands: _Subparsers, base: argparse.ArgumentParser, settings_help: str
) -> None:
    """Add ``sqi label`` to the top-level subparsers ``commands``.

    ``base`` supplies ``--server`` and ``--json``; ``settings_help`` ends each
    command's epilog.
    """
    epilog = EXIT_CODES_HELP + "\n" + settings_help
    raw = argparse.RawDescriptionHelpFormatter
    label = commands.add_parser("label", help="manage job labels", description="Manage job labels.")
    sub = label.add_subparsers(dest="label_command", metavar="COMMAND")
    sub.required = True

    def add(name: str, run: Callable[..., ExitCode], help_text: str) -> argparse.ArgumentParser:
        parser = sub.add_parser(
            name,
            parents=[base],
            help=help_text,
            description=help_text.capitalize() + ".",
            epilog=epilog,
            formatter_class=raw,
        )
        parser.set_defaults(run=run)
        return parser

    add("list", _run_list, "list every label")
    add("show", _run_show, "show one label").add_argument(
        "label", metavar="LABEL", help=_LABEL_REF_HELP
    )
    create = add("create", _run_create, "create a label")
    create.add_argument("name")
    create.add_argument("--color", required=True, type=_color, metavar="COLOR", help=_color_help())
    create.add_argument("--description", metavar="TEXT")
    update = add("update", _run_update, "change a label")
    update.add_argument("label", metavar="LABEL", help=_LABEL_REF_HELP)
    update.add_argument("--name")
    update.add_argument("--color", type=_color, metavar="COLOR", help=_color_help())
    update.add_argument("--description", metavar="TEXT")
    add("delete", _run_delete, "delete a label").add_argument(
        "label", metavar="LABEL", help=_LABEL_REF_HELP
    )


_LABEL_REF_HELP = (
    "the label's ID or its name (matched ignoring case); an ID that matches wins over a name"
)


def _color_help() -> str:
    return "one of: " + " ".join(COLORS)


def add_set_labels(
    commands: _Subparsers, base: argparse.ArgumentParser, settings_help: str, *, target: str
) -> None:
    """Add ``set-labels`` to the ``job`` or ``product`` subparsers ``commands``."""
    parser = commands.add_parser(
        "set-labels",
        parents=[base],
        help=f"replace a {target}'s labels (no names clears them)",
        description=f"Replace a {target}'s labels with exactly the names given; "
        "with no names, remove them all. Prints the labels it now has; with --json, as a "
        "JSON list.",
        epilog=EXIT_CODES_HELP + "\n" + settings_help,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    if target == "job":
        parser.add_argument("job_id")
        parser.set_defaults(run=_run_set_job_labels)
    else:
        parser.add_argument("product")
        parser.set_defaults(run=_run_set_product_labels)
    parser.add_argument("names", nargs="*", metavar="NAME", help="label names")
