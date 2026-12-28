<div align="center">

<img src="docs/assets/lambe-mascot.png" alt="Lambe, a friendly Lambeosaurus" width="140">

# Lambe

**Keep your coding agents working. Know when the work is actually done.**

[![CI](https://github.com/andrew-bierman/lambe/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/andrew-bierman/lambe/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/andrew-bierman/lambe)](https://github.com/andrew-bierman/lambe/releases/latest)
[![Go Reference](https://pkg.go.dev/badge/github.com/andrew-bierman/lambe.svg)](https://pkg.go.dev/github.com/andrew-bierman/lambe)
[![Go version](https://img.shields.io/github/go-mod/go-version/andrew-bierman/lambe)](go.mod)
[![License: GPL-3.0-or-later](https://img.shields.io/badge/license-GPL--3.0--or--later-blue.svg)](LICENSE)

</div>

Lambe is a supervisor for coding agents. It takes work from your
task queue, runs an agent on each
task, restarts the ones that stall, and marks a task done only when your
checks pass.

Lambe follows the [Symphony](https://github.com/openai/symphony) spec for
agent supervisors and adds durable state and claim fencing on top. It isn't
affiliated with OpenAI.

<p align="center">
  <img src="docs/assets/dashboard.png" alt="The Lambe terminal dashboard in a Rex window, showing a queue of runs with live agent output" width="900">
</p>

## Why Lambe

- **Done means verified.** A task finishes when its completion gate passes
  (a shell command, a GitHub Actions run, or a pull request check), not when
  the agent process exits.
- **Stalls and crashes recover.** Lambe notices a silent agent, retries with
  backoff, and resumes from a checkpoint after a restart. After the attempt
  limit, the task goes to a human with the reason attached.
- **Bring your own tools.** Beads, GitHub Projects (`github-project`), or a task-store adapter for the queue, [Pi](https://github.com/badlogic/pi-mono/tree/main/packages/coding-agent),
  Codex or any [ACP](https://agentclientprotocol.com) agent for the work,
  [Rex](contrib/rex/README.md) or any terminal for watching.

## Quickstart

```sh
curl -fsSL https://raw.githubusercontent.com/andrew-bierman/lambe/master/scripts/install.sh | sh
lambe init     # from your project, choose a harness and task store
lambe doctor   # verify the setup before starting
lambe run      # start the supervisor
```

Install an agent and a task store, then add a `[gate]` completion check to the
starter formula before running Lambe. The default setup uses Pi and
[`bd`](https://github.com/gastownhall/beads). You can select another ACP agent
or supply a [task-store adapter command](docs/TASK-STORE-ADAPTERS.md) during
init. Run `lambe doctor` after editing the formula.

Other ways to install:

```sh
brew install andrew-bierman/tap/lambe        # macOS and Linux
go install github.com/andrew-bierman/lambe/cmd/lambe@latest
```

**Supported platforms.** macOS, Linux, and Windows on amd64 and arm64.
Prebuilt release archives target macOS and Linux; native Windows binaries can
be built with `go install github.com/andrew-bierman/lambe/cmd/lambe@latest` or
`go build ./cmd/lambe`. On Windows, Lambe uses `LockFileEx` file locks,
Windows Job Objects for process-tree cleanup, creation-time process identity
verification, and Windows Service Control Manager (SCM) via
`lambe service install` (requires an Administrator prompt). Windows caveats:
shell completion gates, workspace hooks, and `--symphony` mode expect a POSIX
`sh`/`bash` on `PATH` (for example Git for Windows); there is no `SIGHUP` live
config reload (restart the service with `lambe service install --force`); and
Rex integration is Unix-only.

Each [release](https://github.com/andrew-bierman/lambe/releases) also has
`.deb`, `.rpm`, and `.apk` packages for amd64 and arm64. They install
`/usr/bin/lambe` and an example unit under `/usr/share/doc/lambe/examples/`;
no service is enabled. Every release artifact (archives, deb/rpm/apk, SBOMs,
`checksums.txt`) is signed with cosign and carries a build attestation; see
[docs/RELEASING.md](docs/RELEASING.md#verifying-a-release) to verify them.

The installer verifies the archive against the release checksum (and the
cosign signature when `cosign` is on your PATH) and puts
`lambe` in `~/.local/bin`. Set `LAMBE_VERSION` to pin a release. Prefer to
read it first? It is [scripts/install.sh](scripts/install.sh), and archives
are on the [releases page](https://github.com/andrew-bierman/lambe/releases).

## Tour

### Terminal dashboard

Try the dashboard with sample tasks using an installed `lambe`. This
read-only view needs no agent, task store, or daemon.

```sh
curl -fsSL https://raw.githubusercontent.com/andrew-bierman/lambe/master/examples/demo/snapshot.json | lambe tui --snapshot -
```

`lambe tui` attaches to a running daemon (quitting it leaves the daemon
running). Queue shows ready, active, and blocked work with live agent output.
Press `:` for the command palette, `1` `2` `3` to switch views, `/` to filter.

<p align="center">
  <img src="docs/assets/stalled.png" alt="A stalled run selected in the Queue view" width="900">
</p>

Attention gathers everything that needs you: retries, failed gates, stalled
(silent) runs, and blocked tasks with the reason and dependency IDs. History keeps recent
attempts and their outcomes.

<p align="center">
  <img src="docs/assets/attention.png" alt="The Attention view with a retrying, an escalated, and a blocked task" width="440">
  <img src="docs/assets/history.png" alt="The History view with recent attempts" width="440">
</p>

### Narrow terminals and split panes

The layout adapts. In a 40-column split it shows one pane at a time and fits
more runs per page, so the dashboard can sit beside your shell.

<p align="center">
  <img src="docs/assets/dashboard-mobile.png" alt="The dashboard in a narrow Rex split next to a shell pane" width="900">
</p>

### Rex

Rex users can open the dashboard from the command palette, search live and
archived runs, and show daemon status as a badge. See [Lambe in Rex](contrib/rex/README.md).

For a desktop view of Lambe queues, use [Abacus](https://github.com/andrew-bierman/abacus).

## Supported agents

| Agent | How | Notes |
| --- | --- | --- |
| [Pi](https://github.com/badlogic/pi-mono/tree/main/packages/coding-agent) | default | Reopens its saved workspace session after a restart |
| Codex | `lambe init -harness codex` | Through the [Codex ACP adapter](https://github.com/agentclientprotocol/codex-acp) |
| Codex app-server | `lambe init --harness codex-app-server` | Direct stdio protocol |
| Claude Code | `lambe init --harness claude` | Direct stream-json protocol; resumes its saved session |
| Antigravity | `lambe init --harness agy` | Direct stream-json protocol; resumes its saved conversation |
| Other ACP agents | `harness: acp` | Named agent or explicit argv, for example OpenCode |

Setup details are in [Agent harnesses](docs/REFERENCE.md#agent-harnesses).

## Kick off work from events

Lambe periodically scans the task store. To dispatch sooner, configure a
`wake_command` that waits for a task-store notification and exits successfully
when new work may be ready. Lambe then scans using the usual workflow labels
and claim checks. The command runs in the task-store directory and Lambe
restarts it after it exits. Its exit status is the notification. Lambe
resolves relative executable paths from the config directory. Restart
Lambe to apply a change to the command.

```yaml
wake_command: [./bin/wait-for-task-event]
supervisor:
  tick_seconds: 30
```

For CI, alerting, or a webhook receiver, the loopback state API can [enqueue an
existing task into a named workflow](docs/api/state-api.md#post-apiv1enqueue)
with an idempotency key. A successful enqueue asks the scheduler to run
immediately. A producer that already updated the task store can instead
[request a refresh](docs/api/state-api.md#post-apiv1refresh-is-a-mutating-operator-action).

## Completion gates

Gates live in the configured formula directory and run when the agent
says it is finished. Three kinds ship today: `shell`, `gh:run`, and `gh:pr`.
A rejected gate counts as a failed attempt and the task is retried.
[Run a disposable task](docs/OPERATIONS.md#run-a-disposable-task) walks
through a throwaway tracker, one task, and a shell gate.

## Overrides and failover

Put personal run settings in `overrides.yaml` beside your config file, or in an
untracked `.lambe.local.yaml` in the task-store directory. An untracked
`WORKFLOW.local.md` beside `WORKFLOW.md` overrides its front matter. Edits to
these files apply from the next claim, without a restart. For daemon settings,
an untracked `config.local.yaml` beside `config.yaml` layers over it. When a harness reports a provider limit,
`fallback_harness` names the ones to try next.

```yaml
# overrides.yaml
global:
  harness: claude
  fallback_harness: [agy, pi]
projects:
  api:
    env: {LOG_LEVEL: debug}
```

`lambe run` also has flags for these settings. See
[Overrides and failover](docs/OVERRIDES.md) for precedence and every key.

## More than one machine

Lambe claims work through the configured task store, so two supervisors can share a tracker
without taking the same task. Configure `global.peers` to aggregate multi-host
State API feeds in `lambe global`; see [Multiple machines](docs/MULTI-MACHINE.md).

## FAQ

**Does Lambe write code?**
No. It runs the agent you configure and supervises it. Lambe decides when to
retry, when to stop, and whether the result passed your checks.

**What happens if the daemon or my machine restarts?**
Lambe keeps checkpoints in its state directory and resumes pinned workflows,
attempts, and retry deadlines. See
[Keeping the daemon running](docs/REFERENCE.md#keeping-the-daemon-running)
for launchd, systemd, and Windows Services (`lambe service install`).

**Will agents touch my other tasks?**
Only tasks that match your configured `labels`. On a shared tracker, set
labels so Lambe claims just its own lane.

**What do agents have access to?**
Whatever the `lambe` process has: your environment, filesystem, and
credentials. See [SECURITY.md](.github/SECURITY.md).

**Is there a stable API?**
An opt-in local state API serves JSON on loopback behind a per-start bearer
token—including `/api/v1/status`, `/api/v1/config`, `/api/v1/claims`, and a
built-in `/mcp` endpoint. The contract is in [docs/api/state-api.md](docs/api/state-api.md).
Scripts that do not want the API can run `lambe status -json` (the same
snapshot shape, read from the tracker) and `lambe state-dir -json` (where
the state directory and descriptors are).

**Why is it called Lambe?**
Lambe is named for Lambeosaurus, a dinosaur whose hollow crest may have amplified its calls like a horn. We chose it as a nod to the Symphony spec that Lambe implements. [Research on the crest](https://pmc.ncbi.nlm.nih.gov/articles/PMC13644884/)

## How it relates to other projects

- **[Symphony](https://github.com/openai/symphony)** is the specification
  Lambe targets at commit `8001b52`. See the [conformance audit](docs/SYMPHONY.md).
  Lambe adds durable state
  and claim fencing on top and is not affiliated with OpenAI.
- **[Beads](https://github.com/gastownhall/beads)** is the default task tracker and
  the source of truth for what is queued and claimed.
- **[Rex](contrib/rex/README.md)** is a terminal multiplexer Lambe integrates
  with. It is optional.

## Documentation

| | |
| --- | --- |
| [Operations guide](docs/OPERATIONS.md) | Run a disposable task, day-to-day operation |
| [Reference](docs/REFERENCE.md) | CLI exit codes and completions, harnesses, workflows, restart behavior |
| [Configuration reference](docs/reference/config.md) | Every config key, default and environment variable (generated) |
| [Overrides and failover](docs/OVERRIDES.md) | Per-project, store and role run settings, and fallback harnesses |
| [Troubleshooting](docs/TROUBLESHOOTING.md) | Symptoms, causes and fixes; start with `lambe doctor` |
| [Glossary](docs/GLOSSARY.md) | Symphony, Beads, gates, attempts, claims, leases, workflows |
| [Upgrading](docs/UPGRADING.md) | What to do on each upgrade and what changed |
| [Architecture](docs/ARCHITECTURE.md) | Contributor overview: package map and design decisions |
| [State API](docs/api/state-api.md) | The versioned local JSON contract |
| [Multiple machines](docs/MULTI-MACHINE.md) | Sharing one tracker across hosts |
| [Releasing](docs/RELEASING.md) | How releases are cut and versioned |
| [Roadmap](ROADMAP.md) | Current milestones and open directions |
| [Changelog](CHANGELOG.md) | Release notes |

## Contributing

Run `scripts/e2e` on Linux or macOS with Python 3.9+ and the Go version in `mise.toml`. The suite builds Lambe and exercises the installer script, setup and missing-gate diagnostics, CLI exit codes, config and state discovery, the README snapshot TUI in a real PTY, loopback state API recovery, and MCP server startup. Real Beads-backed walkthrough flows also run automatically when `bd` is on `PATH` (or required when `LAMBE_TEST_BD=1`); without `bd`, those cases skip and no Beads installation, credentials or agent is needed. Scratch files go under `~/.cache/lambe-e2e`, or `LAMBE_E2E_ROOT` if set. The suite refuses to start when a Beads tracker exists above that location, because `bd` would find and use it.

Issues and pull requests are welcome. Start with
[CONTRIBUTING.md](CONTRIBUTING.md). Report security problems privately, as
described in [SECURITY.md](.github/SECURITY.md).

## License

Lambe is licensed under the [GNU General Public License v3.0 or
later](LICENSE). The Symphony specification (Apache-2.0) and Beads (MIT) are
attributed in [NOTICE](NOTICE).
