# `br-sqlite` Command Task-Store Adapter

Zero-daemon SQLite task-store adapter for `lambe` implementing protocol v1 ([`docs/TASK-STORE-ADAPTERS.md`](../../docs/TASK-STORE-ADAPTERS.md)) directly on top of `beads_rust` (`br`)'s `.beads/beads.db` in `WAL` mode.

## Usage

```yaml
workflow_path: /path/to/repo/WORKFLOW.md
trackers:
  - name: local
    type: command
    path: /path/to/repo
    command: ["/path/to/lambe/adapters/br-sqlite/lambe-br-sqlite", "--sync-jsonl"]
```

- `--db PATH`: override the SQLite database path (defaults to `<cwd>/.beads/beads.db`).
- `--sync-jsonl`: flush `.beads/issues.jsonl` via `br sync --flush-only` after write RPCs (`BR_BIN` overrides `br`). A failed export is reported on stderr and does not fail the write; the next export includes it.
- Lambe-specific state (`lambe_leases`, `lambe_attempts`, `lambe_enqueue_receipts`, `lambe_metadata`, `lambe_events`) is stored in sidecar tables so `br`'s own schema and `br sync` remain intact.
- Requires Python 3.9 or later.
- The ready front follows `br ready`, except that assigned issues are left out: a child is workable while its parent is open but not blocked, an epic waits for its open children, and pinned, template, ephemeral, and still-deferred issues are never dispatched.
- `delete_task` leaves a `br` tombstone, as `br delete` does. The protocol's `tombstone` call is different: it marks a completed issue in `lambe_metadata` and leaves it closed.
- A `br` status Lambe does not know, such as `draft` or a custom status, is reported as `blocked`; `State` keeps the original.
