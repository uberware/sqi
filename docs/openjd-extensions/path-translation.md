<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

# SQI_PATH_TRANSLATION

- Origin: vendor
- Status: supported
- Summary: Per-product checklist of path-delivery mechanisms.

## Motivation
Path translation in sqi is otherwise automatic and all-at-once. This extension
lets a product/template author choose, per job, how concrete paths reach the
application — and adds command-flag, environment-variable, and local-staging
deliveries that base-spec OpenJD does not provide.

## Relationship to native OpenJD
- `translation_file` is the native OpenJD `pathmapping-1.0` file plus the
  `{{Session.PathMappingRulesFile}}` format string. Prefer it (and the format
  string) whenever your app can read a mapping file.
- `command_flags` / `environment` deliver the mapping as individual `src`/`dest`
  pairs, which the native rules-file format string cannot express. Use them only
  for apps that need per-pair flags/env.
- `swap_in_place` maps `PATH` parameter values, as OpenJD defines `Param` for a
  `PATH` parameter. Declaring the extension without it leaves `Param`
  unmapped.
- `stage_locally` is beyond the OpenJD spec: a sqi convenience for worker-local
  staging.

## Schema
Declare the extension and a top-level `SQI_PATH_TRANSLATION` block:

    extensions: [ SQI_PATH_TRANSLATION ]
    SQI_PATH_TRANSLATION:
      deliveries:
        - swap_in_place
        - translation_file
        - command_flags: { pattern: "--remap {src}={dest}" }
        - environment:   { variable: "PROJECT_ROOT" }
        - stage_locally

A delivery is a bare string (no settings) or a single-key map (with settings).

## Validation
- The block and the extension must both be present, or neither.
- `deliveries` must be non-empty when the extension is declared.
- `command_flags.pattern` must be non-empty and contain both `{src}` and `{dest}`.
- `environment.variable` must be non-empty.
- Unknown delivery names are rejected.
- Any other key in the block or in a delivery's settings is rejected as an
  unknown field, at its pointer.

## Worker behavior
Deliveries run in fixed order: stage_locally → swap_in_place → translation_file →
command_flags → environment. Staging copies job-level PATH parameters
(`dataFlow` IN/INOUT) to worker-local scratch before the run and copies OUT/INOUT
back after, via `staging.sync_command` when the operator has configured one.
The other deliveries advertise the effective (post-staging) mappings. A staged
source's rule is labeled as a storage-location rule is (see
[Storage locations](../storage-locations.md#translation-mechanisms)): an `s3://`
source is `URI` in a job that declares EXPR.
`command_flags` appends `pattern` rendered per pair; `environment` sets
`variable` to `src=dest` pairs joined by the OS path-list separator. When the
extension is absent, the default is `swap_in_place` + `translation_file`.

The `environment` delivery's variable is set for a task's `onRun` only. It wins
over a variable of the same name from a job or step environment, whether set in
`variables:` or printed with `openjd_env`.

`swap_in_place` maps the value of every `PATH` parameter where it is filled
in: `{{Param.<name>}}` and `{{Task.Param.<name>}}` in a task's command,
arguments, embedded files and environment variables, and `{{Param.<name>}}` in
an environment's actions and variables. It uses the OpenJD path-mapping
algorithm: the matching source with the most path components wins (on a tie, a
Windows rule over a POSIX one, then the last one listed), and a source matches
whole path components (a URI source matches at `/` boundaries, its scheme and
host or bucket compared whole and case-insensitively, as
[Storage locations](../storage-locations.md#translation-mechanisms) describes),
so a rule for `/projects` does not map `/projects2`. A task maps with the
staging rules and then the storage-location rules, leaving out any
storage-location rule for a path that is itself staged. An environment is
entered before staging and maps with the storage-location rules only, in its
`onExit` too. The `apply_path_mapping` expression function uses the same rules.
Nothing else is rewritten:

- `{{RawParam.<name>}}` and `{{Task.RawParam.<name>}}` keep the submitted path.
- `STRING` parameters are not mapped, even when they hold a path.
- A matched value is rewritten in the worker's path flavor and normalized as
  an OpenJD path, so a trailing separator is dropped.
- A path written into the template's own text (a command, an argument or a
  script) is not mapped. Pass it as a `PATH` parameter or a `loc://`
  reference instead.

A template that declares `SQI_PATH_TRANSLATION` without `swap_in_place` gets
an unmapped `{{Param.<name>}}`, EXPR templates included. Its
application then maps paths itself, through `translation_file` or, in an
EXPR template, the `apply_path_mapping` expression function.

`stage_locally` copies only the `PATH` and `LIST[PATH]` job parameters that
declare a `dataFlow` of `IN`, `OUT` or `INOUT`. A `loc://` reference anywhere
else, such as an argument, a script or a `STRING` parameter, is replaced by the
location's root for the worker and not copied. On a worker whose root is an
`s3://` URI the task gets that URI as text, so declare every file it opens as a
`PATH` parameter with a `dataFlow`. When several parameters hold the same path,
they share one local copy.

`stage_locally` works with no worker configuration: an unconfigured
worker falls back to a TEMP scratch directory
(`<os.TempDir()>/sqi-staging`) and sqi's own built-in copy in place of a shell
`sync_command`, logging a one-time WARN the first time it does so
(`staging.defaults`, on by default — see
[Worker configuration → `staging`](../worker-configuration.md#staging--local-path-staging-stage_locally-delivery)).
Set `staging.defaults: false` to make staging fail hard on an unconfigured
worker instead.

The built-in copy moves only bytes the worker can already reach (local disk,
or a filesystem already shared or mounted on that worker), so it suits local
and development setups and does no remote transfer. `stage_locally` is
the primary mechanism for accessing S3-backed storage on ephemeral cloud
workers and, more generally, for a farm whose workers span multiple compute
locations: that setup needs an explicit `staging.sync_command`
(`rsync`, `aws-cli` and so on). See
[`docs/storage-s3.md`](../storage-s3.md) for setup instructions, per-provider
`sync_command` recipes (AWS, MinIO, R2, B2), and the mounted-vs-staged
decision guide.
