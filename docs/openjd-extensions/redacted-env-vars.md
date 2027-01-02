<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

# REDACTED_ENV_VARS

- Origin: official
- Status: supported
- Summary: openjd_redacted_env stdout directive; redacts a variable's value from logs.

## Motivation
Lets an environment set a session environment variable whose cleartext value must
not appear in captured logs (for example, a token).

## Schema
An environment's `onEnter` action prints an `openjd_redacted_env` line on stdout,
in either form:

```
openjd_redacted_env: NAME=value
openjd_redacted_env: "NAME=value with \"quotes\"\nand a second line"
```

The second form is one JSON string. The template declares `REDACTED_ENV_VARS` in
its `extensions` list.

## Validation
The extension name must be declared to be accepted (registry lookup); see
`internal/openjd/validate.go`.

## Worker behavior
The variable is set for the actions that follow, as with
[`openjd_env`](../openjd-submission.md#variables-an-environment-sets), and its
value is shown as `<redacted>` in the task log and the worker's log for the rest
of the session, also after its environment has exited. Both the decoded value
and the text as printed are replaced. Output is read one line at a time, so each
line of a value with several lines is also replaced on its own, when it has 4
characters or more, ignoring surrounding spaces. A shorter line of such a value is
not redacted. A value of one line has no minimum length.

Replacement is plain text matching, so a short or common value also blanks
unrelated output.

Only an environment's `onEnter` sets a variable. An `openjd_redacted_env` line
printed by an `onExit` action or by a task's own `onRun` command sets none, but
its value is redacted in that line and from then on. This follows the
specification, which lets only the action that enters an environment set a
variable, and asks for the value to be redacted in the line and in any later one.

A malformed line, or one printed on stderr, is shown as
`openjd_redacted_env: <redacted>`. Its value is not known, so it is **not**
redacted in later output.

Limits:

- Stdout and stderr are read separately, so a value printed on stderr just after
  its directive can reach the log before it is known.
- A line of a task's output longer than 64 KiB is delivered in pieces, and each
  piece is redacted on its own. A value that falls across the end of a piece, or
  is itself longer than a piece, can show. The directive line is not affected: it
  is read whole. Lines an environment prints are redacted before they are cut.
- A directive line over 4 MiB never shows its value. In a task's output the value
  is cut at 4 MiB; one written as a JSON string is then malformed. An
  environment's line is replaced by a
  [note that it was too long](../observability.md#task-logs) and sets no variable.

Implemented in `internal/worker/openjd/envdirective.go`,
`internal/worker/session` and, for a task's own output, `scanOutput` in
`internal/worker/executor/run.go`.
