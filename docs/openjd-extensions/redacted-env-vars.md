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

An `onExit` action's `openjd_redacted_env` line sets no variable, but its value
is redacted from then on.

!!! warning "Not for a task's own command"
    A step's `onRun` output is not read for environment directives. An
    `openjd_redacted_env` line a task prints sets no variable and **redacts
    nothing**: the line reaches the task log as printed. Print it from an
    environment's `onEnter`.

Implemented in `internal/worker/openjd/envdirective.go` and
`internal/worker/session`.
