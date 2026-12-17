# SPDX-FileCopyrightText: 2026 Uberware Inc. <https://uberware.net>
# SPDX-License-Identifier: AGPL-3.0-or-later
"""The ``sqi`` command line.

``sqi label`` manages job labels, and ``sqi job set-labels`` and ``sqi product
set-labels`` put them on a job or a product.

``sqi job wait <id>`` blocks until a job ends and exits with a code naming the
outcome, so a person, script or agent wakes on the event instead of polling.
``sqi job watch <id>`` prints one line per job status change, task status
change and step progress milestone until the job ends, then exits the same
way. Both follow the job over the WebSocket event stream, so they need the
``ws`` extra (``pip install "sqi-sdk[ws]"``).

The server is ``--server``, else ``$SQI_SERVER_URL``, else ``server_url`` in
the submitter settings file (``~/.sqi/submitter.json``, or the path in
``$SQI_SUBMITTER_SETTINGS``), else ``http://localhost:8080``. The credential is
``$SQI_TOKEN``, else ``$SQI_API_KEY``, else ``api_key`` in that file; there is
no flag for it, which keeps it out of shell history and process listings.
"""

from __future__ import annotations

import argparse
import math
import os
import sys
from collections.abc import Mapping
from enum import IntEnum
from typing import TextIO

import httpx

from ..client import SqiClient
from .config import load_settings, resolve_server_url, resolve_token, settings_path

__all__ = ["ExitCode", "main"]


class ExitCode(IntEnum):
    """The ``sqi`` command's exit codes. An interrupt (Ctrl-C) exits 130."""

    COMPLETED = 0
    """The job completed."""
    FAILED = 1
    """The job failed."""
    USAGE = 2
    """The command line was not valid."""
    CANCELED = 3
    """The job was canceled."""
    NOT_FOUND = 4
    """The job does not exist, was deleted while waiting, or is not visible."""
    TIMEOUT = 5
    """``--timeout`` elapsed before the job ended."""
    CANNOT_START = 6
    """The ``ws`` extra is missing, the credential was refused, or the server
    could not be reached at the start."""


_INTERRUPTED = 130

_EXIT_CODES_HELP = """\
exit codes:
  0  the job completed
  1  the job failed (a summary of the failed tasks follows the status line)
  2  usage error
  3  the job was canceled
  4  the job was not found, was deleted, or is not visible to this credential
  5  --timeout elapsed
  6  cannot start: the 'ws' extra is missing, the credential was refused, or
     the server could not be reached at the start
"""

_WAIT_HELP = """\
Wait until a job ends, then print 'job <id> <status> (<name>)'. For a failed
job, a summary of its failed tasks follows, with the end of the first one's
log. Prints nothing while waiting.
"""

_WATCH_HELP = """\
Print one line per event until a job ends, then exit like 'sqi job wait'.
Each line starts with the event's UTC time:

  2026-12-09T14:02:11Z job running
  2026-12-09T14:02:12Z task Render[Frame=1] running on <worker>
  2026-12-09T14:02:40Z progress Render 10%
  2026-12-09T14:05:02Z task Render[Frame=1] failed on <worker>: exit status 1
  2026-12-09T14:09:58Z job failed

A progress line is printed when a step's progress reaches a new high multiple
of --progress-every. For a failed job, the failure summary follows the last
line. With --json, each line is a JSON object whose "kind" is "job", "task",
"progress" or "failure_report".
"""

_SETTINGS_HELP = """\
The server is --server, else $SQI_SERVER_URL, else server_url in
~/.sqi/submitter.json ($SQI_SUBMITTER_SETTINGS overrides the path), else
http://localhost:8080. The credential is $SQI_TOKEN, else $SQI_API_KEY, else
api_key in the same file.
"""


def main(argv: list[str] | None = None, *, environ: Mapping[str, str] | None = None) -> int:
    """Run the ``sqi`` command and return its exit code.

    Args:
        argv: The arguments after the program name; ``None`` reads
            :data:`sys.argv`.
        environ: The environment to resolve the server and credential from;
            ``None`` uses :data:`os.environ`.
    """
    env = os.environ if environ is None else environ
    # A name, reason or log line the output's encoding cannot hold (a Windows
    # code page when piped) is replaced rather than ending the command.
    _replace_unencodable(sys.stdout)
    _replace_unencodable(sys.stderr)
    try:
        code = _main(argv, env)
        sys.stdout.flush()
    except BrokenPipeError:
        # Stdout's reader went away (``sqi job watch … | head``): stop quietly.
        from .wait import silence_stdout

        silence_stdout()
        return ExitCode.COMPLETED
    except Exception as exc:
        # Never a traceback, and never an exit code that names an outcome.
        print(f"sqi: unexpected error: {type(exc).__name__}: {exc}", file=sys.stderr)
        return ExitCode.CANNOT_START
    return code


def _replace_unencodable(stream: TextIO) -> None:
    reconfigure = getattr(stream, "reconfigure", None)
    if reconfigure is not None:
        reconfigure(errors="replace")


def _main(argv: list[str] | None, env: Mapping[str, str]) -> int:
    parser = _build_parser()
    try:
        args = parser.parse_args(argv)
    except SystemExit as exc:  # argparse exits for --help and usage errors
        return _system_exit_code(exc)

    try:
        settings = load_settings(settings_path(env))
        server = resolve_server_url(args.server, env, settings)
        try:
            client = SqiClient(server, token=resolve_token(env, settings))
        except (ValueError, httpx.InvalidURL) as exc:
            print(f"sqi: invalid server URL {server!r}: {exc}", file=sys.stderr)
            return ExitCode.CANNOT_START
        try:
            return int(args.run(client, args, server))
        finally:
            client.close()
    except KeyboardInterrupt:
        print("sqi: interrupted", file=sys.stderr)
        return _INTERRUPTED


def _system_exit_code(exc: SystemExit) -> int:
    if exc.code is None:
        return 0
    if isinstance(exc.code, int):
        return exc.code
    print(exc.code, file=sys.stderr)
    return ExitCode.USAGE


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="sqi",
        description="Follow jobs on an sqi render farm.",
        epilog=_SETTINGS_HELP,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    commands = parser.add_subparsers(dest="command", metavar="COMMAND")
    commands.required = True

    job = commands.add_parser("job", help="follow a job", description="Follow a job.")
    job_commands = job.add_subparsers(dest="job_command", metavar="COMMAND")
    job_commands.required = True

    common = argparse.ArgumentParser(add_help=False)
    common.add_argument(
        "--server", metavar="URL", help="server URL (default: see the end of this help)"
    )
    common.add_argument(
        "--timeout",
        type=_positive_seconds,
        metavar="SECONDS",
        help="give up (exit 5) after this many seconds (default: wait until the job ends)",
    )
    common.add_argument(
        "--json", dest="as_json", action="store_true", help="print JSON instead of text"
    )

    # Shared by the label commands, which take no --timeout.
    base = argparse.ArgumentParser(add_help=False)
    base.add_argument(
        "--server", metavar="URL", help="server URL (default: see the end of this help)"
    )
    base.add_argument(
        "--json", dest="as_json", action="store_true", help="print JSON instead of text"
    )

    wait = job_commands.add_parser(
        "wait",
        parents=[common],
        help="wait until a job ends; the exit code is the outcome",
        description=_WAIT_HELP,
        epilog=_EXIT_CODES_HELP + "\n" + _SETTINGS_HELP,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    wait.add_argument("job_id", help="the job to wait for")
    wait.set_defaults(run=_run_wait)

    watch = job_commands.add_parser(
        "watch",
        parents=[common],
        help="print a job's events until it ends; the exit code is the outcome",
        description=_WATCH_HELP,
        epilog=_EXIT_CODES_HELP + "\n" + _SETTINGS_HELP,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    watch.add_argument(
        "--progress-every",
        type=_progress_every,
        default=10,
        metavar="PERCENT",
        help="print a step's progress at each multiple of PERCENT, 1 to 50; 0 prints none "
        "(default: 10)",
    )
    watch.add_argument("job_id", help="the job to watch")
    watch.set_defaults(run=_run_watch)

    from .labels import add_label_commands, add_set_labels

    add_set_labels(job_commands, base, _SETTINGS_HELP, target="job")
    product = commands.add_parser("product", help="manage products", description="Manage products.")
    product_commands = product.add_subparsers(dest="product_command", metavar="COMMAND")
    product_commands.required = True
    add_set_labels(product_commands, base, _SETTINGS_HELP, target="product")
    add_label_commands(commands, base, _SETTINGS_HELP)
    return parser


def _positive_seconds(text: str) -> float:
    try:
        value = float(text)
    except ValueError:
        raise argparse.ArgumentTypeError(f"not a number of seconds: {text!r}") from None
    if not math.isfinite(value) or value <= 0:
        raise argparse.ArgumentTypeError(f"must be a positive number of seconds: {text!r}")
    return value


def _progress_every(text: str) -> int:
    try:
        value = int(text)
    except ValueError:
        raise argparse.ArgumentTypeError(f"not a whole number: {text!r}") from None
    if not 0 <= value <= 50:
        raise argparse.ArgumentTypeError(f"must be 0 or 1 to 50: {text!r}")
    return value


def _run_wait(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    # Imported here: wait.py imports ExitCode from this module.
    from .wait import run_wait

    return run_wait(
        client,
        args.job_id,
        timeout=args.timeout,
        as_json=args.as_json,
        out=sys.stdout,
        server=server,
    )


def _run_watch(client: SqiClient, args: argparse.Namespace, server: str) -> ExitCode:
    from .watch import run_watch

    return run_watch(
        client,
        args.job_id,
        timeout=args.timeout,
        as_json=args.as_json,
        progress_every=args.progress_every,
        out=sys.stdout,
        server=server,
    )
