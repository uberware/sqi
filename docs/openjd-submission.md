# OpenJD Job Submission

`sqi-server` accepts jobs in the
[OpenJD v2023-09](https://github.com/OpenJobDescription/openjd-specifications)
format, submitted as YAML or JSON to `POST /api/v1/jobs`.

This document shows three progressively richer examples:

1. [Minimal single-task job](#1-minimal-single-task-job) — one step, one task, no parameters.
2. [Parameter-space job](#2-parameter-space-job) — one step expanded into many tasks via a range.
3. [Multi-step job with dependencies](#3-multi-step-job-with-dependencies) — sequential steps,
   shared parameters, and step-level environments.

See [`docs/api.md`](api.md) for the HTTP mechanics (endpoint, query parameters,
response shape, error handling). See
[`docs/openjd-conformance.md`](openjd-conformance.md) for which spec version
and extensions `sqi` implements, and what it does not.

---

## Template structure at a glance

```
specificationVersion: "jobtemplate-2023-09"
name: <string>                  # required; may reference job parameters
description: <string>           # optional
parameterDefinitions:           # optional list of job-level parameters
  - name: <Name>
    type: INT | FLOAT | STRING | PATH
    default: <value>            # optional; omitting makes the param required
    allowedValues: [...]        # optional
steps:                          # at least one required
  - name: <Name>
    script:
      actions:
        onRun:
          command: <executable>
          args: [...]           # may reference Param.* and Task.Param.*
    parameterSpace:             # optional; controls task expansion
      taskParameterDefinitions:
        - name: <Name>
          type: INT | FLOAT | STRING | PATH
          range: <range-expression> | [<value>, ...]   # string form is INT/CHUNK[INT] only
      combination: <expr>       # optional; default is Cartesian product of all params
    dependencies:                # optional; list of step dependencies
      - dependsOn: <Name>        # name of a step that must complete first
    stepEnvironments: [...]     # optional; per-step environment blocks
jobEnvironments: [...]          # optional; applied to every step
```

The type lists above are the base spec's. Declaring `extensions: [TASK_CHUNKING]`
adds the `CHUNK[INT]` task-parameter type, and `extensions: [EXPR]` adds RFC 0007's
`BOOL`, `RANGE_EXPR` and six `LIST[*]` job-parameter types along with
case-insensitive type names — see
[`docs/openjd-extensions.md`](openjd-extensions.md).

---

## 1. Minimal single-task job

A job with a single step and no parameter space. `sqi-server` creates exactly
one task for the step.

```yaml
specificationVersion: "jobtemplate-2023-09"
name: Hello World

steps:
  - name: Greet
    script:
      actions:
        onRun:
          command: echo
          args:
            - "Hello from sqi!"
```

Submit it:

```sh
curl -s -X POST \
  "http://localhost:8080/api/v1/jobs?farm_id=$FARM_ID&queue_id=$QUEUE_ID&owner=alice" \
  -H "Content-Type: application/x-yaml" \
  --data-binary @hello.yaml | jq '{id, name, status}'
```

---

## 2. Parameter-space job

`parameterSpace` expands a step into one task per parameter combination.
This is the primary mechanism for fan-out workloads such as rendering an
image sequence.

### 2a. Integer range

Renders frames 1–100 — each frame becomes one task.

```yaml
specificationVersion: "jobtemplate-2023-09"
name: "Render {{Param.SceneName}} — frames {{Param.StartFrame}}–{{Param.EndFrame}}"

parameterDefinitions:
  - name: SceneName
    type: STRING
    description: Scene file name without extension
  - name: StartFrame
    type: INT
    default: "1"
  - name: EndFrame
    type: INT
    default: "100"
  - name: OutputDir
    type: PATH
    description: Root directory for rendered frames

steps:
  - name: Render
    script:
      actions:
        onRun:
          command: /usr/bin/blender
          args:
            - "--background"
            - "{{Param.SceneName}}.blend"
            - "--render-output"
            - "{{Param.OutputDir}}/frame_####"
            - "--render-format"
            - "OPEN_EXR"
            - "--render-frame"
            - "{{Task.Param.Frame}}"
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "{{Param.StartFrame}}-{{Param.EndFrame}}"
```

Submit with explicit parameter values. Job-level parameters without a
`default` (`SceneName` and `OutputDir` below) must be supplied on the query
string as `param.<Name>=<value>`; omitting a required parameter is a
**422**. See the OpenAPI spec (`internal/api/openapi.yaml`, served at
`GET /api/v1/openapi.yaml`) for the full `param.*` rules (type checking,
`allowedValues`, etc.):

```sh
curl -s -X POST \
  "http://localhost:8080/api/v1/jobs?farm_id=$FARM_ID&queue_id=$QUEUE_ID&owner=alice&priority=70&param.SceneName=hero_shot&param.OutputDir=/renders/hero_shot" \
  -H "Content-Type: application/x-yaml" \
  --data-binary '
specificationVersion: "jobtemplate-2023-09"
name: "Render hero_shot"

parameterDefinitions:
  - name: SceneName
    type: STRING
  - name: StartFrame
    type: INT
    default: "1"
  - name: EndFrame
    type: INT
    default: "100"
  - name: OutputDir
    type: PATH

steps:
  - name: Render
    script:
      actions:
        onRun:
          command: /usr/bin/blender
          args:
            - "--background"
            - "hero_shot.blend"
            - "--render-output"
            - "/renders/hero_shot/frame_####"
            - "--render-frame"
            - "{{Task.Param.Frame}}"
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "1-100"
'
```

### 2b. Cartesian product of two ranges

Combine two parameters with `*` to get every pair. The example below simulates
a grid of tile coordinates — useful for tiled rendering or distributed
simulation.

```yaml
specificationVersion: "jobtemplate-2023-09"
name: Tiled Render

steps:
  - name: RenderTile
    script:
      actions:
        onRun:
          command: /opt/renderer/bin/render
          args:
            - "--tile-x"
            - "{{Task.Param.TileX}}"
            - "--tile-y"
            - "{{Task.Param.TileY}}"
    parameterSpace:
      taskParameterDefinitions:
        - name: TileX
          type: INT
          range: "0-3"      # 4 columns → values 0, 1, 2, 3
        - name: TileY
          type: INT
          range: "0-3"      # 4 rows → values 0, 1, 2, 3
      combination: "TileX * TileY"   # 16 tasks total
```

### 2c. Zip (association) of two ranges

Parentheses zip parameters together rather than forming a product. Both ranges
must have the same length.

```yaml
parameterSpace:
  taskParameterDefinitions:
    - name: InputChunk
      type: PATH
      range: ["chunk_001.dat", "chunk_002.dat", "chunk_003.dat"]
    - name: OutputChunk
      type: PATH
      range: ["out_001.dat", "out_002.dat", "out_003.dat"]
  combination: "(InputChunk, OutputChunk)"   # 3 tasks, not 9
```

A STRING, PATH or FLOAT `range` must be a YAML list. The succinct
`<IntRangeExpr>` string form (`"1-100:2"`) exists only for INT and
`CHUNK[INT]`; a bare string given to a STRING, PATH or FLOAT parameter is
decoded into `RangeExpr`, which `expand.go` never reads for those types, so the
template validates and then fails at submission with `range list is empty`.

An `<IntRangeExpr>` expands to its values in increasing order, however its
elements are written: `"10-15:2,1-5"` gives tasks 1, 2, 3, 4, 5, 10, 12, 14.
A range can count down with a negative step (`"10-1:-1"`, the same ten tasks
as `"1-10"`), but its step must point from its start toward its end, so
`"5-1"` and `"1-10:-1"` are refused at submission.

### 2d. Mixed combination

Zip one pair, then cross it with a third range:

```yaml
combination: "(SceneFile, Camera) * Frame"
```

---

## 3. Multi-step job with dependencies

Steps that `dependsOn` earlier steps are held in `pending` state until all
dependency steps reach `completed`. This models sequential pipelines:
download → transcode → upload, or render → composite → encode.

```yaml
specificationVersion: "jobtemplate-2023-09"
name: "VFX Pipeline — {{Param.ShotName}}"

parameterDefinitions:
  - name: ShotName
    type: STRING
  - name: FrameStart
    type: INT
    default: "1001"
  - name: FrameEnd
    type: INT
    default: "1100"
  - name: InputPath
    type: PATH
  - name: OutputPath
    type: PATH

jobEnvironments:
  - name: PipelineEnv
    variables:
      SHOT_NAME: "{{Param.ShotName}}"
      LOG_LEVEL: "info"

steps:
  # ── Step 1: Render ────────────────────────────────────────────────────────
  - name: Render
    script:
      actions:
        onRun:
          command: /opt/vfx/bin/render
          args:
            - "--scene"
            - "{{Param.InputPath}}/{{Param.ShotName}}.ma"
            - "--frame"
            - "{{Task.Param.Frame}}"
            - "--output"
            - "{{Param.OutputPath}}/render/frame.{{Task.Param.Frame}}.exr"
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "{{Param.FrameStart}}-{{Param.FrameEnd}}"

  # ── Step 2: Composite ─────────────────────────────────────────────────────
  # Runs only after every Render task succeeds.
  - name: Composite
    dependencies:
      - dependsOn: Render
    script:
      actions:
        onRun:
          command: /opt/vfx/bin/composite
          args:
            - "--input"
            - "{{Param.OutputPath}}/render/frame.{{Task.Param.Frame}}.exr"
            - "--lut"
            - "/luts/aces_output.cube"
            - "--output"
            - "{{Param.OutputPath}}/comp/frame.{{Task.Param.Frame}}.exr"
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "{{Param.FrameStart}}-{{Param.FrameEnd}}"

  # ── Step 3: Encode ────────────────────────────────────────────────────────
  # Runs after Composite completes. Single task — no parameter space.
  - name: Encode
    dependencies:
      - dependsOn: Composite
    script:
      actions:
        onRun:
          command: /usr/bin/ffmpeg
          args:
            - "-framerate"
            - "24"
            - "-i"
            - "{{Param.OutputPath}}/comp/frame.%04d.exr"
            - "-c:v"
            - "libx264"
            - "-crf"
            - "18"
            - "{{Param.OutputPath}}/{{Param.ShotName}}_v001.mp4"
```

---

## 4. Usage pools

A usage pool is a named concurrency limit that sqi enforces by counting active
claims — it caps how many tasks may run at once against a shared, finite
resource. Software licenses are the typical use case (e.g. a 10-seat Arnold
license), but a usage pool works for *any* dimension where you want a ceiling:
a product, a renderer version, a show, or a client code.

Declare a usage pool requirement on a step via an OpenJD host-requirement
amount named `amount.worker.usagepool.<name>`, where `<name>` matches a pool
registered on the Usage Pools page (or via `POST /api/v1/usage-pools`). The
scheduler will not assign a task from that step unless the pool has a free slot,
and the slot is released when the task reaches a terminal state.

Example — cap concurrent render tasks on a show named `starfield` to the
pool's registered limit:

```yaml
specificationVersion: "jobtemplate-2023-09"
name: comp

steps:
  - name: render
    hostRequirements:
      amounts:
        # "starfield" must match a usage pool registered on the server.
        - name: amount.worker.usagepool.starfield
          min: 1
    script:
      actions:
        onRun:
          command: /opt/renderer/bin/render
          args:
            - "--scene"
            - "scene.ma"
            - "--frame"
            - "{{Task.Param.Frame}}"
    parameterSpace:
      taskParameterDefinitions:
        - name: Frame
          type: INT
          range: "1-100"
```

A step may list multiple `amount.worker.usagepool.*` amounts. The scheduler
dispatches a task only when every named pool has a free slot; if any pool
is at capacity, the task waits. This lets you enforce overlapping limits
simultaneously — for example, a per-show cap and a global license count at
the same time.

A freed slot goes to the next ready task in the scheduler's dispatch order,
so a job submitted while a pool is full waits behind older jobs of its
priority; see [`priority`](api.md#submit-a-job).

> **Unregistered pools.** If a step names a pool that is not
> registered on the server, sqi treats that pool as having zero capacity.
> Tasks in that step will never be dispatched. If tasks remain stuck in
> `ready` state longer than expected, check the Usage Pools page to confirm
> every pool referenced in your job template is registered.

Live utilization — slots in use vs. available — is visible on the **Usage
Pools** page and the dashboard.

The optional `server_hint` field on a pool records a license server address
(FLEXlm/RLM) for diagnostics; leave it empty for non-license dimensions.

---

## 5. CPU, memory and GPU reservations

### CPU

`amount.worker.vcpu` `min` is a per-task CPU-core reservation. The scheduler
co-schedules tasks on a worker only while their combined reservations fit the
worker's total core count. This is the same consumable-amount mechanism as
usage pools, applied at the host level.

**Declaring CPU cores:**

```yaml
steps:
  - name: Transcode
    hostRequirements:
      amounts:
        - name: amount.worker.vcpu
          min: 4          # reserve 4 cores per task on the assigned worker
    script:
      actions:
        onRun:
          command: ffmpeg
          args: ["-threads", "4", "-i", "input.mov", "output.mp4"]
    parameterSpace:
      taskParameterDefinitions:
        - name: Chunk
          type: INT
          range: "1-10"
```

With `min: 4` on a 16-core worker, four tasks run in parallel (4 × 4 = 16
cores committed). A 4-core worker runs one task at a time (4 × 1 = 4 cores).

**Omitting `amount.worker.vcpu` reserves the whole machine.** A step with no
`amount.worker.vcpu` amount is treated as requiring all of the worker's cores —
one such task runs per worker at a time. This is the safe default: jobs that
do not declare CPU requirements never oversubscribe a host. The task starts only
on a worker that is running nothing else; see
[Large tasks on a mixed farm](#large-tasks-on-a-mixed-farm).

Example — a 4-core worker running one undeclared task vs. four 1-core tasks:

```yaml
# One task at a time (reserves whole machine): omit hostRequirements entirely.
# An explicit-but-empty `hostRequirements: {}` is rejected — a present
# hostRequirements block must declare at least one amount or attribute.

# Four tasks in parallel on a 4-core worker:
hostRequirements:
  amounts:
    - name: amount.worker.vcpu
      min: 1
```

> **`min` defaults.** Only `min` is used as a reservation. A step that
> declares `amount.worker.vcpu` but omits `min` (including a `max`-only
> declaration) defaults to a 1-core reservation — per OpenJD jobtemplate-2023-09,
> an omitted `min` defaults to the capability's reserved minimum, which is 1 for
> `amount.worker.vcpu`. Only omitting `amount.worker.vcpu` entirely reserves the
> whole machine. Declare an explicit `min` to reserve more than one core. A
> fraction is rounded up (`min: 2.5` reserves 3 cores), and a `min` below 1,
> `0` included, reserves 1.

### Memory and GPUs

A task can reserve memory and GPUs the same way, and a worker is leased tasks
only while their combined cores, memory and GPUs all fit what it reports:

| Amount | Unit | Omitted | What it does |
|---|---|---|---|
| `amount.worker.vcpu` | cores | the whole machine | matched and reserved |
| `amount.worker.memory` | MiB | nothing reserved | matched and reserved |
| `amount.worker.gpu` | GPUs | nothing reserved | matched and reserved |
| `amount.worker.gpu.memory` | MiB on each GPU | no requirement | matched only |

```yaml
hostRequirements:
  amounts:
    - name: amount.worker.vcpu
      min: 4
    - name: amount.worker.memory
      min: 24576        # 24 GiB per task
    - name: amount.worker.gpu
      min: 1
```

On a worker with 32 cores, 64 GiB and 4 GPUs, two of these tasks run at once:
memory runs out first. A third waits until one of them ends, while tasks that
need less, or no memory, can still use what is left.

- **State the cores too.** A step that omits `amount.worker.vcpu` still takes the
  whole machine, whatever memory and GPUs it states.
- **Only `min` reserves**, rounded up to a whole MiB or GPU. `max` limits which
  workers match: `amount.worker.memory` with `max: 16384` runs only on workers
  with 16 GiB or less.
- **A worker that reports no memory or no GPU** is never leased a task needing
  one. `GET /api/v1/workers/{id}` and the worker's page show what a worker reports
  and what is reserved on it.
- **To choose a memory figure**, run the job once and read the peak memory of its
  tasks, shown with each attempt and on the job.

Limits to know about:

- A reservation is not enforced on the running process. A task that uses more
  than it reserved is not stopped.
- A task that needs many cores, much memory or many GPUs can wait a long time on
  a busy farm: smaller tasks behind it take what is free as soon as it frees. See
  the next section.
- Tasks that state no memory reserve none, so they can still fill a worker's
  memory between them.
- A task is limited to its GPUs only through an environment variable; see
  [Which GPU a task gets](#which-gpu-a-task-gets).
- On Apple Silicon, GPU memory is system memory. Reserve it under
  `amount.worker.memory`.
- Canceling a task frees its reservation at once, while its process may still be
  stopping.

### Which GPU a task gets

A task that states both a GPU and a core count can share its worker, so the
worker tells it which GPUs are its own, in the variable for the GPUs' vendor:

| GPU vendor | Variable |
|---|---|
| NVIDIA | `CUDA_VISIBLE_DEVICES` |
| AMD | `HIP_VISIBLE_DEVICES` |
| Intel | `ZE_AFFINITY_MASK` |

Two one-GPU tasks on a two-GPU worker are given one card each. Every action of
the task's session has the variable, and the job's own environment variables
override it.

The worker picks from devices `0` to one less than the number it detected. When
the worker's own environment already sets the variable, it picks from those
entries instead, so a task never sees a card the operator kept from the worker.
The worker still reports every card it detected, so set
[`capabilities.gpu.count`](worker-configuration.md#capabilitiesgpucount) to the
number of entries, or tasks will share cards; the worker logs a warning at
startup when it reports more than are visible. Only the variable in the table is
read: a restriction made through another one, such as `ROCR_VISIBLE_DEVICES`, is
not.

No variable is set, and the task sees every GPU:

- when the task states no core count, so it runs alone on the worker, or states
  no GPU;
- on Apple Silicon, and on a host with GPUs of more than one vendor;
- when the worker detected no GPU and only declares one with
  `capabilities.gpu.count`.

Programs that do not read the variable still see every card. That includes
Vulkan and DirectX renderers, and a container started by the task, which needs
the value passed to its runtime.

### Scratch space

`amount.worker.disk.scratch` selects workers by the size, in GiB, of the disk
holding their session directories. It is the installed size, not the free space,
and nothing is reserved. See [`capabilities.scratch_gb`](worker-configuration.md#capabilitiesscratch_gb).

### Large tasks on a mixed farm

A worker passes over a task that needs more than it has free and takes smaller
work behind it in line. A task that states no cores needs a worker that is running
nothing else. On a farm where other jobs ask for one or two cores, workers are
rarely empty, so such a task can wait indefinitely, whatever its priority. The
built-in products and the presets state no core count, so their jobs are affected.

There are three ways to deal with this:

- **State the cores the task needs.** A task that asks for 8 cores of a 32-core
  worker can start beside other work, once 8 are free at the same time. It can
  still wait while smaller tasks take each core that frees.
- **Have the server hold a worker.** With
  [`scheduler.hold_worker_after`](configuration.md#schedulerhold_worker_after)
  set, a task passed over that long has one worker held for it until there is
  room. This suits a farm where large tasks are occasional. The setting is off by
  default, and a held worker is partly idle while it empties.
- **Dedicate workers to large tasks.** For steady large work, create a queue for
  it, list only that queue in
  [`worker.queue_ids`](worker-configuration.md#workerqueue_ids) on some workers,
  and submit the large jobs there. Small work in other queues never reaches those
  workers, and they are idle while the queue is empty.

---

## Parameter reference syntax

Inside `command`, `args`, step `variables`, and environment `variables`, use
double-brace syntax to reference values:

| Expression | Resolves to |
|---|---|
| `{{Param.Name}}` | Job-level parameter value (a `PATH` parameter arrives path-mapped) |
| `{{RawParam.Name}}` | The same job-level parameter, *without* path mapping applied |
| `{{Task.Param.Name}}` | Task-level parameter value (from `parameterSpace`) |
| `{{Task.RawParam.Name}}` | The same task-level parameter, without path mapping applied |
| `{{Task.File.Name}}` | Path of an embedded file materialized for the task (step script scope only) |
| `{{Session.WorkingDirectory}}` | The session's working directory on the worker |
| `{{Session.PathMappingRulesFile}}` | Path of the OpenJD `pathmapping-1.0` rules file (an empty rule list when the session has no rules). Undefined when the job's [`SQI_PATH_TRANSLATION`](openjd-extensions/path-translation.md) deliveries leave out `translation_file` |
| `{{Session.HasPathMappingRules}}` | Whether the session has any path-mapping rules |

`Session.*` is unavailable in job-level positions (the job `name`, a step's
`hostRequirements` and its `parameterSpace`), which are evaluated at
submission before any session exists. `Task.*` is available only inside a
step's `script`.

An embedded file with no `filename` is written under a name `sqi` generates, so
refer to it as `{{Task.File.Name}}` or `{{Env.File.Name}}`. Set `filename` when a
program needs a certain name or extension. All scripts of a session share one
directory: an environment and a step that set the same `filename` overwrite each
other's file, and an environment's files are written again before its `onExit`.

A `}}` with no opening `{{` is an error, as is a `{{` with no closing `}}`.
Embedded file `data` is a format string too. Text that needs a literal `}}`,
such as JSON or a Python dict, can come from a parameter value: a value is
substituted as it is and is never read as a format string.

---

## Variables an environment sets

An environment gives the actions that follow it environment variables, in two
ways: its `variables:` map, and lines its `onEnter` prints on stdout.

```
openjd_env: NAME=value
openjd_redacted_env: NAME=value
openjd_unset_env: NAME
```

`openjd_redacted_env` works like `openjd_env` and also
[redacts the value](openjd-extensions/redacted-env-vars.md) in logs.

The text after `openjd_env:` and `openjd_redacted_env:` can also be one JSON
string holding `NAME=value`. Use this form for a value with line breaks or other
characters a plain line cannot carry:

```
openjd_env: "BANNER=first line\nsecond line"
```

A name is letters, digits and underscores, and does not start with a digit. A
value cannot hold a NUL character. The worker ignores a malformed line and says
so in the [task log](observability.md).

### Order

Each action starts with these, and a later entry wins over an earlier one:

1. the environment the task inherits from the worker;
2. each environment entered and not yet exited, outermost first (the job's, then
   the step's, each in the order listed): its `variables:`, then what its
   `onEnter` printed;
3. for a task's `onRun` only, the variable of a
   [path-delivery `environment`](openjd-extensions/path-translation.md).

So a later environment's `variables:` win over a value an earlier environment
printed. A `variables:` value is resolved once, when the environment is entered.

### Exit

When an environment exits, everything it set or unset is undone. Its own
`onExit` still sees its changes and those of the environments outside it. An
`openjd_env` or `openjd_unset_env` line from an `onExit` changes nothing.

An environment's `onExit` runs even when its `onEnter` fails, times out, is
canceled or cannot start, so `onExit` must cope with a setup that only partly
happened. It does not run when the environment fails before that, for example
on a format string that does not resolve.

An `onExit` with no `timeout:` is stopped after 300 seconds. Set a longer one
for a slow cleanup.

### Commands on an environment's PATH

When an environment changes `PATH`, a `command` with no path separator is looked
up on that `PATH`, for `onRun`, `onEnter` and `onExit`. On Windows, `PATHEXT`
applies. A relative entry is taken from the session's working directory, and an
empty one is skipped. A `PATH` that is unset, set empty or left as it was changes
nothing: the command is found as usual.

A program found there in a directory the worker's own `PATH` does not have is the
one that runs. If the command is found in a directory the worker's own `PATH` also
has, or is not found, the worker uses its
[`worker.commands`](worker-configuration.md#workercommands) entry or detected
install for the name. With neither, the program that was found runs, and a command
that was not found fails with an error that names the `PATH`, even if the worker's
own `PATH` has it.

So a job environment can create a virtual environment, put it on `PATH` and let
the step run its programs by name:

```python
import json, os, sys, venv

venv.create("venv", with_pip=True)
bin_dir = os.path.abspath(os.path.join("venv", "Scripts" if os.name == "nt" else "bin"))
print("openjd_env: " + json.dumps("PATH=" + bin_dir + os.pathsep + os.environ["PATH"]))
```

With [run-as-user isolation](auth.md#task-isolation), the command is looked up
with the job account's rights, so a program only the worker's account can reach is not
found.

---

## Validation errors

`sqi-server` validates templates before persisting them. Errors are returned as
`422 Unprocessable Entity` with a detail message that includes a JSON pointer to
the offending field:

```json
{
  "type": "about:blank",
  "title": "Unprocessable Entity",
  "status": 422,
  "detail": "/steps/1/dependencies/0/dependsOn: references unknown step \"Rendur\"",
  "instance": "a1b2c3d4e5f60708"
}
```

(The validator's output for a step named `Composite` at index 1 whose
`dependencies[0].dependsOn` names a step `Rendur` that does not exist in the
template. Multiple validation failures are joined with `; ` in a single
`detail` string.)

Common validation failures:

- `specificationVersion` missing or not `"jobtemplate-2023-09"`
- No steps defined
- Step name not unique within the job
- `dependsOn` references a step name that does not exist
- `parameterSpace.combination` references a parameter name not in
  `taskParameterDefinitions`
- Zipped parameters (`(A, B)`) have different range lengths
- Required job parameter not provided in the submission query string
- Named storage location referenced in a `PATH` parameter has no root defined
  for the target compute location (see `docs/api.md` — storage locations)

---

## Submitting JSON instead of YAML

All examples above can be submitted as JSON with
`Content-Type: application/json`. The field names are the same as the YAML
keys:

```json
{
  "specificationVersion": "jobtemplate-2023-09",
  "name": "Hello World",
  "steps": [
    {
      "name": "Greet",
      "script": {
        "actions": {
          "onRun": {
            "command": "echo",
            "args": ["Hello from sqi!"]
          }
        }
      }
    }
  ]
}
```
