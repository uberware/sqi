# Web UI Development Guide

This document covers local development of the `sqi-server` web UI: prerequisites,
the dev-server workflow against a live server and worker, the proxy
configuration, and how to add a new route, an API query hook, and a WebSocket
subscription. For the Go server/worker side, see
[`development.md`](development.md); for the production build and embedding, see
[`web-build.md`](web-build.md).

The UI source lives in [`web/`](https://github.com/uberware/sqi/tree/main/web); see [`web/README.md`](https://github.com/uberware/sqi/blob/main/web/README.md)
for the directory layout.

---

## Prerequisites

| Tool | Purpose | Install |
|---|---|---|
| Node.js ≥ 24 with npm ≥ 11 | Build and develop the web UI | [nodejs.org](https://nodejs.org/) or `nvm use` |
| Go ≥ 1.27 (the `go` directive in `go.mod` pins 1.27.0) | Build and run `sqi-server` / `sqi-worker` to develop against | [go.dev/dl](https://go.dev/dl/) |

The Node and npm minimums are pinned in `.nvmrc` (repo root) and the `engines`
field of `web/package.json`. From the repo root:

```sh
nvm use            # selects the Node version from .nvmrc
cd web
npm ci             # install dependencies exactly as locked (run once, and after dependency changes)
```

---

## Local development workflow

The Vite dev server provides hot-module reload and proxies API traffic to a
local `sqi-server`, so UI changes appear on save while reading and writing
real data.

A complete loop runs three processes. Run each in its own terminal from the
repo root unless noted.

```sh
# Terminal 1 — sqi-server (SQLite + embedded NATS, defaults to :8080)
make run
# or, after `make build`: ./bin/sqi-server serve

# Terminal 2 — a worker, so submitted jobs run.
# On a LAN it finds the server via mDNS; point it explicitly with the NATS URL
# if discovery is off or the server is elsewhere.
SQI_WORKER_NATS_URL=nats://127.0.0.1:4222 ./bin/sqi-worker start
# (build it first with `make build` if needed)

# Terminal 3 — the Vite dev server (from web/)
cd web && npm run dev
```

Open the URL Vite prints (default `http://localhost:5173`). The dashboard should
show live worker data; submitting a job from `/submit` runs it on the worker and
the job list updates in real time over WebSocket.

Most views need no worker: the server alone serves the job and worker lists and
the dashboard. Add a worker when you want jobs
to progress through `running` → `succeeded` and to exercise the live log viewer.

Quick checks while developing:

| Command (run in `web/`) | Purpose |
|---|---|
| `npm run dev` | Dev server with HMR + proxy |
| `npm run typecheck` | `tsc -b`, no emit — catch type errors early |
| `npm run lint` | ESLint (`--max-warnings 0`) |
| `npm run test:watch` | Vitest in watch mode |

Before considering a change done, run the full gate (matches CI):

```sh
npm run format:check && npm run typecheck && npm run lint && npm run test:coverage
```

The test scripts start Vitest through `scripts/vitest.mjs`, which loads it
from the canonical path of `web/`. On Windows, a bare `npx vitest` run from a
directory whose drive letter is lowercase (`c:\...`, as some editors' terminals
open) fails every test file with "Vitest failed to find the current suite", so
pass arguments through the npm scripts instead, e.g.
`npm test -- src/pages/WorkerList.test.tsx`.

---

## Proxy configuration

The dev server proxies API traffic to the server instead of calling its origin,
which avoids CORS and lets the relative `/api/...` paths the production bundle
uses work in development. The relevant block in `web/vite.config.ts`:

```ts
server: {
  proxy: {
    // Forward all /api requests (REST + WebSocket) to a local sqi-server.
    // ws: true enables WebSocket upgrade proxying, covering /api/v1/ws.
    '/api': {
      target: 'http://localhost:8080',
      changeOrigin: true,
      ws: true,
    },
  },
}
```

- Every request whose path starts with `/api` is forwarded to `target`.
- `ws: true` proxies the WebSocket upgrade, so the live-update connection at
  `/api/v1/ws` works through the dev server.
- If your server listens elsewhere (e.g. `SQI_HTTP_ADDR=127.0.0.1:9090`), change
  `target` to match.

Because the client code builds API URLs from `import.meta.env.VITE_API_BASE_URL`
(defaulting to `/` — see `src/api/client.ts`), production and development use the
same relative paths; only the proxy differs.

---

## Adding a new route

Routes are declared in [`web/src/routes.tsx`](https://github.com/uberware/sqi/blob/main/web/src/routes.tsx) using React
Router.

1. Create the page component under `src/pages/`, e.g. `Presets.tsx`, default-
   exporting a React component. Co-locate styles as `Presets.module.css` and a
   test as `Presets.test.tsx`.
2. Register it in `routes.tsx`:

   ```tsx
   import Presets from '@/pages/Presets'
   // …
   <Route path="/presets" element={<Presets />} />
   ```

   Keep the catch-all `<Route path="*" element={<NotFound />} />` last.

   The product management pages live at `/products` (list), `/products/new` and
   `/products/:name/edit` (the create/edit form), and `/products/:name` (read-only
   detail). Built-in products are read-only and offer "Duplicate to custom".

   The product submission flow uses three routes:

   | Route | Component | Description |
   |---|---|---|
   | `/submit` | `ProductPicker` | Product picker — lists all catalog products for the user to choose from |
   | `/submit/product/:name` | `ProductSubmit` | Product submission form — fetches parameters and renders a dynamic form |
   | `/submit/raw` | `Submit` | Raw OpenJD editor for direct template submission without the catalog |

   The preset library (under the Admin hub) uses two routes:

   | Route | Component | Description |
   |---|---|---|
   | `/presets` | `PresetLibrary` | Browse all presets from the index with per-preset status and a Refresh button |
   | `/presets/:name` | `PresetDetail` | Preview a preset's metadata and template (read-only); Install / Update / Reinstall button |

3. Surface it in navigation:
   - **Operational views** (dashboard, submit, jobs, workers) are top-level
     entries in `src/components/layout/Sidebar.tsx` — add a `<NavLink>` so the
     active link highlights based on the URL.
   - **Admin / management views** (farms, queues, usage pools, storage, compute
     locations, capacity groups, products, preset library, labels, server log,
     servers, users, API keys) are not in the sidebar; they live on the **Admin hub**
     (`/admin`, `src/pages/Admin.tsx`). Add an entry
     to its `ADMIN_LINKS` registry (`label`, `description`, `to`) and the card grid
     renders it. The sidebar's only management entry is **Admin** itself; the server
     log is its own route, `/server-log`.
     The sidebar's fixed set of top-level entries is the `PHASE1_NAV` array in
     `Sidebar.tsx` (Dashboard, Submit, Jobs, Workers, Admin); there are no
     disabled or "coming soon" placeholder entries.

Use the `@/` path alias (configured in both `vite.config.ts` and
`tsconfig.app.json`) for imports instead of relative `../../` paths.

### Product parameter widgets (`selectWidget`, `ProductParamField`)

`ProductSubmit`'s form is generated from a product's parameters
(`GET /products/{name}/parameters`), not hand-coded per product.
`web/src/lib/productForm.ts`'s `selectWidget(p: ProductParameter): Widget`
picks the input for one parameter — an explicit `user_interface.control`
first, else a fallback by declared `type` — and `ProductParamField`
(`web/src/components/ProductParamField.tsx`) renders whichever `Widget` comes
back:

| Widget | Rendered as |
|---|---|
| `text` | `<input type="text">` |
| `textarea` | `<textarea>` |
| `select` | `<select>`, options from `allowed_values` |
| `checkbox` | `<input type="checkbox">` |
| `number` | `<input type="number">` |
| `hidden` | nothing — `ProductParamField` returns `null` |
| `list` | `ListParamField` (`web/src/components/ListParamField.tsx`) — one row per element, with Add item / Remove buttons |

`list` is selected by any of RFC 0007's six `*_LIST` `userInterface`
controls — `LINE_EDIT_LIST`, `SPIN_BOX_LIST`, `CHECK_BOX_LIST`, and the three
`CHOOSE_*_LIST` file-picker controls, which map to the row editor rather than
a file dialog because the web UI has no file-picker widget, as with their
scalar `CHOOSE_*` counterparts (plain text) — or, absent an explicit control,
by a bare `LIST[STRING]` / `LIST[PATH]` / `LIST[INT]` / `LIST[FLOAT]` /
`LIST[BOOL]` type. `LIST[LIST[INT]]` is excluded from that
type-based fallback: RFC 0007 gives it no
control but `HIDDEN` and describes its use case as programmatic, so it falls
through to a raw JSON text field instead of a doubly-nested row editor.
`ListParamField` falls back to that same raw-JSON field whenever the incoming
value doesn't parse as a JSON array (a malformed stored default, say), so a
bad value never blocks the form from rendering.

The row editor's serialisation must match `internal/openjd/paramjson.go`'s
canonical JSON form on element type. `ListParamField` encodes with plain
`JSON.stringify` (no inserted whitespace, each element as its own JSON type:
number, boolean, or string), because the server decodes a submitted list value
with `encoding/json` and checks each element's JSON type against the
parameter's declared element type: a number must arrive as a JSON number, not a
string, and likewise for booleans. Byte equality is not required, since
`BindJobParameters` (`internal/openjd/bind.go`) stores a submitted value
verbatim and nothing compares it against the canonical default. The two
encoders agree on separators, string escaping (including `< > &`) and float
formatting; they differ only on U+2028/U+2029 and lone surrogates, which Go
escapes and the editor never emits, and each side decodes the other's output
identically. Nothing mechanical keeps the two encoders in agreement: both
sides' tests assert the same literal strings, with Go's `TestEncodeListDefault` table
mirrored into the TypeScript suite for every element type the row editor
renders (strings, ints, floats, bools, paths, and the empty list; the table's
two `LIST[LIST[INT]]` rows are left out because that type falls to the
raw-JSON field — see above). If you touch either encoder, update both.

---

## Authentication (login route, `AuthProvider`, `useAuth`)

`GET /api/v1/auth/me` is the single signal that drives the whole app's
auth gating — there is no separate "is auth enabled?" flag on the client.
`AuthProvider` (`src/auth/context.tsx`) wraps the app and calls it via the
`useAuthMe` query hook, resolving to one of three `status` values:

- `'loading'` — the initial request hasn't resolved yet.
- `'authed'` — `/auth/me` returned `200`. This covers both a logged-in user
  and the anonymous superuser principal `/auth/me` returns when the server has
  `auth.enabled=false` (`kind: "anonymous"`), so the same client code serves
  both modes without a separate feature flag.
- `'anon'` — `/auth/me` returned `401` (no/invalid/expired session), or any
  other request error; a network failure or 5xx is treated as `'anon'` too,
  so the app never gets stuck rendering the shell against an unconfirmed
  identity.

`App.tsx` reads `useAuth().status` and renders `<Login />` in place of the
whole shell (sidebar, routes, WebSocket provider) whenever status is `'anon'`,
and a loading placeholder for `'loading'`. There is no `/login` entry in
`routes.tsx`: the login screen replaces the app root rather than being a routed
page, so it renders whatever URL the user was on.

`src/pages/Login.tsx` submits `POST /auth/login` via the `useLogin` mutation
and, on success, calls `refresh()` from `useAuth()` (which invalidates the
`auth.me` query) to let `AuthProvider` re-resolve and flip the app back to the
shell. A global handler in `src/api/queryClient.ts` also invalidates `auth.me`
whenever any query gets a `401`, so an expired or revoked session anywhere in
the app returns the user to the login screen.

The web UI stores no token. There is no localStorage, sessionStorage, or
in-memory token cache: the session is an `HttpOnly` cookie the browser attaches
automatically and JavaScript cannot read, so a script injected into the page
cannot read or copy the credential. Every request goes through `apiFetch` (`src/api/client.ts`),
which sets `credentials: 'include'` so the cookie rides along on same-origin
requests without any client-side bookkeeping.

---

## Role gating (`can`, `RequireRole`, nav/card filtering)

The web UI mirrors the server's role→permission matrix
(`docs/auth.md#roles--permissions`) so nav items, Admin-hub cards, and route
access all agree with what the server allows.

`can(principal, perm)` (`src/auth/policy.ts`) is the single source of truth
on the client: a `GRANTS` map from role → the set of `Permission` strings it
holds, kept in lockstep with the Go grants map
(`internal/auth/policy/policy.go`) and the matrix in `docs/auth.md`. It
returns `true` whenever `principal.kind === 'anonymous'` — the principal
`/auth/me` returns when the server has `auth.enabled=false` — so an auth-off
deployment never hides anything, and `false` for a `null` principal (identity
not yet resolved).

`<RequireRole permission="…">` (`src/components/RequireRole.tsx`) is a route
guard: it renders `children` if `can(principal, permission)`, otherwise a
"Not authorized" page instead of a failing fetch. Wrap any
admin/operator-only route in `routes.tsx` with it (see the `infra.manage`-,
`users.manage`-, and `jobs.write`-gated routes there) so deep-linking to a
page a role can't use degrades cleanly.

Nav and card registries filter the same way: `Sidebar.tsx`'s `PHASE1_NAV`
entries carry an optional `permission`, and `visibleNavItems` drops any item
`can()` denies; `Admin.tsx`'s `ADMIN_LINKS` entries each carry a required
`permission`, and the card grid is `ADMIN_LINKS.filter((link) =>
can(principal, link.permission))`. A control that mutates state (a Delete
button, a create form) should be hidden or disabled with the same `can()`
check as well as the route guard: the guard stops navigation, and `can()` stops
the control from rendering.

Prefer gating on a permission from `principal.permissions` (via `can()`) rather
than on a role name. The server computes permissions from the policy matrix, so
an externally-mapped role from LDAP/OIDC needs no client change.

---

## Adding a new API query hook

The REST layer lives in `web/src/api/`. A read endpoint is added in three steps:
the wire type, a raw fetch function, and a TanStack Query hook.

1. **Type the response** in `src/api/types.ts`, matching the server's JSON wire
   format (verify against `GET /api/v1/openapi.yaml`):

   ```ts
   /** Wire shape returned by GET /api/v1/presets. */
   export interface Preset {
     id: string
     name: string
     // …
   }
   ```

2. **Add a raw fetch function** and a query-key entry in `src/api/queries.ts`.
   The key factory enables prefix-based invalidation:

   ```ts
   export const queryKeys = {
     // …
     presets: { all: ['presets'] as const },
   }

   export function fetchListPresets(): Promise<ListResponse<Preset>> {
     return apiFetch('/presets')
   }
   ```

   `apiFetch<T>` (in `src/api/client.ts`) sets the JSON headers, prefixes
   `/api/v1`, and throws a typed `ApiError` on non-2xx responses.

3. **Wrap it in a `useQuery` hook**:

   ```ts
   /** List all presets. */
   export function useListPresets() {
     return useQuery({
       queryKey: queryKeys.presets.all,
       queryFn: fetchListPresets,
     })
   }
   ```

For a write endpoint, add a `useMutation` hook in `src/api/mutations.ts` that
calls `apiFetch` with the appropriate method and invalidates the affected query
keys in `onSuccess` (see `useCancelJob` / `useRetryJob` / `useSubmitJob` for the pattern). Add
unit tests next to the code, mirroring `client.test.ts`, `queries.test.ts`, and
`mutations.test.tsx`.

---

## Adding a WebSocket subscription

Live updates flow over a single WebSocket managed by `src/ws/`. To react to push
messages in a component:

1. Confirm (or add) a typed payload in `src/ws/events.ts` with a matching type
   guard (such as `isJobEvent`, `isTaskEvent`, `isWorkerEvent`).
2. Subscribe with the `useWebSocket(subject, handler)` hook from
   `src/ws/context.tsx`. It subscribes on mount and unsubscribes automatically
   on unmount (or when `subject` changes), and stabilises the handler so inline
   arrow functions are safe:

   ```tsx
   useWebSocket('workers', (payload) => {
     if (isWorkerEvent(payload)) {
       // update local state / patch the query cache in place
     }
   })
   ```

Subjects mirror the server's hub (e.g. `jobs`, `jobs/{jobId}/tasks`, `workers`,
`tasks/{taskId}/logs`). The provider lives at the app root
(`WebSocketProvider` in `main.tsx`), and `ConnectionStatusBadge` surfaces the
connection state in the sidebar so operators can tell whether live updates are
flowing.

One subject is handled centrally rather than in each view. `WebSocketProvider`
subscribes to `labels` for as long as it is mounted, live (`subscribe(subject,
handler, { live: true })` replays none of the subject's buffered pushes, since
the provider refetches on reconnect anyway), and on each push (a label
created, changed or deleted, or a product's default labels set) refetches the
labels, jobs and products once, through `invalidateLabelled`, since any view
may show a label. The Labels admin page also subscribes to `jobs`, to refetch
the label usage counts when a job's labels change (`change: "labels"`).

Pushes can be missed, and the provider covers both ways: after a reconnect, and
after an `overflow` frame (the server dropped pushes for a subject because this
connection fell behind), it invalidates every query, so whatever is on screen
is refetched. The overflows of one burst cost one refetch
(`OVERFLOW_REFRESH_DELAY_MS`). A handler therefore only needs to react to the
pushes it understands; it does not need to refetch on unrelated pushes to cover
for a dropped one. That refetch repairs only what lives in the query cache. A
component that appends pushes to state of its own has to catch up itself:

- `useMissedPushes(subject, onMissed)` (`src/ws/context.tsx`) calls back on an
  overflow of `subject` and after a reconnect. `LogViewer` uses it to read the
  stored chunks past its cursor, page by page, and puts each in the server's
  order in place of the live copy. While earlier pages are still unloaded it
  leaves that to **Load more**. Chunks match on `(attempt_id, seq_num)`, since a
  push carries no `nats_seq`.
- `DiagnosticsPanel` needs no callback: its query is one the provider refetches,
  and it then shows only the live records newer than the newest one returned.

A resubscribe after a reconnect also replays the pushes the server still holds
(except on a live subscription), so a component that keeps pushes must ignore
one it already shows.

`JobList` exposes per-row and bulk retry affordances: each row for a job with
`failed` or `canceled` tasks shows a **Retry** button (backed by `POST
/api/v1/jobs/{id}/retry` via the `useRetryJob` mutation); the bulk toolbar
shows a **Retry M** button when retryable jobs are selected alongside (or
instead of) cancelable ones. The select-all header includes retryable jobs in
its scope.

The bulk toolbar also offers **Pause M** (selected `pending`, `running` or `blocked` jobs)
and **Resume M** (selected `paused` jobs), backed by `PATCH /api/v1/jobs/{id}`
with `{ "action": "pause" }` or `{ "action": "resume" }`. The statuses each job
action applies to live in `src/lib/jobStatus.ts`, as `canPauseJob`,
`canResumeJob`, `canCancelJob` and `canRetryJob`; the pause and resume sets
mirror `resolveAction` in `internal/api/jobs.go`. `useJobActions`
(`src/api/mutations.ts`) returns each action's mutation keyed by its verb.
`JobList` rows and the `JobDetail` action bar both use these, so the two pages
offer the same actions in the same states.

Per-row and bulk actions on `JobList` and `WorkerList`, and the job actions on
`JobDetail`, run through the `useActionRunner` hook
(`src/hooks/useActionRunner.ts`). It runs the action for each item in turn,
tracks which items are busy, and keeps one failure message per action, such as
"Cancel failed for 2 of 5 jobs: …", that a later success in the same batch
cannot clear. Do not drive an action's error banner from a mutation's
`isError`: the next success resets it and hides the failure. Use the hook for
any new page with item actions.

The `jobs` subject carries a synthetic `status: "removed"` event when a job is
hard-deleted — either by a per-row or bulk **Delete** action in `JobList`, or
automatically by the server's retention sweep. `JobList` handles this by
removing the row from the displayed list immediately on receipt. Bulk delete
shows a confirmation dialog before issuing the requests. When adding components
that display job data from the `jobs` subject, handle the `removed` status to
avoid stale rows lingering in the UI.

A `jobs` event with a `change` field is not a status change: the server sends
`change: "estimate"` when a job's estimate is edited, so other open pages
refresh their remaining-time figures, and `change: "note"` when its note is
edited. Its `status` is only the status the server read while handling the edit
and may already be stale, so `JobList` and `JobDetail` refetch on any event
carrying `change` rather than apply it. Handle it the same way in new
components.

`JobDetail` also surfaces *why* tasks failed: a job-level failure banner
(built from the `JobDetail.failure_summary` field, which is omitted while no
task has failed) above the task list, and a per-task reason string next to
each failed row's status (`Task.failure_reason`). Neither needs a dedicated
WebSocket message type — both are ordinary REST fields on the existing
job/task responses, refreshed the same way the rest of the page is: `JobDetail`
invalidates the job-detail and task-list queries on `jobs` and
`jobs/{jobId}/tasks` WebSocket events, so the banner and reason strings update
live. See
[`docs/observability.md`](observability.md#why-did-my-task-fail) for what the
reason strings mean and where the underlying data comes from.

Each task row is also independently expandable to a full **attempt
timeline**: a disclosure button toggles a detail row rendering every attempt
(number, status, worker, exit code, the per-attempt message, and
started→ended duration) via `GET /api/v1/tasks/{id}/attempts`. Unlike the
failure banner and reason string above, this data is fetched lazily: the
`useTaskAttempts(id)` hook (`src/api/queries.ts`) is mounted only in an
expanded row, so collapsed rows issue no request. The `jobs/{jobId}/tasks`
WebSocket handler invalidates `queryKeys.tasks.attempts(payload.task_id)` on
every task event; TanStack Query refetches an invalidated query only while it
has an active (expanded) observer, so an open timeline stays live and a
collapsed one refetches on next expand. An operator can see why a specific
attempt failed even for a task mid-retry, whose task-level `failure_reason`
has been cleared — see
[Attempt history](architecture.md#5-status-ingestion) in the architecture doc.

---

## TypeScript conventions

- **Strict everywhere.** `tsconfig` enables `strict`, `noUncheckedIndexedAccess`,
  and `exactOptionalPropertyTypes`. Index access yields `T | undefined`; handle
  it rather than asserting. Optional properties are not implicitly `undefined`-
  assignable; model absent fields with `?`.
- **No `any`.** Parse unknown input (e.g. WebSocket payloads) as `unknown` and
  narrow with type guards, as `src/ws/events.ts` does.
- **Path alias.** Import with `@/` (→ `src/`), not relative `../../` chains.
- **Wire types are the contract.** Keep `src/api/types.ts` and `src/ws/types.ts`
  aligned with the OpenAPI spec and the server's wire structs; the spec is
  authoritative when they diverge.
- **Functional components and hooks** only; styles via CSS Modules
  (`*.module.css`) co-located with the component.
- **JSDoc on public API.** Exported functions and types in `src/api/` and
  `src/ws/` carry JSDoc so editors surface descriptions without a round-trip to
  the OpenAPI spec.

See the project [`CONTRIBUTING.md`](contributing.md) "Web UI contributions"
section for the component testing approach and styling conventions, and
[`web-accessibility.md`](web-accessibility.md) for the accessibility baseline.
