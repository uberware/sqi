# sqi-worker Configuration Reference

`sqi-worker` is configured through four layers applied in order, with later
layers overriding earlier ones:

1. **Built-in defaults**, suitable for local development.
2. **Config file**, YAML or JSON. Without `--config /path/to/file`, the worker
   uses the first file it finds among `./config/sqi-worker.yaml`,
   `~/.sqi/sqi-worker.yaml` and `/etc/sqi/sqi-worker.yaml`, trying each path
   with a `.json` extension after the `.yaml` one. A Windows service does not
   search: it refuses to start without `--config` (see
   [registering the service by hand](worker-deployment.md#registering-the-service-by-hand)).
   A key the worker does not know, such as a misspelled one, fails startup
   with an error naming its line and dotted path (e.g.
   `line 2: unknown key isolation.requird`), the same as the server. So does a
   key in a custom detector, and a second YAML document after a `---` line,
   which would otherwise go unread.
3. **Environment variables**, prefixed `SQI_WORKER_`, e.g.
   `SQI_WORKER_NATS_URL`. Two have no `WORKER` infix: `diagnostics.enabled`
   uses `SQI_DIAGNOSTICS_ENABLED` and `staging.defaults` uses
   `SQI_STAGING_DEFAULTS`. A numeric, duration or boolean variable that does
   not parse fails startup with an error naming the variable, and every such
   variable is reported at once. Booleans accept `1`/`true`/`yes`/`on` and
   `0`/`false`/`no`/`off` in any case, the same as the server. An unset or
   empty variable leaves the value from the lower layers, and so does a
   comma-separated list variable holding only commas and blanks.
4. **CLI flags**, highest priority. `--config`/`-c`, `--log-level` and
   `--log-format` are root flags available on every subcommand; `--dry-run` and
   `--nats-insecure-skip-verify` belong to `start` only.

`sqi-worker config init` writes a starter file holding the settings a worker
needs to start (`nats.url` when you pass `--nats-url`, and `worker.data_dir`) to
the platform's default location, with the file permissions a service needs; see
[Configuration](worker-deployment.md#configuration) in the deployment guide.

Print the effective merged configuration at any time with:

```sh
sqi-worker config print
```

Validate configuration and print the capabilities the worker would register,
without connecting to the server:

```sh
sqi-worker start --dry-run
```

A fully commented example file is at
[`config/sqi-worker.example.yaml`](https://github.com/uberware/sqi/blob/main/config/sqi-worker.example.yaml).

Duration values use Go syntax: `30s`, `1m30s`, `500ms`, `2h`, etc.

A setting whose table has a **Since** row or column first appears in that
release; the others are available in every release. The [quick reference
table](#quick-reference-table) has the same column. Compare it with
`sqi-worker version` before using the setting: v0.3.0 does not check for
unknown keys and ignores a newer one without a warning.

---

## `nats` — Remote NATS connection

### `nats.url`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (empty — use mDNS discovery) |
| **Env var** | `SQI_WORKER_NATS_URL` |

URL of the NATS broker: the one embedded in `sqi-server`, e.g.
`nats://sqi-server.local:4222`, or the external NATS cluster the server runs
on (`nats.mode: external` on the server). For a cluster, list every node,
comma-separated: the worker connects to one of them and moves to another
when it is lost. Required when `discovery.enable_mdns` is `false`. When set,
mDNS discovery is skipped.

```yaml
nats:
  url: "nats://sqi-server.example.com:4222"
```

```yaml
nats:
  url: "tls://nats-a:4222,tls://nats-b:4222,tls://nats-c:4222"
```

With `discovery.enable_mdns` and no `url`, the worker uses the one broker URL
the server advertises in its `nats_url` record, as given. An advertisement
with no usable `nats_url` is skipped with a WARN naming
`server advertises no broker URL`, and the worker keeps browsing.

---

### `nats.tls_cert_file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (disabled) |
| **Env var** | `SQI_WORKER_NATS_TLS_CERT_FILE` |

Path to the client TLS certificate (PEM-encoded). Required for mutual TLS
when the server demands client certificates. Must be set together with
`nats.tls_key_file`.

```yaml
nats:
  tls_cert_file: "/etc/sqi/client.crt"
  tls_key_file:  "/etc/sqi/client.key"
```

---

### `nats.tls_key_file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (disabled) |
| **Env var** | `SQI_WORKER_NATS_TLS_KEY_FILE` |

Path to the client TLS private key (PEM-encoded). Must be set together with
`nats.tls_cert_file`.

---

### `nats.tls_enabled`

| | |
|---|---|
| **Type** | `string` — `"auto"`, `"true"` or `"false"` |
| **Default** | `"auto"` |
| **Env var** | `SQI_WORKER_NATS_TLS_ENABLED` |
| **Since** | v0.4.0 |

Whether to use TLS on the broker connection. Three-valued, like the server's
[`auth.session.cookie_secure`](configuration.md#authsessioncookie_secure):

| Value | Meaning |
|---|---|
| `"auto"` | Use TLS when any `nats.tls_*` file or `nats.insecure_skip_verify` is set, or when the server discovered over mDNS advertises a `tls://` broker URL |
| `"true"` | Always use TLS. With no `tls_ca_file`, the certificate is verified against the system roots, which works for a publicly trusted broker certificate and fails for a farm CA |
| `"false"` | Never apply the `nats.tls_*` settings or `insecure_skip_verify`. A `tls://` URL still uses TLS, verified against the system roots |

The file and the environment also accept `1`/`yes`/`on` for `"true"` and
`0`/`no`/`off` for `"false"`. Any other value fails startup with a
`nats.tls_enabled` validation error.

Under `"auto"`, a worker that discovers a `tls://` broker URL enables TLS and
logs that it did; if no `tls_ca_file` is configured it also warns that the
system roots cannot verify a farm CA. Under `"false"`, a `tls://` URL, whether
discovered or configured, still connects over TLS, because the NATS client
requires TLS for that scheme, but with none of this worker's TLS settings: the
certificate is verified against the system roots, with no client certificate.
That succeeds only against a publicly trusted certificate, so a worker that
discovers a `tls://` URL under `"false"` warns that `tls_ca_file`,
`tls_cert_file` and `insecure_skip_verify` are not applied, because the
certificate error that follows does not name this setting.

```yaml
nats:
  tls_enabled: "auto"
```

---

### `nats.tls_ca_file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (use system CA pool) |
| **Env var** | `SQI_WORKER_NATS_TLS_CA_FILE` |

Path to the CA certificate (PEM-encoded) that verifies the broker's TLS
certificate: the one configured as `nats.embedded.tls.cert_file` on the
server, or the external cluster's.

Empty means the system certificate pool. When set, only certificates issued by
this CA are accepted. Separate from
[`nats.server_tls_ca_file`](#natsserver_tls_ca_file), which verifies the HTTPS
API on a different port and may have a different issuer.

```yaml
nats:
  tls_ca_file: "/etc/sqi/ca.crt"
```

---

### `nats.insecure_skip_verify`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_NATS_INSECURE_SKIP_VERIFY` |
| **CLI flag** | `--nats-insecure-skip-verify` |

Skip verification of the broker's TLS certificate. Development only: with
verification off, the connection can be intercepted. Under
`nats.tls_enabled: "auto"`, setting this also turns TLS on.

---

### `nats.max_reconnect_attempts`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `-1` (retry indefinitely) |
| **Env var** | `SQI_WORKER_NATS_MAX_RECONNECT_ATTEMPTS` |

Maximum number of reconnection attempts before the worker gives up and shuts
down. `-1` retries indefinitely and is the recommended setting. Delays between
attempts are set by [`nats.reconnect_wait`](#natsreconnect_wait).

```yaml
nats:
  max_reconnect_attempts: -1
```

> Keep this above `0`. When broker authentication is on and the server
> rejects this worker's credential mid-run (usually after
> `sqi-server worker revoke` or `DELETE /api/v1/workers/{id}/credential`), the
> worker keeps retrying for 2 minutes, in case `sqi-server` or its database is
> only restarting, then logs that its credential was rejected and that it must
> re-enroll, and exits. It learns the reason from a reconnect attempt, so with
> `0` it attempts none and logs only a generic "connection closed".

---

### `nats.reconnect_wait`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"2s"` |
| **Env var** | `SQI_WORKER_NATS_RECONNECT_WAIT` |

Base delay between reconnection attempts. The first attempt after the worker
loses its connection waits twice this delay, and each later attempt doubles it
again, up to 2 minutes; every delay varies randomly by ±20% so workers that
lose the server together do not reconnect in step. At the default, the attempts
come about 4, 12, 28 and 60 seconds after the connection is lost. Not validated
at load; `0` reconnects with no delay.

```yaml
nats:
  reconnect_wait: "2s"
```

---

### `nats.credential_file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (resolves to `<worker.data_dir>/worker.nk`) |
| **Env var** | `SQI_WORKER_NATS_CREDENTIAL_FILE` |
| **Since** | v0.4.0 |

Path to this worker's nkey seed file, which it presents to authenticate to the
broker. Empty resolves to `<worker.data_dir>/worker.nk`. A worker presents the
seed whenever this file exists, and a farm whose
[`nats.auth.enabled`](configuration.md#natsauthenabled) is `false` refuses any
connection that presents a key, so on an auth-off farm the file must not
exist.

Enrollment and `sqi-worker keygen` both create the file at the resolved path;
`keygen` loads the same configuration layers as `start`, so a non-default
path set here or in `SQI_WORKER_NATS_CREDENTIAL_FILE` applies to both. The
worker refuses to load one that other accounts can read. On POSIX the file's
mode is `0600`. On Windows only its owner, the account the worker runs as,
SYSTEM and Administrators may have access; a conditional allow entry (`icacls`
cannot write one) counts as access whether or not its condition holds. The
worker writes the file through a temporary file in the same directory and
renames it into place, so it needs write permission on the directory: a
directory set to `0500` fails the write even when the seed file inside is
owner-writable.

On Windows, a seed or TLS key written with Administrators enabled (an elevated
session) grants SYSTEM and Administrators only, so a service running as
`LocalSystem` can load it. Three cases need a step from you:

- To read the key as the same person without elevation, or from a service
  installed with `--user` whose account is not an administrator, grant that
  account access: `icacls <path> /grant "DOMAIN\name:F"`. For the worker's own
  seed, grant only the account the worker runs as.
- A seed that names an account other than the one reading it is refused, such
  as one that grants the person who wrote it when a service reads it. Run
  `sqi-worker keygen --force` and enroll the new key (see
  [Key rotation and re-enrollment](auth.md#key-rotation-and-re-enrollment)), or
  remove the entry with `icacls <path> /remove:g "DOMAIN\name"`.
- A key written without elevation names the account that wrote it, so write it
  from an elevated session if a service under another account must load it.

```yaml
nats:
  credential_file: "/var/lib/sqi-worker/worker.nk"
```

---

### `nats.join_token`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` |
| **Env var** | `SQI_WORKER_NATS_JOIN_TOKEN` |
| **Since** | v0.4.0 |

A worker enrollment token, used once on first start to obtain a credential
and ignored once `nats.credential_file` exists. Prefer
[`nats.join_token_file`](#natsjoin_token_file), since a token in a config file
is a secret stored at rest.

```yaml
nats:
  join_token: ""
```

---

### `nats.join_token_file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` |
| **Env var** | `SQI_WORKER_NATS_JOIN_TOKEN_FILE` |
| **Since** | v0.4.0 |

Path to a file containing a join token. Takes precedence over
[`nats.join_token`](#natsjoin_token).

```yaml
nats:
  join_token_file: "/run/secrets/sqi-join-token"
```

---

### `nats.server_url`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` |
| **Env var** | `SQI_WORKER_NATS_SERVER_URL` |
| **Since** | v0.4.0 |

`sqi-server` HTTP base URL used for enrollment, e.g.
`"http://sqi-server.example:8080"`. Enrollment runs over REST because the
broker rejects unauthenticated connections, so a worker cannot get its first
credential over NATS.

mDNS discovery does not supply this value. Set it whenever
[`nats.join_token`](#natsjoin_token) or
[`nats.join_token_file`](#natsjoin_token_file) is configured; a worker that
needs to enroll without it fails with an error naming this field.

When the server has `http.tls` enabled this must be an `https://` URL, and
[`nats.server_tls_ca_file`](#natsserver_tls_ca_file) must name the CA that
signed its certificate. A worker that discovers an HTTPS server over mDNS
warns at startup when this URL is `http://`.

```yaml
nats:
  server_url: "https://sqi-server.example:8080"
```

---

### `nats.server_tls_ca_file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (use system CA pool) |
| **Env var** | `SQI_WORKER_NATS_SERVER_TLS_CA_FILE` |
| **Since** | v0.4.0 |

Path to the CA certificate that verifies `sqi-server`'s HTTPS certificate at
[`nats.server_url`](#natsserver_url), for enrollment.

Separate from [`nats.tls_ca_file`](#natstls_ca_file) because the two verify
different certificates on different ports, which can come from different
issuers (for example a publicly issued certificate on the API and a farm CA on
the broker). On a farm set up with `sqi-server tls init` both are the same
`ca.crt`.

Enrollment needs this when the server uses a private CA: without it, a worker
cannot verify the HTTPS server and so cannot obtain its first credential.
Empty means the system roots; when set, only this CA is accepted.

```yaml
nats:
  server_tls_ca_file: "/etc/sqi/ca.crt"
```

---

### `nats.server_tls_insecure_skip_verify`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_NATS_SERVER_TLS_INSECURE_SKIP_VERIFY` |
| **Since** | v0.4.0 |

Skip verification of `sqi-server`'s HTTPS certificate during enrollment.
Development only: it accepts any certificate, so the enrollment request and
its join token can be intercepted.

---

## `worker` — Identity and runtime behavior

### `worker.name`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `os.Hostname()` |
| **Env var** | `SQI_WORKER_NAME` |

Human-readable label for this worker shown in the `sqi-server` web UI and
logs. Defaults to the machine hostname. Use a descriptive name on farms with
many workers of the same type, e.g. `render-gpu-01`.

```yaml
worker:
  name: "render-gpu-01"
```

---

### `worker.farm_id`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (no farm) |
| **Env var** | `SQI_WORKER_FARM_ID` |

Farm this worker belongs to. When set, the worker only receives tasks
belonging to that farm. When empty (the default), the worker accepts tasks
from any farm, which suits single-farm and development setups. Set it on farms
that must not share workers.

```yaml
worker:
  farm_id: "studio-a"
```

---

### `worker.data_dir`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `~/.sqi/worker` (Linux/macOS); `%USERPROFILE%\.sqi\worker` (Windows); `/var/lib/sqi-worker` when no home directory can be determined |
| **Env var** | `SQI_WORKER_DATA_DIR` |

Directory holding the worker ID file (`worker.id`), the worker's lock
(`worker.lock`), its process-tree ledger (`proctrees/`), its record of open
sessions (`opensessions/`), the default location of the nkey seed (`worker.nk`),
and on Windows the DPAPI-encrypted run-as-user credential store
(`<data_dir>\isolation\`). Created on first start as a private (`0700`)
directory, and never widened for run-as-user traversal.

The worker ID lets the server recognize this worker across restarts. Do not
delete `worker.id` unless you intend to re-register as a new worker. For
production, use an absolute path on local disk.

Each worker instance needs its own `data_dir`: two workers sharing one load
the same `worker.id` and collide on the server. A worker holds an exclusive
lock on `<data_dir>/worker.lock` while it runs, and a second worker started on
the same directory exits with `another sqi-worker is already running with
data_dir <dir>`. See
[running multiple workers on one host](#running-multiple-workers-on-one-host).

On Linux and macOS, `<data_dir>/proctrees/` records every task process tree
the worker is running (and every OpenJD environment `onEnter`/`onExit`
action), and each process of such a tree carries `SQI_PROCESS_TREE=<token>`
in its environment. If the worker is killed outright (SIGKILL, the OOM killer,
a crash), its trees keep running. The next worker to start on the same
`data_dir` kills every process that still carries a recorded token before it
registers, so the tasks its registration reclaims do not run beside their old
processes. It logs `killed a process tree the previous worker left running`
for each tree, waits at most 5 seconds, and never kills a process it cannot
prove was recorded. Windows needs none of this: a tree's job object dies with
the worker, ending what is in it. A packaged app outside the job keeps running
(see [`isolation`](#isolation--run-as-user-task-execution)). On every platform,
the next worker then stops the Docker containers of the sessions its predecessor
had open, which `<data_dir>/opensessions/` records (see
[Stopping containers](observability.md#stopping-containers)). Four other cases
are not covered:

- A worker that is killed and not restarted. Its trees run until their work
  ends, while the server reclaims their tasks for other workers.
- A process that clears its environment (`env -i`, or a program that starts
  its children with an empty environment), or that writes its process title
  over its environment (Python's `setproctitle`, nginx, PostgreSQL). Leaving
  the process group with `setsid` does not escape the sweep.
- A service an `onEnter` action starts, or a background process a task leaves
  when it exits normally. Its record is removed when the action or task ends,
  so a later kill and restart of the worker leaves it running.
- A root worker running tasks as other accounts (run-as-user) without
  `CAP_SYS_PTRACE`, which reading another account's environment needs even for
  root. A root process on a host has it; a default container does not. It
  matters in a container only when something restarts the worker inside it:
  where `sqi-worker` is the container's main process, as in the shipped image,
  killing it ends the container and every task with it. The worker then logs
  `could not check processes in a previous worker's process group; they were
  left running` and leaves them.

On macOS 27 the kernel withholds the environment of Apple's own binaries
(`/bin/sh`, `/bin/sleep`), which run inside a task's tree whenever its command
is a shell line. The sweep identifies such a process by its process group
instead. The record holds the group leader's start time, and if a process
holds the leader's number it must have started then. When the leader has gone
and members remain, the members are taken to be the recorded tree's, so an
unrelated process is protected only while the leader is alive or the group
number has not been reused. An Apple-supplied process that left the group with
`setsid` cannot be found, because nothing identifies it. Processes from other
software (Blender, Python, a render) still expose their environment and are
matched by token.

Session working directories are configured separately by
[`worker.session_dir`](#workersession_dir). With it unset, they live outside
`data_dir` on any worker that can use run-as-user isolation (a root POSIX
worker, or any Windows worker), and at `<data_dir>/sessions` on a non-root
POSIX worker, which cannot isolate.

```yaml
worker:
  data_dir: "/var/lib/sqi-worker"
```

---

### `worker.session_dir`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` → resolved at startup (see below) |
| **Env var** | `SQI_WORKER_SESSION_DIR` |

Directory under which session working directories are created
(`<session_dir>/<sessionID>/`). Kept separate from `data_dir` because, under
run-as-user isolation (see [`isolation`](#isolation--run-as-user-task-execution)),
session scratch must be traversable by the run-as-user account, while
`data_dir` holds the worker ID and must stay private. An explicitly set
directory is created at `0711` if it does not exist.

Left unset, the value is resolved at startup:

- **Running as root (POSIX)**: `/var/lib/sqi-worker-sessions`, created at
  `0711`. It sits beside `data_dir`'s no-home fallback (`/var/lib/sqi-worker`)
  rather than inside it, because a session root under the `0700` `data_dir`
  would fail the traversal check described below.
- **Windows (any account)**: `%ProgramData%\sqi\worker\sessions`. A worker
  running as LocalSystem has its home directory under
  `System32\config\systemprofile`, which is unsuitable for render scratch.
  Directory modes have no effect on Windows; each session directory is
  protected by an NTFS DACL instead (see [Windows](#windows) below). On a host
  where `%ProgramData%\sqi` exists it is administrators-only, so a worker run by
  any other account — a `--user` service, or a console `sqi-worker start` from
  a shell that is not elevated — must set `worker.session_dir` to a directory
  that account can write; `config init --user` writes one, and
  `service install --user` refuses a configuration without one.
- **Otherwise (non-root POSIX)**: `<data_dir>/sessions`, created at `0750`. A
  non-root worker cannot run tasks as another user, so session scratch needs no
  wider access.

```yaml
worker:
  session_dir: "/var/lib/sqi-worker-sessions"
```

> sqi never widens a directory: it does not `chmod` an existing directory to make it
> traversable. A directory is either created at the correct mode, or the
> worker refuses with an error naming the ancestor that needs `chmod o+x`.
> At boot this check runs only when `isolation.required: true`, so a root
> worker that never receives an isolated assignment can still start with a
> restricted `staging.scratch_dir` or `session_dir`. Otherwise the same check
> runs when an assignment with run-as-user isolation arrives, and fails only
> that task.

> A root worker's default session root is on `/var`. The root/non-root
> choice above depends only on the worker's effective uid at startup, not on
> whether any queue sets `run_as_user`. If `data_dir` is on a dedicated
> scratch volume, set `session_dir` to a directory on that volume too, but
> not inside `data_dir`: a session root under the `0700` `data_dir` fails the
> traversal check above on the first isolated assignment.

---

### `worker.compute_location`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (none) |
| **Env var** | `SQI_WORKER_COMPUTE_LOCATION` |

Named compute location for this worker. When set, `sqi-server` registers the
name in its compute-location registry if it is not there already, so the entry
need not be created first. The value is used for:

- **Storage-location path mapping**: the server resolves `loc://` URI
  references using the root keyed by this name in each storage location (see
  [`docs/storage-locations.md`](storage-locations.md)).
- **Step affinity matching**: steps that declare
  `attr.worker.computelocation: [<name>]` in their OpenJD host requirements
  are only assigned to workers whose `compute_location` matches.

Leave empty if you are not using named storage locations and no steps declare
a compute-location requirement.

```yaml
worker:
  compute_location: "nas-studio-a"
```

See [`docs/compute-locations.md`](compute-locations.md) for the full guide,
including the auto-registration model, non-blocking deletes, and the
relationship to storage-location roots.

---

### `worker.capability_tags`

| | |
|---|---|
| **Type** | `[]string` |
| **Default** | `[]` (empty) |
| **Env var** | `SQI_WORKER_CAPABILITY_TAGS` (comma-separated) |

Capability tags merged with auto-detected capabilities at registration. Use
them for software or hardware the detectors cannot discover. An entry is a
bare tag (`gpu`) or a `key=value` pair (`maya=false`), and it overrides any
auto-detected tag with the same key. A bare tag means `true`, the value a
detector gives its tags, so a job requirement such as `attr.worker.tag.gpu`
with `anyOf: ["true"]` matches it. `key=` clears a tag to an empty value,
which no requirement matches. A bare tag means `true` since v0.4.0; on v0.3.0
it registers with an empty value, so write `gpu=true` there.

```yaml
worker:
  capability_tags:
    - maya_2025
    - arnold_7
    - gpu
    - highram
```

```sh
SQI_WORKER_CAPABILITY_TAGS=maya_2025,arnold_7,gpu sqi-worker start
```

See [`docs/worker-capabilities.md`](worker-capabilities.md) for the full
reference including auto-detected tags.

---

### `worker.commands`

| | |
|---|---|
| **Type** | map of command name → `{path, args}` |
| **Default** | `{}` (none) |
| **Env var** | none (config file only) |
| **Since** | v0.4.0 |

Says where a command a job runs really lives. A job template names the program
it runs (`nuke`, `blender`); this table maps that name to the executable to
start instead, with optional arguments placed before the ones the job
supplies.

The worker starts a job's command directly, with no shell, so a shell alias
never resolves, and some software installs under a versioned name (Nuke on
Windows is `Nuke17.1.exe`, never `nuke`). Without an entry the worker looks the
name up on its own `PATH`, or only on the `PATH` of the job's environments when
one of them changed it (below).

An entry is the first thing consulted, unless an environment changed `PATH` and
the command is on it in a directory the worker's own `PATH` does not have
(below). After it, a command of the same name already on `PATH` is used, and
only if there is neither does a detector's install path apply: the Nuke built-in
supplies the newest install it finds. A detector can also add arguments the
application requires, however the command was found: the Silhouette built-in
adds `-nogui` to `sfxcmd` on Linux, from `PATH` too (see [Detected
commands](worker-capabilities.md#detected-commands)). `sqi-worker capabilities`
prints what each command resolves to and why.

```yaml
worker:
  commands:
    nuke:
      path: "C:/Program Files/Nuke17.1v2/Nuke17.1.exe"
      args: ["--nc"]            # Nuke's non-commercial license flag
    ffmpeg:
      path: ffmpeg-7            # a bare name is resolved through the worker's PATH
```

- **`path`** is required: an absolute path, or a bare name resolved through the
  worker's `PATH`. A relative path with a directory part is rejected, because a
  task's working directory is a per-session scratch directory. On Windows write
  paths with forward slashes in YAML, or single-quote them.
- **`args`** are literal. They are not format strings, and are placed first, so
  `args: ["--nc"]` runs `Nuke17.1.exe --nc -x -X Write1 …`.
- **The name** must be a bare command name, with no `/` or (on Windows) `\`. A
  job that names a path is naming a file, so a mapping never captures it. On
  Windows names match case-insensitively, as the platform does.
- **Where it applies:** every command a job starts: a task's `onRun`, and an
  environment's `onEnter` and `onExit`.
- **An environment wins over an entry.** When a job's environment changes
  `PATH`, and the command is on it in a directory the worker's own `PATH` does
  not have, the worker runs that program in place of the entry or detected
  install, without their `args`. The task log says so:
  `sqi: "nuke" is /path/to/nuke, from the PATH an environment set; this worker's own setting for it is not used`.
  A command found in a directory the worker's own `PATH` also has, or not found
  on the changed `PATH`, still uses the entry or detected install. With neither,
  a command that is not on the changed `PATH` fails, even if the worker's own
  `PATH` has it. See [Commands on an environment's PATH](openjd-submission.md#commands-on-an-environments-path).
- **Who controls it:** only the operator. The table is worker configuration;
  nothing a job or the server sends can add to it.
- **Run-as-user isolation:** the mapped path is started under the session's
  account like any other command, so that account must be able to execute it.

An entry for a command a detector knows (`nuke`, `blender`) also advertises that
detector's capability tag, provided its target exists on the host, so a worker
with the software in an unusual place needs no `capability_tags` entry as well. A
tag set by hand still wins; see [Detected
commands](worker-capabilities.md#detected-commands).

The worker logs each mapping at startup, and warns about a mapping whose target
cannot be found on that host, so a mistyped path shows up in the worker log
rather than as a job failure.

**`bash` on Windows:** the `bash` found on a Windows `PATH` is often the WSL
launcher (`…\AppData\Local\Microsoft\WindowsApps\bash.exe`), which runs the
command inside WSL and drops the backslashes in the Windows paths the worker
passes it. A worker that runs `bash` steps, including the `bash:` simple
actions of [FEATURE_BUNDLE_1](openjd-extensions/feature-bundle-1.md#simple-actions),
should map `bash` to Git Bash. Git Bash also accepts the CRLF line endings that
a `bash:` simple action's script has on Windows.

```yaml
worker:
  commands:
    bash:
      path: "C:/Program Files/Git/bin/bash.exe"
```

---

### `worker.heartbeat_interval`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"15s"` |
| **Env var** | `SQI_WORKER_HEARTBEAT_INTERVAL` |

How often the worker publishes a heartbeat to `sqi-server`. The server marks a
worker stale when heartbeats stop, so keep this shorter than the server's
`scheduler.heartbeat_timeout` (default 30 s); the default sends two per
timeout window. Must be `> 0`.

```yaml
worker:
  heartbeat_interval: "15s"
```

---

### `worker.shutdown_grace_period`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"30s"` |
| **Env var** | `SQI_WORKER_SHUTDOWN_GRACE_PERIOD` |

Maximum time the worker waits for in-flight tasks to finish after SIGINT,
SIGTERM or a Windows service stop. Tasks still running at the end of this
window receive SIGTERM, then SIGKILL a third of this period later, and are
reported as `worker_shutdown`, which the server treats as a reclaim: the task
returns to `ready` and runs again from the start, with no retry consumed and no
failure counted. On workers you restart while they are busy, set it to
your longest expected task duration. A task whose environment is still being
entered counts as in flight: its `onEnter` actions get the same grace, and one
still running at the end of it is stopped by its `cancelation:` method and the
task is reported as `worker_shutdown`. A job or task cancel likewise reaches an
`onEnter` in progress, and the task is reported as `canceled`. When an `onEnter`
fails, is stopped or cannot start, its own environment and every one entered
before it still run their `onExit`, each bounded only by that action's own
`timeout:` (300 seconds when it sets none). The worker keeps heartbeating
throughout the drain, so a long grace period does not cost it its tasks.

On machines an autoscaler terminates, set the autoscaler's termination hook to
at least the grace period plus a third of it, plus, for jobs that use
environments, the notify period of an entering environment whose
`cancelation:` is `NOTIFY_THEN_TERMINATE` (30 s unless the template sets one,
600 s at most) and the `onExit` timeouts of that environment and the ones already
entered ([Capacity groups](capacity.md#draining-and-shutdown_grace_period)).
Must be `> 0`.

```yaml
worker:
  shutdown_grace_period: "5m"
```

---

### `worker.environment_exit_wait`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"10m"` |
| **Env var** | `SQI_WORKER_ENVIRONMENT_EXIT_WAIT` |
| **Since** | v0.6.0 |

The longest a finished task's status waits for the `onExit` actions of the
environments it ran in. The worker runs them before it reports the task's
outcome, so the task log is complete when the task shows done
([Task logs](observability.md)). When this runs out, the worker reports the
outcome the task reached, logs a warning, and lets the `onExit` run on to its
own `timeout:`, which is 300 seconds when the action sets none; what it prints
after that is not in the task log. The task's cores are freed then too, so the
worker can take new work while that `onExit` still runs. A shutdown once its
grace period has passed ends the wait the same way; a cancel does not. `0` waits
for as long as the `onExit` runs. Must be `>= 0`.

This setting does not apply to a task whose environments could not all be
entered, because an `onEnter` failed or a shutdown stopped it: the failure or
hand-back is reported once the `onExit` actions have run, each bounded only by
its own `timeout:`.

```yaml
worker:
  environment_exit_wait: "30m" # a cache upload in onExit can take a while
```

An upload that takes more than 300 seconds also needs a `timeout:` on the
`onExit` action itself, or it is stopped:

```yaml
onExit:
  command: upload-cache
  timeout: 1800
```

---

### `worker.allow_root`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_ALLOW_ROOT` |

Allow the worker to run as root on Linux and macOS; with `false`, a root
worker refuses to start. Disabled by default because running render processes
as root is a security risk. Enable it inside a container where root is the
only user, or for run-as-user isolation (see
[`isolation.required`](#isolationrequired)). Ignored on Windows.

```yaml
worker:
  allow_root: false
```

---

### `worker.keep_failed_sessions`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_KEEP_FAILED_SESSIONS` |

Keep a session's working directory after the session fails (task
cancellation, non-zero exit code, or environment setup error), for inspecting
partial outputs and environment state. Leave it off in production so failed
sessions do not fill [`worker.session_dir`](#workersession_dir) on busy
workers.

```yaml
worker:
  keep_failed_sessions: false
```

---

### `worker.capacity_group`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (joins no group) |
| **Env var** | `SQI_WORKER_CAPACITY_GROUP` |
| **Since** | v0.4.0 |

The capacity group this worker asks to join when it registers. The server
honors it only with broker authentication off, and only for a sized group in
the worker's farm; with authentication on, membership comes from the group
token the worker enrolled with and this value is ignored. While the value is
set, removing the worker from its group through the API lasts only until its
next registration, when it joins again.
See [Capacity groups](capacity.md#joining-a-group), which also explains why an
image must be built without a worker ID in `worker.data_dir`.

```yaml
worker:
  capacity_group: "cloud-spot"
```

---

### `worker.preemption.watch`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `"none"` |
| **Env var** | `SQI_WORKER_PREEMPTION_WATCH` |
| **Since** | v0.4.0 |

Watch the cloud provider's instance metadata service for a notice that this
spot or preemptible machine is about to be reclaimed. One of `none`, `aws`,
`gcp` or `azure`; any other value fails startup naming the key. With `none`
nothing is polled and no network request is made.

| Value | Request | A notice is |
|---|---|---|
| `aws` | IMDSv2 token `PUT /latest/api/token`, then `GET /latest/meta-data/spot/instance-action` on `169.254.169.254` | status 200, unless its `action` is `stop` or `hibernate`, which keep the instance (404 means none) |
| `gcp` | `GET /computeMetadata/v1/instance/preempted` with `Metadata-Flavor: Google` on `metadata.google.internal` | body `TRUE` |
| `azure` | `GET /metadata/scheduledevents?api-version=2020-07-01` with `Metadata: true` on `169.254.169.254` | an event with `EventType` `Preempt` |

On a notice the worker cancels its running tasks at once, without waiting out
[`worker.shutdown_grace_period`](#workershutdown_grace_period). The tasks are
reported as `worker_shutdown`, which the server reclaims and re-queues rather
than counting as a failure, and the worker deregisters as `preempted`, so an
ephemeral capacity-group member is removed. Each request has a 2 s timeout and
goes to the metadata service directly, never through a proxy named by
`HTTP_PROXY` or `HTTPS_PROXY`. A failed poll never stops the watcher; it is
logged at debug, with a warning after 10 consecutive failures.

```yaml
worker:
  preemption:
    watch: aws
```

---

### `worker.preemption.poll_interval`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"5s"` |
| **Env var** | `SQI_WORKER_PREEMPTION_POLL_INTERVAL` |
| **Since** | v0.4.0 |

How often the metadata service is polled. Must be between `1s` and `60s`;
providers give from 30 s (Azure) to 2 minutes (AWS) of warning.

---

### `worker.preemption.endpoint`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (the provider's well-known address) |
| **Env var** | `SQI_WORKER_PREEMPTION_ENDPOINT` |
| **Since** | v0.4.0 |

Replaces the metadata base URL, for a proxy or a test. This is the only way to
send the polls through a proxy: the environment's `HTTP_PROXY` is not used.
Ignored with `watch: none`.

---

### `worker.cloud_instance_id.source`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `"none"` |
| **Env var** | `SQI_WORKER_CLOUD_INSTANCE_ID_SOURCE` |
| **Since** | v0.4.0 |

Read this machine's cloud instance ID from the provider's metadata service once
at startup, and report it when the worker registers. One of `none`, `aws`, `gcp`
or `azure`; any other value fails startup naming the key. With `none` nothing is
read and no network request is made.

| Value | Request | The ID is |
|---|---|---|
| `aws` | IMDSv2 token `PUT /latest/api/token`, then `GET /latest/meta-data/instance-id` on `169.254.169.254` | the EC2 instance ID, `i-...` |
| `gcp` | `GET /computeMetadata/v1/instance/name` with `Metadata-Flavor: Google` on `metadata.google.internal` | the instance name, which `gcloud ... delete-instances` takes |
| `azure` | `GET /metadata/instance/compute/resourceId?api-version=2021-02-01&format=text` with `Metadata: true` on `169.254.169.254` | the last path segment of the resource ID, the scale-set instance ID |

> Documentation-derived: the requests above are written from each provider's
> documentation and are exercised only against a stand-in metadata server, not
> a real cloud.

Each request has a 2 s timeout and goes to the metadata service directly, never
through a proxy named by `HTTP_PROXY` or `HTTPS_PROXY`. The read is made once and
never retried: a metadata service that does not answer is one warning in the
log, and the worker registers without an ID. A registration without an ID keeps
the one the server already stored for the worker.

The server shows the ID as `cloud_instance_id` in `GET /workers`, and sends it
to a capacity group's script provider as the member's `instance_id`. Every
member of a sized group driven by a script needs one: orphan cleanup is skipped
while any member lacks it, and the example scripts refuse a retire batch holding
such a member. See [Cloud instance IDs](capacity.md#cloud-instance-ids).

```yaml
worker:
  cloud_instance_id:
    source: gcp
```

---

### `worker.cloud_instance_id.endpoint`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (the provider's well-known address) |
| **Env var** | `SQI_WORKER_CLOUD_INSTANCE_ID_ENDPOINT` |
| **Since** | v0.4.0 |

Replaces the metadata base URL, for a proxy or a test. Ignored with
`source: none`.

---

### `worker.power.allow_remote_sleep`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_POWER_ALLOW_REMOTE_SLEEP` |
| **Since** | v0.4.0 |

Let `sqi-server` order this machine to sleep or shut down when it retires the
worker from a capacity group. With `false` both are refused. Either is refused
too while the worker is running a task, whatever this says. A value that is not
a boolean fails startup naming the variable. Asking a worker to send
Wake-on-LAN packets for a peer is not governed by this setting. See
[Power control on the worker](capacity.md#power-control-on-the-worker).

This is the worker's half of a double opt-in: the server sends a sleep or
shutdown only to a member of a group whose provider is `wake_on_lan` (the
group's `retire_action` says which), and the worker carries it out only with
this set. Grant the worker's account the privilege its command needs as well
(a polkit rule on Linux, root for `shutdown` on macOS; the Windows service's
LocalSystem account has it); see the
[setup checklist](capacity.md#setup-checklist).

Whatever this says, a worker reports its network interfaces (name, MAC address
and addresses of each interface that is up, not loopback and has a hardware
address) when it registers, so the server can wake it with a magic packet later.
A registration that reports none keeps the interfaces already stored.

```yaml
worker:
  power:
    allow_remote_sleep: true
```

---

### `worker.power.sleep_command` and `worker.power.shutdown_command`

| | |
|---|---|
| **Type** | `[]string` (program, then arguments; no shell) |
| **Default** | `[]` (the platform's own command) |
| **Env var** | none; config file only |
| **Since** | v0.4.0 |

The commands that suspend and power off the machine. Empty uses `systemctl
suspend` / `systemctl poweroff` on Linux, `pmset sleepnow` / `shutdown -h now`
on macOS, and a PowerShell suspend call / `shutdown.exe /s /t 0` on Windows.
There is no default on any other platform, so a request there is refused until
one is set. The first element must not be blank.

The Windows sleep command is
`powershell.exe -NoProfile -NonInteractive -Command` with
`[System.Windows.Forms.Application]::SetSuspendState('Suspend', $false, $false)`:
sleep, not hibernate. After a successful sleep command the worker registers
again when it sees the machine resume, or 60 seconds after the command
returned, whichever is first. A shutdown command that returns success but
leaves the machine running is handled like a sleep that did not take: the
worker registers again 60 seconds after it returned.

```yaml
worker:
  power:
    sleep_command: ["/usr/local/bin/sleep-now"]
```

---

### `worker.queue_ids`

| | |
|---|---|
| **Type** | `[]string` |
| **Default** | `[]` (all queues) |
| **Env var** | `SQI_WORKER_QUEUE_IDS` (comma-separated) |

Restrict this worker to specific queue IDs. The worker registers the whole
list, and the server offers it ready work only from the listed queues, in the
usual priority order across all of them. The worker keeps one outstanding
lease request per listed queue, on `work.lease.<workerID>.<queueID>`. When
empty (the default), it issues a single lease request on
`work.lease.<workerID>._any`, and the server offers it ready work from any
queue it is eligible for. Set this on farms where some workers serve only a
subset of queues.

Each entry becomes one NATS subject token, so an entry that is empty or
contains `.`, whitespace, `*` or `>` is rejected at load with an error
naming it. Such an entry would otherwise produce lease requests that the
broker refuses or the server never answers, with nothing in the worker's log
saying why. A queue listed twice is also rejected at load.

An ID that names no queue (a typo, or a queue deleted since) does not stop the
worker from registering. The server logs a warning naming the worker and the
ID, and the ID matches no job, so the worker gets work only from its other
queues. A queue in a farm other than the worker's `farm_id` is warned about in
the same way, since the worker is never offered another farm's work. A worker
whose every listed queue is gone gets no work at all; it is never treated as
serving every queue. The worker's page in the web UI lists its queues by name
and shows an unknown ID as it is.

```yaml
worker:
  queue_ids:
    - gpu-renders
    - cpu-preview
```

---

### `worker.pull_idle_backoff`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"2s"` |
| **Env var** | `SQI_WORKER_PULL_IDLE_BACKOFF` |

> Deprecated. Accepted by the config loader but has no effect (a negative
> value still fails validation). The server holds an unfulfilled lease
> request for up to 30 s and the worker re-issues it on return, so there is
> no polling loop to throttle.

---

### `worker.pull_nack_delay`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"5s"` |
| **Env var** | `SQI_WORKER_PULL_NACK_DELAY` |

> Deprecated. Accepted by the config loader but has no effect (a negative
> value still fails validation). The server checks eligibility before
> leasing a task, and the worker runs what it is given.

---

## `health` — Worker health checks

A worker that can no longer do its work should stop asking for it. While a
required path is missing or unreachable, or after `fault_limit` failures in a
row that are the worker's own (a session directory it cannot create, a file it
cannot write, staging it cannot do), the worker asks for no work, hands
back unstarted any assignment that arrives anyway (a `failed` report flagged
as the hand-back `worker_unhealthy`, which costs the task no attempt: the
server puts it back to `ready`), finishes the tasks it already holds and
reports itself unhealthy, with the reason, on its heartbeat. The server
leases it nothing while the reason is set. It recovers by itself: when every
path passes again, or when `fault_cooldown` has passed. The unhealthy reason is
shown on the worker page. With defaults nothing is checked and only the
worker-fault count is active.

| Key | Type | Default | Range | Env var | Since |
|---|---|---|---|---|---|
| `health.required_paths` | `[]string` | `[]` (off) | — | `SQI_WORKER_HEALTH_REQUIRED_PATHS` (comma-separated) | v0.5.0 |
| `health.check_interval` | duration | `30s` | `5s`–`10m` | `SQI_WORKER_HEALTH_CHECK_INTERVAL` | v0.5.0 |
| `health.check_timeout` | duration | `5s` | `1s`–`check_interval` | `SQI_WORKER_HEALTH_CHECK_TIMEOUT` | v0.5.0 |
| `health.fault_limit` | `int` | `3` | `>= 0` (`0` = off) | `SQI_WORKER_HEALTH_FAULT_LIMIT` | v0.5.0 |
| `health.fault_cooldown` | duration | `10m` | `1m`–`24h` | `SQI_WORKER_HEALTH_FAULT_COOLDOWN` | v0.5.0 |

```yaml
health:
  required_paths: [/mnt/projects, /mnt/assets]
  check_interval: 30s
  check_timeout: 5s
  fault_limit: 3
  fault_cooldown: 10m
```

`required_paths` lists the directories the worker needs, usually the mounts its
jobs read and write. Each must be an absolute path (on Windows a drive or UNC
path, or one starting at the root of the current drive); a relative one fails
startup naming it, since it would be checked against the worker's working
directory. Each is checked with a stat and a directory read every
`check_interval`. Until its first check returns the worker takes no work, but
does not report itself unhealthy. The unhealthy reason for a path is `<path>: <error>`, for
example `/mnt/projects: stat timed out after 5s`; for faults it is `<n> worker
faults in a row`, for example `3 worker faults in a row`. The fault reason quotes
no fault's message, because everyone who may read workers sees it and a
message can name another owner's files; the last fault's message is in the
worker's `WARN` line `workerhealth: worker faults in a row reached the limit`,
as `last_fault` (see [Observability](observability.md)). A failing path
outranks the fault verdict.

**A hung mount.** A stale NFS or SMB mount hangs a stat rather than failing it.
A check that takes longer than `check_timeout` counts as failed, and the path
stays failed until a later check finishes cleanly within the timeout. At most
one check per path is in flight, so a hung mount does not pile up threads
however long it stays hung. The worker keeps leasing nothing meanwhile and
keeps heartbeating.

`fault_limit` counts consecutive worker faults; any other outcome resets the
count. `0` turns the fault verdict off. Two worker faults are not counted,
because a job can cause them on every worker: a task or environment program
that will not start (a mistyped executable fails the same way everywhere), and
a queue's run-as account the worker cannot resolve or log on as. They are still
reported to the server as the worker's, which charges them to the job once a
second worker reports one (see
[What the server does by itself](operations.md#what-the-server-does-by-itself)),
and they neither add to the count nor reset it. A malformed value fails startup naming it, like
every `SQI_WORKER_*` variable.

---

## `isolation` — Run-as-user task execution

Runs job-supplied task and environment actions as the OS user configured on
the queue (`run_as_user`/`run_as_group`; see
[`docs/configuration.md`](configuration.md#queue-identity-run_as_user--run_as_group-task-isolation)
and [`docs/auth.md`](auth.md#task-isolation)) instead of the worker daemon's
own account. Supported on POSIX (Linux/macOS) and on Windows through the
`logon_user` provider; see [Windows](#windows) below for its setup. When no
queue is configured for isolation, this section has no effect.

> Enabling this raises the worker daemon's own privilege. On POSIX, sqi
> switches to another user with `setuid`/`setgid`/`setgroups`, which requires
> the daemon to run as root: the worker's isolation check fails unless the
> effective uid is 0. A worker that otherwise runs unprivileged needs root so
> that its tasks can run without it.

### `isolation.required`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_ISOLATION_REQUIRED` |

Exit at boot if this worker cannot assume another OS identity (on POSIX, when
it is not running as root). With the default `false`, the worker starts
anyway, and an isolated assignment that it cannot run fails only that task.
The worker learns which queues use isolation only from each assignment, so
this setting is the way to make a misconfigured worker fail at boot.

On POSIX, `isolation.required: true` conflicts with `worker.allow_root: false`
(the default): isolation needs root, and `allow_root: false` refuses to start
as root. Config validation rejects the combination at load with a message
naming both keys. Set `worker.allow_root: true` alongside it, or leave
`isolation.required: false`. The check does not apply on Windows, where
`worker.allow_root` has no effect and the provider checks its own privileges
at boot.

```yaml
isolation:
  required: true
worker:
  allow_root: true
```

### `isolation.provider`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `"logon_user"` |
| **Accepted values** | `logon_user` (`s4u` is recognised and refused; any other value fails Windows provider construction) |
| **Env var** | `SQI_WORKER_ISOLATION_PROVIDER` |

Selects the Windows credential mechanism. Ignored on Linux and macOS.
`logon_user` is the only supported value; `s4u` is refused (see
[Windows](#windows) below).

### `isolation.env_passthrough`

| | |
|---|---|
| **Type** | `[]string` |
| **Default** | `[]` (empty — only the minimal base is inherited) |
| **Env var** | `SQI_WORKER_ISOLATION_ENV_PASSTHROUGH` (comma-separated) |

Environment variable name patterns (`filepath.Match` globs, e.g.
`FLEXLM_*`) that an isolated task inherits from the worker daemon's
environment, in addition to a minimal base (`PATH`, `HOME`/`USERPROFILE`,
`TMPDIR` and a few others, rewritten for the target user where they name the
daemon's, and the GPU lists `CUDA_VISIBLE_DEVICES`, `HIP_VISIBLE_DEVICES` and
`ZE_AFFINITY_MASK`). Each pattern is validated at config load; an invalid glob (e.g. an
unbalanced `[`) fails startup naming the field, `isolation.env_passthrough[N]`.

This applies only to variables inherited from the daemon. Variables the job
supplies (an OpenJD `Environment.variables` block, an `openjd_env` export, a
task template variable) always reach the task.

The usual reason to set it is licensing: many license managers are configured
by an environment variable on the render node, and that variable must reach
the isolated task:

```yaml
isolation:
  env_passthrough:
    - "foundry_LICENSE"     # Nuke
    - "ARNOLD_LICENSE"      # Arnold (Maya/Houdini)
    - "solidangle_LICENSE"  # Arnold, older variable name
```

> Avoid broad globs. `"*"`, or a pattern like `"*KEY*"`, passes the
> daemon's own credentials, tokens and internal service addresses to every
> isolated task. List the exact variable names. When a task fails on a
> missing license variable, add that one name.

### Windows

On Windows, task isolation uses the `logon_user` provider. See
[Known gaps](auth.md#known-gaps) in `docs/auth.md` for its limitations.

The worker must run as a service under LocalSystem, or as an account
granted `SeAssignPrimaryTokenPrivilege`. Windows requires that privilege to
start a process under another account's token, and an elevated Administrator
does not hold it by default. A missing privilege is the most common cause
of `isolation: worker cannot assume another OS identity` on Windows; the
worker reports it at boot and names the fix.

The boot check also requires `SeIncreaseQuotaPrivilege` (needed by
`CreateProcessAsUser`), and loading the target account's profile needs
`SeBackupPrivilege` and `SeRestorePrivilege`. LocalSystem holds all four. An
account you install the service under with `sqi-worker service install --user …`
holds them only if you grant them (Local Security Policy → User Rights
Assignment: *Replace a process level token*, *Adjust memory quotas for a
process*, *Back up files and directories* and *Restore files and
directories*). Granting them may not be enough: Microsoft documents
`LoadUserProfile` as callable only by an administrator or LocalSystem. Treat
LocalSystem as the supported account for run-as-user isolation. See
[Choosing the account](worker-deployment.md#choosing-the-account) for
installing the worker under another account.

Each run-as-user account needs the "Log on as a batch job" right
(`SeBatchLogonRight`). The provider logs the account on with
`LOGON32_LOGON_BATCH`, which does not require "Allow log on locally" and,
unlike an S4U logon, carries network credentials. Default workstation policy
grants that right only to Administrators, Backup Operators and Performance Log
Users, so a purpose-made standard account does not hold it until you grant
it, and credential resolution fails with:

    isolation: logon "render-svc": LogonUserW: Logon failure: the user has not
    been granted the requested logon type at this computer.

Grant it in `secpol.msc` under **Local Policies → User Rights Assignment → Log
on as a batch job**. To script it, or on an edition without `secpol.msc`
(Windows Home), call `LsaAddAccountRights` with the account's SID;
`scripts/test-isolation-windows.ps1` does this for its test accounts and can
serve as a reference.

Provisioning credentials: each run-as-user account needs its password
stored on every worker that serves a queue configured for it. From an elevated
shell:

    sqi-worker isolation set-credential render-svc

The secret is read from stdin; an argument would be visible to every process
on the host. It is encrypted with the machine DPAPI key and written under
`<data_dir>\isolation\` with an ACL granting only SYSTEM and Administrators.

> With machine-scope encryption the file ACL is the security boundary.
> Anything running on the host that can *read* the file can decrypt it. Do not
> relax the ACL, and treat a backup that copies it elsewhere on the same
> machine as a credential disclosure.

Session directories are secured with a protected NTFS DACL granting only
the target account, SYSTEM and Administrators. Inheritance is stripped, so a
session directory does not inherit a `BUILTIN\Users` grant from its parent.
Ownership is not transferred to the target account, because a Windows owner
implicitly holds `WRITE_DAC` and could open its session to other accounts.

The session root defaults to `%ProgramData%\sqi\worker\sessions` (see
[`worker.session_dir`](#workersession_dir)).

Bypass traverse checking: Windows grants `SeChangeNotifyPrivilege` to
`Everyone` by default, so sqi does not check ancestor directory permissions as
it does on POSIX. If your environment removes that privilege from the target
account, credential resolution fails with a message naming the policy; sqi
does not widen the directories above a session root.

The `s4u` provider is not implemented and is refused. An S4U logon needs
no password, but its token carries no network credentials: any UNC path,
mapped drive, or authenticated license server fails as `ANONYMOUS` inside the
task.

Process containment: Windows task processes run inside a job object, so a
grandchild orphaned before a cancel or timeout is still reaped. A task's
process is started suspended and runs only once it is in the job, so every
process the task or its descendants create starts inside it. The exception is
a packaged app, such as the Microsoft Store's Python: Windows starts it
outside the job when `cmd`, PowerShell or another program in the job starts
it, and likewise the programs a packaged app starts. The worker finds those by
their parent process IDs, about once a second and again at a cancel, and stops
them with the job. One whose parent started and exited between two looks is
missed. These processes keep running if the worker process itself exits. A
process a system service starts at the task's request (Task Scheduler, WMI, an
out-of-process COM server) is the service's child, outside the job. This applies
to every Windows worker, isolated or not: a running task is terminated when
the worker process exits, including on a graceful service restart.

An environment's `onEnter` and `onExit` actions are contained the same way:
each is started suspended, assigned to a job object, and then resumed, and a
process that was not started suspended is refused, which fails the action. While the action
runs, its job is kill-on-close, so the action's processes are terminated if
the worker process exits (one outside the job, such as a packaged app, is
not). When the action exits on its own, its job is
released and a service it started keeps running for the session's tasks. On
POSIX each action runs in its own process group. A `timeout:` on the action,
or a cancel, stops the action's whole tree by the action's `cancelation:`
method. `TERMINATE` (the default) kills it at once. `NOTIFY_THEN_TERMINATE`
notifies it (SIGTERM to the process group; on Windows `taskkill /T`, falling
back to terminating the job), waits until the tree has exited or the notify
period has passed (30 seconds when the action names none; 120 for a task's
`onRun`; at most 600), then kills it.

> An isolated task controls its session directory. The ACL grants the
> target account full access, so the task can replace anything under its
> scratch subdirectory, including swapping a file it wrote for a symlink or a
> directory junction. Stage-out opens every source through an `os.Root`
> rooted at the scratch directory, so the kernel refuses a reparse point or
> an escape at the open, and the built-in copy reads that same descriptor.
> An operator-configured `sync_command` receives path strings instead; see
> [`staging.sync_command`](#stagingsync_command) for the risk that leaves.

### Privileged accounts and groups are refused outright

The worker refuses these requests:

- A `run_as_user` naming a known-privileged account (`root`, `Administrator`,
  `SYSTEM`, ...) or resolving to uid 0, whatever its name.
- A `run_as_group` naming a known-privileged group (`root`, `wheel`, `admin`,
  `sudo`, `sudoers`, `adm`, `docker`, `disk`, `shadow`, `staff`,
  `administrators`). This checks the group requested on the queue; the target
  account's existing memberships are covered below.
- A `run_as_user` account whose primary group is gid 0, even with no
  `run_as_group` set. gid 0 is refused whatever the platform calls it (`root`
  on Linux, `wheel` on macOS/BSD).

### A target account's existing group memberships are not stripped

Isolation always strips gid 0 (`root`) from a target account's supplementary
groups. It keeps every other group the account belongs to, such as `docker`,
`disk`, `shadow` or an in-house group, because those memberships are often
how a render account reaches project storage. Do not point a queue's
`run_as_user` at an account in `docker` (a one-step escalation to root)
or `disk`/`shadow`. Check with `id <user>` before assigning an account to
an isolated queue.

### The NSS (directory-backed account) fallback, and its caveats

`sqi-worker` is built with `CGO_ENABLED=0`, so Go's `os/user` package reads
only `/etc/passwd` and `/etc/group` and never consults NSS. An account that
exists only in a directory service (LDAP/AD, `sssd`, `winbind`) would not
resolve. When the direct read fails, sqi runs `id`/`getent` (from `/usr/bin`
or `/bin`, falling back to a `PATH` search with a warning) and parses their
output.

Two caveats:

- The `id`/`getent` parsers are not verified against a real directory
  server. Confirm that a directory-backed `run_as_user` account resolves
  correctly in your environment before relying on it.
- A sandbox that blocks `exec` breaks this fallback. If a systemd unit (or
  similar) restricts syscalls or forbids running external binaries,
  `id`/`getent` cannot run and directory-backed accounts fail to resolve.

```yaml
isolation:
  required: false
  env_passthrough:
    - "foundry_LICENSE"
    - "ARNOLD_LICENSE"
    - "solidangle_LICENSE"
```

---

## `expr` — EXPR expression limits

Five keys bound what one assignment may spend evaluating OpenJD `EXPR`
expressions on this host at task-execution time, after the server has
accepted the job. They are separate from the server's submission-time limits
([`openjd.expr_*`](configuration.md#expr-expression-limits--read-this-before-changing-any-of-them)),
and each worker reads its own, so hosts with different memory can be sized
differently. See [`docs/openjd-extensions/expr.md`](openjd-extensions/expr.md)
for the extension itself.

These limits are always enforced. `0` does not mean unlimited: it is out of
range, and an out-of-range value fails startup rather than being clamped.

They count operations and bytes, not time. Two things bound how long the
evaluation takes:

- **The action's OpenJD `timeout`.** For an `onRun`, `onEnter` or `onExit`
  action, the timeout starts when the worker begins resolving the action's
  expressions, not when its process starts. One timeout therefore covers both.
  If it passes during resolution, the action fails as timed out, and the
  process is never started. If resolution finishes in time, the process gets
  only the rest of the timeout. An `onRun` whose timeout runs out after
  resolution but before its process starts also fails as timed out without
  starting it.
- **A cancel, or the worker shutting down.** Either stops an `onRun` or
  `onEnter` resolution part-way. The task is then reported as canceled or
  handed back, not failed. An `onExit` resolution ignores both, like the rest
  of teardown, so its own timeout is the only bound on it.

### Four caveats before you change any of them

**1. This worker must not be tighter than the server.** Each key is compared
with a server limit that meters the same values at submission:

| This worker's key | must be ≥ the server's |
|---|---|
| `expr.operation_limit` | `openjd.expr_operation_limit` |
| `expr.memory_limit` | `openjd.expr_memory_limit` |
| `expr.assignment_positions` | `openjd.expr_template_positions` |
| `expr.assignment_retained_bytes` | `openjd.expr_template_retained_bytes` |
| `expr.let_retained_bytes` | `openjd.expr_template_retained_bytes` |

The last row compares a per-table limit with a template-wide one, because the
server has no per-table limit. The server counts only what `let:` bindings
retain, while this worker counts the whole table, parameters included, so
passing that comparison does not guarantee a table fits; see
[`expr.let_retained_bytes`](#exprlet_retained_bytes).

The worker advertises all five when it registers, and the server does not
dispatch EXPR jobs to it while any of them is lower than the server's
value. The worker keeps running all other work. The server logs a `WARN` when
the worker registers, in its own log (Admin → Server log, component
`server`), not in this worker's diagnostics. While the server's unschedulable
sweep is on (`scheduler.unschedulable_grace > 0`, the default), it also marks
any task that no worker can run; with the sweep off, such a task waits in
`ready`. Either way the worker's page in the web UI (Capabilities → EXPR limits)
and `GET /api/v1/workers/{id}` show the limits it advertised and, while it is
withheld EXPR work, the server's reason (`expr_withheld_reason`).

Passing the comparison does not guarantee a job will fit. At execution time
expressions see concrete values where the server saw placeholders, so they
can cost more here than at submission, and an accepted job can still exceed
this worker's limits. That is why the operation and memory defaults are well
above the server's.

Raise worker limits before server limits. Two defaults equal the server's:
`expr.assignment_positions` (10,000) matches `openjd.expr_template_positions`,
and `expr.let_retained_bytes` (10,000,000) matches
`openjd.expr_template_retained_bytes`. Raising either server key at all
withholds EXPR work from every worker still on the defaults. The other three
defaults have headroom: 100x the server's operation limit, 20x its memory
limit, and 2x its template retained bytes for `expr.assignment_retained_bytes`.
Roll out the new worker value, refresh each worker's page and confirm it shows
the new limits, then raise the server. A worker page that was already open
does not reload a worker's limits when it restarts.

**2. `operation_limit` and `assignment_positions` multiply.** Their product is
the upper bound on operations for one assignment: 10¹⁰ at the defaults
(1,000,000 x 10,000) and 10¹² at the maxima (10,000,000 x 100,000). Nothing
counts operations across an assignment; the product is derived, not
enforced. `memory_limit` does not multiply it: it raises how large a value
one evaluation may hold, not how long an operation takes.

**3. None of these limits bounds wall-clock time.** Specification section
1.3.10 rule 3 charges a string operation its length divided by 256, so
operations on the same string can be charged the same and differ several-fold
in CPU time. Raising a limit lengthens the slowest assignment this host can be
asked to resolve, roughly in proportion. The time is spent in the task slot
the assignment already occupies. See
[the server's caveat 2](configuration.md#2-none-of-these-limits-bounds-wall-clock-time)
for figures, which apply per position here too.

**4. The byte limits count cumulative allocation, not peak live memory.** A
session is charged the sum over every environment it enters, even if it never
holds more than a few MB at once. Sizing host RAM against
`assignment_retained_bytes` over-provisions, and setting that key from an
observed RSS under-sizes it. For host RAM, size against `50 x memory_limit`
(the most a single `let:` block can hold, 1 GB at the default) per task slot
resolving expressions at the same time.

### `expr.operation_limit`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `1000000` |
| **Range** | `10000` – `10000000` |
| **Env var** | `SQI_WORKER_EXPR_OPERATION_LIMIT` |

Operations (specification section 1.3.10) that one expression evaluation
on this host may spend. The floor equals the server's default
`openjd.expr_operation_limit`.

```yaml
expr:
  operation_limit: 1000000
```

### `expr.memory_limit`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `20000000` |
| **Range** | `1000000` – `200000000` |
| **Env var** | `SQI_WORKER_EXPR_MEMORY_LIMIT` |

Live bytes (specification section 1.3.9) that one expression evaluation on
this host may hold. The floor equals the server's default
`openjd.expr_memory_limit`. A `let:` block can hold up to 50x this value, so
size host RAM against that product (caveat 4).

```yaml
expr:
  memory_limit: 20000000
```

### `expr.assignment_positions`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `10000` |
| **Range** | `2000` – `100000` |
| **Env var** | `SQI_WORKER_EXPR_ASSIGNMENT_POSITIONS` |

Expression positions (a command, one args entry, one embedded file, one
variable value) one assignment may resolve, summed across the task and every
environment the session enters. Only environment entry is charged: teardown
is exempt, so an exhausted budget never skips an `onExit` action such as a
license check-in or an unmount.

Must not be lower than the server's `openjd.expr_template_positions`:
the server withholds EXPR work from a worker that is (caveat 1). The floor of
2,000 covers a large session of one task action plus 50 entered environments.

```yaml
expr:
  assignment_positions: 10000
```

### `expr.assignment_retained_bytes`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `20000000` |
| **Range** | `2000000` – `200000000` |
| **Env var** | `SQI_WORKER_EXPR_ASSIGNMENT_RETAINED_BYTES` |

Bytes that all `let:` blocks in one assignment may retain in total, summed
across the task's symbol table and every environment's. The default is 2x
`expr.let_retained_bytes`, enough for a task and one environment each near
the per-table limit. This counts cumulative allocation, not peak live memory
(caveat 4).

```yaml
expr:
  assignment_retained_bytes: 20000000
```

### `expr.let_retained_bytes`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `10000000` |
| **Range** | `1000000` – `100000000` |
| **Env var** | `SQI_WORKER_EXPR_LET_RETAINED_BYTES` |

Bytes one symbol table may hold live. The whole table counts, not only
its `let:` bindings, so large job parameters use up part of this budget. A
`let:` block that would push the table past this limit stops with an error at
that binding.

The server has no per-table limit, so this key is compared with
`openjd.expr_template_retained_bytes` (caveat 1's last row). That comparison
can withhold EXPR work from a worker whose per-table limit would never have
been reached.

> Before lowering it: the floor of `1000000` is a tenth of the
> server's default `openjd.expr_template_retained_bytes`. A worker set below
> the server's value for that key is offered no EXPR work at all until one
> of the two changes, and the server reports this with a registration `WARN`,
> an `unschedulable_reason` and the worker's `expr_withheld_reason` (shown on
> its page), each naming both keys.

Even at or above the server's value, this key can reject an accepted job: it
measures the whole table, and at execution time bindings hold concrete values
the server saw only as placeholders (`"x" * Task.Param.N` costs nothing at
submission).

It may be set higher than `expr.assignment_retained_bytes`; the lower of the
two then applies.

```yaml
expr:
  let_retained_bytes: 10000000
```

---

## `capabilities` — Software and GPU detection

Configures software detection and overrides the detected GPU. Twenty-six built-in detectors (Maya, Nuke,
Houdini, Blender, Cinema 4D, 3ds Max, After Effects, Mistika Boutique/Ultima,
Mistika VR, Mistika Workflows, ffmpeg, the standalone renderers Arnold kick,
V-Ray, husk, Redshift, RenderMan, 3Delight and Mantra, Katana, Fusion, Silhouette, VRED, KeyShot, Modo, Unreal Engine 5, and oiiotool) run at
startup with no configuration and advertise a `key=true` tag for each tool
found. You can add custom detectors for in-house tools. Full reference,
including the detector schema and the tag/version model:
[`docs/worker-capabilities.md`](worker-capabilities.md#capability-auto-detection-built-in-dcc-detectors).

### `capabilities.detect`

| | |
|---|---|
| **Type** | `[]Detector` |
| **Default** | `[]` (empty — only the built-ins run) |
| **Env var** | — (config file only) |

Custom detectors, in the same schema as the built-ins. They have no
environment-variable form; on cloud fleets, put them in the config file baked
into the image. Each entry is validated at config load, and an invalid one
(missing `tag`, no `checks`, a check without exactly one of
`exe`/`path_glob`/`env`/`registry`, a bad `os` value, or a regex that does not
compile) fails startup with an error naming it.

```yaml
capabilities:
  detect:
    - tag: mytool
      checks:
        - exe: mytool
        - path_glob: "/opt/mytool*/bin/mytool"
      version:
        from: "mytool(?P<v>[0-9.]+)"
```

### `capabilities.disable`

| | |
|---|---|
| **Type** | `[]string` |
| **Default** | `[]` (empty — all built-ins run) |
| **Env var** | `SQI_WORKER_CAPABILITIES_DISABLE` (comma-separated, appended to any config-file entries) |

Built-in detectors to turn off, by exact tag: `maya`, `nuke`, `houdini`,
`blender`, `cinema4d`, `threedsmax`, `aftereffects`, `mistika`, `mistikavr`,
`mistikaworkflows`, `ffmpeg`, `arnold`, `vray`, `husk`, `redshift`,
`renderman`, `threedelight`, `mantra`, `oiiotool`, `katana`, `fusion`,
`silhouette`, `vred`, `keyshot`, `modo` or `unreal`. Use this when a built-in
misfires on a nonstandard host layout, typically with a `capabilities.detect`
entry for the same tag that has more specific checks.

```yaml
capabilities:
  disable: [blender]
```

```sh
SQI_WORKER_CAPABILITIES_DISABLE=blender,nuke sqi-worker start
```

Run `sqi-worker capabilities` to print every tag the worker would advertise,
with its source (`auto`, `builtin:<tag>`, `custom`, or `manual`), to check
whether a detector fires.

### `capabilities.gpu.count`

| | |
|---|---|
| **Type** | `int` |
| **Default** | unset (report the detected GPUs) |
| **Env var** | `SQI_WORKER_CAPABILITIES_GPU_COUNT` |
| **Since** | v0.7.0 |

The number of GPUs the worker reports, in place of the detected number. `0`
reports no GPU, which keeps jobs that require one off the machine. The tasks
running on the machine never [reserve more
GPUs](openjd-submission.md#memory-and-gpus) than this together. Set it
together with `capabilities.gpu.memory_mb` to report a GPU `sqi` does not
detect, such as an AMD GPU on Linux or the GPU of an Intel Mac. See [GPU
fields](worker-capabilities.md#gpu-fields) for what is detected on each
platform.

```yaml
capabilities:
  gpu:
    count: 1
    memory_mb: 16384
```

### `capabilities.gpu.memory_mb`

| | |
|---|---|
| **Type** | `int` (MiB) |
| **Default** | unset (report the detected memory) |
| **Env var** | `SQI_WORKER_CAPABILITIES_GPU_MEMORY_MB` |
| **Since** | v0.7.0 |

The memory of each GPU, in place of the detected value. On a machine with
different GPUs, use the smallest one's. It has no effect on a worker that
reports no GPU.

### `capabilities.scratch_gb`

| | |
|---|---|
| **Type** | `int` (GiB) |
| **Default** | unset (the size of the session directory's volume) |
| **Env var** | `SQI_WORKER_CAPABILITIES_SCRATCH_GB` |
| **Since** | v0.7.0 |

The scratch space the worker reports, matched against
`amount.worker.disk.scratch`. `0` reports none, which keeps jobs that require
scratch space off the machine. Use it when tasks write somewhere other than the
session directory, or to hold some of the disk back.

---

## `staging` — Local path staging (`stage_locally` delivery)

Used by jobs that run a `stage_locally` delivery of the `SQI_PATH_TRANSLATION`
extension. `scratch_dir` and `sync_command` can be set only in the config file;
on cloud fleets, bake them into the config shipped in the image. `defaults`
(env var `SQI_STAGING_DEFAULTS`) controls whether a worker without them still
runs `stage_locally` jobs.

### `staging.scratch_dir`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` → `<os.TempDir()>/sqi-staging` whenever unset |
| **Env var** | — (config file only) |

Base directory for per-attempt staged copies. When unset, staging uses
`sqi-staging` under the platform temp directory (e.g. `/tmp/sqi-staging` on
Linux, `%TEMP%\sqi-staging` on Windows), whatever `staging.defaults` says.
That suits development; use a dedicated scratch volume in production.

### `staging.sync_command`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` → built-in copy when unset and `staging.defaults` is true |
| **Env var** | — (config file only) |

Command template run once per path, with `{src}`, `{dest}`, and optional
`{object_type}` placeholders (e.g. `rsync -a {src} {dest}`). The same template
serves copy-in and copy-out. The template is split on whitespace and run
directly, not through a shell: quoting, pipes and redirection are not
interpreted, and each placeholder is substituted within its own argument.

Leave it unset, or set it to `builtin`, to use sqi's built-in cross-platform
copy instead of an external command. The built-in copy handles a single file
or a directory tree and preserves file mode, but not ownership or extended
attributes.

`sync_command: builtin` selects the built-in copy even when
`staging.defaults` is `false`, and works with `scratch_dir` unset (the temp
directory fallback above applies). Because it is an explicit choice, it does
not log the one-time warning described under `staging.defaults`.

> The built-in copy only moves bytes the worker can already reach (local
> disk or a filesystem mounted on that worker). It does not transfer data
> between hosts. A farm whose workers span multiple compute locations (see
> [`docs/compute-locations.md`](compute-locations.md)) needs a `sync_command`
> such as `rsync` or `aws s3 cp` to move data between them.

> sqi refuses to stage a file that has more than one hardlink. On
> stage-in the built-in copy refuses such an input; on stage-out the check
> runs before any copy, built-in or `sync_command`. The task fails with one
> of two messages, both containing `has more than one hardlink`:
>
> - stage-in: `copy refused: opened "<path>" has more than one hardlink; sqi
>   will not copy a file that may alias content beyond scratch`
> - stage-out: `stage-out refused: "<path>" has more than one hardlink; sqi
>   will not copy a file that may alias content beyond scratch`
>
> The stage-out message gives the path relative to the scratch directory. A
> file with a second hardlink may be another name for a file outside the
> staged tree, and the worker reads it with its own privileges, so it is
> refused as a symlink would be. Inputs
> delivered by a content-addressed or deduplicating asset store, or by
> `cp -al` / `rsync --link-dest`, are multiply linked and will be refused.
> Deliver them with a real copy (`rsync -a` without `--link-dest`, `cp`
> without `-l`) or configure a `sync_command` that makes one.
>
> Separately, a `sync_command` must not create hardlinks into scratch when run-as-user
> isolation is in use (e.g. `cp -al` or `rsync --link-dest`). Chowning the
> scratch copy to the run-as-user account would chown the original file too.
> `rsync -a` without `--link-dest` and the built-in copy are both safe: they
> always write a new inode.

> A `sync_command` must not dereference symlinks at either end, on stage-in
> or stage-out. Before running the command on stage-out, sqi opens the source
> through an `os.Root` rooted at the scratch directory, so the kernel enforces
> containment during the open (`OBJ_DONT_REPARSE` on Windows, `openat` with
> per-component `O_NOFOLLOW` on POSIX) and refuses a source reached through a
> symlink or a directory junction. It then checks on the open descriptor that
> the source is a regular file with a single hardlink. sqi cannot control what
> the command does after that: `rsync -a` preserves a symlink, while
> `rsync -aL` and plain `cp` follow it. A command that follows a symlink a task
> planted at its output path gives the `sync_command` process, which runs as
> the worker daemon (root under POSIX isolation), whatever the link points to
> on stage-out, and writes through a symlink planted at the destination on
> stage-in.
>
> A configured `sync_command` also leaves a race open. sqi passes it a
> path string, not an open descriptor, so a task process still running after
> its task exits successfully (only timeout and cancel kill it) can swap a
> hardlink into its scratch subdirectory between sqi's check and the
> command's own open. The built-in copy (`sync_command` unset or `builtin`)
> reads the descriptor it validated, so it has no such gap. When run-as-user
> isolation is in use, treat this as a permanent property of any external
> `sync_command`.

### `staging.defaults`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `true` |
| **Env var** | `SQI_STAGING_DEFAULTS` |

When `true` (the default), a worker without `scratch_dir` and `sync_command`
still runs `stage_locally` jobs, using the temp scratch directory and the
built-in copy described above. It logs a one-time `WARN` the first time it
uses the built-in copy with no `scratch_dir` set.

With `false`, a worker runs `stage_locally` jobs only when both `scratch_dir`
and `sync_command` are set, or `sync_command` is `builtin`; otherwise each
such job fails before execution.

```yaml
staging:
  scratch_dir: /scratch/sqi
  sync_command: "rsync -a {src} {dest}"
  defaults: true
```

---

## `diagnostics` — Diagnostic-log publishing

### `diagnostics.enabled`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `true` |
| **Env var** | `SQI_DIAGNOSTICS_ENABLED` (no `WORKER` infix) |

When enabled (the default), the worker publishes its own `slog` output on the
core-NATS subject `worker.diag.<workerID>`, which the server keeps in its
in-memory diagnostics buffer and shows in the web UI. Set to `false` to stop
publishing; the worker still logs locally, to stderr or to `log.file`. The
server side is controlled by its `diagnostics.buffer_size`.

```yaml
diagnostics:
  enabled: true
```

```sh
SQI_DIAGNOSTICS_ENABLED=false sqi-worker start
```

---

## `log` — Structured logging

### `log.level`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `"info"` |
| **Accepted values** | `debug`, `info`, `warn`, `error` |
| **Env var** | `SQI_WORKER_LOG_LEVEL` |
| **CLI flag** | `--log-level` |

Minimum log level to emit. Use `debug` during initial deployment to verify
registration and task flow. Switch to `info` or `warn` in production.

```yaml
log:
  level: "info"
```

---

### `log.format`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `"json"` |
| **Accepted values** | `json`, `text` |
| **Env var** | `SQI_WORKER_LOG_FORMAT` |
| **CLI flag** | `--log-format` |

Log output format. `json` suits production, where log aggregators (Loki,
Datadog, Splunk, etc.) can index its fields. `text` writes human-readable
`key=value` pairs, which suits local development.

```yaml
log:
  format: "json"
```

---

### `log.file`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `""` (log to stderr) |
| **Env var** | `SQI_WORKER_LOG_FILE` |
| **CLI flag** | — |
| **Since** | v0.4.0 |

Path of a file to write log output to instead of stderr, rotated by size (see
`log.max_size_mb` and `log.max_backups`). Relative paths resolve against the
working directory; a Windows service runs in the directory that holds its
config file. Empty logs to stderr.

The directory must already exist: sqi-worker does not create it, and startup
fails with a `log.file` validation error naming the missing directory. A path
that ends with a separator or names an existing directory also fails
validation.

When `sqi-worker` runs as a Windows service and `log.file` is empty, logs go to
`%ProgramData%\sqi\logs\<service-name>\<service-name>.log` instead, since a service has no
stderr to write to. That default directory is created for you.

```yaml
log:
  file: "D:\\sqi-logs\\sqi-worker.log"
```

---

### `log.max_size_mb`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `100` |
| **Env var** | `SQI_WORKER_LOG_MAX_SIZE_MB` |
| **CLI flag** | — |
| **Since** | v0.4.0 |

Size in megabytes at which `log.file` is rotated. Must be `> 0`. Has no effect
while `log.file` is empty and the worker is not running as a Windows service.

```yaml
log:
  max_size_mb: 100
```

---

### `log.max_backups`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `5` |
| **Env var** | `SQI_WORKER_LOG_MAX_BACKUPS` |
| **CLI flag** | — |
| **Since** | v0.4.0 |

How many rotated files (`<file>.1` through `<file>.N`) are kept. `0` keeps
none: the file is discarded and started fresh when it reaches
`log.max_size_mb`. Must be `>= 0`.

```yaml
log:
  max_backups: 5
```

---

## `metrics` — Local HTTP server

The worker runs a small HTTP server for health probes and Prometheus metrics.
By default it listens on loopback only.

| Path | Purpose |
|---|---|
| `/healthz` | Liveness probe; returns 200 while the process is running |
| `/readyz` | Readiness probe; returns 503 while the NATS connection is down |
| `/metrics` | Prometheus metrics endpoint |
| `/debug/pprof/` | Go profiling endpoints (only when `metrics.enable_pprof: true`) |

### `metrics.addr`

| | |
|---|---|
| **Type** | `string` |
| **Default** | `"127.0.0.1:9091"` |
| **Env var** | `SQI_WORKER_METRICS_ADDR` |

TCP address the HTTP server listens on. Use `0.0.0.0:9091` to expose the
endpoints to Prometheus scrapers on the network, and firewall the port.

The listener is plaintext unless [`metrics.tls.enabled`](#metricstlsenabled)
is set; the `nats.tls_*` settings cover only the broker connection. It
serves metrics, health and (optionally) pprof, never credentials or job
payloads. Turn TLS on with any address reachable from other hosts.

When [running multiple workers on one host](#running-multiple-workers-on-one-host),
give each instance a distinct port; a second worker on the same port fails to
bind.

```yaml
metrics:
  addr: "127.0.0.1:9091"
```

---

### `metrics.tls.enabled`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_METRICS_TLS_ENABLED` |
| **Since** | v0.4.0 |

Serve HTTPS on `metrics.addr`. As with the server's listeners, the same port
switches to TLS and no plaintext port remains.

Requires `metrics.tls.cert_file` and `metrics.tls.key_file`
(`SQI_WORKER_METRICS_TLS_CERT_FILE` / `SQI_WORKER_METRICS_TLS_KEY_FILE`); the
worker refuses to start without both, or with a pair it cannot load. Use a
certificate issued for the worker's own host, from
`sqi-server tls issue --host <worker-host>` or from a CA your monitoring stack
already trusts.

```yaml
metrics:
  addr: "0.0.0.0:9091"
  tls:
    enabled: true
    cert_file: "/etc/sqi/certs/worker.crt"
    key_file: "/etc/sqi/certs/worker.key"
```

---

### `metrics.enable_pprof`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `false` |
| **Env var** | `SQI_WORKER_METRICS_ENABLE_PPROF` |

Expose Go runtime profiling endpoints at `/debug/pprof/`. Profiles reveal
memory contents, goroutine stacks and CPU hotspots, so enable this only
temporarily, for performance diagnosis.

```yaml
metrics:
  enable_pprof: false
```

---

## `discovery` — mDNS server auto-discovery

### `discovery.enable_mdns`

| | |
|---|---|
| **Type** | `bool` |
| **Default** | `true` |
| **Env var** | `SQI_WORKER_DISCOVERY_ENABLE_MDNS` |

Enable mDNS discovery of `sqi-server`. When `true` and `nats.url` is empty,
the worker browses for `_sqi._tcp` services on the local network and uses the
first server found. Disable it on networks without multicast, which includes
most cloud VPCs and container networks.

```yaml
discovery:
  enable_mdns: true
```

---

### `discovery.mdns_timeout`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"5s"` |
| **Env var** | `SQI_WORKER_DISCOVERY_MDNS_TIMEOUT` |

Maximum time to wait for an mDNS discovery result before startup fails.
Increase it if the server is slow to respond on a congested network. Used only
when `discovery.enable_mdns` is `true` and `nats.url` is empty.

```yaml
discovery:
  mdns_timeout: "5s"
```

---

## `log_streamer` — Log chunk publisher

Controls how task process stdout/stderr is batched and streamed to
`sqi-server` over NATS JetStream. These values trade NATS message overhead
against how quickly output appears in the web UI log viewer. In each key, `0`
selects the default and a negative value fails validation.

### `log_streamer.max_lines_per_chunk`

| | |
|---|---|
| **Type** | `int` |
| **Default** | `50` |
| **Env var** | `SQI_WORKER_LOG_STREAMER_MAX_LINES_PER_CHUNK` |

Maximum number of output lines batched into one NATS message; the buffer is
flushed as soon as it reaches this count. Increase it for very verbose
processes to reduce per-message overhead, or decrease it for finer-grained
live output.

```yaml
log_streamer:
  max_lines_per_chunk: 50
```

---

### `log_streamer.max_bytes_per_chunk`

| | |
|---|---|
| **Type** | `int` (bytes) |
| **Default** | `16384` (16 KB) |
| **Env var** | `SQI_WORKER_LOG_STREAMER_MAX_BYTES_PER_CHUNK` |

Byte threshold for the line content buffered for one NATS message. The buffer
is flushed when, after a line is added, its total reaches this value, so a
message can exceed it by up to one line. Lines are not split or truncated.

```yaml
log_streamer:
  max_bytes_per_chunk: 16384
```

---

### `log_streamer.flush_interval`

| | |
|---|---|
| **Type** | `duration` |
| **Default** | `"500ms"` |
| **Env var** | `SQI_WORKER_LOG_STREAMER_FLUSH_INTERVAL` |

Maximum time a line may wait in the buffer before it is flushed, whatever the
size thresholds. Smaller values show output sooner, at the cost of more small
NATS publishes from processes that print slowly.

```yaml
log_streamer:
  flush_interval: "500ms"
```

---

## Quick reference table

| Key | Type | Default | Env var | CLI flag | Since |
|---|---|---|---|---|---|
| `nats.url` | string | `""` | `SQI_WORKER_NATS_URL` | — | |
| `nats.tls_enabled` | string | `auto` | `SQI_WORKER_NATS_TLS_ENABLED` | — | v0.4.0 |
| `nats.tls_cert_file` | string | `""` | `SQI_WORKER_NATS_TLS_CERT_FILE` | — | |
| `nats.tls_key_file` | string | `""` | `SQI_WORKER_NATS_TLS_KEY_FILE` | — | |
| `nats.tls_ca_file` | string | `""` | `SQI_WORKER_NATS_TLS_CA_FILE` | — | |
| `nats.insecure_skip_verify` | bool | `false` | `SQI_WORKER_NATS_INSECURE_SKIP_VERIFY` | `--nats-insecure-skip-verify` | |
| `nats.max_reconnect_attempts` | int | `-1` | `SQI_WORKER_NATS_MAX_RECONNECT_ATTEMPTS` | — | |
| `nats.reconnect_wait` | duration | `2s` | `SQI_WORKER_NATS_RECONNECT_WAIT` | — | |
| `nats.credential_file` | string | `""` (`<worker.data_dir>/worker.nk`) | `SQI_WORKER_NATS_CREDENTIAL_FILE` | — | v0.4.0 |
| `nats.join_token` | string | `""` | `SQI_WORKER_NATS_JOIN_TOKEN` | — | v0.4.0 |
| `nats.join_token_file` | string | `""` | `SQI_WORKER_NATS_JOIN_TOKEN_FILE` | — | v0.4.0 |
| `nats.server_url` | string | `""` | `SQI_WORKER_NATS_SERVER_URL` | — | v0.4.0 |
| `nats.server_tls_ca_file` | string | `""` | `SQI_WORKER_NATS_SERVER_TLS_CA_FILE` | — | v0.4.0 |
| `nats.server_tls_insecure_skip_verify` | bool | `false` | `SQI_WORKER_NATS_SERVER_TLS_INSECURE_SKIP_VERIFY` | — | v0.4.0 |
| `worker.name` | string | hostname | `SQI_WORKER_NAME` | — | |
| `worker.farm_id` | string | `""` | `SQI_WORKER_FARM_ID` | — | |
| `worker.data_dir` | string | `~/.sqi/worker` (Linux/macOS); `%USERPROFILE%\.sqi\worker` (Windows); `/var/lib/sqi-worker` with no home directory | `SQI_WORKER_DATA_DIR` | — | |
| `worker.session_dir` | string | `""` → resolved at startup | `SQI_WORKER_SESSION_DIR` | — | |
| `worker.compute_location` | string | `""` | `SQI_WORKER_COMPUTE_LOCATION` | — | |
| `worker.capability_tags` | []string | `[]` | `SQI_WORKER_CAPABILITY_TAGS` | — | |
| `worker.commands` | map | `{}` | — (config file only) | — | v0.4.0 |
| `worker.heartbeat_interval` | duration | `15s` | `SQI_WORKER_HEARTBEAT_INTERVAL` | — | |
| `worker.shutdown_grace_period` | duration | `30s` | `SQI_WORKER_SHUTDOWN_GRACE_PERIOD` | — | |
| `worker.environment_exit_wait` | duration | `10m` | `SQI_WORKER_ENVIRONMENT_EXIT_WAIT` | — | v0.6.0 |
| `worker.allow_root` | bool | `false` | `SQI_WORKER_ALLOW_ROOT` | — | |
| `worker.keep_failed_sessions` | bool | `false` | `SQI_WORKER_KEEP_FAILED_SESSIONS` | — | |
| `worker.capacity_group` | string | `""` | `SQI_WORKER_CAPACITY_GROUP` | — | v0.4.0 |
| `worker.preemption.watch` | string | `none` | `SQI_WORKER_PREEMPTION_WATCH` | — | v0.4.0 |
| `worker.preemption.poll_interval` | duration | `5s` | `SQI_WORKER_PREEMPTION_POLL_INTERVAL` | — | v0.4.0 |
| `worker.preemption.endpoint` | string | `""` | `SQI_WORKER_PREEMPTION_ENDPOINT` | — | v0.4.0 |
| `worker.cloud_instance_id.source` | string | `none` | `SQI_WORKER_CLOUD_INSTANCE_ID_SOURCE` | — | v0.4.0 |
| `worker.cloud_instance_id.endpoint` | string | `""` | `SQI_WORKER_CLOUD_INSTANCE_ID_ENDPOINT` | — | v0.4.0 |
| `worker.power.allow_remote_sleep` | bool | `false` | `SQI_WORKER_POWER_ALLOW_REMOTE_SLEEP` | — | v0.4.0 |
| `worker.power.sleep_command` | []string | `[]` | — | — | v0.4.0 |
| `worker.power.shutdown_command` | []string | `[]` | — | — | v0.4.0 |
| `worker.queue_ids` | []string | `[]` | `SQI_WORKER_QUEUE_IDS` | — | |
| `worker.pull_idle_backoff` | duration | `2s` | `SQI_WORKER_PULL_IDLE_BACKOFF` | — (deprecated, no effect) | |
| `worker.pull_nack_delay` | duration | `5s` | `SQI_WORKER_PULL_NACK_DELAY` | — (deprecated, no effect) | |
| `health.required_paths` | []string | `[]` | `SQI_WORKER_HEALTH_REQUIRED_PATHS` | — | v0.5.0 |
| `health.check_interval` | duration | `30s` | `SQI_WORKER_HEALTH_CHECK_INTERVAL` | — | v0.5.0 |
| `health.check_timeout` | duration | `5s` | `SQI_WORKER_HEALTH_CHECK_TIMEOUT` | — | v0.5.0 |
| `health.fault_limit` | int | `3` | `SQI_WORKER_HEALTH_FAULT_LIMIT` | — | v0.5.0 |
| `health.fault_cooldown` | duration | `10m` | `SQI_WORKER_HEALTH_FAULT_COOLDOWN` | — | v0.5.0 |
| `isolation.required` | bool | `false` | `SQI_WORKER_ISOLATION_REQUIRED` | — | |
| `isolation.provider` | string | `logon_user` | `SQI_WORKER_ISOLATION_PROVIDER` | — | |
| `isolation.env_passthrough` | []string | `[]` | `SQI_WORKER_ISOLATION_ENV_PASSTHROUGH` | — | |
| `expr.operation_limit` | int | `1000000` | `SQI_WORKER_EXPR_OPERATION_LIMIT` | — | |
| `expr.memory_limit` | int | `20000000` | `SQI_WORKER_EXPR_MEMORY_LIMIT` | — | |
| `expr.assignment_positions` | int | `10000` | `SQI_WORKER_EXPR_ASSIGNMENT_POSITIONS` | — | |
| `expr.assignment_retained_bytes` | int | `20000000` | `SQI_WORKER_EXPR_ASSIGNMENT_RETAINED_BYTES` | — | |
| `expr.let_retained_bytes` | int | `10000000` | `SQI_WORKER_EXPR_LET_RETAINED_BYTES` | — | |
| `capabilities.detect` | `[]Detector` | `[]` | — (config file only) | — | |
| `capabilities.disable` | `[]string` | `[]` | `SQI_WORKER_CAPABILITIES_DISABLE` | — | |
| `capabilities.gpu.count` | int | unset (detected) | `SQI_WORKER_CAPABILITIES_GPU_COUNT` | — | v0.7.0 |
| `capabilities.gpu.memory_mb` | int | unset (detected) | `SQI_WORKER_CAPABILITIES_GPU_MEMORY_MB` | — | v0.7.0 |
| `capabilities.scratch_gb` | int | unset (detected) | `SQI_WORKER_CAPABILITIES_SCRATCH_GB` | — | v0.7.0 |
| `staging.scratch_dir` | string | `""` | — (config file only) | — | |
| `staging.sync_command` | string | `""` | — (config file only) | — | |
| `staging.defaults` | bool | `true` | `SQI_STAGING_DEFAULTS` | — | |
| `diagnostics.enabled` | bool | `true` | `SQI_DIAGNOSTICS_ENABLED` | — | |
| `log.level` | string | `info` | `SQI_WORKER_LOG_LEVEL` | `--log-level` | |
| `log.format` | string | `json` | `SQI_WORKER_LOG_FORMAT` | `--log-format` | |
| `log.file` | string | `""` | `SQI_WORKER_LOG_FILE` | — | v0.4.0 |
| `log.max_size_mb` | int | `100` | `SQI_WORKER_LOG_MAX_SIZE_MB` | — | v0.4.0 |
| `log.max_backups` | int | `5` | `SQI_WORKER_LOG_MAX_BACKUPS` | — | v0.4.0 |
| `metrics.addr` | string | `127.0.0.1:9091` | `SQI_WORKER_METRICS_ADDR` | — | |
| `metrics.tls.enabled` | bool | `false` | `SQI_WORKER_METRICS_TLS_ENABLED` | — | v0.4.0 |
| `metrics.tls.cert_file` | string | `""` | `SQI_WORKER_METRICS_TLS_CERT_FILE` | — | v0.4.0 |
| `metrics.tls.key_file` | string | `""` | `SQI_WORKER_METRICS_TLS_KEY_FILE` | — | v0.4.0 |
| `metrics.enable_pprof` | bool | `false` | `SQI_WORKER_METRICS_ENABLE_PPROF` | — | |
| `discovery.enable_mdns` | bool | `true` | `SQI_WORKER_DISCOVERY_ENABLE_MDNS` | — | |
| `discovery.mdns_timeout` | duration | `5s` | `SQI_WORKER_DISCOVERY_MDNS_TIMEOUT` | — | |
| `log_streamer.max_lines_per_chunk` | int | `50` | `SQI_WORKER_LOG_STREAMER_MAX_LINES_PER_CHUNK` | — | |
| `log_streamer.max_bytes_per_chunk` | int | `16384` | `SQI_WORKER_LOG_STREAMER_MAX_BYTES_PER_CHUNK` | — | |
| `log_streamer.flush_interval` | duration | `500ms` | `SQI_WORKER_LOG_STREAMER_FLUSH_INTERVAL` | — | |

---

## Worked example: GPU render farm node

A node in a GPU render farm running Houdini 20.5 with a single NVIDIA GPU:

```yaml
# /etc/sqi/sqi-worker.yaml

nats:
  url: "nats://render-server.studio.local:4222"

discovery:
  enable_mdns: false

worker:
  name: "gpu-node-04"
  farm_id: "studio-main"
  data_dir: "/var/lib/sqi-worker"
  compute_location: "nas-studio"
  capability_tags:
    - houdini_20_5
    - karma-renderer
    - gpu
  heartbeat_interval: "15s"
  shutdown_grace_period: "10m" # Houdini frames can take several minutes

log:
  level: "info"
  format: "json"

metrics:
  addr: "0.0.0.0:9091"        # expose to Prometheus scraper
```

---

## Running multiple workers on one host

A single worker runs tasks in parallel: the server leases it as many tasks as
fit its CPU cores, memory and GPUs (see [reservations in OpenJD
templates](openjd-submission.md#5-cpu-memory-and-gpu-reservations)). Concurrency
is set by the server's accounting of `amount.worker.vcpu`,
`amount.worker.memory` and `amount.worker.gpu`; the worker has no local
task-count cap.

Run separate worker processes when you want distinct worker identities, each
with its own heartbeats, registration, capability set or queue assignment, for
example to simulate a farm or test the scheduler. `sqi-worker` connects out to
the server's NATS and listens only on its metrics port, so several instances
can share a host as long as these settings differ:

| Setting | Env var | Why it must differ |
|---|---|---|
| [`worker.data_dir`](#workerdata_dir) | `SQI_WORKER_DATA_DIR` | Holds the persistent `worker.id` UUID and, when `nats.credential_file` is left at its default, the worker's nkey seed. Sharing it gives two instances one identity on the server and one credential. |
| [`metrics.addr`](#metricsaddr) | `SQI_WORKER_METRICS_ADDR` | The local health/metrics HTTP server; a second instance on the same port fails to bind. |
| [`worker.name`](#workername) | `SQI_WORKER_NAME` | Display only. It defaults to the hostname, so instances would otherwise share a label in the web UI. |

Other settings (NATS URL, discovery, capability tags) may be shared or differ.
With broker authentication on, each instance that enrolls needs its own join
token: tokens are single-use by default (`nats.auth.join_token_single_use`),
so a second instance redeeming the same token fails enrollment.

For local development, the `make run-workers` target sets all of this up; see
[Running multiple workers locally](development.md#running-multiple-workers-locally)
in the development guide. A manual example starting three workers:

```sh
for i in 1 2 3; do
  SQI_WORKER_NAME="worker-$i" \
  SQI_WORKER_DATA_DIR="$HOME/.sqi/worker-$i" \
  SQI_WORKER_METRICS_ADDR="127.0.0.1:$((9090 + i))" \
    sqi-worker start &
done
```

---

## See also

- [`config/sqi-worker.example.yaml`](https://github.com/uberware/sqi/blob/main/config/sqi-worker.example.yaml) — Fully commented example with every option.
- [`docs/worker-capabilities.md`](worker-capabilities.md) — Auto-detected capability tags and how to override them.
- [`docs/worker-deployment.md`](worker-deployment.md) — systemd, launchd, and Windows service installation.
- [`docs/configuration.md`](configuration.md) — `sqi-server` configuration reference.
- [`docs/auth.md`](auth.md#task-isolation) — The task-isolation model: `isolation.manage`, `run_as_user` update semantics, and why isolation raises the daemon's privilege to lower the task's.
