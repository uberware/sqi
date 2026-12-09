# OpenJD Spec Conformance

This page states, in one place, how far `sqi`'s OpenJD support goes: which spec
version it implements, where that is enforced in code, which extensions it
understands, and what it does not implement and why.

## Spec version

`sqi` implements `jobtemplate-2023-09`, the OpenJD job template schema. A
template's `specificationVersion` field must equal that string exactly; anything
else (missing, a different version string) is a `422` validation error.

`sqi` does not implement the standalone `environment-2023-09` template type, a
separate top-level document format in the OpenJD spec for defining reusable
environments outside a job template. `sqi` parses only `jobtemplate-2023-09`
documents; environments are supported as they appear embedded in a job
template (`jobEnvironments`, `stepEnvironments`). The spec does not require an
implementation to support both template types.

## Where validation lives

The pipeline is parse, then validate, then expand:

1. **`internal/openjd/parse.go`** (`Parse`) — decodes YAML or JSON into a
   `*JobTemplate` (`internal/openjd/model.go`). Parsing is strict about shape:
   a field that must be a scalar but arrives as a mapping or sequence is a parse
   error, not a silently-wrong value.
2. **`internal/openjd/validate.go`** (`Validate`, `ValidateWithOptions`) — walks
   the parsed template and returns zero or more `ValidationError`s, each a JSON
   Pointer (RFC 6901) to the offending field plus a message. `Validate(t)` is
   `ValidateWithOptions(t, ValidateOptions{EnforceLimits: true})`; the submission
   pipeline can run with `EnforceLimits: false` (quantitative caps such as range
   size relaxed) while every *structural* correctness check — required fields,
   dependency resolution, extension gating, host-requirement shape — still runs
   unconditionally. A structural check must not depend on `EnforceLimits`.
3. **`internal/openjd/expand.go`** — turns a validated template's parameter
   spaces into concrete tasks.

A `422 Unprocessable Entity` from `POST /api/v1/jobs` carries a `detail` string
built from `ValidationErrors.Error()` — one or more `<pointer>: <message>` entries
joined with `; `. See [`docs/openjd-submission.md`](openjd-submission.md#validation-errors)
for an example.

## Supported extensions and the vendor-prefix rule

OpenJD extensions are opt-in: a template lists the ones it needs in its
top-level `extensions: [...]` array. `sqi` validates that array unconditionally
(not gated by `EnforceLimits`) against a fixed registry
(`internal/openjd/extension.go`, `LookupExtension`):

| Extension | Origin | What it does |
|---|---|---|
| `TASK_CHUNKING` | official | Chunked integer task parameters (`CHUNK[INT]`). See [`docs/openjd-extensions/task-chunking.md`](openjd-extensions/task-chunking.md). |
| `REDACTED_ENV_VARS` | official | The `openjd_redacted_env` stdout directive that redacts a variable's value from logs. See [`docs/openjd-extensions/redacted-env-vars.md`](openjd-extensions/redacted-env-vars.md). |
| `EXPR` | official | The expression language: a Python subset in format strings, `let` bindings, the RFC 0006 function library, and the RFC 0007 parameter types. See [EXPR](#expr) below and [`docs/openjd-extensions/expr.md`](openjd-extensions/expr.md). |
| `SQI_PATH_TRANSLATION` | vendor | Per-product path-delivery checklist (`swap_in_place`/`translation_file`/`command_flags`/`environment`/`stage_locally`). See [`docs/openjd-extensions/path-translation.md`](openjd-extensions/path-translation.md). |
| `SQI_CHUNK_BOUNDS` | vendor | Exposes a `CHUNK[INT]` chunk's first/last integer as `Task.Param.<name>.Start`/`.End`. See [`docs/openjd-extensions/sqi-chunk-bounds.md`](openjd-extensions/sqi-chunk-bounds.md). |
| `SQI_LOG_CHECKS` | vendor | A step-level block that fails a task on a log pattern (`failOn`) or a missing success line (`requireLine`); enforced by the worker, and jobs declaring it are only given to workers that advertise support. See [`docs/openjd-extensions/sqi-log-checks.md`](openjd-extensions/sqi-log-checks.md). |
| `SQI_LOG_PROGRESS` | vendor | A step-level block of patterns that turn the step's `onRun` output lines into task progress and status text; applied by the worker but not worker-enforced, so jobs declaring it are not gated on worker support. See [`docs/openjd-extensions/sqi-log-progress.md`](openjd-extensions/sqi-log-progress.md). |

The name of every vendor extension (`Origin: OriginVendor`, one `sqi` defines
itself rather than one specified by OpenJD) must carry the `SQI_` prefix. A
test invariant (`internal/openjd/extension_test.go`) enforces this, so a vendor
extension name never collides with an official OpenJD name, which is always a
bare identifier (e.g. `TASK_CHUNKING`). If a vendor extension is adopted into
the OpenJD spec, its registry entry drops the `SQI_` prefix and its `Origin`
becomes `OriginOfficial`; the entry moves rather than gaining a second copy.

Declaring an extension name not present in the registry is a `422` at
`/extensions/{i}`, regardless of `EnforceLimits`. Declaring `CHUNK[INT]` without
`TASK_CHUNKING` in `extensions` is also rejected.

## Runtime stdout messages

`openjd_progress` takes any finite number from 0 to 100 (the specification's
sample uses `50.0`). The worker stores it as an integer percent rounded down.
`openjd_status` and `openjd_fail` are honored on stdout only; the same lines on
stderr are treated as ordinary output. Progress and status changes are published
as throttled snapshots, at most one per 2 s per attempt.

## What `sqi` does not implement

Standalone `environment-2023-09` templates are out of scope. The other entry
is a known gap:

- **`Job.Name` / `Step.Name` in `hostRequirements` and `parameterSpace`** — a
  known gap against section 7.3.1. `checkStepExpressions` evaluates both of
  those positions at `ScopeJob`, whose fixed-symbol set (`scopeFixed`,
  `internal/openjd/scope.go`) is empty, so a bare `Job.Name` or `Step.Name`
  there is rejected as an unknown symbol:

  ```
  /steps/0/hostRequirements/attributes/0/anyOf/0: col 1: unknown symbol "Step.Name"
  /steps/0/hostRequirements/attributes/0/anyOf/0: col 1: unknown symbol "Job.Name"
  /steps/0/parameterSpace/taskParameterDefinitions/0/range/0: col 1: unknown symbol "Step.Name"
  ```

  Section 7.3.1's symbol table grants both: `Step.Name` is "Available within
  the Step Template scope: `stepEnvironments`, `hostRequirements`,
  `parameterSpace`, and `script`", and `Job.Name` is "Available in every Format
  String in the Job Template, except the `name` field of the Job Template
  itself". Section 3.6.2 does not authorize the rejection: it governs where
  *`let` names* are visible and is silent on the fixed symbols. No fixture
  covers this, so it does not show in the scores below. A submitted `EXPR`
  template that hits this gap gets a `422`.
- **Standalone `environment-2023-09` templates** — see [Spec version](#spec-version)
  above.

The job-execution fixtures show more gaps, listed under
[Job-execution fixtures](#job-execution-fixtures).

**Unimplemented extensions are rejected.** A template declares the extensions
it needs so that an implementation lacking one can refuse it. Accepting a
template whose syntax `sqi` cannot interpret would produce a job that submits
and then does something other than what its author asked. The spec does not
mandate either behavior; `sqi` answers `422` at submission.

### EXPR

`EXPR` is a supported extension: an `EXPR` template is parsed, validated,
scope-checked, expression-checked at submission with concrete parameters, and
resolved on the worker at run time. `EXPR/job_templates` is scored by
`TestConformance_Templates` through the same `openjd.Parse` +
`openjd.ValidateWithOptions` path as every other live directory. It scores
231 / 236 pass, 5 baselined.

Two of the baselined fixtures are EXPR gaps:

- `expr1.2.1--path-literal-host-context-windows-format.yaml` is valid, and
  `sqi` rejects it. In a host-context field the spec leaves a literal path
  unresolved until the task runs, because the worker's path format is not
  known before then. `sqi` evaluates `path("C:\\a\\5")` as a POSIX path at
  submission instead.
- `7.3--task-rawparam-path-property.invalid.yaml` is invalid, and `sqi`
  accepts it. `Task.RawParam.<name>` of a `PATH` task parameter is a string,
  but `sqi` types it as a path, so it allows the path property `name` on it.

The other three are not EXPR failures. All three are valid
templates that `sqi` rejects for the same reason:
they declare `FEATURE_BUNDLE_1` — a separate official OpenJD extension
([RFC 0004][rfc0004]) `sqi` does not register — and use that extension's `bash:`
`SimpleAction` in place of `script:`, so each reports both an unsupported
extension name and a missing required `script`. They are
`3.6--let-bindings.yaml`, `3.6--let-host-context-symbols.yaml` and
`7.3.1--job-step-name-in-step-let.yaml`; per-fixture errors are in
`test/conformance/baseline.txt`. They leave the list only if `sqi` implements
`FEATURE_BUNDLE_1`. `<SimpleAction>.let` — the fourth `let`
location — is unreachable for the same reason; the other three
(`<StepTemplate>.let`, `<StepScript>.let`, `<EnvironmentScript>.let`) are
implemented and enforce section 3.6's rules.

`3.6--let-bindings.yaml` declares a `LIST[INT]` job parameter, which parses
(the RFC 0007 parameter types are implemented), so only the `FEATURE_BUNDLE_1`
gap blocks it. Of the five `3.6--let-comprehension-shadows*.invalid.yaml`
fixtures, which pass and are not baselined, four are rejected by section
1.3.7's loop-variable-shadowing rule at the position that carries it; the fifth
uses a `bash:` `SimpleAction` and is a `FEATURE_BUNDLE_1` rejection. A
protected-fixture test (below) records which is which.

Two other fixtures pass for a reason narrower than the rule they name; the
aggregate score cannot show it:

`expr1.3.9--memory-limit-exceeded` (`{{ 'a' * 100000000 }}`) passes, but not
because section 1.3.9's memory limit rejected it. That limit is implemented
and is operator configuration
([`openjd.expr_memory_limit`](configuration.md#openjdexpr_memory_limit),
default 1,000,000 bytes) but this fixture never reaches it: the expression is
refused with the same error at the submission defaults and with no limit
options at all. It passes because `internal/openjd/expr` carries a
non-configurable safety bound (`limits.go`'s `maxStringBytes`, 10,000,000
bytes, applied by `checkRepeat`), and that bound rejects the expression.
String repetition itself is implemented (`ops.go`'s `OpMul` table registers
`{TString, TInt} -> repeatString`, and `'a' * 3` evaluates to `"aaa"`). A
per-operation ceiling is not a memory budget, so this is not a section 1.3.9
pass.

`7.3--apply-path-mapping-in-timeout.invalid.yaml` is rejected by `decodeAction`
(`internal/openjd/parse.go`), which decodes `timeout` with a strict integer
parse, so `openjd.Parse` fails with `openjd: timeout must be an integer` before
validation — and therefore before the scope model — runs at all.
`checkActionExpressions` does carry a timeout position, but it is
wired-and-unreachable for any real template; see the standing comment above that
function in `internal/openjd/exprcheck.go`. Its sibling
`7.3--apply-path-mapping-in-job-name.invalid.yaml` is rejected by the scope model:
`apply_path_mapping` is host-context-only and the job name field is not a host
context.

Protected-fixture tests. An aggregate score cannot show one fixture regressing
while another starts passing for an unrelated reason. Seven `TestConformance_*Fixtures` tests in
`test/conformance/suite_test.go` pin fixtures by name against that swap. Each
entry carries a "why" string naming the rule it depends on, and each test's
doc comment states how much its entries pin: several are rejection floors
rather than proofs that a named mechanism still fires, because
`conformance.Result` blanks `Reason` the moment a fixture passes. The one
covering `let` bindings also asserts each fixture's exact validation-error text
by re-running the pipeline on the side.

[rfc0004]: https://github.com/OpenJobDescription/openjd-specifications/blob/mainline/rfcs/0004-enhanced-limits-and-capabilities.md

This is why the portability claim in `README.md` and `ROADMAP.md` carries a
caveat. The gaps fall into three classes:

- **Unimplemented extensions**, rejected by name at submission time, as
  described above. A template hits this only by opting in explicitly. This is
  what three of the five baselined `EXPR/job_templates` fixtures are: valid
  templates turned away because they also declare `FEATURE_BUNDLE_1`.
- **Under-permissiveness** in an implemented extension: one valid template,
  `expr1.2.1--path-literal-host-context-windows-format.yaml`, is refused (see
  [EXPR](#expr)).
- **Over-permissiveness**: templates the spec says are invalid that `sqi`
  accepts. One template-validation fixture,
  `7.3--task-rawparam-path-property.invalid.yaml`, is accepted (see
  [EXPR](#expr)).

`test/conformance/baseline.txt` lists every failing template fixture. CI fails
if an entry is added for a test that does not fail, or is left after its test
starts passing or matches nothing.

### Extended parameter types (RFC 0007)

`sqi` implements [RFC 0007][rfc0007], the EXPR extension's extended parameter
types:

[rfc0007]: https://github.com/OpenJobDescription/openjd-specifications/blob/mainline/rfcs/0007-extend-parameter-types.md

- **Case-insensitive type names** for every type, job and task, including
  compound ones (`list[list[int]]`). Gated on `extensions: [EXPR]`: without it
  `type: int` is rejected, because RFC 0007 is an extension specification and
  accepting lowercase unconditionally would widen what the base spec admits.
- **`BOOL`**, with the RFC's accepted-values table (`true`/`1`/`1.0`/`yes`/
  `on` and their negatives) and its explicit prohibition on `allowedValues`.
- **`RANGE_EXPR`**, validated against the `<IntRangeExpr>` grammar under the
  specification's permissive policy rather than `internal/openjd`'s
  stricter one, as documented on `validateRangeExprParamConstraints`: the
  fixture declares `"10-1:-1"` and `"-1--10:-1"`, which the strict policy
  rejects, and the permissive policy is what the value meets downstream anyway.
  Literal base-spec range text keeps the strict policy.
- **Six `LIST[*]` types** with nested `item:` constraints, one level deep.
  A list default is stored as canonical JSON in the existing `Default` field;
  element checking is by JSON type, which is what the RFC's `<string>` /
  `<integer>` schemas constrain.
- **The `*_LIST` controls**, plus the list form of the two rules written
  against the scalar spin box (`singleStepDelta`, `decimals`).
- **The `<ArgString>` control-character amendment** — CR, LF and TAB become
  legal in an argument when `EXPR` is declared, "to support multi-line
  expressions in YAML literal block scalars". `<CommandString>` is a separate
  type and is not amended, so a command keeps the base-spec rule.

None of the baselined `EXPR` fixtures is an RFC 0007 failure (see
[EXPR](#expr)).

The runtime half (submitted-value validation, element-wise `loc://`
resolution, and per-element staging and path mapping for `LIST[PATH]`) is
outside what a conformance fixture can see: the fixtures only parse and
validate, never expand or submit.

### A second, independent check on EXPR: the reference-implementation oracle

The fixture suite scores whether `sqi` reaches the right verdict on the
templates upstream ships. It cannot show whether the evaluator agrees with
upstream on an expression no fixture contains, and it cannot catch a
misreading of the spec applied consistently across `sqi`'s own tests.

`make test-expr-oracle` evaluates a corpus with both `sqi`
and the implementation the EXPR spec names as its reference, and comparing.
It supplements this suite and does not replace it. The reference is Beta, so
the spec outranks it. Setup, the baseline format, and the
accepted divergences are documented in
[`docs/development.md`](development.md#differential-testing-expr-against-the-reference-implementation).

## Known divergence: sqi names under the reserved `worker` scope

The spec reserves `worker`, `job`, `step`, and `task` as the first identifier
after a capability namespace, "for use in this and future revisions" (§3.3.1.1).
`sqi` validates that: a name under a reserved scope must be one the spec defines,
so `amount.worker.custom` is rejected.

Four `sqi` names are exempted, which diverges from the spec:

| Name | Backs |
|---|---|
| `attr.worker.tag.*` | [worker capability tags](worker-capabilities.md) — every shipped DCC preset gates on one |
| `amount.worker.usagepool.*` | [usage pools](openjd-submission.md#4-usage-pools) |
| `attr.worker.computelocation` | [compute locations](compute-locations.md) |
| `attr.worker.os.version` | OS version matching |

Enforcing the spec strictly would invalidate `sqi`'s own presets. A conformant
spelling would put them behind a vendor prefix (`sqi:attr.worker.tag.nuke`,
which the validator accepts; see
[the vendor-prefix rule](#supported-extensions-and-the-vendor-prefix-rule)),
which would rename a capability every template and worker configuration uses.
The exemption list lives in
`sqiReservedScopeNames` in `internal/openjd/validate.go`.

## Adding a divergence

If `sqi` needs to diverge from strict spec conformance (for example, to offer a non-standard parameter control such as `CHIP_INPUT`), the
route is the extension mechanism above, not a parser change:

1. A registry entry in `internal/openjd/extension.go` naming the divergence,
   e.g. `SQI_UI_CONTROLS`, with `Origin: OriginVendor` (so the `SQI_` prefix is
   required, as the test invariant enforces).
2. Parse/validate support in `internal/openjd` gated on that extension being
   declared — the divergent behavior only activates for a template that opts
   in by name.
3. A doc under `docs/openjd-extensions/`, following the shape of the existing
   entries (motivation, schema, validation, worker behavior).
4. Any worker-side behavior the divergence needs, under `internal/worker/`.

`SQI_UI_CONTROLS` does not exist; it illustrates the shape a divergence takes:
opt-in, named, registered and documented, never a bare change to what the base
spec's syntax means.

## Validation rules that reject templates

A few rules `sqi` applies, because the specification requires them, turn away
templates other tools may accept:

- **No two elements of an integer range overlap, measured on their spans**
  (Template Schemas §3.4.1.1.1): an element's span runs from the smallest to
  the largest value it produces, so `"1-9:2,2-10:2"` is rejected even though the
  two elements share no value, while `"1-10:4,10-15"` is accepted, since the
  span of `1-10:4` ends at 9. An interleaved order such as odd frames then even
  frames has to be written as one range list instead.
- **Every format-string reference names something declared where it appears**
  (§7.3): a `{{Param.X}}`, `{{RawParam.X}}`, `{{Task.Param.X}}` or
  `{{Task.RawParam.X}}` naming no job parameter, or no task parameter of its
  step, is rejected when the template is validated, with or without `EXPR`.
  The same holds for `{{Task.File.X}}` and `{{Env.File.X}}` and the script's
  embedded files.
- **An `<ArgString>` holds no control character, line feeds included, unless
  the template declares `EXPR`** (§5.2, RFC 0005).
- **A host-requirement name or value given as a format string is checked once
  it is resolved**, at submission (§3.3): it must then be a well-formed
  capability name, no two names alike, and an amount bound a number.
- **Every key is one the schema defines at that position**, or one a supported
  extension adds there. A misspelt key anywhere in the template (`onExt` in an
  environment, `atributes` under `hostRequirements`, `timout` on an action) is
  rejected at its pointer with "unknown field; the <object> schema defines no
  such key", where a tool that drops unknown keys would run the job without
  that setting. The names under an environment's `variables` are data and are
  never checked. A job parameter's `fileFilters` and `fileFilterDefault` belong
  under its `userInterface` (§2.2), and are unknown keys anywhere else.

Two rules accept templates a stricter reading would reject: the 1024-value cap of
§3.4 bounds only the list form of a task parameter's `range`, not an
`<IntRangeExpr>` such as `"1-5000"` (a step is bounded by its task limit
instead), and an environment's `script` may give `onExit` alone (§3.5: at least
one of `onEnter` and `onExit`).

## Conformance results

`sqi` runs the official [OpenJD conformance test
suite](https://github.com/OpenJobDescription/openjd-specifications/tree/mainline/conformance-tests)
on every CI build, from a pinned submodule (commit `c8e579a43227`). These are the
results:

| Suite | Result |
|---|---|
| `base/job_templates` | 459 / 459 pass |
| `base/env_templates` | not applicable — standalone environment templates unsupported (39 tests) |
| `TASK_CHUNKING/job_templates` | 12 / 12 pass |
| `base/jobs` | 155 / 184 pass, 29 baselined, 27 not applicable — see [Job-execution fixtures](#job-execution-fixtures) |
| `TASK_CHUNKING/jobs` | 16 / 18 pass, 2 baselined — see below |
| `REDACTED_ENV_VARS` | no template fixtures — the suite ships only `jobs/` (8 job-execution tests), which are not run; see Scope below |
| `EXPR/job_templates` | 231 / 236 pass, 5 baselined — see [EXPR](#expr) |
| `EXPR/jobs` | 179 / 242 pass, 63 baselined, 11 not applicable — see [Job-execution fixtures](#job-execution-fixtures) |
| `EXPR/env_templates` | not applicable — standalone environment templates unsupported (6 tests) |
| `FEATURE_BUNDLE_1/job_templates` | not applicable — extension not registered (42 tests) |
| `FEATURE_BUNDLE_1/env_templates` | not applicable — extension not registered (4 tests) |
| `WRAP_ACTIONS/env_templates` | not applicable — extension not registered (9 tests) |
| `ENV_PARAMS/job_templates` | not applicable — extension not registered (214 tests) |
| `ENV_PARAMS/env_templates` | not applicable — extension not registered (50 tests) |

`TestConformance_TaskChunkingJobOutputs` runs each fixture through the
production pipeline (`presettest.Capture`: submission, the scheduler's
assignment, the worker's resolution) and matches the output the fixture expects
against each task's resolved script, which every fixture writes as raw Python
string literals. Two fixtures are baselined:
`noncontiguous-format-canonical.test.yaml` and its `-interior-pair` sibling put
a multi-line `|` block in `args` in a template without `EXPR`. Template Schemas
§5.2 forbids the Cc characters a line feed belongs to in an `<ArgString>`, and
it is the `EXPR` extension that relaxes that (RFC 0005), so `sqi` rejects them
as written. Their subject, the canonical spelling of a `NONCONTIGUOUS` chunk, is
covered by the `EXPR` twin of the interior-pair fixture.

The six `EXPR/env_templates` fixtures are `environment-2023-09` documents, a
top-level format `sqi` does not implement, so they are not applicable whichever
extension they declare.

1,071 template fixtures collected in total: 702 live passes, 5 baselined
failures, 364 not applicable.

**Scope.** Template-validation tests run for every directory. Job-execution
tests run only for `TASK_CHUNKING`, `base` and `EXPR`.

`env_templates`: `sqi` does not implement standalone `environment-2023-09`
templates at all — every fixture under any `env_templates/` directory,
`base` included, is rejected on `/specificationVersion: unsupported version
"environment-2023-09"; expected "jobtemplate-2023-09"`, never on the fixture's
own encoded defect, so an `.invalid` fixture would read as a pass for the
wrong reason. `env_templates` fixtures are therefore classified
`StateNotApplicable` unconditionally (`test/conformance/classify.go`,
`Classify`) and are not scored.

Not-applicable rows cover two cases, both fixtures whose rejection says nothing
about the rule the fixture tests:

- templates declaring an extension `sqi` does not implement, which it rejects;
- every `env_templates` fixture, which `sqi` rejects whatever its extensions,
  because it does not implement the standalone environment document type.

They are reported separately and never counted as passes.

Known template failures are listed in `test/conformance/baseline.txt`, the
two `TASK_CHUNKING/jobs` divergences in `chunkingJobDivergences`
(`test/conformance/chunkingjobs_test.go`), and the `base/jobs` and `EXPR/jobs`
failures in `test/conformance/baseline-jobs.txt`. CI fails all three when an
unlisted test breaks and when a listed test starts passing.

### Job-execution fixtures

`TestConformance_JobFixtures` (`test/integration/conformance_jobs_test.go`, run
by `make test-conformance-jobs`) runs every `base/jobs` and `EXPR/jobs` fixture
through a real `sqi-server` and two real `sqi-worker` processes on one farm.
It submits the fixture's template with its parameters over the REST API, waits
for the job to finish, and scores the tasks' logs by the rules of the spec's own
runner (`conformance-tests/run_openjd_cli_tests.py`):

- a valid fixture passes when every `output` line (and every `output_posix` or
  `output_windows` line for the worker's OS) appears in the logs, no
  `forbidden` line does, and a `taskFailure` exit code matches when the
  fixture gives one, whatever the job's final status, as in the spec's runner.
  A job refused at submission or flagged unschedulable fails;
- an `.invalid` fixture passes when the run fails for any reason: a `422` at
  submission, a task flagged unschedulable, or a job that ends in any status
  other than `completed`.

The server validates templates as a default server does: OpenJD's limit
checks on, and the default expression limits and submission deadline. Its
other settings suit a farm that runs hundreds of short jobs, many of them meant
to fail: one attempt per task, no worker-failure limit or quarantine, no
worker fault limit, a 2 s unschedulable grace and no request rate limit. None
of these decides whether a template is accepted or what a task prints.

A fixture's `pathMapping` rules become storage locations for the run. These
fixtures run one at a time, after the others.

Not applicable:

- fixtures with top-level `environments:`, which are standalone environment
  templates;
- fixtures whose `runOn` excludes the worker's OS.

Every other fixture is scored. A job `sqi` will never run counts as a
failure, for example one whose host requirements name a capability no worker
can advertise.

The failures are listed in `test/conformance/baseline-jobs.txt`, grouped by
cause. The main gaps:

- PATH parameter defaults and values are not joined with a base directory
  (§2.2, §2.12).
- Environment `onEnter`/`onExit` output does not reach the task log.
- The worker's unstaged-S3 check fails a task whose command line only prints
  an `s3://` URI.
- `swap_in_place` path delivery rewrites `RawParam` values.
- Float values do not keep their source spelling.
- Negative range steps are refused.
- Host requirements on farm-defined `amount.custom.*` or `attr.custom.*`
  capabilities are never met.
- Path-mapping rules with a URI source (`s3://`, `https://`) are untested:
  the unstaged-S3 check fails those tasks first.
- String literals: several escapes (bell, backspace, form feed, vertical tab,
  octal, line continuation) are kept verbatim, CR and CRLF are not read as a
  line feed, and `\N{name}` does not know Hangul syllable names or name
  aliases.
- `re_sub` accepts a control character in its replacement, and `repr_sh`
  accepts a NUL character.
- The two EXPR gaps described under [EXPR](#expr): literal paths in
  host-context fields, and `Task.RawParam` of a `PATH` task parameter.
- A host-requirement `allOf` of format strings is checked before the items
  that resolve to null are dropped.

CI runs the suite on Linux. The results above are for a POSIX worker; there
are no Windows results.

Two `EXPR/jobs` fixtures, `expr1.1.5--string-escape-surrogate-U.invalid` and
`expr1.1.5--string-escape-surrogate-u.invalid`, have names that differ only
in case. A checkout on a case-insensitive file system (Windows, and macOS by
default) holds one file for the pair, under one name with either file's
content, so a run there scores one fixture fewer, and the submodule reports
that file as modified. To hide that on such a checkout, run
`git config submodule.third_party/openjd-specifications.ignore dirty`. It
hides any other local edit to the fixtures as well, which is why it is a
per-clone setting and not in `.gitmodules`.

## Checking documentation examples against the parser

No test parses the examples in `docs/openjd-submission.md`. When you change
one, check it with `openjd.Parse` and `openjd.Validate`, for example from a
temporary `_test.go` file in `internal/openjd` that parses the block verbatim
and asserts zero validation errors. Two details are easy to get wrong: the
step-level dependency key is `dependencies:` (a list of `{dependsOn: <Name>}`),
and an explicit but empty `hostRequirements: {}` is rejected (omitting the key
reserves the whole machine), because host-requirement structural checks run
unconditionally.
