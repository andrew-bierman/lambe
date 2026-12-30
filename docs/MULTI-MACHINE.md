# Multi-machine operation

How to run Lambe on more than one host against one Beads tracker, what is
guaranteed, and how to reproduce the proof. The shared-tracker results were
proven against an isolated throwaway Dolt server, never a production tracker.

- [Design](#design): one daemon per machine, one shared tracker.
- [Worker hosts](#worker-hosts): one daemon running agents on other machines.
- To add, retry or stop a task on another machine, use `lambe act --host NAME`;
  see [Operator actions](REFERENCE.md#operator-actions). If the answer is lost
  after an apply, the outcome is `unknown`: resend with the same key.
- To list queues across machines, see `lambe global --all-hosts` in
  [OPERATIONS.md](OPERATIONS.md).

## Design

- One Lambe daemon per host, each with a distinct actor. `lambe run` writes as
  `lambe@<machine>`, where machine is the short hostname unless the `machine`
  (`LAMBE_MACHINE`) or `actor` (`LAMBE_ACTOR`) config key overrides it; set one
  if two hosts could share a hostname.
- One live `dolt sql-server` owns the database. Every host's `.beads/` points
  at it (`bd init --server --external --server-host H --server-port P`). Claims
  are atomic server-side, so only one host wins a contested claim.
- All hosts that are clients of the same server are ONE bd replica. Leave
  `BEADS_NODE_ID` unset (or give every client of the store the same value), or
  bd's replica guard will skip peers' leases.
- bd's lease TTL is fixed at 5 minutes. A healthy daemon renews it every
  `supervisor.heartbeat_interval` (default 150s).
- Leases live in an ephemeral table on the server (`leases`); they are only
  meaningful on that one server. Do not federate leases across independent
  Dolt remotes; use the shared-server shape instead.

- A daemon with [many stores](OPERATIONS.md#many-stores) claims in each as
  `<actor>/<store>`, so the same rule holds: keep the base actor distinct per
  host. Server-mode stores have no local change signal and are polled, at most
  `multiplex.idle_poll` apart when quiet.

Ownership fences in Lambe (all four are covered by tests below):

1. `bd update --claim` is atomic; the loser gets `tracker.ErrLostRace`.
2. `bd heartbeat` by a non-owner fails; Lambe maps it to `tracker.ErrNotOwner`.
3. A worker whose heartbeat reports `ErrNotOwner` is cancelled
   (`reconcileWorkers`, `internal/symphony/workers.go`).
4. The gate closes with `bd update --if-assignee <actor>`; a stale owner's
   green gate is refused (`gate.ErrCloseRace` -> `GateErr`), never published.

## Automatic reclaim (default OFF)

```yaml
supervisor:
  auto_reclaim: false    # default
  reclaim_grace: 10m     # only used when auto_reclaim is true
```

With `auto_reclaim: true` the daemon runs `bd reclaim --older-than <grace>`
every tick. It reverts `in_progress` issues whose lease expired more than
`reclaim_grace` ago to `open`, so a surviving host can claim them. Config
validation requires `reclaim_grace` > tick interval.

Enable it on exactly one tier of hosts: the shared-server deployment above,
where one daemon dying must not strand work. Leave it off for a single host
(restart recovery already adopts orphans), for per-host embedded trackers, and
whenever a human wants to see stranded work before it moves. The reaper is
unscoped: it reclaims any stale lease on the server, not only Lambe's. With 5m
TTL the default 10m grace means a dead host's work moves after about 15m. Never
set the grace below the TTL plus your worst pause (sleep, GC, partition); a
live-but-paused owner is protected only by fences 2-4, which stop it on wake.

## Worker hosts

The design above runs one daemon per machine. One daemon can also run agents on
other machines over SSH. The two combine: every daemon may have worker hosts.

```yaml
machine: desk
capabilities: [linux]
hosts:
  - name: mini
    transport: ssh
    target: me@mini.local      # an ssh destination; defaults to the name
    worker: true
    capabilities: [macos, xcode]
    workspace_root: ~/lambe-ws # default ~/.local/state/lambe/worker-workspaces
    max_concurrent: 2          # default 1
    max_load: 1.5              # load per CPU above which it takes no new work
    env: ["PATH=/opt/homebrew/bin:/usr/bin:/bin"]
worker:
  local: true                  # false runs agents only on worker hosts
  local_max_concurrent: 0      # no extra cap on this machine
  offline_grace: 10m
  probe_interval: 30s
  probe_timeout: 10s
```

The daemon keeps the claim, checkpoints, retries, and tracker writes. On the
worker host it creates the workspace, runs hooks, starts the agent, and runs
`shell` gates. `gh:run` and `gh:pr` gates query GitHub from the daemon's machine.
Changing these keys needs a daemon restart. `agent.max_concurrent_agents` still
caps the total. `lambe run --symphony` does not use worker hosts.

With [many stores](OPERATIONS.md#many-stores) in one daemon, all stores share the
worker hosts: `max_concurrent`, `local_max_concurrent`, and health checks apply
once, not per store. Each store gets its own directory below `workspace_root`.

### Requirements on a worker host

- `ssh -o BatchMode=yes TARGET true` works: a key or agent, a known host key,
  and no prompt.
- `sh`, `awk`, `sleep`, and a `ps` that accepts `-A -o -p`. BusyBox `ps` and
  images without `ps` do not work.
- The agent is installed and logged in. Commands run under `sh -lc`, which reads
  `~/.profile` but not `.zprofile` or `.bashrc`, so set `PATH` in `env` if needed.
- `workspace_root` is private to one daemon. Two daemons sharing one would stop
  each other's agents.

### Daemon packaging

Each fleet host runs one daemon under its canonical OS service unit, generated
from `internal/ops` host profiles. The unit pins `LAMBE_MACHINE` to the host
name, so the actor stays `lambe@<host>` regardless of hostname changes, and it
enables `LAMBE_STATEAPI_ENABLE=true` so abacus and `lambe global` can discover
live worker and gate state.

| Host | OS | Manager | Unit path | Default config |
|---|---|---|---|---|
| `nucbox` | Linux | systemd user | `~/.config/systemd/user/lambe.service` | `~/.config/lambe/config.yaml` |
| `nzxt` | Linux | systemd user | `~/.config/systemd/user/lambe.service` | `~/.config/lambe/config.yaml` |
| `macmini-andrew` | macOS | launchd agent | `~/Library/LaunchAgents/com.lambe.daemon.plist` | `~/Library/Application Support/lambe/config.yaml` |

Linux units use `Restart=on-failure`, `Nice=10`, and
`TMPDIR=%h/.cache/lambe/tmp`; the macOS agent uses `KeepAlive`, `Nice=10`, and
a per-user `TMPDIR` under `~/.cache/lambe/tmp`. On `macmini-andrew`,
`xcode-run` and GitHub runner jobs share `gh-runner-slot-lock.sh` /
`mac-xcode`; the long-lived lambe launchd job must not wrap itself in that lock
or hold `GC_MAC_XCODE_LOCK` (that would block builds while lambe idles).
Instead its `PATH` puts the factory xcode guard directory ahead of
`~/.local/bin`, so agent builds serialize through the same lock.

```sh
mise run bootstrap -- nucbox            # build, install ~/.local/bin/lambe, enable systemd unit
mise run bootstrap -- nzxt
mise run bootstrap -- macmini-andrew    # run on the Mac; bootstrap launchd agent
lambe service render --host nucbox      # preview without installing
lambe service validate --host nucbox --file ~/.config/systemd/user/lambe.service
```

A live `lambe service install --host HOST` must run on the matching OS; use
`--dry-run` or `--root DIR` to preview another host's unit from anywhere. On
Linux, run `loginctl enable-linger "$USER"` so the unit runs without an active
login. See [service management](OPERATIONS.md#service-management) for render,
validate, and install details.

`lambe doctor` contacts each worker host and looks for the agent there.
`env` values and harness profile `env` are sent over the connection's standard
input, not on a command line. The daemon's own environment is not sent, though
`SendEnv` in your ssh configuration still applies.

### Choosing a host

| Label | Meaning |
|---|---|
| `lambe/machine:<name>` | Run only on that machine: a daemon's own or a worker host |
| `lambe/requires:<capability>` | Run only where every required capability is listed |
| `lambe/prefers:<capability or host>` | Prefer a match, but run elsewhere if none is free |

Among eligible hosts that are online, below their concurrency limit, and below
`max_load`, the most preferences wins, then the fewest active runs, then this
machine, then configuration order. An issue no configured machine could run is
left for another daemon. An issue that could run, but not now, stays unclaimed.
Later turns and retries stay on the same host, where the workspace is.

### Failover

A host is offline when a health check or an operation cannot reach it. Overload
stops only new work.

- **Agent not yet prompted:** the run moves at once, without using an attempt.
- **Agent prompted:** the run waits for its host. After `offline_grace` it
  starts again on another eligible host as a new attempt, from the full prompt
  in a new workspace. Uncommitted work on the lost host is not carried over.
- **During a gate:** the gate is held, and does not count toward escalation.
- **Pinned with `lambe/machine:`, or no other eligible host:** the run waits.

The old agent may still be running on a host that is cut off but alive. It cannot
close the issue, because only the daemon runs gates and writes to the tracker, but
it can still push commits or call other services. Choose `offline_grace` with that
in mind. When the host returns, its leftover agent and workspace are not cleaned
up automatically; the log names them ("left behind").

The offline clock restarts with the daemon. Work placed on the daemon's own
machine never moves.

### Why not Rex

`transport: rex` works for `lambe global`, but not with `worker: true`. Rex runs
programs in terminals and has no way to carry an agent's standard input and output
as a clean protocol stream. Use SSH for workers, including to machines you also
reach through Rex.

## Reproduce

Prerequisites: `bd` 1.3.x, `dolt`, Go via mise. In this repo:

```sh
# Check 1-3 at CLI level (loopback, ~1 min; backdates the lease instead of
# waiting 5 minutes; REAL_EXPIRY=1 waits it out):
ROUNDS=20 scripts/multihost-proof.sh

# Automated tests for checks 1-4 (need dolt on PATH; skip without it):
LAMBE_TEST_BD=1 go test -race -run MultiHost ./internal/tracker ./internal/gate

# Cross-machine: on host A (binds the server to one tailnet/LAN address only):
BIND=<A tailnet ip> PORT=33992 scripts/multihost-remote-proof.sh
# On host B, with the password printed in A's $ROOT/pw (throwaway):
SERVER=<A tailnet ip> PORT=33992 DBPW=<pw> sh scripts/multihost-peer.sh
```

The server user is a throwaway created inside a temp dir; both scripts delete
their state on exit. Never point them at a real tracker.

## Results

Run 2026-11-20. Host A: MacBook Pro, bd 1.3.4, dolt 2.7.5. Host B: Mac mini
(`macmini` Rex host), bd 1.3.2, over Tailscale (A bound to its tailnet IP).

| # | Check | Local (A + simulated B, loopback) | Real Mac mini over Tailscale |
|---|---|---|---|
| 1 | One winner per contested claim | 20/20 rounds, exactly one winner (A=9 B=11); Go test 8 rounds | 30 issues raced concurrently: every issue has exactly one owner (mac=21, mini=9), no double wins |
| 2 | Healthy lease survives | `bd reclaim --older-than 0s` by B left A's live claim; B heartbeat refused | Mac heartbeated 40s while the mini ran reclaim + heartbeat 6 times: claim never moved, every mini heartbeat refused |
| 3 | Peer recovers after owner disappears | lease backdated, reclaim, B claims, A heartbeat/release then `ErrNotOwner` | Mac claimed and went silent; mini recovered after the REAL 5m lease expired (317s on the mini, 321s on the Mac), then Mac's late heartbeat was refused |
| 4 | Lost owner cannot publish completion | `TestMultiHostLostOwnerCannotPublishCompletion`: A's green gate after B took over (and after reclaim to unowned) returns an error verdict; issue unchanged, not tombstoned. Mutation check: with an unguarded close the test fails | not run |

Notes:

- Check 4's worker-stop half (a heartbeat reporting `ErrNotOwner` cancels the
  run) is covered by the existing symphony loop tests with a fake tracker
  (`TestRetryStandsDownAfterClaimLost`); the real-bd tests prove the signal
  (`ErrNotOwner`) and the completion fence, not a full daemon-to-daemon run.
- The mini ran bd only (as a client of A's server), not a Lambe daemon. No Lambe
  daemon pair was run end to end.
- Server binding: A's server was bound to its Tailscale address only, with a
  throwaway `bd` user and password (Dolt's `root` is loopback-only).
- bd 1.3.2 (mini) against a server initialised by bd 1.3.4 worked.
