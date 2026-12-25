# Roadmap

Current milestones and direction for Lambe. Completed releases are tracked in
[CHANGELOG.md](CHANGELOG.md); Symphony specification details and checklist items
live in [docs/SYMPHONY.md](docs/SYMPHONY.md).

## Shipped (through v0.15.x)

- **Supervisor core**: single-instance daemon (`lambe run`), checkpoint recovery
  across restarts, kill ladder and silence watchdog (`internal/proc`), graceful
  shutdown, and OS service management (`lambe service install|status|uninstall`
  for launchd and systemd).
- **Symphony loop & workflow-owned profile**: `WORKFLOW.md` hot reload,
  sanitized per-issue workspaces with lifecycle hooks, retry backoff and
  reconciliation, plus `lambe run --symphony` with strict Liquid templates and
  Codex app-server policy overrides.
- **Task stores**: Beads (`bd` hub, repo, and in-repo layouts; claim fencing,
  leases, orphan-claim TTL, and `lambe claims`), custom command task-store
  adapters, and `wake_command` event-driven kickoff.
- **Multi-store multiplexing**: one daemon supervising many independent stores
  (`multiplex.enable`) with isolated claims, locks, workspaces, and snapshots,
  one global worker cap, and change detection that leaves quiet embedded Beads
  stores without polling subprocesses.
- **Agent harnesses**: Pi RPC, Codex ACP, Codex app-server, Claude Code,
  Antigravity (`agy`), generic ACP agents, and named harness profiles with Git
  identity overrides.
- **Verified-completion gates**: `shell`, `gh:run`, and `gh:pr` formula gates
  with rejection persistence and escalation to needs-human.
- **Multiple machines** (unreleased, [docs/MULTI-MACHINE.md](docs/MULTI-MACHINE.md)):
  SSH worker hosts with capability labels, load limits, and failover, and
  `lambe global --all-hosts` over SSH or Rex.
- **Operator surfaces**: interactive terminal dashboard (`lambe tui` and
  read-only `lambe tui --snapshot`), `lambe status`, `lambe global`,
  `lambe logs`, `lambe doctor`, `lambe enqueue`, `lambe config`,
  `lambe state-dir`, opt-in loopback state API ([docs/api/state-api.md](docs/api/state-api.md)),
  stdio MCP server (`lambe mcp`), Rex integration (`lambe setup rex`), and
  `bash`/`zsh`/`fish` completions.
- **Distribution & verification**: signed GoReleaser archives, Homebrew cask,
  `.deb`/`.rpm`/`.apk` packages, checksum/cosign installer (`scripts/install.sh`),
  fault-injection suite (`test/faultsuite`), real-`bd` supervision E2E tests,
  the codified QA walkthrough flows (#173), and `scripts/e2e`.

## Next

- **Symphony conformance completion** ([docs/SYMPHONY.md](docs/SYMPHONY.md)):
  item-by-item §17 acceptance matrix evidence, §17.2 workspace-key alignment,
  §13.7 HTTP extension audit, and pinned live Codex app-server verification.
- **Multi-machine & shared-store scale**: cleanup of agents and workspaces left
  on a worker host that returns after failover, worker hosts in `lambe status`
  and the dashboard, worker hosts for `lambe run --symphony`, shared Dolt-server
  mode hardening ([docs/solutions/dolt-server-mode.md](docs/solutions/dolt-server-mode.md)),
  and a change signal for multiplexed Dolt-server and command stores, which are
  still polled with backoff.
- **Harnesses & provider limits**: additional first-class harness drivers and
  profiles (such as OpenCode) and limit-classifier tuning on
  real traffic.
- **Beads integration**: `bd`-as-library embedding to remove subprocess
  overhead, and guarded Beads hard-delete once an atomic guarded backend
  primitive is available.

## Open Decisions & Exploring

- **State API mutations (#59)**: decide whether `/api/v1/` adds guarded
  run-control or queue-mutation routes beyond `refresh` and `enqueue`, or stays
  read-only for external clients.
- **Rex mutating palette actions** ([docs/solutions/rex-mutations.md](docs/solutions/rex-mutations.md)):
  decide whether to expose queue mutations directly from Rex.
- **Cross-host state API**: `lambe global` reads other hosts, but `/api/v1/` stays
  a single-daemon loopback contract. Decide whether a client needs more.
- **Ecosystem interop**: Gas-City interop, and `ghx` caching proxy at multi-agent scale.
