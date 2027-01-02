# lambe local state API — wire contract v1

This document specifies version 1 of lambe's local HTTP state API: the
loopback surface a running daemon serves so operator apps — the SwiftUI
dashboard, scripts, future clients — can read supervised state without
touching the tracker, the live projection file, or any Go code. A client can
be implemented from this document plus the committed fixtures in
[`testdata/contract/v1/`](../../testdata/contract/v1/) alone.

The fixtures are generated and pinned by
[`internal/httpstate/contract_test.go`](../../internal/httpstate/contract_test.go):
any DTO drift fails CI, and the Swift tests decode the same files.

## Overview

- The surface is **opt-in**: with `stateapi.enable` unset or false the daemon
  serves nothing — no listener, no discovery file. Enabling it is an operator
  decision (see [Configuration](#configuration)).
- The listener binds a **loopback address only**. `stateapi.addr` defaults to
  `127.0.0.1:0` (ephemeral port); configuration validation accepts only the
  exact literal `127.0.0.1` in `host:port` form — `localhost`, `[::1]`, other
  `127.x.x.x` addresses, and a missing port are all rejected. There is no
  TLS: the surface is for same-machine, same-user clients.
- Every response — success and error — is a single JSON document with
  `Content-Type: application/json`, UTF-8, HTML characters unescaped, and a
  trailing newline. The wire encoding is not indented; the committed fixtures
  are indented for review.
- Every response carries a `daemon` identity block and a `schema_version`.
- Every list-valued field is decoded defensively by clients: JSON `null` and
  `[]` are equivalent for every list in this contract. (`/api/v1/state`
  serializes empty sections as `null`; `/api/v1/queue` and `/api/v1/history`
  serialize empty lists as `[]`. Clients must accept both everywhere.)
- Timestamps are RFC 3339 in UTC (`2026-11-19T12:00:00Z`). Human age strings
  (`last_event_age`) always have an RFC 3339 machine counterpart
  (`last_event_at`).

## Configuration

| Key | Default | Meaning |
| --- | --- | --- |
| `stateapi.enable` | `false` | Serve the API on loopback. Off means nothing listens. |
| `stateapi.actions` | `false` | Also allow `POST /api/v1/actions`. Reads do not need it. |
| `stateapi.addr` | `127.0.0.1:0` | Host:port to bind; port `0` selects an ephemeral port. The host must be the exact literal `127.0.0.1` — `localhost`, `[::1]`, and other 127.x.x.x addresses are rejected. |

Environment overrides follow the documented flattening rule:
`LAMBE_STATEAPI_ENABLE` and `LAMBE_STATEAPI_ADDR`.

## Discovery

An enabled daemon publishes a per-instance descriptor after it acquires its
instance lock, and removes it during shutdown before the lock is released.

### Descriptor file

- Path: `<state-dir>/live/stateapi-<instance>.json`
- `<instance>` is the daemon's instance name — the instance lock name without
  its `.lock` suffix (form `lambe-<hex>`). The name embeds a hash of the
  configured tracker paths. **Clients must never reconstruct this name**;
  they enumerate the directory instead (below).
- Mode `0600` inside the `0700` `live` directory: the file carries the bearer
  token, so it is readable only by the daemon's user.
- Written atomically (temp file + rename): a reader never sees partial
  content. A descriptor may be briefly absent during daemon startup, and a
  file left by a crashed daemon may name a dead process — both are normal
  discovery outcomes, not errors.
- Clients never delete descriptors; the owning daemon removes its own file.
- A daemon that supervises [many stores](../OPERATIONS.md#many-stores) writes
  one descriptor per open store. They share `addr` and `pid` but each has its
  own `instance` and `bearer_token`, and the token selects the store a request
  is about. Clients need no special handling: treat each descriptor as a
  separate daemon. There is no combined endpoint, but an
  [action](#post-apiv1actions) can name another store in its `store` field.

### Descriptor schema (version 1)

The descriptor schema version is independent of the HTTP wire schema.
Example (committed as [`descriptor.json`](../../testdata/contract/v1/descriptor.json)):

```json
{
  "schema_version": 1,
  "instance": "lambe-1a2b3c4d5e6f",
  "addr": "127.0.0.1:53412",
  "bearer_token": "descriptor-fixture-token-not-a-secret",
  "pid": 4242,
  "identity": "darwin:boot:1:2",
  "version": "v0.9.0",
  "config_path": "/Users/operator/lambe/lambe.yaml",
  "started_at": "2026-11-19T11:30:00Z"
}
```

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Descriptor schema version. Skip entries with an unknown value. |
| `instance` | string | always | Instance name, as in the file name. |
| `store` | string | optional | Name of the store in a daemon that supervises several; absent otherwise. |
| `addr` | string | always | Bound `host:port` the API answers on. |
| `bearer_token` | string | always | Bearer token for every route (below). Secret: never log or embed it. |
| `pid` | number | always | Daemon process id. |
| `identity` | string | optional | Process-incarnation identity; absent when the platform cannot provide one. |
| `version` | string | always | Daemon build version. |
| `config_path` | string | optional | Configuration file the daemon loaded; absent when it ran without one. |
| `started_at` | string | always | Daemon start time, RFC 3339 UTC. |

### The `state-dir` command

`lambe state-dir [-json]` prints where discovery happens, so a client need not
re-derive the default or guess at an override:

```json
{
  "state_dir": "/Users/operator/.local/state/lambe",
  "source": "default",
  "exists": true,
  "live_dir": "/Users/operator/.local/state/lambe/live",
  "descriptors": [
    {
      "path": "/Users/operator/.local/state/lambe/live/stateapi-lambe-1a2b3c4d5e6f.json",
      "instance": "lambe-1a2b3c4d5e6f",
      "addr": "127.0.0.1:53412",
      "pid": 4242,
      "version": "v0.9.0",
      "config_path": "/Users/operator/lambe/lambe.yaml",
      "started_at": "2026-11-19T11:30:00Z"
    }
  ]
}
```

- `source` is `env` when `LAMBE_STATE_DIR` chose the directory, else `default`.
  The command reads the environment of the process that runs it, so run it with
  the environment you would give the daemon.
- `exists: false` with `descriptors: []` is a normal answer (no daemon has used
  the directory); the command never creates it. `descriptors` is `[]`, not
  `null`.
- Descriptors are filtered like discovery step 3-4 below: stale, malformed, or
  non-loopback entries are omitted. **The bearer token is never printed**; read
  the descriptor file named by `path` to get it, under the client duties.
- Exit codes: 0 ok, 2 usage. This command is additive and does not change the
  wire contract or `api_version`.

### Discovery algorithm

1. Enumerate `stateapi-*.json` in `<state-dir>/live/`. Never rebuild the
   instance name or any hash from configuration.
2. Read each candidate with a bounded timeout and a small retry (a descriptor
   can appear while you are enumerating, and a daemon may be restarting).
   Skip unreadable or malformed files.
3. Skip stale entries: a process whose `pid` no longer exists, or whose
   process identity does not match the descriptor's `identity`. Pids are
   recyclable; the identity check is what distinguishes a restart from an
   impostor.
4. Skip entries whose `addr` host is not literally `127.0.0.1` before ever
   reading the token out of the file (see [Authentication](#authentication)).
5. Select the entry whose `instance` (or `config_path`) matches the daemon
   you mean to talk to. Multiple daemons under one state directory publish
   multiple files — a merged document never exists.
6. On repeated connection failure, re-enumerate: a launchd/systemd restart
   produces a new pid, a new ephemeral port, and a new per-start token.

## Authentication

- **Every route requires the bearer token — including `POST /api/v1/refresh`.**
  Send `Authorization: Bearer <token>` on all requests.
- The token is a fresh random value per daemon start (32 bytes from
  `crypto/rand`, base64url-encoded). It is delivered only in the 0600
  descriptor — never in logs, configuration summaries, or error strings.
- A missing or wrong token is answered with the same 401 envelope on every
  route; the two cases are indistinguishable by design. 401 responses carry
  `WWW-Authenticate: Bearer realm="lambe-stateapi"`.
- A request whose `Host` header does not name the bound loopback host is
  rejected with 403 `bad_host` before any handler runs, even with a valid
  token. (The port on the Host header is ignored; the host must match.)
- No `Access-Control-*` header is ever emitted, on any response, including
  OPTIONS. The surface serves same-origin loopback clients only.
- Token comparison is constant time (`crypto/subtle`) server-side.

### Client duties (non-negotiable hardening)

1. Validate that the descriptor's `addr` host is literally `127.0.0.1`
   **before** attaching the token to any request.
2. Never follow redirects: a 3xx response is an error, not a hop.
3. Never disclose the token — not in logs, not in error values, not in
   user-facing diagnostics.
4. Use bounded request timeouts; fail fast rather than hanging.

## Routes

| Method | Path | Response DTO | Success status |
| --- | --- | --- | --- |
| GET | `/api/v1/state` | `SnapshotResponse` | 200 |
| GET | `/api/v1/status` | `StatusResponse` | 200 |
| GET | `/api/v1/queue` | `QueueResponse` | 200 |
| GET | `/api/v1/history` | `HistoryResponse` | 200 |
| GET | `/api/v1/config` | `ConfigResponse` | 200 |
| GET | `/api/v1/claims` | `ClaimsResponse` | 200 |
| GET | `/api/v1/quota` (`?spend=1` adds spend) | `QuotaResponse` | 200 |
| GET | `/api/v1/{issue}` | `IssueResponse` | 200 |
| POST | `/api/v1/refresh` | `RefreshResponse` | 202 |
| POST | `/api/v1/enqueue` | `EnqueueResponse` | 200 |
| POST | `/api/v1/actions` | `ActionResponse` | 200 |
| POST | `/api/v1/claims/release` | `ClaimReleaseResponse` | 200 |
| POST | `/api/v1/runs/spawn` | `RunSpawnResponse` | 202 |
| POST | `/api/v1/runs/cancel` | `RunCancelResponse` | 200 |
| POST | `/mcp` | MCP JSON-RPC 2.0 (Streamable HTTP) | 200 |

The bearer token grants access to all routes, including mutating POST actions
and `/mcp`. Read-only clients should restrict requests to GET. Use GET to poll
for changes.

### Route precedence

The literal path names `state`, `status`, `queue`, `history`, `config`,
`actions`, `claims`, `quota`, `refresh`, and `enqueue` under `/api/v1/` are **reserved**: they
match their own routes before the `/api/v1/{issue}` wildcard. An issue whose
identifier collides with a reserved name — `state` or `config`, for example —
is shadowed: `GET /api/v1/state` always returns the snapshot, never that
issue's detail. This is pinned by test.

Multi-segment POST endpoints `/api/v1/claims/release`, `/api/v1/runs/spawn`,
and `/api/v1/runs/cancel` accept POST only; other methods on those exact paths
answer 405 with `Allow: POST`. Every wrong method on a known endpoint answers
405 with the error envelope and an `Allow` header naming the accepted methods
(`GET /api/v1/refresh`, `POST` on any GET route, and `PUT`, `PATCH` or `DELETE`
anywhere included). Every unmatched request answers 404 with the error envelope
— never the net/http plaintext page. The two 404 shapes differ by source: a
single-segment identifier under `/api/v1/` that names no issue reaches the
wildcard and answers `unknown issue "<id>"`; paths that match no route at all
— an empty identifier (`/api/v1/`), or an unknown multi-segment path such as
`/api/v1/a/b` — answer the catch-all `unknown route`.

### `POST /api/v1/refresh` is a mutating operator action

The route is **not** an advisory refresh hint. An accepted request (202) asks
the daemon to run one full supervision cycle in the background: hub pull →
supervisor tick → flush queued writes → **hub push** → report refresh. That
cycle can write to the hub — heartbeats, status writes, gate bookkeeping.

Guidance:

- Dashboards and other read-only clients must never call it. Their refresh is
  GET-only (manual or on a poll cadence); the daemon refreshes its own
  projections on its tick.
- Overlapping refresh requests collapse into one in-flight cycle, and the
  response returns immediately with HTTP 202, `accepted: true`, and
  either `queued: true` or `coalesced: true`. Regular polling continues.
- Any future client that treats refresh as an operator action needs an
  explicit human decision to ship it — it is a write path, not a read
  optimization.

## DTO reference

Rules that apply to every DTO:

- **Absent means unknown.** Optional fields use JSON `omitempty`: the server
  omits a field when its value is genuinely unknown, never as an empty-string
  placeholder. Clients must treat *absent* as "unknown" — not as `""`, `0`,
  or any other meaningful value — and *present* as known, even when the value
  is empty text.
- Unknown fields must be ignored by clients (see
  [Evolution](#versioning-and-evolution)).
- The `daemon` block is identical across concurrent responses from one daemon
  life; a change in `pid` or `identity` means the daemon restarted.

### `DaemonDTO`

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `pid` | number | always | Serving process id. |
| `identity` | string | optional | Process incarnation; absent when the platform cannot provide one. |
| `machine` | string | optional | Configured dispatch identity. |
| `version` | string | optional | Daemon build version. |
| `config_path` | string | optional | Configuration file loaded; absent when the daemon ran without one. |
| `actor` | string | optional | Tracker identity the daemon claims and heartbeats as (`lambe@<machine>` by default). Additive. |

### `SnapshotResponse` — `GET /api/v1/state`

The full supervised state. Fixture:
[`snapshot.json`](../../testdata/contract/v1/snapshot.json).

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `runs` | list | always, `null` when empty | Supervised runs in report order. |
| `deferred_until` | string | optional | When the supervisor deferred its next action, RFC 3339; absent when not deferred. |
| `wake_at` | string | optional | When the supervisor will wake to re-evaluate; absent when unset. |
| `needs_human` | list | always, `null` when empty | Items awaiting human attention. |
| `gate_rejections` | list | always, `null` when empty | Recent gate rejections, oldest first. |
| `runs_as_of` | string | optional | When the runs section was read (serve time on a live daemon). |
| `needs_human_as_of` | string | optional | When the needs-human section was last read from the tracker; absent before the first read. |
| `gate_rejections_as_of` | string | optional | When the gate-rejection section was last read; absent before the first read. |
| `tick_at` | string | optional | Loop heartbeat, RFC 3339: stamped at the start and end of every daemon cycle (read from the live projection). A value much older than a cycle (see `supervisor.tick_seconds`) on a live daemon means a wedged loop. Absent before the first cycle. Additive. |
| `stall_after_seconds` | number | optional | The stall threshold (`supervisor.stall_after`) behind every run's `stalled` flag. Additive. |
| `codex_totals` | object | optional | `UsageTotalsDTO`: usage summed over every agent since the daemon started. The name is Symphony's (§13.7); it covers any harness that reports usage (`codex-app-server`, `claude`, `agy`). Absent from `lambe status -json`. Additive. |
| `rate_limits` | object | optional | `RateLimitsDTO`: the latest rate-limit report from any agent, whichever bucket it names. Absent until an agent sends one; only `codex-app-server` does. Additive. |

`UsageTotalsDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `input_tokens`, `output_tokens`, `total_tokens` | number | always | Token sums. Agents repeat cumulative totals; the daemon counts only the growth. `total_tokens` is the agents' own total and can include cached tokens. |
| `seconds_running` | number | always | Seconds agents spent on turns, open turns included. |

`RateLimitsDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `id`, `name` | string | optional | Provider bucket. |
| `reached_type` | string | optional | The provider's reason that a limit was reached. |
| `primary`, `secondary` | object | optional | One window each: `used_percent` (number, always), `window_seconds` (number, optional) and `resets_at` (RFC 3339, optional). |

`RunDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `issue` | string | always | Issue identifier the run works on. |
| `identifier` | string | optional | The tracker's display identifier when it differs from `issue`, as with a Symphony command tracker. Additive. |
| `session` | string | optional | Harness session; absent when none. |
| `attempt` | number | always | Attempt number, starting at 1. |
| `state` | string | always | Coarse state (see [Vocabularies](#state-and-phase-vocabularies)). |
| `last_event_age` | string | always | Human age of the last observed event (`"30s"`, `"n/a"` when none observed). |
| `last_event_at` | string | optional | RFC 3339 counterpart of `last_event_age`; absent when no event observed. |
| `phase` | string | optional | Operator-facing phase; absent when not yet observed. |
| `workflow` | string | optional | Named workflow the run executes. Additive. |
| `machine` | string | optional | Configured machine of the daemon that owns the run. Additive. |
| `actor` | string | optional | Tracker actor of the daemon that owns the run. Additive. |
| `last_activity_at` | string | optional | RFC 3339 time of the last agent event of any kind (tool, message, diagnostic); absent when none seen. Unlike `last_event_at`, supervisor bookkeeping never moves it. Additive. |
| `stalled` | boolean | always | Server-computed: `state` is `running`, the phase is not `stopped: ...`, and the freshest of `last_activity_at` and `last_event_at` is older than `stall_after_seconds`. Deferred and finished runs are never stalled. Clients should render this instead of re-deriving a threshold. Additive. |

`NeedsHumanDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `issue` | string | always | Issue identifier. |
| `title` | string | optional | Issue title. Additive. |
| `reason` | string | always | Why a human is needed: the escalation's recorded reason, or the last gate output summary when no recorded reason exists. Never a placeholder. |
| `detail` | string | optional | Human-readable explanation. |
| `since` | string | optional | When the item was raised, RFC 3339; absent when the record carries no time. |
| `findings` | list | optional | Structured review-gate findings (`ReviewFindingDTO`) stored for the task when a review cycle cap parked it; absent (omitted) for non-review escalations. Additive. |

`ReviewFindingDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `severity` | string | optional | Reviewer-supplied severity label. |
| `file` | string | optional | Repository-relative path the finding concerns. |
| `line` | number | optional | 1-based line in `file`; absent when not line-specific. |
| `message` | string | optional | Actionable problem statement. |
| `suggestion` | string | optional | Reviewer's proposed fix. |

`GateRejectionDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `issue` | string | always | Issue identifier. |
| `gate` | string | optional | Gate kind (`"gh:pr"`, `"shell"`, …) — present only when the source record carries it. Absent means unknown; it is never guessed. |
| `reason` | string | always | Rejection reason. |
| `at` | string | optional | When the rejection was observed, RFC 3339; absent when the record carries no time. |

### `IssueResponse` — `GET /api/v1/{issue}`

One issue's live detail. Fixture:
[`issue.json`](../../testdata/contract/v1/issue.json). The path names the issue
by `issue` or by its display `identifier`; an exact `issue` match wins, then a
live run, then the latest one. Unknown identifiers answer 404 `not_found`.

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `issue` | string | always | The issue described. It equals the requested segment unless that was a display `identifier`. |
| `identifier` | string | optional | As in `RunDTO`. Additive. |
| `state` | string | always | Coarse state. |
| `attempt` | number | always | Current attempt number. |
| `session` | string | optional | Active harness session. |
| `last_event_age` | string | always | As in `RunDTO`. |
| `last_event_at` | string | optional | RFC 3339 counterpart. |
| `summary` | string | optional | Short human-readable status. |
| `phase` | string | optional | Operator phase; absent when not observed. |
| `turn` | number | optional | Current conversation turn within the attempt; absent when 0. |
| `thread` | string | optional | Harness conversation the run continues. |
| `workspace` | string | optional | Run's working directory. |
| `workflow` | string | optional | Named workflow the run executes. |
| `wake_at` | string | optional | When a deferred run wakes; absent unless deferred. |
| `last_gate` | string | optional | Bounded preview of the last gate output. |
| `tail` | string | optional | At most 4 KiB of the run's most recent output, cut on a UTF-8 boundary. Full output lives in artifacts, never here. |
| `tail_truncated` | boolean | optional | `true` when the tail was cut at the bound; absent (false) otherwise. |
| `machine`, `actor` | string | optional | Owning daemon's machine and tracker actor. Additive. |
| `last_activity_at` | string | optional | As in `RunDTO`. Additive. |
| `stalled` | boolean | always | As in `RunDTO`. Additive. |
| `stall_after_seconds` | number | optional | Threshold behind `stalled`. Additive. |

There is deliberately no `log_path`: Lambe keeps no per-issue log file (agent
output is in `tail`, and `lambe logs -issue ID` reads the live projection).
A field will be added only once a real file exists.

### `QueueResponse` — `GET /api/v1/queue`

Readiness rows for every configured label. Fixture:
[`queue.json`](../../testdata/contract/v1/queue.json).

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `as_of` | string | optional | When the readiness projection was read from the tracker; absent before the first read. Rows are served from that cached read, never re-read per request. |
| `rows` | list | always, `[]` when empty | Ready rows first; blocked rows carry reason and blockers. |
| `status_counts` | object | omitted when unknown | Count of issues and pull requests on the board by displayed status name, including done and closed items. Draft items and Lambe attempt records are excluded; items with no status are counted as `No Status`. |

`QueueRowDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `id` | string | always | Issue identifier. |
| `title` | string | optional | Issue title. |
| `reason` | string | optional | Why the task is ready or blocked. |
| `blocked` | boolean | always | `true` when the task cannot be dispatched now. |
| `blockers` | list | optional | Blocking issues; absent when none. |

`QueueBlockerDTO`: `id` (string, always) and `title` (string, optional).

### `HistoryResponse` — `GET /api/v1/history`

Finished and archived attempts, grouped per issue. Fixture:
[`history.json`](../../testdata/contract/v1/history.json).

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `as_of` | string | optional | When the merge was built. |
| `runs` | list | always, `[]` when empty | One row per issue, newest first, bounded at **100** entries. |

Semantics:

- **Ordering:** newest first by the row's `updated_at`.
- **Bound:** at most 100 rows (issues); older history lives in the tracker, not
  here.
- **Grouping:** one row per issue. The row's own fields (`phase`, `attempt`,
  `outcome`, ...) describe the issue's **latest attempt**: the highest attempt
  number, where a restart-`interrupted` (or phase-less) record never shadows a
  real outcome recorded for the same attempt number. The `attempts` list
  carries every known attempt, one entry per attempt number, newest first,
  headline included. Clients that predate grouping keep working: the row
  fields they read are unchanged, there are simply fewer rows.
- **Merge:** terminal rows still in the live projection (phase `stopped: …`),
  attempts archived across daemon restarts (phase `interrupted`), and
  terminal registry rows that never got a projection record (coarse `state`
  and `outcome`, no phase) are merged and deduplicated per `issue`+`attempt`,
  then grouped per issue.
  A daemon restart preserves history; it does not reset it.

`HistoryRunDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `issue` | string | always | Issue identifier. |
| `title` | string | optional | Issue title, when the projection carried it. |
| `phase` | string | optional | Operator phase the attempt ended in (`"stopped: gate red"`, `"interrupted"`, …); absent for registry-terminal rows. |
| `state` | string | optional | Coarse state, when known. |
| `attempt` | number | always | Attempt number. |
| `outcome` | string | optional | How the run ended, when the record carries one. |
| `updated_at` | string | optional | When the latest attempt was last observed; the ordering key. |
| `attempt_count` | number | always | How many attempts of the issue are known (at least 1); additive. |
| `attempts` | list | optional | `HistoryAttemptDTO` entries, newest first, headline first; additive. Absent from sources that do not group. |

`HistoryAttemptDTO`: `attempt` (number, always), `phase`, `state`, `outcome`,
and `updated_at` (strings, optional, same meaning as on the row).

### `RefreshResponse` — `POST /api/v1/refresh`

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `accepted` | boolean | always | `true` — the request was accepted for processing. |
| `queued` | boolean | always | This request scheduled a refresh cycle. |
| `coalesced` | boolean | always | An existing refresh covers this request. |

### `POST /api/v1/enqueue`

Preview assignment of an existing open, unassigned, unblocked task to a
configured named workflow. Supply `{"issue":"proj-42","workflow":"Repo tasks"}`
with the state API bearer token. The response includes `schema_version`,
`issue`, `workflow`, `applied`, and `would_add_label`. Preview is the default.

To apply, include `"dry_run": false` and a single `Idempotency-Key` header
unique to the event. Lambe records a local receipt before changing the
tracker, verifies the workflow's completion gates, and uses the existing
dispatch cycle after adding the workflow label. The response includes
`receipt_id` and means the assignment was accepted. Worker start and
completion are reported through the state API.

Replaying the same key with the same issue and workflow on the same daemon
instance returns its original receipt, including after restart. Reusing the
key for a different assignment returns 409. Invalid requests return 400,
ineligible issues or workflows return 422, and an unavailable tracker or
ambiguous outcome returns 503. Retry an ambiguous response with the same key.
Receipts live under the daemon state directory and are retained for replay.

### `POST /api/v1/actions`

Add, retry or stop one existing task. Actions are a separate opt-in from the
API itself: unless `stateapi.actions` is true, previews and applies answer
`unsupported`. The format is `abacus.action.v1`, owned
by abacus; lambe's copies are
[`action-request.json`](../../testdata/contract/v1/action-request.json),
[`action-response.json`](../../testdata/contract/v1/action-response.json) and
[`action-error.json`](../../testdata/contract/v1/action-error.json).

```json
{"schema":"abacus.action.v1","action":"stop","issue":"proj-42","workflow":"",
 "reason":"wrong branch","dry_run":true,"expect_state":"in_progress","via":"abacus:tui@nzxt"}
```

`action`, `issue` and `schema` are required. `workflow` is required by `add`
and empty otherwise, `reason` belongs to `stop`, and `via` is a label for the
audit line, not an identity. `store` is for a daemon that supervises
[many stores](../OPERATIONS.md#many-stores):

| `store` | Acts on |
| --- | --- |
| absent or empty | The store the bearer token belongs to. |
| a tracker name | That store, with any store's token. A name the daemon does not supervise answers `not_found`. |
| `"*"` | The one store that has the task. If several have it, the answer is `bad_request` and the message names them. |

With `"*"` the daemon reads the task in every open store. If none has it the
answer is `not_found`, or `daemon_unavailable` when some store is not open and
might. An open store that cannot be read answers `tracker_unavailable`, because
it might have the same ID. Naming the store avoids both. A store that is not
open does not stop an action on a task another store has; an action on that
store itself answers `daemon_unavailable`.

| Action | Allowed from | Effect |
| --- | --- | --- |
| `add` | open, unassigned, unblocked, configured workflow | The rules of `POST /api/v1/enqueue`. |
| `retry` | needs-human, deferred, or blocked if lambe parked it | Return to open, clear the assignee and the park and defer records, zero the gate-error, gate-deferral and review-cycle counters, and dispatch with the same attempt number. |
| `stop` | open with a workflow label, or in progress and claimed by this daemon | Park as needs-human. A running agent is canceled on the next tick and its workspace is kept. A gate already settling finishes first. |

**Preview** is the default: with `dry_run` absent or true the daemon runs every
check and answers `effects`, `state_before` and `state_after`, writing nothing.
Pass `state_before` back as `expect_state` so a stale preview fails with
`state_changed`.

**Apply** with `"dry_run": false` and a single `Idempotency-Key` header. A
receipt is saved under the state directory before the tracker write. The same
key with the same action, issue and workflow returns the original result with
`replayed: true`, also after a restart; anything else returns
`idempotency_conflict`. Each store remembers its own keys; a key sent with
`"*"` goes to the store that already used it. `stop` answers once the park is
written; the next read confirms the run stopped. A `retry` right after a `stop`
answers `not_retryable` until the agent has exited.

The response has `schema`, `action`, `issue`, `instance`, `machine`,
`dry_run`, `applied`, `replayed`, `state_before`, `state_after`, `effects`,
`receipt_id` (when applied) and `at`, and `store` from a daemon that
supervises several. Errors are
`{"schema", "error", "message", "outcome"}`, where `outcome` is `not_applied`
or `unknown`; `unknown_workflow` adds `workflows`.

| `error` | HTTP |
| --- | --- |
| `bad_request` | 400 |
| `not_found` | 404 |
| `unknown_workflow`, `not_eligible`, `not_retryable`, `not_stoppable`, `not_owner`, `unsupported` | 422 |
| `state_changed`, `idempotency_conflict` | 409 |
| `daemon_unavailable`, `tracker_unavailable`, `unknown_outcome` | 503 |

`unknown_outcome` means the write may have landed: resend the same key.
Authentication failures keep the `ErrorResponse` envelope every route uses.

Every applied or refused apply is appended to `<state-dir>/actions.jsonl`
(mode 0600) as an `attempt` line followed by `ok`, `error` or `unknown`. Each
line carries the action, issue, receipt id, idempotency key and, for `stop`,
the recorded stop reason; `store` is added when the daemon supervises several
and the request reached or named one, and `via` is copied when supplied. A
replay of a completed key returns the saved result without appending another
line pair. If the attempt line cannot be written, the action is not performed.

`retry` and `stop` need a Beads or GitHub Project task store. Command stores
and `--symphony` answer `unsupported`.

### `ConfigResponse` — `GET /api/v1/config`

Non-secret runtime configuration summary shared with `lambe config show --json`
and the `lambe_config` MCP tool. Credentials, bearer tokens, and raw harness
profile environment maps are never included.

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `config` | object | always | `ConfigSummaryDTO` (`machine`, `actor`, `harness`, `workflow_path`, `workspace_root`, `labels`, `stateapi_enable`, `stateapi_addr`, `multiplex_enable`, `rex_enable`, `tick_seconds`, `attempt_cap`, `stall_after_seconds`, `trackers` (`[]` when empty), `workflows` (`[]` when empty), `hosts`). |

### `ClaimsResponse` — `GET /api/v1/claims`

Orphaned claims recorded on disk that remain claimed in the tracker, oldest
first. Shared with `lambe claims list --json` and `lambe_claims_list`.

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `as_of` | string | optional | When the claims list was read, RFC 3339 UTC. |
| `claims` | list | always, `[]` when empty | `OrphanClaimDTO` entries (`issue`, `owner`, `workspace`, `workspace_present`, `since`, `age_seconds`, `reason`). |

### `QuotaResponse` — `GET /api/v1/quota`

Read-only quota of the machine the daemon runs on: Claude account headroom
from `cswap list --json` and, on request, token spend from `ccusage`. It is
shared with `lambe quota --json`. The numbers describe the host, so every store
of a multiplexed daemon reports the same accounts. There is no committed fixture
for this response. A daemon older than the route answers 404 `not_found`, as
for any unknown issue. Additive.

`?spend=1` (also `true` or `yes`) adds `spend`; any other value leaves it out.
Allow at least 10 seconds for the answer: with nothing cached, the daemon waits
up to 4 seconds for `cswap` and then, with `spend`, up to 6 for `ccusage`.

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `daemon` | object | always | `DaemonDTO`. |
| `as_of` | string | optional | When this response was built, not when the numbers were read; see each section's own `as_of`. |
| `cswap` | object | always | `CswapQuotaDTO`. |
| `spend` | object | optional | `SpendSummaryDTO`; absent unless requested. |

`CswapQuotaDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `available` | boolean | always | `false` when `cswap` is not installed, failed, or printed something unreadable. That is still a 200 response. |
| `cached` | boolean | optional | `true` when this was served from the daemon's cache; absent on a fresh read. |
| `as_of` | string | optional | When `cswap` was run. A cached answer keeps the original time. |
| `note` | string | optional | Why `available` is `false`. |
| `active_account_number` | number | optional | `number` of the account in use. It can name a disabled account, which `accounts` leaves out. |
| `accounts` | list | always, `[]` when empty | `CswapAccountDTO` entries for enabled accounts, in `cswap` order, at most 64. |

`CswapAccountDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `number` | number | optional | Account number in `cswap`. |
| `alias`, `email` | string | optional | Account names. `email` is personal data; do not log it. |
| `active` | boolean | optional | `true` for the account in use; absent otherwise. |
| `plan`, `plan_tier` | string | optional | Display name and provider tier. |
| `usage_status` | string | optional | `cswap`'s status for its usage read, passed through. |
| `usage_fetched_at` | string | optional | When `cswap` last fetched usage from the provider; it can be older than `as_of`. |
| `five_hour`, `seven_day` | object | optional | `CswapWindowDTO` for each allowance window. |
| `scoped` | list | optional | Windows for one model: a `CswapWindowDTO` plus `name` (string, always). At most 16. |

`CswapWindowDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `pct` | number | optional | Percent of the window already used. Absent means unknown, not 0. |
| `resets_at` | string | optional | When the window resets. |
| `expected_pct` | number | optional | Percent an even pace would have used by now. |
| `ahead_of_pace` | boolean | optional | Use is faster than an even pace. |
| `will_last_to_reset` | boolean | optional | At the current pace the allowance lasts until the reset. |
| `projected_exhaustion_at` | string | optional | When the current pace uses up the allowance. |

`SpendSummaryDTO`:

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `available` | boolean | always | `false` when `ccusage` is not installed or no harness could be scanned. |
| `cached`, `as_of`, `note` | boolean, string, string | optional | As in `CswapQuotaDTO`, for the `ccusage` scan. |
| `ttl_seconds` | number | optional | How long the daemon reuses one scan. |
| `since` | string | optional | First day scanned, `YYYY-MM-DD` in UTC. The scan covers 7 days. |
| `total_cost_usd`, `total_tokens` | number | always | Sums over `harnesses`. Cost is `ccusage`'s offline estimate, not a bill. |
| `harnesses` | list | always, `[]` when empty | `HarnessSpendDTO` entries by name. Harnesses without usage, or whose scan failed while another succeeded, are left out. |

`HarnessSpendDTO`: `harness` (string), `total_cost_usd` and `total_tokens`
(numbers, always); `input_tokens`, `output_tokens`, `cache_read_tokens` and
`cache_creation_tokens` (numbers, absent when 0); and `days` (list, optional) of
`date` (string), `total_cost_usd` and `total_tokens` (numbers).

The daemon runs `cswap` at most once per 30 seconds and `ccusage` at most once
per 10 minutes (never more often than every 5), however many clients poll. A
multiplexed daemon keeps one such cache per store. Failed reads are cached for
the same time, so a newly installed tool can take that long to appear.
`LAMBE_CSWAP_BIN` and `LAMBE_CCUSAGE_BIN` in the daemon's environment name the
binaries when they are not on its `PATH`. A 503 `quota_unavailable` means that
the daemon cannot serve quota at all, or that the request was canceled.

### `POST /api/v1/claims/release`

Explicitly release one orphaned claim back to the open pool (shared with
`lambe claims release [--force] [--json]` and `lambe_claims_release`). Body:
`{"issue":"proj-42","force":false}`. Unless `force` is `true`, the daemon
refuses with 422 (`claim_release_refused`) when the issue is not a recorded
orphan, still has a workspace on disk, or its agent is not provably gone.
Success answers 200 with `ClaimReleaseResponse` (`schema_version`, `daemon`,
`issue`, `released`, `forced`).

### `POST /api/v1/runs/spawn` and `POST /api/v1/runs/cancel`

Guarded supervised run control (shared with `lambe runs spawn|cancel` and
`lambe_spawn` / `lambe_cancel`):

- `POST /api/v1/runs/spawn`: body `{"issue_id":"proj-42","prompt":"...","workspace":"...","caller_depth":0}`.
  Enforces the supervision depth ceiling (403 `depth_refused` when
  `caller_depth + 1 > max_depth`; negative `caller_depth` returns 400) and
  rejects closed issues (422 `run_invalid`). Returns 202 with
  `RunSpawnResponse` (`schema_version`, `daemon`, `handle`, `issue_id`,
  `status`) immediately without blocking on execution.
- `POST /api/v1/runs/cancel`: body `{"handle":"proj-42"}`. Best-effort cancel
  via the daemon's kill ladder. Returns 200 with `RunCancelResponse`
  (`schema_version`, `daemon`, `handle`, `state`, `outcome`), 404 `not_found`
  for unknown handles, or 422 `run_cancel_refused` when a run cannot be
  canceled directly.

### Streamable HTTP MCP endpoint — `POST /mcp`

When `stateapi.enable` is true, the daemon mounts its MCP server at `/mcp`
behind the exact same loopback `Host: 127.0.0.1` check and per-start
`Authorization: Bearer <token>` middleware (no CORS headers, uniform 401/403
JSON envelopes). It serves stateless JSON-RPC 2.0 responses
(`Content-Type: application/json`) over MCP Streamable HTTP and exposes the
same 15 operator and run-control tools as stdio `lambe mcp` (`lambe_spawn`,
`lambe_status`, `lambe_output`, `lambe_cancel`, `lambe_list`, `lambe_state`,
`lambe_queue`, `lambe_history`, `lambe_issue`, `lambe_config`,
`lambe_claims_list`, `lambe_claims_release`, `lambe_refresh`, `lambe_enqueue`,
`lambe_instances`). In multiplexed daemons, each store's bearer token routes
`/mcp` to that store's MCP server automatically.

### `ErrorResponse` — every non-2xx response

Fixture: [`error.json`](../../testdata/contract/v1/error.json).

| Field | Type | Presence | Meaning |
| --- | --- | --- | --- |
| `schema_version` | number | always | Wire schema version (1). |
| `error` | string | always | Machine-stable code (below). |
| `message` | string | always | Human-readable explanation; never quotes credentials. |

| Status | Code | When |
| --- | --- | --- |
| 400 | `bad_request` | Malformed request reaching a handler (defensive; the mux routes empty identifiers to the 404 catch-all). |
| 401 | `unauthorized` | Missing or invalid bearer token — every route, refresh included. |
| 403 | `bad_host` | `Host` header does not name the bound loopback host. |
| 404 | `not_found` | Unknown issue under `/api/v1/{issue}` (`unknown issue "<id>"`), or any path matching no route (`unknown route`). |
| 405 | `method_not_allowed` | Wrong method on a known endpoint. |
| 503 | `quota_unavailable` | `GET /api/v1/quota` on a daemon that cannot serve host quota. A missing `cswap` is a 200 with `available: false` instead. |

Exact envelopes:

```json
{"schema_version":1,"error":"unauthorized","message":"missing or invalid bearer token"}
{"schema_version":1,"error":"bad_host","message":"request host does not match the bound loopback address"}
{"schema_version":1,"error":"not_found","message":"unknown issue \"T-404\""}
{"schema_version":1,"error":"not_found","message":"unknown route"}
{"schema_version":1,"error":"method_not_allowed","message":"wrong method for this endpoint"}
{"schema_version":1,"error":"bad_request","message":"missing issue identifier"}
```

## State and phase vocabularies

Two vocabularies are served side by side; they answer different questions and
must not be collapsed:

- **`state` is the machine contract**: the coarse enum aligned with the
  Symphony §13.7 / MCP vocabulary. Values: `pending`, `running`, `deferred`,
  `settled`, `failed`, `canceled`. This set is stable; machines branch on it.
- **`phase` is the operator display**: richer live-projection strings.
  Values served today: `claiming`, `preparing`, `running`, `retry`, `gating`,
  `deferred`, `interrupted`, and terminal `stopped: <reason>` strings
  (`stopped: gate green`, `stopped: gate red`, `stopped: gate escalation`,
  `stopped: closed externally` — the issue was closed by someone else, not a
  failure; daemons before this phase name served `stopped: recovered closed
  issue` — and other stop reasons). The set is open —
  new phases may appear without a schema bump.

Typical pairings (illustrative, not a normative transition table):

| state | phases typically seen |
| --- | --- |
| `pending` | `claiming`, `preparing` |
| `running` | `running`, `gating`, `retry` |
| `deferred` | `deferred` |
| `settled` | `stopped: gate green` |
| `failed` | `stopped: gate red`, `stopped: gate escalation` |
| `canceled` | `stopped: closed externally` (neutral, not a failure) |
| (archived) | `interrupted` — a run cut off by a daemon restart |

Client rules: render `phase` when present and fall back to `state`; treat
unknown `phase` values as neutral display text; never branch logic on
`phase`.

## Freshness

Every tracker-derived section carries an `as_of` stamp so a client can show
how fresh what it renders is:

| Section | Stamp | Freshness behavior |
| --- | --- | --- |
| snapshot runs | `runs_as_of` | Read per request from the in-memory registry — fresh on every poll. |
| snapshot needs-human | `needs_human_as_of` | Cached tracker read, refreshed every few supervisor ticks (about a minute at the default 10s tick) and on an accepted refresh; absent before the first read. |
| snapshot gate rejections | `gate_rejections_as_of` | Read per request from the live projection. |
| queue | `as_of` | Cached canonical tracker read shared with the status projection; stale by the report cadence is normal. Absent before the first read. |
| history | `as_of` | Merge built per request from the live projection and registry. |
| quota accounts | `cswap.as_of` | Host read shared by all clients and reused for 30 seconds; `cached` is `true` when reused. `usage_fetched_at` is the age of `cswap`'s own data. |
| quota spend | `spend.as_of` | Offline log scan reused for `ttl_seconds` (at least 5 minutes, 10 by default). |
| issue detail | (none) | Live in-memory read; `last_event_at` is the freshness anchor. |

An absent `as_of` means "not read yet", not "no data" — serve the section as
unknown rather than empty. Clients should label stale sections (a degraded
banner with the `as_of` value) and never silently mix sections whose
freshness differs sharply.

## Reading the same document without a daemon

`lambe status -json [-config FILE]` prints a `SnapshotResponse` assembled from
the tracker with the daemon's own conversion, so it works when `stateapi.enable`
is off or nothing is running. It is a subset, and what it cannot know stays
unknown: `runs` are the tracker's in-progress claims (`state` `running`,
`last_event_age` `"n/a"`, no `phase`; `actor` is the claim holder),
`needs_human` is read from the tracker (`needs_human_as_of` is the read time),
and `gate_rejections` is empty with no `gate_rejections_as_of`, `tick_at` is
absent, and `daemon.pid` is `0` with no `identity` because the CLI is not the
daemon (never signal or liveness-check pid 0). `runs` and `gate_rejections`
are `null` when empty, as on the HTTP route. `daemon.version` is the CLI build and `daemon.config_path` the config
it loaded. Exit codes match `lambe doctor`: 0 ok, 1 a problem (nothing is
printed to stdout), 2 usage. Use the HTTP route when you need live phases,
stall verdicts, or gate history.

With `multiplex.enable` and no `--store NAME`, the command prints a wrapper
with one entry per configured store, in file order:

```json
{"schema_version":1,"stores":[
  {"name":"api","path":"/home/you/code/api","snapshot":{"schema_version":1}},
  {"name":"web","path":"/home/you/code/web","error":"read tracker web: ..."}
]}
```

`snapshot` is the full `SnapshotResponse` that `--store NAME` prints on its own
(shortened here). A store that cannot be read has `error` instead; the document
is still complete, and the exit code is 1.

## Versioning and evolution

- `schema_version` is `1` on every response envelope in this contract.
- **Evolution is additive-only at a given version**: new optional
  (`omitempty`) fields, new `phase` values, new list entries. Existing field
  names and the meanings documented here do not change within a version.
  Correcting a wrong *value* (a placeholder reason, an unset timestamp) is
  not a shape break.
- **Bump policy:** `schema_version` is bumped only for a breaking change — a
  field removed or renamed, a type or semantic reversed, a route removed.
- **Higher-version behavior (clients):** when a response's `schema_version`
  is greater than the client supports, the client shows a "daemon newer than
  app" state. It must not fail to decode: ignore unknown fields, take the
  fields it knows, and degrade visibly rather than crash.
- **Fixtures:** `testdata/contract/v1/*.json` are canonical examples pinned
  by the Go contract test (byte-stable, decode-checked) and decoded by the
  Swift tests. Regenerate with
  `go test ./internal/httpstate -run TestContract -update` after an
  additive change; a committed-fixture mismatch fails CI.

## A minimal client, in pseudocode

```
descs = enumerate(<state-dir>/live, "stateapi-*.json")   // bounded read, small retry
for d in descs:
    if parse(d) fails or d.schema_version != 1: continue
    if host(d.addr) != "127.0.0.1": continue             // before touching the token
    if not alive(d.pid) or identity(d.pid) != d.identity: continue
    selected = d                                          // match by instance
request(base = "http://" + selected.addr):
    headers  = {Authorization: "Bearer " + selected.bearer_token}
    redirects = refused
    timeout   = bounded
GET /api/v1/state   -> SnapshotResponse
GET /api/v1/queue   -> QueueResponse
GET /api/v1/history -> HistoryResponse
GET /api/v1/<id>    -> IssueResponse | 404
# POST /api/v1/refresh is an operator action; read-only clients never call it.
```
