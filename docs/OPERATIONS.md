# Operating lambe

How to run the lambe supervisor in production: setup, a disposable first task,
the sync model, liveness invariants, and what to do when lambe asks for a human.

## Setup

1. Install an [agent harness](REFERENCE.md#agent-harnesses) and a task store.
   The defaults are Pi and [Beads](https://github.com/gastownhall/beads).
2. Run `lambe init` from your project and select a detected harness and Beads
   store, or enter a custom ACP or [task-store adapter](TASK-STORE-ADAPTERS.md)
   command. Setup writes the config, a starter `WORKFLOW.md`, and a starter
   formula. Add a `[gate]` completion check before starting the daemon.
3. Run `lambe doctor` and fix anything it marks `fail`.
4. Install the OS service so the daemon survives crashes and reboots:
   `lambe service install`, or `mise run bootstrap -- HOST` for a canonical
   fleet host (`nucbox`, `nzxt`, `macmini-andrew`). This is the recommended
   setup, not an optional one: an unsupervised supervisor is the dominant
   documented failure mode.
5. Check the morning read: `lambe status`.

Lambe locks each tracker instance within its state directory so a second
`lambe run` for that instance exits. Separate task stores can run side by side,
as separate daemons or [in one](#many-stores).

## Deployment recipes

### One repo

Use a repo-local task store and keep the workflow and completion gates with
the project. Run `lambe status --config FILE` or `lambe tui --config FILE` for
that instance. This fits repos that need separate credentials, ownership, or
configuration.

### One queue for several repos

Put tasks in a shared store and run one daemon for that queue on each worker
host. Give each repo or project group a unique routing label, such as
`repo:payments`, and map it to a named workflow. Give each workflow the
workspace setup and completion gates for its target repo. For an existing
task, `lambe enqueue --config FILE --workflow NAME --apply ISSUE_ID` applies
the routing label. Each task must match exactly one workflow.

Keep cross-repo dependencies in the shared store so they are visible to the
scheduler. Use one task per repo when the work needs separate checkouts,
owners, or completion checks. See [named workflows](REFERENCE.md#named-workflows)
and [shared-store operation across machines](MULTI-MACHINE.md).

### One view across queues

For a shared queue, one instance's queue view already spans its named
workflows. For independent queues on one machine, run `lambe global`;
for several machines see [Queues on other hosts](#queues-on-other-hosts).
It groups active runs and queued tasks by supervisor instance and state
directory. Enable `stateapi.enable` on a daemon to include its cached ready
and blocked tasks. Active runs remain visible when queue readiness is
unavailable. Use repeatable `--state-dir DIR` flags for installations with
separate state directories. `lambe global --json` emits those same grouped
queues for clients. A daemon with [many stores](#many-stores) appears as one
queue per store. Each queue carries `config_path` (the file its daemon
loaded) and, when that is a project `.lambe/config.yaml`, `project_dir`,
the folder it belongs to. A daemon that loaded the user-level config has no
`project_dir`: it is not tied to one folder. The default is every queue on
the machine; `lambe global --project` keeps only those of the project that
holds the current directory.

`lambe global --json` emits those groups with readiness in `rows` and active
work in `runs` when present. `needs_human` lists the tasks parked for a person
(`id`, `title`, `reason`, `since`); it is absent when there are none or when the
daemon or host is too old to report them. `lambe tui` connects to one instance
at a time.
See [state API discovery](api/state-api.md#discovery).

### Queues on other hosts

`lambe global` reads only this machine unless you ask for more. List the other
machines under `hosts` in the config, then name them on the command line:

```yaml
hosts:
  - name: studio
    transport: ssh            # or rex
    target: me@studio.local   # default: the name
  - name: mini
    transport: rex
    state_dirs: ["~/.local/state/lambe", "~/work/queue-state"]
    lambe: ~/bin/lambe        # default: lambe on the login PATH
```

```sh
lambe global --all-hosts                  # this machine and every host
lambe global --host studio --timeout 20s  # this machine and one host
```

Lambe runs each host's own `lambe global --json` over the transport. State API
tokens and loopback ports stay on their host, and a queried host never queries
others. SSH must work without a prompt (`ssh -o BatchMode=yes TARGET true`).
The command runs under `sh -lc`, which reads `/etc/profile` and `~/.profile`
but not zsh or bash startup files; set `lambe` to a path if the binary is not
found. `state_dirs` belong to the remote machine, and `~/` is its home. The
`--state-dir` flag affects only this machine, and `--project` cannot be combined
with other hosts.

Local queues print first, then each host's in config order, with the configured
name in the HOST column. Hosts are read at the same time, up to 16 at once, and
each has `--timeout` (default 10s) to answer. A host that is offline, slow, or
has no usable `lambe` becomes one `unavailable` row with the reason. The other
queues still print, and the exit code is still 0. Scripts that need every host
should check for `error_kind` in the JSON. A reachable host with no live
instances adds nothing.

Queues are not deduplicated across hosts: `lambe global --json` carries no
identity that proves two daemons are the same one. If two entries point at one
machine, or an entry points at this one, its queues appear once per entry.

### Acting on a task

`lambe act add|retry|stop` changes one task through its daemon, here or with
`--host NAME` on a configured host. It previews unless `--apply` and
`--idempotency-key` are given. Authority over another host is your SSH key or
Rex access; no token or port is exposed. See
[Operator actions](REFERENCE.md#operator-actions).

A Rex host that times out can keep a small private directory under
`~/.cache/lambe/remote`, because cleanup gets only two more seconds.

### Hundreds of repos

Group repos that can share a queue and worker permissions. Use one daemon
per queue per worker host, with named workflows for repo-specific behavior.
The daemon starts workers as tasks are claimed. Set
`agent.max_concurrent_agents` in the daemon's default `WORKFLOW.md` to cap
concurrent work across its named workflows. When repo-local stores must stay
independent, let one daemon supervise [many stores](#many-stores). Use
separate daemons where credentials or operating-system users differ.

### Many stores

By default a daemon supervises the first entry in `trackers` and warns about
the rest. Set `multiplex.enable` to supervise them all from one process:

```yaml
multiplex:
  enable: true
  max_workers: 6    # agents running at once across all stores
  idle_poll: 5m     # longest a quiet store goes between scans
trackers:
  - {name: api, type: repo, path: /home/you/code/api}
  - {name: web, type: repo, path: /home/you/code/web}
```

[examples/multi-store](../examples/multi-store/lambe.yaml) has a commented
version. Each store uses its tracker's `workflow_path`, else the
configuration's `workflow_path` or first named workflow, else `WORKFLOW.md` in
the store's directory, else the one in the user config directory. Completion
gates come from each store's own formulas unless a named workflow sets its own
gate directory.

**Before enabling it on existing stores, let running work finish and stop the
old daemons.** Each store claims as `<actor>/<store>` and keeps workspaces
under `<workspace root>/<instance>/`. Both differ from a single-store daemon,
so claims and workspaces from before the change are not picked up. A separate
daemon still running on one of the stores keeps its lock, and that store shows
as `down` until the daemon stops.

**Isolation.** Every store has its own lock, actor, claims, checkpoints,
workspaces, gate log and live snapshot. Two stores may use the same issue IDs.
A store that cannot start (missing directory, workflow or gate) is `down` and
retried with a growing delay while the others run. The daemon exits only when
no store at all can be opened. All stores share one process, user, harness
configuration and environment, so this is not a security boundary.

**Workers.** `multiplex.max_workers` caps agents across all stores. Stores that
are waiting get free slots in turn. Each workflow's
`agent.max_concurrent_agents` still applies within its store.

**Idle cost.** A quiet embedded Beads store costs one small file read per tick
and starts no subprocess: the daemon reads the database's manifest and scans
the store when it changes. A new task is therefore noticed within about one
tick. Busy stores are scanned every tick, and `supervisor.bd_max_concurrency`
limits `bd` processes across all stores.

A `command` store gets the same treatment when its tracker lists the files its
tasks live in:

```yaml
trackers:
  - name: api
    type: command
    path: /home/you/code/api
    command: [./task-adapter]
    watch: [tasks.db]    # relative to path; at most 16 files
```

The daemon checks each file's size, modification time and mode once per tick,
without opening it, and scans the store when one changes, appears or
disappears. List only files that change when tasks change. If the adapter
rewrites a listed file on every read, each scan causes another and the store is
scanned every tick. A listed file that does not exist is not an error, so check
the spelling: a store that watches only a wrong path looks quiet.

As a reference point, one daemon over 100 empty stores on a workstation
started no `bd` process in a 30-second idle window, and used 0.06 s of CPU in
that window and 36 MB of memory. Opening a store takes several `bd` calls and
only a few stores open at once, so those 100 took about 90 seconds to all come
up; each is supervised as soon as it is open.

Some changes do not touch those files. A quiet store notices them only at its
next scan, up to `idle_poll` later:

- a deferral that expires in the task store
- [formula triggers](REFERENCE.md#recurring-responsibilities)
- any change in a server-mode Beads store or a `command` store without `watch`;
  `wake_command` prompts a scan of these, but not of a store with `watch`

Lower `idle_poll` if that is too slow. Lambe's own scheduled retries are not
affected.

**Commands.** Issues from several stores are written `STORE/ISSUE`.

| Command | Without `--store` | With `--store NAME` |
| --- | --- | --- |
| `lambe status` | every store; empty ones share one line, unreadable ones are reported in place and make the exit code 1 | that store's report |
| `lambe logs` | output from every store, as `STORE/ISSUE` | that store, with plain issue IDs |
| `lambe tui` | combined dashboard with store health; it cannot create or change tasks | that store, with its queue and task actions |
| `lambe claims`, `enqueue`, `mcp` | usage error: they act on one store | that store |
| `lambe doctor` | checks every store and groups the results | not available |

`lambe status` reads every tracker with several `bd` calls each, so it takes a
while with a hundred stores. `lambe tui` and `lambe logs` read the daemon's
snapshot and cost the same for any number.

`SIGHUP` reloads the configuration. Adding or removing stores needs a restart.

### Event-driven kickoff

For an event that should route an existing task, send it through an authenticated
receiver and call the local enqueue API with a stable idempotency key derived
from the event. If the producer already updated the task store, request a
refresh or use `wake_command` to notify the daemon. Keep periodic polling
enabled to reconcile missed notifications and out-of-band updates.
See the [enqueue and refresh endpoints](api/state-api.md).

## Doctor: finding stall risks

`lambe doctor [--config FILE] [--json]` is read-only and exits 1 when any check
fails. It answers "could my agents be silently stalled right now?":

| Check | What it looks at | Typical fix |
| --- | --- | --- |
| `config` | the config loads and validates | `lambe init` |
| `workflow` | `WORKFLOW.md` exists and parses (front matter, env vars) | fix the file |
| `tracker`, `gates` | the Beads directory exists or the adapter answers its capabilities probe, and completion gates are configured | initialize Beads or fix the adapter command, then check the formula directory |
| `bd` | for Beads only, `bd` is on PATH and answers `--version` | install Beads |
| `harness` | the configured agent executable and runtime are present | install it, or set `harness` |
| `gate-tools` | shown only with `gh:run`, `gh:pr` or `review` gates: `gh` or the reviewer's CLI is on PATH on the daemon's machine and on the service unit's PATH; warns when `gh` has no login; fails for a `review` gate with `worker.local: false` | install the tool, run `gh auth login`, or reinstall the service with `--path DIR` |
| `wake` | the optional notification command executable is present | install it or edit `wake_command` |
| `daemon` | state lock held and live snapshot belongs to a live process; an unfinished run with a dead daemon is a `fail` | `lambe service install` / `lambe run` |
| `identity` | the resolved machine and actor; warns on generic hostnames (`localhost`, `macbook`, ...) with a derived actor, and on a bd `node_id` set against a shared server | set `machine:` / `actor:`; unset `node_id` |
| `disk` | free space behind the state directory and local workspaces: warns below 10% or 2 GiB, fails below 256 MiB; on macOS also warns when the service log passes 256 MiB | free space; truncate the log or add a newsyslog rule |
| `progress` | each active run's quiet time: warns past `supervisor.stall_after`, fails past `supervisor.silence_timeout` | read `lambe logs -issue ID`; restart a wedged daemon |
| `loop` | age of the daemon's loop heartbeat (`tick_at`) while its PID is alive; warns when a cycle is slow, fails when the loop is wedged | check the daemon log; restart the daemon |
| `service` | launchd/systemd unit installed, running, and pointing at this config | `lambe service install [--force]` |
| `stateapi` | with `stateapi.enable`, the descriptor's loopback API answers with its token | restart the daemon |
| `stores` | with `multiplex.enable`, the stores the running daemon reports as down or failing | fix the named store; the daemon keeps retrying |
| `rex` | Rex detected (optional) | none |

With `multiplex.enable`, the workflow, tracker, gates, gate tools and state API
checks run for every store: passing stores share one line, and stores with the
same problem share another.

`daemon`, `progress` and `loop` read the daemon's live snapshot. `progress`
measures the latest agent activity or phase change; `loop` measures the loop
heartbeat the daemon stamps at the start and end of every cycle, so a live PID
with a stuck loop is caught. A snapshot from an older daemon has no heartbeat
and `loop` skips. The tracker lease heartbeat itself is not checked.

## Service management

Canonical host profiles ship in `internal/ops` and are rendered and validated
by `lambe service render --host HOST` and `lambe service validate --host HOST`.
Use them for the fleet hosts; use the generic `lambe service install` path
below for a custom or isolated daemon.

### Fleet host profiles

| Host | OS | Manager | Unit path | Default config | Packaging requirements |
|---|---|---|---|---|---|
| `nucbox` | Linux | systemd user | `~/.config/systemd/user/lambe.service` | `~/.config/lambe/config.yaml` | `Restart=on-failure`, `Nice=10`, `TMPDIR=%h/.cache/lambe/tmp`, `LAMBE_STATEAPI_ENABLE=true` |
| `nzxt` | Linux | systemd user | `~/.config/systemd/user/lambe.service` | `~/.config/lambe/config.yaml` | `Restart=on-failure`, `Nice=10`, `TMPDIR=%h/.cache/lambe/tmp`, `LAMBE_STATEAPI_ENABLE=true` |
| `macmini-andrew` | macOS | launchd agent | `~/Library/LaunchAgents/com.lambe.daemon.plist` | `~/Library/Application Support/lambe/config.yaml` | `KeepAlive`, `Nice=10`, `TMPDIR=~/.cache/lambe/tmp`, `LAMBE_STATEAPI_ENABLE=true`, runner/xcode serialization |

Every canonical unit sets `LAMBE_MACHINE` to the profile name, so a daemon on
`nucbox` writes as `lambe@nucbox` and one on `macmini-andrew` writes as
`lambe@macmini-andrew` even if a hostname changes. Units also set
`LAMBE_STATEAPI_ENABLE=true`, which makes the daemon publish its loopback
state API descriptor under the state directory so abacus (and `lambe global`)
can discover live worker, gate, and PR state. `--state-dir DIR` bakes
`LAMBE_STATE_DIR` into the unit if the state directory is not the default.
No tokens or secrets are written into a unit; agent and GitHub credentials
stay in the user's normal config or credential store.

Linux units create `%h/.cache/lambe/tmp` before starting and put
`~/.local/bin` and mise shims on `PATH`; `systemd` runs the daemon with
`Restart=on-failure` and stops it with `TimeoutStopSec=45` (exit code 3 means
the lock is already held and is not a failure). On `macmini-andrew`, the
launchd agent uses `KeepAlive`, `Nice=10`, `LowPriorityIO`, and
`ProcessType=Background`. It deliberately does not wrap the daemon in
`gh-runner-slot-lock.sh` or hold `GC_MAC_XCODE_LOCK`: doing so would block
every build while lambe idles. Instead its `PATH` puts the factory xcode guard
directory (`~/Code/gascity-config/runtime/mac-tools/bin`) ahead of
`~/.local/bin`, so agent builds serialize through the same slot lock as
`xcode-run` and GitHub runner jobs.

Render and validate without touching the service manager:

```sh
lambe service render --host nucbox                       # unit to stdout
lambe service render --host nzxt --output ~/.config/systemd/user/lambe.service
lambe service render --host macmini-andrew --output ~/Library/LaunchAgents/com.lambe.daemon.plist
lambe service validate --host nucbox
lambe service validate --host macmini-andrew --file ~/Library/LaunchAgents/com.lambe.daemon.plist
```

`render` and `validate` accept `--binary`, `--config`, `--home`, `--path` and
`--state-dir` when rendering; `validate --file FILE` checks an existing unit
against the profile. `validate` exits 1 and names the failing directive or
plist key when a unit is not canonical. `--output` writes mode `0600` with
parent directories `0750`. Cross-host previews (`render`, `validate`,
`install --host ... --dry-run`, and `--root DIR`) work on any OS; a live
`install --host` refuses to run for a host whose OS does not match the current
machine. `--host` cannot be combined with `--label`, and `--manager` must
agree with the profile.

### Bootstrap task

`mise run bootstrap` builds `lambe`, installs the binary atomically at
`~/.local/bin/lambe` (override with `LAMBE_BOOTSTRAP_BIN=/path/to/lambe`), and
runs `lambe service install --host HOST` with any extra install flags:

```sh
mise run bootstrap -- nucbox --dry-run     # preview the canonical systemd unit; writes no files
mise run bootstrap -- nucbox               # build, install binary, enable/start
mise run bootstrap -- macmini-andrew       # run on the Mac; launchd agent
mise run bootstrap -- nzxt --force         # replace a differing unit and restart
```

The task forwards `--config`, `--path`, `--state-dir`, `--dry-run`,
`--no-start`, `--force`, and `--root` to `lambe service install`. After the
first Linux install, run `loginctl enable-linger "$USER"` once so the user
unit survives logout. Re-run the task (or `lambe service install --host HOST
--force`) after moving the binary or changing the config path.

### Custom and isolated units

`lambe service install | status | uninstall` generates and manages a launchd
user agent (macOS, `~/Library/LaunchAgents/com.lambe.daemon.plist`) or a
systemd user unit (Linux, `~/.config/systemd/user/lambe.service`). The
generated unit differs from a copy-pasted example in ways that matter for
stalls: it bakes in a PATH for the configured tools (service managers
start with a minimal one), gives the daemon 45s to run its kill ladder before
the OS kills it, and on macOS creates the log directory
(`~/Library/Logs/lambe/daemon.log`), without which launchd fails the job
silently.

```sh
lambe service install --dry-run      # print the unit and where it would go
lambe service install                # write it and load it
lambe service install --force        # replace a unit that differs (reload)
lambe service status                 # unit file + launchd/systemd state
lambe service uninstall
```

`--path DIR[:DIR]` appends directories to the unit's PATH for tools installed
somewhere the installer cannot see. `lambe doctor` compares the unit's config
and PATH with what it checked: a unit that runs a different config is reported
with that config's path (check it with `lambe doctor --config FILE`, or
reinstall with `--force`), and a harness missing from the unit's PATH is a warning.

`--label NAME` installs under another launchd label / systemd unit name
(`dev.me.lambe-test`, `lambe-test.service`) with its own log file, for a second
or throwaway daemon; pass the same flag to `status` and `uninstall`, and
`--label NAME` to `lambe doctor`. If `LAMBE_STATE_DIR` is set when you
install, the unit carries it. `uninstall` waits for launchd to finish stopping
the daemon before it returns.

`--root DIR` writes the unit under DIR instead of `$HOME` and never calls
launchctl/systemctl, for inspection and tests; `--no-start` writes without
loading; `--manager launchd|systemd` overrides OS detection. Restarting the
daemon after a config change: `lambe service install --force`. On Linux, also
run `loginctl enable-linger "$USER"` to keep the unit running after logout.

## Run a disposable task

Try the full loop before pointing lambe at a tracker you care about. Install
[Beads](https://github.com/gastownhall/beads) (`bd`) and authenticate
[Pi](https://github.com/badlogic/pi-mono/tree/main/packages/coding-agent) with
your model provider. Lambe starts Pi when eligible work appears. For Codex or
another ACP agent, see [Agent harnesses](REFERENCE.md#agent-harnesses).

Run this in a fresh terminal. It creates a local tracker with one task, a
separate state directory, and a workspace hook that supplies the task's input.

```sh
mkdir -p "$HOME/Code"
demo=$(mktemp -d "$HOME/Code/lambe-demo.XXXXXX")
cd "$demo" || exit
git init -q
bd init --non-interactive --prefix demo --skip-agents --skip-hooks
lambe init -non-interactive -config "$PWD/lambe.yaml"

cat > WORKFLOW.md <<'EOF'
---
hooks:
  after_create: "printf 'hello, lambe!\\n' > input.txt"
---

Complete this task in the current workspace: {{ issue }}
EOF

cat >> .beads/formulas/keep-tests-green.formula.toml <<'EOF'

[gate]
type = "shell"
command = "test \"$(cat greeting.txt)\" = 'HELLO, LAMBE!'"
EOF

bd create 'Write an uppercase copy of input.txt to greeting.txt' --type task
export LAMBE_STATE_DIR="$PWD/state" LAMBE_WORKSPACE_ROOT="$PWD/workspaces"
lambe run -config "$PWD/lambe.yaml"
```

Lambe runs the gate in the agent's workspace and closes the task when the check
passes. Watch the daemon output, then press Ctrl-C and confirm the closure with
`bd list --status closed` in the demo directory.

## The sync model

lambe is a single writer to the tracker. Each tick it:

1. pulls the machine's local clone,
2. writes claims, status transitions, heartbeats, and gate results,
3. pushes.

Consequences for humans:

- Owner edits (changing priorities, adding items) should flow through the same
  clone the daemon uses — push to the shared remote and let the daemon pull —
  or stop the daemon first (`systemctl --user stop lambe.service` / `launchctl
  bootout gui/$(id -u)/com.lambe.daemon`), edit, push, then start it again. Never commit directly into the
  daemon's working clone while it is running.
- Everything the daemon writes is fenced by Beads claims, so even if a second
  supervisor points at the same tracker, work is not double-assigned.

## Heartbeat, TTL, and reclaim

The liveness machinery rests on three invariants. Keep them true in any config
change:

- TTL must be greater than the sync interval — the heartbeat must be able to
  reach the remote tracker before the old one expires.
- Grace must be greater than the sync interval — a slow push must not read as
  a dead agent.
- Reclaim fires at roughly 2× TTL — an unclaimed item waits one full TTL to
  expire plus headroom before another agent picks it up.

Reclaim is OFF unless `supervisor.auto_reclaim: true` is set; it is meant for
several hosts sharing one Dolt server. See [MULTI-MACHINE.md](MULTI-MACHINE.md)
for when to enable it and the proof of the ownership fences.

Agents do not wait for the tick: the next turn, a due retry, or a new task in a
freed slot starts about a second after the event that allows it. The tick sets
how soon Lambe notices changes made by others, and how often it evaluates
formula triggers and repeats a gate that could not be evaluated.

Default pacing: tick 10s, heartbeat 150s. If you lengthen the tick, lengthen
the heartbeat proportionally.

The daemon heartbeats every claim it holds each `heartbeat_interval`. Crashed-host claims are reclaimed by an external `bd reclaim --older-than 10m`; the daemon does not run a reaper.

## Orphaned claims

A claim this actor holds that recovery cannot resume (no durable continuation
state, typically left by an older daemon) is kept and heartbeated, because its
agent might still be alive. Left alone, a large pile of them used to flood the
tracker with `bd heartbeat` calls. Now:

- The heartbeat loop beats live work first, orphans second, and never runs
  more than 4 beats at once. A round that exhausts its 30s budget means the
  tracker is saturated, so the next rounds are skipped with backoff, and each
  round starts after a small random delay.
- After `supervisor.orphan_claim_ttl` (default 1h, counted from when the claim
  first blocked and persisted across restarts) the daemon stops heartbeating
  the claim, provided its recorded agent is provably gone. The lease then
  expires on its own (or `auto_reclaim` / `bd reclaim` picks it up). A claim
  whose agent may still be alive keeps heartbeating.
- Startup recovery inspects claims 4 at a time, each time-boxed, and a pass
  is capped at 15s per tick, so new issues dispatch while old claims are still
  being checked. A blocked claim is re-checked every 5 minutes.
- Checkpoints of closed issues are dropped.

`lambe status` shows an "orphaned claims" section (issue, age, owner,
workspace present, reason), and `lambe doctor` warns when any exist.

```sh
lambe claims list                    # the same table, from checkpoints
lambe claims release ISSUE           # release one orphan back to the open pool
lambe claims release --force ISSUE   # skip the workspace and agent checks
```

`release` is the only way lambe releases such a claim. Without `--force` it
refuses when the claim is not a recorded orphan, its workspace still exists, or
its recorded agent is not provably dead. The release is guarded by this
actor's identity, so another host's claim is never touched.

## Configuration

Every config key, its type, default, environment variable and meaning is in the
generated [configuration reference](reference/config.md). Unknown keys and
values of the wrong type are rejected at load time, so a typo fails loudly
instead of silently using a default. Two knobs deserve a note here:

- `supervisor.bd_timeout`: raise it (180s) on a slow embedded hub; see
  [slow embedded Dolt](solutions/slow-embedded-dolt.md).
- `supervisor.orphan_claim_ttl`: see [Orphaned claims](#orphaned-claims).

## Stalls and quiet tool calls

`supervisor.silence_timeout` (default 10m) is how long an agent may emit
nothing. A silent agent is probed (Pi) or killed (every other harness) and the attempt is
retried after the failure backoff (10s, doubling). A tool call that is still
running does not count as silence, so a long build or test run is never
mistaken for a stall; `supervisor.turn_timeout` (default 1h) still bounds the
whole turn, tool calls included.

Pi compacts a conversation that has outgrown its model's context before it
accepts the next prompt, which can take minutes. The same two limits apply to
that wait.

## Provider limits with Claude Code and Antigravity

A turn that fails on a provider limit is put back to wait without using up an
attempt. Lambe reads Claude Code's structured fields first: the HTTP status,
the error category, and the reset time of the rejected usage window. Error text
is a fallback, and the only signal `agy` gives. Without a reset time Lambe
waits 15 minutes. What the agent writes in its own messages is never treated
as a limit.

Both CLIs retry short limits themselves before they report one. `agy` does so
without printing anything, so keep `supervisor.silence_timeout` above five
minutes when you use it.

To continue on another harness instead of waiting, set `fallback_harness`. The
task is deferred only when every harness in the list is limited or unavailable.
See [Failover](OVERRIDES.md#failover).

Other tasks do not repeat the discovery: while every harness they could use is
limited they stay unclaimed in the queue, and Lambe tries the harness with one
task now and then to notice an early recovery. An idle daemon with a full queue
therefore usually has `harness limited; new tasks will not start on it` in its
log. See [Shared limits](OVERRIDES.md#shared-limits).

## Needs-human

A work item lands in needs-human when:

- it hits the attempt cap (default 8) without passing its gates,
- a Pi agent fails three times in a row before it takes the prompt, or
- its gates fail in a way lambe knows is not transient (e.g. a `gh:pr` gate
  reporting a review block).

Resolve it by reading `lambe status`, fixing the underlying cause (often in
the repo or the tracker item itself), then resetting the item's attempts in
the tracker. lambe picks it up on the next tick; there is no resume command to
run.

## Desktop client

[Abacus](https://github.com/andrew-bierman/abacus) can show Lambe queues and run
status. Lambe runs independently through `lambe run` or its launchd/systemd unit.
See the [state API contract](api/state-api.md) for client setup and controls.

## Log lines to watch

Structured logs go to stdout; the service manager captures them
(`journalctl --user -u lambe -f` / `log stream --predicate
'process == "lambe"'`).

- `claim` / `release` — work items entering and leaving an agent's ownership
- `gate` with result — every verified-completion check and its outcome
- `reclaim` — a dead agent's work being picked up; frequent occurrences mean
  agents are dying, not that lambe is flaky
- `needs_human` — an item exhausted its attempts or hit a hard gate failure
- `sync error` — pull→write→push failed; persistent failures usually mean a
  remote conflict (see the sync model) or lost credentials
- `panic contained; the daemon continues` — a bug in Lambe hit one task, one
  heartbeat or one reclaim round; please report it with the logged `stack`. The
  task is retried with backoff as a failed attempt, or only its gate is if the
  agent had finished; the other tasks go on. A panic in the scheduling loop, in
  a stage of a multi-stage workflow or in an agent's event stream still ends the
  daemon, and the service manager restarts it.

## ghx (optional)

At multi-agent scale, many concurrent agents hammering the GitHub API will
rate-limit. ghx is an optional `gh` caching proxy: install it, point the
`gh`-family gates at the proxy via config, and agents share a warm cache. This
is a config-level adoption — the gate seam does not change.
