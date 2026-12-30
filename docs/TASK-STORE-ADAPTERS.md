# Task store adapters

Lambe can supervise work from an adapter executable in any language. Select the adapter in `lambe init`, or edit your Lambe YAML:

```yaml
workflow_path: /path/to/project/WORKFLOW.md
trackers:
  - name: project
    type: command
    path: /path/to/project
    command: [./task-adapter, --project, example]
    formula_dir: /path/to/project/.lambe/formulas
```

The adapter runs with `path` as its working directory. A relative `path` resolves from the directory containing the Lambe YAML. A relative executable containing a slash and a relative `formula_dir` both resolve from the adapter's working directory. An executable name alone resolves on Lambe's PATH. Arguments are passed verbatim. Command trackers default to `<path>/.lambe/formulas` and require no Beads installation.

When one daemon supervises [many stores](OPERATIONS.md#many-stores), it polls a quiet command store with a growing delay, up to `multiplex.idle_poll`. If the adapter keeps its tasks in local files, list them under `watch`, for example `watch: [tasks.db]`, and the daemon scans the store within about one tick of a change instead. `watch` takes up to 16 paths, and relative ones resolve from `path`. Lambe compares each file's size, modification time, and mode, and never opens it. The listed files must change when tasks change and stay untouched by the adapter's read operations, or every scan causes another. `wake_command` does not prompt a scan of a store that has `watch`. Without `multiplex.enable`, `watch` has no effect because the store is scanned every tick.

Restart Lambe after changing the tracker configuration. Checkpoints and enqueue receipts are scoped to the configured task store. Keep the command and its arguments stable across restarts if it still targets the same underlying store.

## Try the protocol

Save this Python 3 example as `task-adapter` in the project and make it executable with `chmod +x task-adapter`. It answers the discovery probe. Implement the remaining operations before starting a daemon with it.

```python
#!/usr/bin/env python3
import json
import sys

request = json.load(sys.stdin)
if request.get("version") == 1 and request.get("method") == "capabilities":
    response = {"version": 1, "result": {}}
else:
    response = {
        "version": 1,
        "error": {"code": "unsupported", "message": "operation is not implemented"},
    }
json.dump(response, sys.stdout)
```

Run `lambe doctor --config /path/to/lambe.yaml` to exercise the read-only handshake and check the rest of your setup. To check the adapter directly:

```sh
printf '%s\n' '{"version":1,"method":"capabilities","actor":"lambe@test","params":{}}' | ./task-adapter
```

## Protocol version 1

Lambe launches one process per call, sends one JSON object to stdin, closes stdin, and waits for one JSON object on stdout. Calls can overlap, including across Lambe processes. Keep stdout for the response, which can be up to 16 MiB. Return exit status zero for an application response, including an error. A nonzero exit, timeout, invalid JSON, or version mismatch fails the operation. Return diagnostic details in the error's `message`.

```json
{"version":1,"method":"claim","actor":"lambe@example","params":{"id":"work-42"}}
{"version":1,"result":{"ID":"work-42","Status":"in_progress","Assignee":"lambe@example"}}
```

A guarded operation that loses its race returns:

```json
{"version":1,"error":{"code":"lost_race","message":"already claimed"}}
```

Include exactly one of `result` or `error`. Successful writes without a return value use `"result": {}`. For an empty result array, use `[]`. The `actor` identifies the Lambe instance making the request. Use this value when checking or setting ownership. Timestamps are RFC 3339.

| Method | Parameters | Result |
| --- | --- | --- |
| `capabilities` | none | `{}` for a basic adapter |
| `dispatchable` | `query` | Issue array |
| `claim` | `id` | Updated issue, owned by the actor |
| `release`, `heartbeat` | `id` | `{}` |
| `reclaim` | `older_than_ms`, `ids` | `{}` |
| `defer` | `id`, `until`, `reason` | `{}` |
| `events` | `since` | Event array in ascending sequence order |
| `ensure_issue` | `key`, `spec` | Existing or newly created issue |
| `put_attempt` | `attempt` | `{}` |
| `attempts` | `session_id` | Attempt array ordered by attempt number |
| `list_attempts` | none | Full attempt array across sessions, for reports and crash recovery |
| `create_task` | `title`, `labels` | Newly created issue |
| `rename_task` | `id`, `title`, `if_status`, `if_assignee` | `{}` |
| `move_task` | `id`, `label`, `remove_labels`, `if_status`, `if_assignee` | `{}` |
| `delete_task` | `id`, `if_status`, `if_assignee` | `{}` |
| `add_workflow_label` | `id`, `label`, `receipt` | `{}` |
| `has_enqueue_receipt` | `id`, `receipt` | Boolean |
| `readiness` | `labels`, `any_labels` | Array of rows with `ID`, `Title`, `Reason`, `blocked`, and `blocked_by` (array of `ID` and `Title` pairs) |
| `comment` | `id`, `body` | `{}` |
| `close` | `id`, `if_assignee`, `reason` | `{}` |
| `needs_human` | `id`, `reason`, `last_gate_output` | `{}` |
| `tombstone`, `is_tombstoned` | `id` | `{}` or boolean, respectively |
| `issue_status` | `id` | Canonical status string |
| `get_metadata` | `id`, `key` | String, or the empty string for a missing value |
| `put_metadata` | `id`, `key`, `value` | `{}` |
| `materialize_formula` | `name`, `path` | `{}`. Called for configured triggers when they fire. |

The nested objects use the following fields. Lambe encodes request fields with the shown casing.

- Query: `Statuses`, `IDs`, `Metadata`, `Labels`, `Unlimited`, `IncludeClosed`. A `ready` status query selects eligible work. An ID lookup must include non-ready work, honor `IncludeClosed`, and carry a known Lambe `Status` in each returned issue. Omit invisible IDs. A malformed returned issue fails the entire ID lookup. Labels have AND semantics and metadata is exact-match. Leave results unbounded when `Unlimited` is true.
- Issue: `ID`, `Title`, `Status`, `Assignee`, `Revision`, `Metadata`, `Identifier`, `Description`, `State`, `Priority`, `Labels`, `BlockedBy`, `URL`, `Dispatchable`, `CreatedAt`, `UpdatedAt`. Optional `branch_name` and `assignee_id` are available to prompt templates. Optional `native_ref` is an object of non-secret provider identifiers reserved for internal tool context. Lambe trims and lowercases labels and drops blank or duplicate labels. The ID must remain stable. Use `State` for provider-native state and `Status` for one of `open`, `in_progress`, `blocked`, `deferred`, `closed`, or `needs-human`.
- Spec: `Title`, `Type`, `Priority`, `Labels`, `Metadata`, `Ephemeral`.
- Event: `Seq`, `At`, `Op`, `IssueID`, `Actor`. Return mutations strictly after the requested sequence. An adapter without a journal returns `journal_disabled`. An expired checkpoint returns `journal_truncated` with the numeric `floor` and `head` in the error object.
- Attempt: `SessionID`, `Number`, `PGID`, `ProcessIdentity`, `WakeAt`. Persist attempts by session and number, and upsert when Lambe adds process identity. Restart recovery relies on these fields.

Apply claims and guarded writes atomically. A claim changes an eligible task to `in_progress`, sets its owner to the request actor, and starts a lease. Only the owner can heartbeat or release it. Return `not_owner` when ownership is gone. Reclaim only leases that are older than the requested threshold and within the optional ID scope. A defer hides the task until its wake time. When closing with a nonempty `if_assignee`, check the owner atomically with the close. When applying a workflow label with a receipt, set the label and durable receipt in the same write, guarded by the task being open and unassigned. For `needs_human`, write status `needs-human` and put the reason and gate output in the issue metadata as `lambe_needs_human_reason` and `lambe_last_gate_output`. Return `not_owner`, changing nothing, when the task is closed or held by another actor, and clear the owner so that a reopened task can be dispatched. Recording an attempt again with process group 0 must keep the process group and identity already recorded.

Advertise `"rename_task": true` in `capabilities` only when the adapter supports an atomic title update with both predicates. Lambe sends `"if_status": "open"` and `"if_assignee": ""` to require an open, unassigned task. Return `lost_race` without writing when either predicate fails. The action updates only the title.

Advertise `"move_task": true` only if one guarded write adds the destination label, removes the supplied competing workflow labels, and preserves unrelated labels and fields. Treat a missing source label as a no-op. Advertise `"delete_task": true` only if one guarded operation verifies the issue has no dependents and deletes the exact ID without cascading or orphaning work. Both requests use the same open and unassigned predicates as title edits. Return `lost_race` without writing if the status or assignee changed. Beads exposes a guarded **Close** action instead of hard delete. Its close preserves references and respects Beads' dependency rules. Beads 1.3.4 and later can move tasks through a mixed lifecycle patch that restates the guarded open status and updates the routing labels in the same transaction.

Protocol version 1 has no park or unpark operation, so the operator actions `stop` and `retry` (`POST /api/v1/actions`) answer `unsupported` on command stores until the protocol adds them. `add` works, through the workflow-label and enqueue-receipt operations above.

Use `frozen` for temporary migration freezes and `unsupported` for optional operations you do not implement. Make `ensure_issue`, `put_attempt`, and formula materialization idempotent across retries. A materializer must deduplicate while its previous root is active and only re-arm after closure. Durable claims, leases, and attempts are required to survive restarts and coordinate multiple instances.

## Symphony read adapter

The [Symphony Draft v1 tracker contract](https://github.com/openai/symphony/blob/8001b52e3062495a16e520e4ceaf8f9de868c4d0/SPEC.md#11-issue-tracker-integration-contract) needs two normalized reads. The Symphony scheduler uses these reads and keeps its own claims and retries in memory. Running Lambe with `trackers[].type: command` requires the operations above.

A command read adapter reuses the versioned stdin/stdout envelope. In a Symphony workflow, set `tracker.kind` to `command`. Under `tracker.provider`, set `command` to the executable argv array. Optional `cwd` defaults to the workflow directory, which is also the base for a relative `cwd`. A relative executable containing a slash resolves from the adapter's working directory. Pass adapter scope as an argv argument. Lambe validates the command and directory before startup. This profile runs provider operations through the adapter executable.

```yaml
tracker:
  kind: command
  active_states: [Todo, Doing]
  terminal_states: [Done, Canceled]
  provider:
    command: [./read-board, --project, example]
```

If the adapter requires credentials, export them in the Lambe host environment and declare the variable names under `tracker.provider.secret_env`. For example, `secret_env: [BOARD_TOKEN]` makes Lambe check that `BOARD_TOKEN` is set and nonblank before startup. The adapter reads it from its own environment. Lambe strips declared variables from the Codex environment, including values set by harness overrides or Bash login scripts. Keep credential values out of repo-owned workflow files and command arguments. Lambe rejects interpolation of declared credential variables in workflow front matter. Changes to the declaration require a Symphony restart.

| Method | Request params | Required behavior |
| --- | --- | --- |
| `fetch_issues_by_states` | `state_names` string array | Apply provider scope and requested state names. Include visible issues even if `dispatchable` is false. Active-state polling and terminal startup cleanup use the same operation. |
| `fetch_issues_by_ids` | `issue_ids` string array | Treat IDs as a set. Return complete, current snapshots of visible requested issues regardless of state. Omit IDs outside the scope or no longer visible. |

The version is `1` and `actor` is the empty string. For both methods, an empty input returns `[]` without starting the command. The default command timeout is 60 seconds and stdout is limited to 16 MiB. Each logical response contains every page, with consistent ordering and no duplicate dispatch IDs. Lambe can omit and log an individually malformed row in a state read. In an ID refresh, one malformed requested row fails the logical response because omission means the issue is no longer visible. Any transport or paging failure fails the entire response.

```json
{"version":1,"method":"fetch_issues_by_states","actor":"","params":{"state_names":["Todo"]}}
```

```json
{
  "version": 1,
  "result": [{
    "id": "board-item-42",
    "native_ref": {"ticket_id": "ticket-77"},
    "identifier": "PROJECT-42",
    "title": "Check the build",
    "description": null,
    "priority": 2,
    "state": "Todo",
    "branch_name": null,
    "url": null,
    "assignee_id": null,
    "labels": ["backend"],
    "blocked_by": [],
    "dispatchable": true,
    "created_at": null,
    "updated_at": null
  }]
}
```

Use the snake-case issue fields from [§4.1.1](https://github.com/openai/symphony/blob/8001b52e3062495a16e520e4ceaf8f9de868c4d0/SPEC.md#411-issue). Every field is present. `id`, `identifier`, `title`, and `state` are nonempty strings. The ID is an opaque, stable dispatch key. The identifier is unique in scope and suitable for human-facing routes and workspace names. Keep `dispatchable` explicit and preserve native state spelling. Normalize labels to trimmed lowercase strings without blanks or duplicates. Use null for unavailable nullable fields and empty arrays for unavailable collection fields. Preserve a useful non-secret provider reference in `native_ref` when the dispatch ID differs from the underlying ticket ID. The scheduler applies required labels, compares states, and enforces concurrency after normalization.

Return adapter errors in the same envelope with a stable `code` and a safe, human-readable `message`. Lambe surfaces those values in its task-adapter error. Keep stdout for the one protocol response.

| Failure | Error category |
| --- | --- |
| Invalid command or working directory | `invalid_tracker_config` |
| Missing or blank declared credential | Startup validation error. An adapter can emit `missing_tracker_secret` for a provider-specific credential failure. |
| Launch failure, timeout, or nonzero process exit | `tracker_request` |
| Provider rejected the request | Adapter emits `tracker_status` |
| Invalid envelope, incomplete ID snapshot, or unrequested record | `tracker_response` |
| Duplicate dispatch ID or incomplete page retrieval | `tracker_pagination` |
| Provider throttling | Adapter emits `tracker_rate_limited` |

A SQLite-backed example needs only a scoped issue table or view and two parameterized queries. Key issues by `(scope, dispatch_id)`, make the workspace identifier unique within scope, and index `(scope, state)` for state reads. Read all rows in a single transaction if the adapter pages, using stable ordering. On a state read, query the selected scope and requested states with no eligibility predicate. On an ID read, query the selected scope and requested dispatch IDs with no state predicate. The adapter sets `dispatchable` from its routing policy. Read-only SQLite access is sufficient for the scheduler's two reads. Issue creation and mutation can happen through an operator or an authorized provider-native tool.

The command fixture exercises empty inputs, provider scope arguments, active and terminal reads, invisible IDs, malformed requested IDs, false dispatchability, distinct native references, label and metadata normalization, and a later-page error that yields no partial results. Use the [§17.3 checklist](https://github.com/openai/symphony/blob/8001b52e3062495a16e520e4ceaf8f9de868c4d0/SPEC.md#173-issue-tracker-adapter) to validate a real provider's scope and pagination.
