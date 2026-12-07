# Symphony conformance

Lambe targets [OpenAI Symphony Draft v1 at `8001b52`](https://github.com/openai/symphony/blob/8001b52e3062495a16e520e4ceaf8f9de868c4d0/SPEC.md).
The [Elixir reference implementation](https://github.com/openai/symphony/tree/main/elixir)
helps interpret the spec. Use the pinned spec to decide conformance and the
targeted app-server protocol to decide wire behavior.

OpenAI describes the board as the control plane. The scheduler reads and
reconciles tasks, while workflow policy determines when a task is ready for
review. Lambe's completion gates can enforce a stricter finish policy where
operators enable them. [OpenAI's Symphony overview](https://openai.com/index/open-source-codex-orchestration-symphony/)

## Run the workflow-owned profile

```sh
lambe run --symphony ./WORKFLOW.md
```

The profile starts Codex through `codex.command`, reads provider-native
states through the [command tracker](TASK-STORE-ADAPTERS.md), and follows task
state changes from the tracker. Claims and attempts live in the daemon
process. The workflow controls polling, hooks, retry, and concurrency.
The optional Lambe config still controls host settings such as the local
state API and Rex.

The command tracker settings and workspace root require a restart. The
daemon rejects edits to those settings while it is running. Set
`workspace.root` to use a dedicated root owned by the current user and
protected from writes by other users. Otherwise Lambe isolates workflows
under `~/.local/state/lambe/symphony_workspaces`. Lambe reserves each root
for one workflow to protect terminal cleanup.
Each workspace uses the sanitized issue identifier followed by a hash of the
provider's opaque issue ID. Lambe adds that suffix even for an identifier that
needs no sanitization, so tasks that share a display identifier cannot reuse
or remove each other's workspaces.

## Core audit

Use §18.1 as the implementation checklist and §17.1–§17.7 as the acceptance
tests. This initial audit records known gaps. Existing seams still need
item-by-item test evidence.

| Area | Lambe today | Work to verify or implement |
| --- | --- | --- |
| Workflow and CLI | Front matter and prompt body, file watch, last-good reload, a positional workflow path, and a cwd `WORKFLOW.md` fallback for a run without Lambe config. Symphony mode stops new dispatch while the workflow is invalid. | Verify the complete CLI startup and host-lifecycle matrix. |
| Typed configuration | The workflow owns tracker, polling, workspace, hooks, retry, concurrency, and Codex command and timing settings in Symphony mode. `hooks.timeout_ms` takes precedence over the legacy `hook_timeout_ms`. | Support and validate the remaining Codex policy overrides against the targeted app-server version. |
| Task-store adapter | The Symphony command adapter implements the two normalized provider reads with process-local scheduler bookkeeping. Lambe's Beads and command-store profiles still support durable writes. | Exercise the real-integration profile with a disposable board and workspace. |
| App-server protocol | The Codex v2 stdio driver handles startup, threads, turns, cancellation, typed token usage, and rate-limit windows. Pi and ACP remain separate drivers. | Verify the full protocol matrix against the target binary. |
| Prompt, workspace, and hooks | Strict variable lookup, per-issue workspaces, terminal startup cleanup, and four lifecycle hooks. | Complete template semantics and the typed `issue` and `attempt` values. Verify the workspace and hook matrix against the spec. |
| Dispatch, retry, and reconciliation | Symphony mode polls, respects native state and eligibility, and continues successful turns without gates. Confirmed terminal tasks trigger cleanup, while missing or inactive tasks keep their workspaces. | Exercise the scheduler across the complete §17 matrix. |
| Observability and shutdown | Structured logging, terminal and Rex views, and an optional loopback state API. | Verify required issue/session fields, token and rate totals, and normal and abnormal exit codes. Audit the shipped HTTP extension against §13.7, including baseline response shapes and port precedence. |

## Extension boundaries

- **Task board.** The Symphony scheduler needs normalized reads by state and
  by dispatch ID. A small local store, including one written in SQLite,
  should be able to supply those reads. Shared claims and Lambe's durable
  attempt records need their own capabilities. The existing command protocol
  supports the current Lambe runtime. [Task-store adapters](TASK-STORE-ADAPTERS.md)
- **Rex.** Keep the integration opt-in. Show which host, instance, and
  workflow owns a task. Open its live output or workspace on the owning
  host, and reuse panes only for the same instance and issue. Keep the
  scheduler and completion behavior independent of Rex.
- **Configuration.** Use the upstream names and precedence rules for the
  Symphony workflow. Keep Lambe host settings and opt-in integrations in
  Lambe's config. Keep an existing key as an alias when introducing its
  upstream equivalent, read the upstream name first, and document the
  precedence. Example configurations should omit features they do not use.
- **Optional spec features.** Track SSH workers and provider-native agent
  tools separately. A shipped extension gets its own §17 coverage. Run §17.8
  integration tests with disposable trackers and workspaces before a
  production compatibility claim.

## App-server verification

Pin a Codex app-server version for deterministic protocol tests. Launch the
configured process in the task workspace with distinct stdout and stderr.
Drive the `initialize` / `initialized` exchange, create or resume a thread,
start a turn, and verify identity and terminal status from the protocol.
Exercise interleaved responses and notifications, malformed frames, late
replies, transport failure, and process cancellation. Assert that approvals
and user-input requests resolve under the documented policy within a bound.
Record usage and rate limits from their protocol events. Run the same smoke
scenario against the pinned real binary in isolated test state.
[Codex app-server protocol](https://github.com/openai/codex/blob/main/codex-rs/app-server/README.md)
