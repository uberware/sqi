<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

# FEATURE_BUNDLE_1

- Origin: official
- Status: supported
- Summary: Raised limits, format-string timeouts and amounts, endOfLine, and python/bash/cmd/powershell/node actions.

## Motivation
[RFC 0004][rfc0004] collects several small additions to the 2023-09 template
schema under one extension name: longer names and more job parameters, action
timing and host-requirement amounts that come from job parameters, control over
an embedded file's line endings, and a short form for a step that runs one
script.

## Schema
A template must list `FEATURE_BUNDLE_1` in its top-level `extensions`.

### Raised limits

| Limit | Base | With the extension |
|---|---|---|
| Job parameters | 50 | 200 |
| Job name, after its format string is resolved | 128 | 512 |
| Step name, environment name | 64 | 512 |
| Job parameter name, embedded file name | 64 | 512 |
| Embedded file `filename` | 64 | 256 |

### Format strings resolved at job creation
These fields take a format string as well as a number:

- an action's `timeout`;
- an action's `cancelation.notifyPeriodInSeconds` and `cancelation.mode`;
- a host requirement amount's `min` and `max`.

They apply to every action: a step's `onRun` and the `onEnter` and `onExit`
of job and step environments. Each is resolved when the job is created, so it
can use the job's parameters (`Param.*`, `RawParam.*`) and, with `EXPR`,
`Job.Name`, `Step.Name` and the step template's `let` bindings. Task, session
and host values (`Task.*`, `Session.*`, `apply_path_mapping`) are not
available. A resolved `timeout` or `notifyPeriodInSeconds` must be a positive
whole number of seconds, `notifyPeriodInSeconds` at most 600, and `mode` must
resolve to `TERMINATE` or `NOTIFY_THEN_TERMINATE`. Under `EXPR`, a `mode` that
resolves to `null` drops the action's `cancelation`, the default.

Whitespace around a number is ignored (`timeout: " 30 "`). A quoted number with
no `{{ }}`, such as `timeout: "30"`, is accepted without the extension, which
the specification does not allow (see [conformance](../openjd-conformance.md)).

### endOfLine
An embedded file may set `endOfLine`:

- `AUTO`, the default: the worker host's own line endings, `CRLF` on Windows
  and `LF` elsewhere;
- `LF` or `CRLF`: every line ending in the data is converted to that one.

Without the extension `endOfLine` is rejected, and the file's data is written
exactly as the template gives it.

### Simple actions
A step may give one of `python`, `bash`, `cmd`, `powershell` or `node` in place
of `script`:

```yaml
extensions: [FEATURE_BUNDLE_1]
steps:
- name: Render
  bash:
    script: |
      echo "rendering"
    args: ["--verbose"]
    timeout: 3600
```

Each takes `script` (required), `args`, `timeout`, `cancelation` and, with
`EXPR`, `let`. sqi expands it into an ordinary step script when the template is
parsed. The script becomes an embedded file named `SimpleAction`, written as
`SimpleAction` plus the interpreter's extension, and the action runs:

| Key | Command |
|---|---|
| `python` | `python <file>.py <args>` |
| `bash` | `bash <file>.sh <args>` |
| `cmd` | `cmd /C <file>.bat <args>` |
| `powershell` | `powershell -File <file>.ps1 <args>` |
| `node` | `node <file>.js <args>` |

The interpreter is found on the worker's `PATH`, or through the worker's
command table
([`worker.commands`](../worker-configuration.md#workercommands)). When an
environment changes `PATH`, the interpreter is looked up on that `PATH` instead
of the worker's own: see
[Commands on an environment's PATH](../openjd-submission.md#commands-on-an-environments-path).

The file takes the default `endOfLine`, `AUTO`. Its path is
`{{Task.File.SimpleAction}}` in `args`; the action's `let` may not refer to
`Task.File.*`.

On Windows, `bash` on `PATH` is often the WSL launcher
(`C:\Users\<user>\AppData\Local\Microsoft\WindowsApps\bash.exe`). It runs
the script inside WSL, which drops the backslashes in the Windows path the
worker passes it, so the action fails with `No such file or directory`. On a
Windows worker that runs `bash:` actions, point `bash` at Git Bash in
`worker.commands`:

```yaml
worker:
  commands:
    bash:
      path: "C:/Program Files/Git/bin/bash.exe"
```

The script file takes `AUTO`, so on Windows it is written with CRLF line
endings. Git Bash accepts them. Other builds of bash may read each carriage
return as part of the command. A simple action has no `endOfLine` key, so for a
bash that needs LF, write the script as a step `script` whose embedded file sets
`endOfLine: LF`. LF does not solve the WSL launcher's path problem above.

## Validation
Each of these is a `422` at the pointer shown:

- A format-string timing field or amount, `endOfLine` or a simple action
  without declaring the extension: `requires declaring the FEATURE_BUNDLE_1 extension in extensions`, at the
  field (`/steps/0/bash`, `/steps/0/script/actions/onRun/timeout`,
  `/steps/0/script/embeddedFiles/0/endOfLine`, ...).
- More than one simple-action key on a step: `a step may declare only one of
  python, bash, cmd, powershell or node`, at `/steps/{i}`.
- A simple action beside `script`: `cannot be combined with script`, at
  `/steps/{i}/<key>`.
- `endOfLine` other than `AUTO`, `LF` or `CRLF`.
- A timing or amount format string that refers to a name not available at job
  creation, at the field; with concrete parameters at submission, a value that
  does not resolve to what the field needs.

An error inside a simple action is reported at the key the template wrote
(`/steps/0/bash/let/0`, `/steps/0/bash/args/1`), not at the expanded `script`.

See `internal/openjd/featurebundle1.go`, `simpleaction.go` and
`actiontiming.go`.

## Worker behavior
The format strings are resolved on the server: at submission, and again when
the scheduler builds a task's assignment from the stored template
(`internal/scheduler/assign.go`). A worker receives plain numbers and a plain
mode.

The worker applies `endOfLine` when it writes an embedded file
(`internal/worker/session/session.go`, `applyEOL`). Because `AUTO` depends on
the worker, `FEATURE_BUNDLE_1` is worker-enforced: a worker lists it in its
registration, and the scheduler only gives a job that declares it to a worker
that does (`internal/scheduler/extcaps.go`), as for
[`SQI_LOG_CHECKS`](sqi-log-checks.md#worker-behavior). A worker that does not
list the extension writes an `AUTO` file's data unchanged.

[rfc0004]: https://github.com/OpenJobDescription/openjd-specifications/blob/mainline/rfcs/0004-enhanced-limits-and-capabilities.md
