# Changelog

All notable changes to lambe will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed

- `lambe tui` no longer calls a healthy daemon stale or wedged when `supervisor.tick_seconds` is above 90. The daemon now publishes how old its loop heartbeat may become (`LoopLimits` in `lambe logs --json`), and `lambe tui` and `lambe doctor` both use that, also after a reload. For an older daemon they work it out from the configuration. (#287)
- With `multiplex.enable` and `stateapi.enable`, a running task no longer makes its embedded Beads store rebuild the whole status report every tick. The daemon took its own heartbeat on the claim for a change to the store, which cost six extra `bd` commands a tick. (#286)
- Resuming a large Pi conversation no longer fails after 30 seconds. Pi compacts it before accepting the prompt, and lambe now waits for that as long as `supervisor.silence_timeout` and `supervisor.turn_timeout` allow. A Pi agent that fails three times in a row before it takes the prompt parks the task as needs-human, like one that cannot start. (#278)
- A turn whose last reply was cut off at the output token limit fails with that reason and is retried, instead of counting as finished work. This covers Pi, ACP agents and Claude Code.
- After a restart, a turn that was put off (a provider limit, for example) resumes once its time has passed. It used to stand still with "session recovery blocked", because the tracker had reopened its issue.
- A shell gate that moves its task itself, for example to needs-human with its own reason, is no longer overwritten by "attempt cap reached" on the last attempt. (#277)
- On a GitHub Project, releasing a claim no longer moves an issue that was parked or blocked meanwhile back to Todo.
- An agent that cannot start three times in a row parks the task as needs-human instead of retrying for ever.
- The daemon now really parks a refused run: its tracker wrapper hid the park operation.
- `lambe status` shows why an issue needs a human, not only its last gate output.
- A provider's "unknown model" refusal also parks the task instead of retrying.
- A turn the provider refuses for good, such as a model the key does not allow or an invalid API key, parks the task as needs-human with the provider's message instead of retrying. Pi's conversation is set aside, so a later retry does not resume it on the refused model.
- Inside a multi-stage workflow, a provider refusal in any stage also parks the task as needs-human with the provider's message. It sets aside that stage's conversation and retries nothing, instead of counting as an ordinary stage failure.
- A formula pour that failed or was interrupted recovers on the next scan: lambe adopts the molecule it left, or pours again. It no longer stops until the ledger is edited by hand.
- `lambe status` shows why a run is waiting to retry, in a new `LAST ERROR` column.
- An idle daemon on a large GitHub Project no longer rereads the whole board back to back, which could use up the account's API quota. A read that takes 2s or more serves the regular scans that follow for three times its duration, at most 2 minutes. Claims, writes, lookups of running tasks, `lambe act` and enqueue still read live; on a board of more than 100 items, lookups, claims and heartbeats read only the items concerned, and writing one does not reread the rest. While GitHub refuses reads for its rate limit, scans pause for 1 minute, then up to 10. (#243)
- Retrying a stopped or escalated task keeps its workflow's `gate_dir` and run settings. In 0.25.0 the retried run was judged by the task store's default gates.
- The Rex transport uses one session per call and ends it. It left one session behind on the remote host on every call, which could fill the host's session limit. A session whose local lambe is killed now ends itself, and a stalled result copy is retried.
- `lambe act` and enqueue no longer wait forever behind ticks that outlast the tick interval, as on a large GitHub Project. An action reads the project once for its checks, and `lambe act` now waits 2m by default.
- `stop` on a GitHub Project says which status it will set, and refuses without writing when the board has neither `status_needs_human` nor `Blocked`.

### Added

- `lambe act` and `POST /api/v1/actions` work when one daemon supervises several stores (`multiplex.enable`). `lambe act` finds the store that has the task; `--store NAME`, or `store` in the request, chooses one when several have the same ID. (#284)
- A workflow stage can have a `when` shell command that decides, just before the stage starts, whether it runs or is skipped. It can send hard tasks to another model. See [Order and concurrency](docs/REFERENCE.md#order-and-concurrency).
- `stateapi.actions` turns operator actions on separately from read access. It is off by default, so enabling the state API no longer lets a client add, retry or stop tasks.
- `lambe global --json` lists the tasks waiting for a person in `needs_human` per queue, and state API `needs_human` items carry a `title`.
- `lambe act add|retry|stop` runs those actions from the command line, on this machine or with `--host` on another over SSH or Rex. See [Operator actions](docs/REFERENCE.md#operator-actions).
- `POST /api/v1/actions` adds, retries or stops one task (`abacus.action.v1`), with a preview, an idempotency key and an `actions.jsonl` audit log. See [the state API](docs/api/state-api.md#post-apiv1actions).
- Multi-stage workflows: `stages` (or `dag`) in `WORKFLOW.md` splits an issue into a dependency graph of agents, each with its own prompt, harness and gates. Stages can run in parallel, read upstream output in their prompts, and keep completed work across retries and restarts. `lambe doctor` validates the graph, and now also checks the files of named workflows. See [Multi-stage workflows](docs/REFERENCE.md#multi-stage-workflows).
- Untracked local overlays: `config.local.yaml` beside the config file layers over it (defaults < config file < local file < `LAMBE_*` environment), and `WORKFLOW.local.md` beside a `WORKFLOW.md` merges its front matter over the tracked workflow, so harness, model, gates and hooks can be changed per checkout without editing tracked files. Both must be private regular files; `--symphony` ignores `WORKFLOW.local.md`. See the [configuration reference](docs/reference/config.md) and [WORKFLOW.local.md](docs/OVERRIDES.md#workflowlocalmd).

- Run settings (harness, model, turn limit, hooks, gates, agent environment and supervisor timeouts) can be overridden per project, store and role in `overrides.yaml`, per checkout in `.lambe.local.yaml`, in `WORKFLOW.md`, or with `lambe run` flags such as `--harness-override` and `--override KEY=VALUE`. File edits apply from the next claim without a restart. See [Overrides and failover](docs/OVERRIDES.md).
- `fallback_harness` lists harnesses to try in order when a provider limit stops the current one. The switch does not use up an attempt, and the task is deferred only when no harness in the list is available.
- `lambe init` lists the install command for a chosen harness or Beads when it is missing, says how to fix a missing adapter command, and can write a commented starter `overrides.yaml` (`--overrides`, or when asked).
- The state API snapshot reports usage totals (`codex_totals`) and the latest provider rate limits (`rate_limits`), and runs carry the tracker's display `identifier`.
- Worker hosts: one daemon can run agents, hooks, and shell gates on other machines over SSH (`hosts` with `worker: true`, and `worker.*`). `lambe/requires:` and `lambe/prefers:` labels route by capability, `lambe/machine:` also accepts a worker host, hosts over `max_load` or their concurrency limit take no new work, and runs move when a host stays offline. `lambe doctor` checks each host. See [docs/MULTI-MACHINE.md](docs/MULTI-MACHINE.md).
- `lambe global --all-hosts` and `--host NAME` include other machines' queues over SSH or Rex, with a per-host `--timeout`. Offline hosts are reported without failing the command.
- One daemon can supervise many independent task stores: set `multiplex.enable` to run every entry in `trackers`. Stores keep separate locks, actors, claims, checkpoints and workspaces, a broken store is retried while the others run, `multiplex.max_workers` caps agents across all of them, and quiet embedded Beads stores start no subprocess. See [Many stores](docs/OPERATIONS.md#many-stores), including what to drain before enabling it on existing stores.
- `--store NAME` on `status`, `logs`, `tui`, `claims`, `enqueue` and `mcp` selects one store. Without it, `status`, `logs` and `tui` cover all stores, and `lambe doctor` checks each one.
- `lambe run` warns when several trackers are configured but only the first is supervised.
- Added `claude` (Claude Code) and `agy` (Antigravity) as built-in harnesses. Both run over the CLI's own stream-json mode with resumable sessions, steering, abort, usage stats, the silence and max-run watchdogs, and provider-limit detection. Select one with `harness:`, `workflows[].harness`, or a `harnesses[].driver` profile.
- Added [ROADMAP.md](ROADMAP.md) summarizing shipped capabilities, upcoming milestones, and open decisions.
- Expanded `scripts/e2e` and the `E2E` GitHub Actions workflow (now running with pinned `bd` and `LAMBE_TEST_BD=1`) to codify the QA walkthrough flows: `scripts/install.sh` resolution and API-blocked fallback, first run without and with a real Beads tracker (`init`, `doctor`, `enqueue`, `run`, `status`, `global`, `logs`, lock contention exit code 3, clean `SIGTERM`), `config`/`state-dir`, CLI exit-code matrix, README snapshot TUI in a real PTY, and `lambe mcp` handshake.

### Changed

- GitHub Project trackers now require `owner`, `project_number` (alias `project`) and `repo` in the config. The old defaults (`andrew-bierman`, `5`, and `<owner>/lambe`, built from the configured owner) are gone, so configs that omit them fail to load with an error naming the missing key until all three are set.
- A harness that cannot start, because it is missing, signed out or broken, now fails over to `fallback_harness` within the same attempt, as a provider limit does. Before, every task kept failing on it while the fallbacks stayed idle. New tasks of that store stay off the harness until one task manages to start it again. See [Harnesses that cannot start](docs/OVERRIDES.md#harnesses-that-cannot-start).
- Work no longer waits for `supervisor.tick_seconds` between steps. When an agent finishes or a retry comes due, the daemon starts the next turn, the fallback harness or a new task in the freed slot within about a second, and it dispatches at startup instead of one tick later. Formula triggers and retries after gate errors keep the tick's pace.
- A provider limit that one task hits now applies to the whole daemon, across stores. New tasks go straight to a fallback harness, or stay unclaimed in the queue when there is none, instead of each starting an agent to hit the same limit. One task probes the limited harness after 1 minute, then less often up to every 15 minutes, so an early recovery is noticed. See [Shared limits](docs/OVERRIDES.md#shared-limits).
- `codex.command` in `WORKFLOW.md` reaches the shell as written. Lambe used to expand `$VAR` itself while loading, which broke commands that use shell variables. Tracker credentials in it are still rejected.
- A tracker path outside any git repository now uses only its own `.beads`. `bd` searches parent directories, so a path without a database silently read and wrote a parent's tracker, such as `~/.beads`. Point the config at the parent, or export `BEADS_DIR`, to share one on purpose. Git repositories, linked worktrees, and `.beads/redirect` work as before.
- `lambe status` no longer reads queue readiness, which it never printed, so it makes fewer tracker calls.
- Config values that used to be accepted and misread are load errors: durations without a unit (`silence_timeout: 30` meant 30 nanoseconds), dotted keys, malformed `trackers` entries, and a project `.lambe` that cannot be read. See [Upgrading](docs/UPGRADING.md#unreleased-next-release).
- A Pi turn that ends on a provider error is no longer treated as finished work. An exhausted quota defers the run without using an attempt, and any other error fails the turn with the provider's message.
- Shell gate output is cut to its last 32 KiB in retry prompts and checkpoints too, and a runaway gate no longer fills the daemon's memory.

### Fixed

- The state API accepts a portless bracketed IPv6 `Host` such as `[::1]` when bound to `::1`, and answers 405 rather than 404 to a percent-encoded `claims/release`, `runs/spawn` or `runs/cancel` reached with the wrong method.
- The TUI shows `due`, not `in 0s`, for a retry whose wake time has arrived.
- `go install github.com/andrew-bierman/lambe/cmd/lambe@latest` works again. It failed for v0.12.0 to v0.16.0 because the module held a test file named `nul`, which Go does not allow.
- GitHub releases show their release notes. They were blank.
- Crash recovery no longer refuses to stop a leftover agent or hook process group because one of its processes was starting a program or exiting at the moment it was checked (Linux).
- `env.NAME` run settings now reach agents on worker hosts, not only local ones.
- With `worker.local: false`, `lambe run`, `lambe doctor`, claims and harness failover no longer require the agent to be installed on the daemon's own machine.
- Reloading the configuration with `SIGHUP` keeps the workflow given to `lambe run WORKFLOW.md` when one daemon supervises many stores.
- `lambe status` reports a failed read of deferred runs instead of printing that there are none.
- `lambe_spawn` refuses a closed issue. It used to create a duplicate issue or return a run that never started.
- Multi-stage workflows: parallel stages no longer crash the daemon when one of them fails over between harnesses more than once. A stage gate that cannot be evaluated always reaches a human after 5 errors, even when a parallel stage's gate passes in between. A stage interrupted twice in a row keeps its turn count.
- A run whose gate errors mix failures and pending checks is handed to a human when Lambe gives it up, instead of being released and started over.
- `WORKFLOW.local.md`: a tracked workflow whose front matter holds only comments no longer crashes Lambe, a different `harness` drops the tracked `model`, `dag` and `stages` replace each other, and correcting the file's permissions applies it without another edit.
- Stopping the daemon while it cleans up a finished run on a worker host no longer leaves that run's workspace there for good. The cleanup gets up to 10 seconds to finish.
- A workspace whose creation or removal was cut short, by a daemon crash or a file that cannot be deleted, is created again with `after_create` instead of being reused half-finished.
- A run whose gate printed several megabytes of output is restored after a restart. Its checkpoint used to be written but was too large to read back.
- Worker hosts: arguments containing backslashes arrive intact with a fish login shell, an `ssh` client killed on the daemon's machine counts as a lost connection, a process record truncated by a host crash no longer blocks its workspace, and a host whose account cannot run commands is offline.
- The Pi driver replaces an agent that exited between turns, no longer counts non-protocol output as a sign of life, and no longer loses a finished turn when Pi exits right after it.
- ACP agents are no longer cut off after ten times the silence timeout when no turn timeout is set. A turn whose agent disconnects reports the exit status, and an agent that closed its output but kept running is stopped.
- Claude and agy limits that give a reset date, or a delay in weeks, months or milliseconds, wait the right time. A clean exit is no longer a failure when a background process keeps stderr open. A Codex app-server that exits during a turn reports its exit status.
- `lambe run` exits 3 when another daemon with the same state directory already serves the store through a symlinked path or beside other trackers.
- A multiplexed daemon no longer ignores `SIGTERM` or `SIGINT` while reloads are pending, uses a freed worker slot at once while a store finishes a scan, and reloads stores that are still opening.
- A `SIGHUP` reload applies `labels` to new claims (without named workflows) and `tick_seconds` to a single-store daemon.
- Stores whose path contains `[`, `*` or `?` are noticed when written instead of being polled.
- `lambe status` works when `.beads` is group-readable and the `needs-human` status is not configured. Gate output summaries no longer contain terminal codes or broken characters.
- Config: piped files (`--config <(...)`) work, and blank or padded values and section-named environment variables such as `LAMBE_MULTIPLEX` no longer reset settings.
- `lambe doctor` no longer hangs when a `rex` or `bd` wrapper does. `lambe service install` writes correct systemd units for paths with `$` and resolves a relative `LAMBE_STATE_DIR`, and `lambe service --manager` with an unknown name exits 2. `lambe setup rex` keeps a symlinked `init.lua` and accepts a relative `--dir`. The dashboard strips 8-bit control characters from errors, and `install.sh` refuses to install over a directory named `lambe`.
- `br-sqlite` adapter: the ready list matches `br ready`, completed tasks stay closed, and unknown statuses no longer fail the refresh. Deleting a task no longer blocks later exports, a failed export no longer reports a committed write as failed, and stale supervisors cannot defer another's claim or reopen closed work. Simultaneous first calls no longer fail with "database is locked", and Python 3.9 and 3.10 work.
- A task adapter response over 16 MiB is reported as such.
- Starting the daemon no longer replaces a Beads project's own custom statuses (`status.custom`); `needs-human` is added to them.
- `gh:run` and `gh:pr` gates read only `gh`'s standard output, so a warning on stderr no longer turns every check into a gate error.
- A shell gate whose command is blank is a configuration error; it used to pass every task.
- `lambe mcp` answers a malformed, unsupported or oversized message with a JSON-RPC error instead of exiting, and `lambe_spawn` refuses an `issue_id` containing spaces or control characters.
- The state API answers paths such as `/api/v1//state` with the JSON 404 instead of a redirect, and a wrong method on an issue id containing an escaped slash with 405.
- `lambe run` no longer dies when whatever reads its log output goes away.
- `WORKFLOW.md`: a byte order mark or trailing blanks on `---` no longer turn the settings into prompt text, empty settings get their defaults, and one numeric or null state name no longer drops every per-state limit. A missing file, invalid YAML and front matter that is not a map are now distinct errors.
- Override files: a half-written save is never applied, a second YAML document is an error instead of being ignored, a project name matches a store configured through a symlink, an invalid `max_turns` is always reported, and one bad edit is logged once even when it breaks several roles.
- A scan that sees a task's own deferral early no longer cancels that write half-way.
- Retry entries record why the attempt failed. Workspace hook starts are logged, and hook output in errors is cut to its last 4 KiB.
- In Symphony mode, `GET /api/v1/{issue}` accepts the display identifier, and every log record about an issue carries `issue_id` and `issue_identifier`.
- `scripts/e2e` refuses to run where `bd` would find a real tracker above its scratch directory. `LAMBE_E2E_ROOT` moves that directory.
- Pi extensions can no longer hang a run by opening a dialog. Lambe answers every dialog request with a cancellation and logs it; it never approves one.
- A Pi session running a [pi-swarm](https://github.com/huggingface/pi-swarm) team is finished only when the swarm is. The completion gate used to run, and the team was killed, as soon as the coordinator's turn ended.
- The Pi driver no longer hangs when the agent stops reading stdin or closes stdout without exiting, no longer spawns an agent after `Close` or several on concurrent starts, and no longer kills a healthy agent after it answered a probe.
- After a daemon crash on Linux, agent processes that outlived their group leader are recognized by a per-run marker (`LAMBE_AGENT_RUN`) and stopped, so the task resumes. Unmarked groups, and macOS, keep the claim blocked as before.
- Claims: a claim lost as its worker returns no longer leaves the agent running or drops a saved continuation, a claim recorded despite a `bd` error is recovered without a restart, and lost claims leave the live view.
- An interrupted turn is replayed when its claim was reclaimed during a daemon outage, a blocked claim keeps the output its gate needs, and `after_run` also runs for attempts that reconciliation cancels.
- `WORKFLOW.md` edits made during startup, or while a claim keeps failing, reach the next claim.
- Deferring a task is guarded by owner and status, so a stale supervisor cannot park another's claim or reopen a closed task. A tracker outage is no longer mistaken for a lost claim when the task id or error text contains "claim" or "lease".
- `bd` and adapter calls that succeed while a leftover child holds their output are no longer reported as failed.
- `gh:run` gates on a commit SHA or a PR work: every workflow run on the commit must finish with at least one success, and any failure is red. `gh` now runs in the attempt's checkout.
- Gate output is cut to its last 32 KiB for tracker comments; larger output made the write fail, so a rejected task was never escalated. A failed closing comment no longer reopens a finished task.
- ACP: closing during startup or starting concurrently no longer leaks agents, an agent that exits between turns is restarted on its session, and tool updates without a status no longer confuse the silence watchdog. A Codex app-server watchdog kill lets the server stop its tools first.
- The state API bounds slow request bodies to 5 seconds and its shutdown drain to 3, and `lambe mcp` cancels in-flight calls on `SIGTERM`.
- `lambe logs -follow` reports a stopped daemon once and no longer drops output across attempts and restarts.
- `lambe service install --force` restarts a changed systemd unit and waits for launchd to stop the old job.
- `lambe init` no longer walks above `$HOME` when searching ancestor directories for an existing Beads store.
- `lambe init` no longer creates `.beads/` when no Beads tracker exists, prints quoted working next steps (`bd init`, a fail-closed starter `[gate]` formula, then `lambe doctor`), and `lambe doctor` now requires an initialized Beads store instead of treating an empty `.beads/` directory as healthy.
- `scripts/install.sh` now sends `GITHUB_TOKEN` when set and falls back to the `releases/latest` redirect when `api.github.com` rate-limits or fails.
- Legacy claim discovery now yields between checkpoints when its recovery budget expires and resumes on a later tick.
- Repeating `lambe enqueue --apply` for a task already on the selected workflow now skips the redundant tracker write in both text and JSON modes.
- Pi commands now report a closed pipe once the response stream ends, even if the agent still accepts input.
- Gate escalation now ends the session on the worker instead of mutating coordinator state from the worker goroutine, so an escalated issue can be dispatched again once it is re-readied, without a daemon restart.
- A gate evaluation interrupted by shutdown is retried instead of counted toward escalation, so a `SIGTERM` during the fifth consecutive gate error no longer deletes the workspace.
- `supervisor.attempt_cap` now reaches the gate escalator; it was validated and reported but the cap stayed at 8.
- Heartbeat backoff no longer overflows after a long tracker outage, which stopped heartbeat rounds until restart.
- The kill ladder returns as soon as a process group exits on `SIGTERM` instead of always waiting out the grace period, which removes a 30-second startup stall per recovered orphan.
- Command task-store adapters may send `"result": null` beside an `error`; the error code (`lost_race`, `not_owner`, `frozen`) is no longer masked as a malformed response.
- `attempts` rows from a command task-store adapter that belong to another session are rejected instead of being used to stop that session's agent.
- The Rex shell client passes `--autostart=false` on every call, reports the exit code and stderr of a failed `rex` command, and gives sanitized or truncated run ids a hash suffix so distinct runs no longer share one status record.
- A workspace hook cancelled by shutdown is reported as canceled, not as a timeout.
- The state API answers 405 with an `Allow` header for every wrong method on a known endpoint, including `PUT`, `PATCH`, `DELETE`, and `POST /api/v1/{issue}`, which previously answered 404.
- An issue deleted, blocked or deferred while its agent works is let go. The daemon used to retry the release until it was restarted, and in rare cases stopped starting new work.
- `after_run` also runs when a run is aborted between `before_run` and the agent, so a lock shared by the two hooks no longer blocks the retry.
- A session checkpoint that cannot be used after a restart is kept as `<issue>.json.unreadable` instead of being overwritten.
- Editing the file behind a symlinked `WORKFLOW.md` reloads the workflow.
- A workspace hook left running by a killed daemon is stopped before the next daemon uses or removes that workspace (Linux; other systems log a warning).
- Edits to a gate formula apply from the next claim with the default workflow, without a restart or a `WORKFLOW.md` change. Runs already claimed keep the gates they started with, and a formula that does not parse now blocks new claims instead of failing after the agent has run.
- A gate that finishes after another host claimed the issue, or after someone closed it, no longer moves that issue to needs-human.
- Hooks and shell gates that print very large output no longer use unbounded memory. Only the last 1 MiB is kept.
- Heartbeats, recovery, `lambe claims list` and `lambe status` see every claim when the tracker caps the rows it returns.
- A gate rejection recorded after an interrupted write is no longer lost, temporary snapshot files left by a killed daemon are removed at the next start, and run history that cannot be read at startup is logged.
- Stopping `lambe run` while it opens its tracker exits 0, and stopping it no longer waits up to 30 seconds for a final status read.
- br-sqlite: issues reopened after needs-human are picked up again, and a resumed attempt keeps its recorded agent process, so recovery after a crash can stop it.
- ACP agents that send updates very quickly, or replay a long history when a session resumes, no longer lose their connection. An agent that exits between turns is replaced even if a process it started still holds its output open.
- Cancelling a run or stopping the daemon gives Claude Code and agy time to save the conversation before they are killed.
- The Codex app-server harness no longer kills a turn at `supervisor.silence_timeout` while a tool call is running, and replaces a server that exited even if its stderr is still held open. Symphony's stall timeout is unchanged.
- When pi exits before accepting a prompt, the run reports the exit status and is retried. A run cancelled at that point stops pi.
- `lambe tui` always exits on `SIGTERM` or `SIGINT`; it could hang with the terminal in raw mode. Ctrl-C in an editor or shell opened from it no longer closes the dashboard.
- Commands no longer query the terminal's colors at startup, which stalled every command for five seconds on terminals that do not answer.
- `lambe global` reads queues larger than 1 MiB, such as stores with thousands of blocked tasks.
- `lambe mcp` exits 0 when `SIGTERM` or `SIGINT` stops it. `lambe_spawn` returns the tracker's real issue ID and uses an existing issue instead of creating a duplicate, a prompt with a very long first line no longer makes it fail, and `lambe_cancel` fails when it has no process to stop instead of reporting the run as canceled.
- `lambe enqueue`, the enqueue API and the dashboard's Move use the completion gates that override files set, and `lambe doctor` counts them. `lambe enqueue` shows the harness that will run, and fails when another client gave the task a different workflow at the same time.
- An `--override` with a mapping no longer discards earlier flags for the same section.
- Configuration that was silently ignored is now an error: a second YAML document in a config file, a user config that is a dangling symlink, and `lambe init --project` in the home directory. A `supervisor.tick_seconds` too large to represent is rejected instead of crashing the daemon.
- `lambe setup rex` writes valid Lua for directories with unusual Unicode characters, and `lambe service install` keeps a custom `XDG_CONFIG_HOME` in the systemd unit.
- Bash and zsh completion complete partly typed subcommands, `lambe help` topics, flags after an argument, and file names with spaces.

## [0.15.1] - 2026-12-08

### Changed

- `lambe doctor` names the config file a service unit actually runs when it differs from the one checked, and gives both ways to resolve it instead of only `service install --force`. It also warns when the harness executable is missing from the unit's own PATH.
- The "cannot find agent executable" error lists the PATH that was searched and how to fix it for a launchd/systemd service.

### Added

- `lambe service install --path DIR[:DIR]` appends extra directories to the unit's PATH.

## [0.15.0] - 2026-12-07

### Added

- `lambe global` shows active work from local supervisors alongside available readiness rows.
- The TUI can move open, unassigned tasks between named workflows on supported stores and confirm task closure or deletion.
- The Symphony profile renders typed Liquid prompts and passes workflow policy overrides to the Codex app-server.

- Run a workflow-owned Symphony scheduler with the read-only command tracker and Codex app-server using `lambe run --symphony WORKFLOW.md`.
- Discover local supervisor queues with `lambe global`, create tasks with `n` in the TUI, and rename open, unassigned tasks on supported stores.
- Choose a detected harness during setup, configure named harness profiles and command task stores, and wake the daemon on task-store notifications.
- Open a read-only dashboard from a JSON snapshot with `lambe tui --snapshot FILE`.
- Keep a project-level config in `.lambe/config.yaml`. It beats the user config (and loses to `--config` and `LAMBE_CONFIG`). Inspect it with `lambe config path|show [--global|--project]`, create it with `lambe init --project`.
- `lambe global --json` reports each queue's `config_path` and `project_dir`, and `lambe global --project` narrows the machine-wide list to the current project.

### Changed

- The terminal dashboard adapts its framed queue and preview panes to the window, with pinned status and keyboard shortcuts.
- Rex daemon sessions and badges are opt-in. Run panes distinguish instances that share a task ID, and the demo is available as a standalone JSON snapshot.

### Removed

- Retired the standalone LambeDash macOS app. Abacus provides the desktop view of Lambe queues.

## [0.14.0] - 2026-12-06

### Added

- The state API reports whether a refresh request queued a new supervision cycle or was coalesced with an existing refresh. The regular polling schedule continues.

### Changed

- The README points desktop users to Abacus for viewing Lambe queues.

## [0.13.0] - 2026-11-25

### Added

- `lambe enqueue --json` prints one object (`schema_version`, `issue`, `workflow`, `applied`, `would_add_label`) instead of prose; exit codes are unchanged.
- Docs: the glossary now links each term to the code or documentation it is grounded in, and defines Beads, Gate, Claim, Lease, Attempt, and Needs-human in more depth (thanks @avaldivieso-meraki, issue #82).

### Changed

- ACP agent teardown no longer always waits the full 3 s after the agent exits: it stops waiting as soon as the SDK has read the agent's stdout to EOF (thanks @harryhawwy69, #131). If a descendant keeps the pipe open the 3 s bound still applies.
- Dependencies: `github.com/coder/acp-go-sdk` v0.13.5 to v0.20.0 (tool-call update fields are now `Patch` values, error data is raw JSON; no behavior change for supervised agents; verified against codex-acp and opencode).

### Fixed

- Daemon: a SIGHUP config reload no longer races the heartbeat, tick, and state-surface goroutines; the running config is now published as an atomic snapshot that every reader loads.
- A config file or `WORKFLOW.md` larger than 1 MiB is now rejected up front instead of being handed to the YAML parser, whose duplicate-key handling is quadratic on hostile input.

### Contributors

Thanks to @harryhawwy69 (#98, #126, #130, #131) and @avaldivieso-meraki (#85).

## [0.12.0] - 2026-11-24

### Added

- Docs: the Rex README now has a compatibility matrix by Rex preview and API revision, an error table, troubleshooting driven by `lambe_check` output, and the OSC status mapping; `docs/solutions/rex-mutations.md` proposes mutating palette actions for the owner to decide (issue #59).
- TUI: `r` (force a snapshot refresh, already bound) is now in the `?` help overlay and the footer hints. A pending `y` copy prefix lapses after 3 seconds with a toast instead of swallowing the next key, and OSC 52 copies inside tmux are wrapped in tmux's DCS passthrough (needs `set -g allow-passthrough on`). The run details Phase row of a stopped daemon shows the dimmed `(running)` form the list rows use.
- TUI: copy and open actions. `y` then `y`/`i` copies the selected issue ID, `w` its workspace path and `o` its last output through an OSC 52 clipboard write (output is capped to its last 48 KB; tmux needs `set-clipboard on`). `o` opens the run's workspace in the file manager (`open`, or `xdg-open`) and `O` in `$EDITOR`. Each also has a palette entry showing its key. Opening a Rex tab is not wired yet because the Rex surface package has no tab-opening call.
- TUI filter rework: `/` now matches what the table shows (id, title, the PHASE word such as `stalled` or `escalated`, and workflow name) by case-insensitive substring with best matches first, so `/passed` no longer matches escalated rows. Scope a term with `phase:`, `wf:`, `id:` or `title:`; all terms must match. The filter survives switching views, highlights matches, shows `(n of m)` and has a clearer empty state.
- TUI: `LAMBE_THEME=light|dark|auto` and `COLORFGBG` choose the palette, and the terminal background query is capped at 200 ms, so the first frame no longer waits 5 s when the terminal never answers.
- `lambe setup rex` now adds a managed, marker-delimited block to Rex's `init.lua` (opt out with `--no-init`), validates the new file with `rex config check --json` before replacing `init.lua` and leaves it untouched if Rex rejects it, can bind suggested keys under a `cmd+shift+l` prefix with `--keys` (skipping keys already bound per `rex keymap --json`), prints a machine-readable plan or result with `--json`, and `--uninstall` removes the block.
- Docs: a generated configuration reference (`docs/reference/config.md`, checked by a Go test so it cannot drift from the code), a real contributor `docs/ARCHITECTURE.md` (the planning-era document moved to `docs/research/`), `docs/TROUBLESHOOTING.md`, `docs/GLOSSARY.md`, `docs/UPGRADING.md`, and a documentation index in the README.
- `lambe completion bash|zsh|fish` prints shell completions generated from the help text. The Homebrew formula installs them, the deb/rpm/apk packages ship them under the standard vendor completion directories, and the release archives include a `completions/` directory.
- Rex: run output can open as a split beside the pane you ran the action from (`placement=split` or `placement = "split"` in `lambe.config.lua`), an already-open run tab is found in any session on the server instead of being duplicated, and run tabs stay open after the run finishes so its output stays readable.
- Rex: **Lambe: Needs You…** lists only the runs waiting on a human. **Open Run…** now sorts needs-you runs first (`▲`), shows plain-language phases, hides `attempt 0 · turn 0`, counts workflow runs per distinct issue, and explains empty lists (stopped daemon, no runs, unknown workflow).
- A luajit test suite for the Rex integration (`luajit contrib/rex/test/run.lua`, CI job `rex-lua`) with a strict `rex` stub, version profiles for Rex preview.16, .19, and .21, and golden picker rows. `lambe_check` now returns a machine-readable report (plugin version, Rex API revision, picker availability, binary, doctor output) and fails when `lambe doctor` fails.

### Changed

- A running run that is silent past `supervisor.stall_after` now needs you: it appears in the dashboard's Attention tab (and its count), in the `Attention` field of `lambe logs --json --brief` (reason `stalled · silent 4m`), and so in the Rex "Needs You" picker. One rule, `daemon.StalledFor`, now drives the Queue's red `stalled` rows too; the dashboard used a fixed 2-minute threshold and now follows `supervisor.stall_after` (default 5m, as the state API and `lambe doctor` already did). A stopped daemon's rows are never stalled. `daemon.NeedsAttention` takes `now` and the threshold.
- Rex badges (OSC 7501): a run that needs a human now shows as `blocked` (an escalated gate asks for permission, an interrupted or stalled run asks a question) and a red gate shows as `error`. Each run reports under its own record `lambe/<issue>` with its issue id as the title and a one-line message, so several runs no longer overwrite each other's badge. The supervisor loop's phases drive the badges, not only MCP-started runs. The daemon clears every lambe record when it exits, and writes badges only when its output is a terminal (under launchd or systemd stdout is a log file).
- Rex surface: the daemon no longer creates a new Rex session for every run it starts. It reuses one session per agent, named `lambe-<agent>`, and finds it again by name after a restart. Detection no longer treats `REX_SERVER` as evidence of Rex (only `REX_SESSION` or a `rex ls` probe do).
- Rex integration: the Lua reads `lambe logs -json -brief` (no agent output, far smaller) and falls back to plain `-json` when the installed lambe predates `-brief`. `lambe setup rex` help now lists `--no-init`, `--keys` and `--json`.
- `lambe logs --json --brief` prints the live snapshot without each run's agent output (about 10x smaller on a 2,500-run snapshot), adding per-run `AgeSec`, an `Attention {Reason, AgeSec}` field for runs that need a human, and `LambeVersion`. The dashboard's Attention view and this field share one rule, `daemon.NeedsAttention`. The Rex "Needs You" picker already reads `Attention`. The full `--json` output is unchanged.
- TUI: transient messages (`Queued demo-55`, errors) now appear as a toast in the footer for about four seconds instead of replacing the header's health, counts and stall warning. `lambe tui -demo` no longer ages into an all-stalled screen, and a task queued in the demo gets an unused id instead of colliding with `demo-55`.
- The Homebrew package is now a cask (`Casks/lambe.rb`, still macOS and Linux) instead of a formula, because goreleaser deprecated formula publishing. If you installed the formula, run `brew uninstall lambe && brew install --cask andrew-bierman/tap/lambe` once.
- Releases now sign every artifact (archives, deb/rpm/apk packages, SBOMs and `checksums.txt`) with cosign, one `<file>.sigstore.json` bundle each, instead of only `checksums.txt`; verification steps are in the README and docs/RELEASING.md. Release binaries and packages are also reproducible from the commit.
- TUI: `?` opens a scrollable help overlay per view (Queue, Attention, History, run details) generated from the same key table that drives the footer hints, so the two cannot drift. The `:` palette now fuzzy-matches command labels and descriptions and shows each command's key hint. `q` in run details returns to the list before quitting, and `Esc` closes every overlay.
- Rex palette actions now raise failures with the reason (lambe not found, no runs yet, a picker that could not show) instead of only logging them, and say once that the pickers need Rex preview.21 (API revision 17) instead of silently opening the dashboard on older servers. `lambe setup rex` now installs a small managed `lambe.lua` shim plus a `lambe/` module directory, and creates `lambe.config.lua` (with the absolute `lambe` path) for your settings so editing them no longer makes updates refuse. Re-run `lambe setup rex --apply` to migrate an older single-file install (an unedited one updates cleanly; if you edited its `override` variables, move them into `lambe.config.lua` and pass `--force`).
- `lambe status` now prints `orphaned claims: unavailable (reason)` when the orphan scan fails, instead of silently omitting the section.
- CLI help and errors: `lambe --help`, `-h`, `help [COMMAND]` and `--version` print to stdout and exit 0; every command has `-h` usage with examples; usage errors exit 2 with a one-line reason and a `run 'lambe help CMD'` hint (unknown commands say so); one-shot commands print `lambe: message` instead of JSON log lines (`run` and `mcp` keep structured logs). Exit codes are documented in docs/REFERENCE.md.
- `lambe tui` polls cheaply: it stats the snapshot first and skips the read and decode when the file is unchanged, and never overlaps reads. On a 2,500-run snapshot the idle poll drops from 5.1 ms (0.8 MB file) / 13.5 ms (7.5 MB) to 24 µs, about 2.0% / 5.4% of a core at 4 Hz down to 0.01%.
- `lambe doctor --label NAME` replaces `-service-label` (still accepted, prints a deprecation note). `LAMBE_CONFIG` sets the default `--config`.

### Removed

- `contrib/rex/check.lua`, replaced by the hermetic suite and the live `lambe_check` action.

### Fixed

- TUI: windows narrower than 20 columns, ids or workflows containing line breaks, and a very narrow filter prompt or footer no longer overflow the window (found by the new `FuzzViewFits`), and the faint text on the selected row in dark terminals is lighter so it meets WCAG AA contrast.
- `lambe tui` no longer shows a wedged or stopped daemon as healthy. The header always carries a health glyph and word (`● running`, `▲ stale 2m`, `▲ wedged 30m`, `■ stopped 4m`, `○ no data`, `✖ unreadable`) at every width, an unhealthy state adds a banner with the last-update age, rows of a stopped daemon read `◌ (running)` instead of `▶ running`, a missing or corrupt snapshot says so instead of a raw error, runs with recent agent activity are no longer flagged as stalled, and `r` re-reads the snapshot now.
- TUI table: the `×N` history suffix no longer shifts the AGE column, archived retry/interrupted history rows show their age instead of a blank or countdown, and the PHASE column is wide enough for `interrupted`.
- Docs: removed the stale duplicated "Reference" half of `docs/OPERATIONS.md`, the configuration tables that named keys that do not exist (`tick`, `sync_interval` / `LAMBE_SYNC_INTERVAL`), and the broken `#os-level-restart-production` anchor. The README mascot image is 124 KB instead of 795 KB.
- **`lambe init` no longer writes outside the directory you ran it in.** It used to adopt any `.beads` found in a parent directory, including a global `~/.beads`, and write `WORKFLOW.md` and a starter formula there. It now ignores stub `.beads` directories, uses a real ancestor tracker only with `--tracker PATH` (or an interactive confirmation that names the path; never for `$HOME`), and `--non-interactive` refuses with a clear message.
- Unknown keys in the config file are now an error with a "did you mean" suggestion, and a value of the wrong type names the bad input (`supervisor.attempt_cap: expected an integer, got "banana"`) instead of silently reading 0.
- `lambe status -json` (and the state API) emit `[]`, never `null`, for empty `runs`, `needs_human` and `gate_rejections`.
- The ACP client no longer has a data race between `SetLogger` and the SDK's read loop: reads from the agent are held until the logger is installed. This was behind intermittent test failures and could surface as a race report against any ACP test.
- The process watchdog's losing timer no longer parks a goroutine behind the winner's kill ladder (which can run for seconds) when the silence and deadline timers fire together.
- A `hook_timeout_ms` large enough to overflow `time.Duration` is now rejected with a clear error instead of producing a negative timeout (thanks @harryhawwy69, #128).
- The ACP client now prefers reject-always over reject-once wherever the agent lists it, as its documentation always said (thanks @harryhawwy69, #129).

### Contributors

Thanks to @harryhawwy69 (#97, #99, #100, #128, #129) and @avaldivieso-meraki for their first contributions.

## [0.11.1] - 2026-11-22

### Fixed

- `lambe doctor` no longer reports a finished run (phase `stopped: ...`, which the daemon keeps in its snapshot) as silent or unfinished, so it no longer fails with "the watchdog should have reclaimed it" long after a run completed.

## [0.11.0] - 2026-11-22

### Added

- `lambe setup rex [--apply] [--uninstall] [--force] [--dir DIR]` installs the Rex palette actions (`contrib/rex/lambe.lua`). It is a dry run by default, writes only a header-marked `lambe.lua`, never edits your `init.lua` (it prints the snippet and a suggested key binding instead), and refuses to overwrite a file you modified without `--force`.
- Rex: run tabs get a pane title `ISSUE · Workflow · state` (refreshed when you reopen the run, never over a title you changed), and the Open Run picker marks each row `●` live, `◌` stopped daemon, or `○` archived, live runs first.
- `lambe status -json` prints the morning report as a state API snapshot (`GET /api/v1/state` shape) read from the tracker, with no daemon needed; `lambe state-dir [-json]` prints the resolved state directory and the live state API descriptors (never the token).
- `lambe service install|status|uninstall -label NAME` and `lambe doctor -service-label NAME` run a second, isolated launchd/systemd service; `service install` bakes in `LAMBE_STATE_DIR` when set.

- `supervisor.orphan_claim_ttl` (default 1h; 0 keeps the old behavior) stops heartbeating a recovered claim that has no continuation state once its recorded agent is provably gone, so the lease expires on its own. `lambe claims list` / `lambe claims release [--force] ISSUE` and an "orphaned claims" section in `lambe status` surface them, `lambe doctor` warns about them, and release only ever happens on explicit operator action.

- `supervisor.bd_timeout`, `bd_write_timeout`, `bd_max_concurrency`, and `bd_queue_wait` tune the `bd` subprocess limits that were a fixed 60s per call with no cap. The per-call timeout now counts only the process run, not the wait for a slot. `lambe doctor` times a trivial `bd list` and a metadata query on an embedded hub and warns when either is slow, recommending Dolt server mode. See `docs/solutions/slow-embedded-dolt.md`.

### Changed

- `bd` subprocesses are capped (default 3) behind a priority queue: writes (claim, attempt record, close) are served before reads and polls, which are served before heartbeats, so a backlog of heartbeats can no longer delay a claim's attempt record and keep the agent from being prompted.
- Recording an attempt costs one `bd create` (already `blocked`, metadata included) instead of create, show, and update; a re-record is one update. Attempt lookups use one id-addressed `bd list --id` instead of a metadata-field scan. Startup and periodic recovery look claims up in grouped reads of 25 (closed included) instead of one or two `bd` calls per claim. The persist and recovery time-boxes stretch to a raised `bd_timeout` instead of cutting a slow but healthy call short.
- History lists one row per issue showing its latest outcome with an attempt count (`passed ×3`), in the TUI and in `GET /api/v1/history`; restart-interrupted attempts no longer headline a row, and the TUI detail pane lists the attempts. The state API stays contract v1: `attempt_count` and `attempts` are additive fields on each history row (fixtures and `docs/api/state-api.md` updated).
- Issues closed outside lambe stop as `stopped: closed externally` (was `recovered closed issue`): neutral glyph and colour in the TUI, still listed in history. Older persisted history is mapped on read.
- `lambe status` now fills "last-night gate rejections" from a bounded per-instance log (`<state-dir>/gates/<instance>.jsonl`, last 24h) that the daemon appends on every red gate verdict: issue, attempt, time, and gate output stripped of control characters and truncated to 512 bytes. It prints `(none)` when the log was read and is empty, and `(history unavailable)` only when it cannot be read.
- Heartbeats beat live work before orphaned claims, skip rounds with backoff when the tracker is slow, and start after a small random delay. Startup recovery inspects claims in a bounded parallel, time-boxed pass, so new work dispatches while old claims are still being checked (see `docs/solutions/orphan-claim-heartbeats.md`).
- `lambe status` now exits 2 on a usage error (it was 1) and rejects stray arguments (they were ignored).

### Fixed

- Stale claims no longer starve real work: dozens of orphaned claims used to produce thousands of failing `bd heartbeat` calls and serial multi-minute startup recovery on a single-writer hub.
- Local checkpoints of closed issues are removed instead of being re-read on every restart.
- Dashboard: darker secondary text and error red on a light terminal so they meet WCAG AA contrast on the selected row and status bar.
- `lambe service uninstall` on macOS waits for launchd to finish stopping the daemon, so the agent is gone when the command returns.
- `lambe doctor` says when a fixed `stateapi.addr` port is already in use instead of "daemon not running?".
- `lambe init` no longer fails with `read answer: EOF` when stdin is not a terminal, and it says when it adopts a Beads tracker found above the current directory.

### Tests

- The SIGKILL restart test asserts on every platform that an orphaned agent survives its daemon and is reaped before the re-prompt. The Linux-only failure was the fake agent dying of SIGPIPE, not a Lambe difference.

### Documentation

- `docs/release-template/`: reusable release setup (goreleaser, workflow, scripts) for other Go tools.
- `docs/solutions/dolt-server-mode.md`: running the Beads hub on a loopback `dolt sql-server` (measurements, migration script with a writer fence, rollback, scheduled backup, off-machine backup options).

## [0.10.1] - 2026-11-21

### Added

- Homebrew formula: `brew install andrew-bierman/tap/lambe`.
- `.deb`, `.rpm`, and `.apk` packages (amd64, arm64) with an example systemd unit under `/usr/share/doc/lambe/examples/`.
- Keyless cosign signature for `checksums.txt`, an SBOM per archive, and GitHub build-provenance attestations; `scripts/install.sh` verifies the signature when `cosign` is installed.

### Changed

- Release workflow actions are pinned to commit SHAs.

## [0.10.0] - 2026-11-20

### Added

- `lambe version --json` and a `state API` line in `lambe version`; development builds report `vX.Y.Z-dev+<shortsha>`.
- Opt-in `supervisor.auto_reclaim` / `reclaim_grace` (default off) for multi-host deployments sharing one Dolt server, with `docs/MULTI-MACHINE.md` and isolated multi-host tests.
- Configurable machine/actor identity, `stall_after`, `probe_window`, and `gate.check_timeout`.
- `lambe doctor` preflight checks and `lambe service install|status|uninstall` for launchd/systemd units.
- Optional per-workflow `harness:` (pi, codex, or acp) for named workflows.
- Rex: **Open Run by Workflow…**, **Switch Host…** and **Check Setup** palette actions, live and archived runs with the owning machine, and a headless `contrib/rex/check.lua`.
- Mac app: first-run setup guide (finds running daemons, shows the exact `lambe` commands, starts a daemon in Terminal), live output that follows a running run, Rex handoff on the machine that owns the run (`rex -S`), workflow and machine on runs, run actions in a context menu and the menu bar with keyboard shortcuts, Settings (General, Instances, Tools), and `--demo` with richer sample data.
- Mac app packaging: universal, ad-hoc signed with the hardened runtime, with app-icon checks; Developer ID signing and notarization are a drop-in through `APPLE_*` environment variables. First-launch steps for Gatekeeper are documented.

### Changed

- Mac dashboard: run actions, stall display, and instance views; Rex action wiring.
- Expand `docs/OPERATIONS.md` with the harness, workflow, dashboard, tuning, and restart-semantics reference.
- Redesign the terminal dashboard (`lambe tui`): header with daemon health and counts, Queue / Attention / History tabs, an aligned status table, a preview pane (side by side when wide, stacked or drill-in when narrow), and a contextual key-hint footer; it works down to a 40-column Rex split.
- **License:** lambe is now GPL-3.0-or-later (was MIT). Earlier releases remain under MIT.
- Releases now use a single `vX.Y.Z` tag for the CLI and the Mac app; see `docs/RELEASING.md`.
- `scripts/install.sh` installs the latest release by default (checksum still verified) and prints next steps.

### Fixed

- Rex palette: `lambe.lua` now finds `lambe` through the login shell (Rex's `rex.exec` PATH omits `~/.local/bin`, so **Open Run…** failed), honors `LAMBE_REX_BIN` and `LAMBE_REX_STATE_DIR`, marks a stopped daemon's rows, shows each run's workflow and host, reuses an already-open run window, and adds **Open Run by Workflow…** and **Switch Host…**. `lambe logs -json` reports `Alive` and `Machine`, and Rex detection no longer autostarts a Rex server.
- A tool call that is quiet for longer than `silence_timeout` is no longer killed as a stall (Pi and ACP); `turn_timeout` still bounds it.
- ACP no longer closes its event stream under an in-flight emit (data race, possible send-on-closed-channel panic).
- Sessions recovered after a daemon restart no longer fail every gate with "no gate formulas configured" when no gate snapshot was taken at claim time.
- Mac app: selection no longer survives a change of daemon, so another daemon's issue IDs never show over the current one's data; the daemon version no longer renders as "vv0.9.3".
- Mac app screenshots run in the background without activating the app or raising a window.

## [0.9.2] - 2026-11-20

### Added

- Package the Mac dashboard as a universal (arm64 + x86_64) app ZIP with a checksum.
- Explain Lambe and Rex host support in the docs.

### Changed

- Surface stalled runs in the dashboard and polish narrow layouts, tabs, and run rows.

### Fixed

- Bound stalled Pi runs and Beads subprocesses so a hung child no longer blocks the loop.
- Bundle the mascot icon in the macOS app.

## [0.9.1] - 2026-11-20

### Added

- Open Lambe run output from the Rex palette.

## [0.9.0] - 2026-11-20

### Added

- Add the read-only native macOS dashboard under `apps/dashboard`. It attaches to a daemon through the opt-in (`stateapi.enable`, default off), bearer-authenticated local state API and shows queue, attention, history, and run detail.
- Serve the local HTTP state API on loopback with per-instance endpoint descriptors, queue and history reads, and daemon identity plus per-section timestamps in every response.
- Document the versioned wire contract in `docs/api/state-api.md` and pin it with Go-generated fixtures in `testdata/contract/v1/`.

### Changed

- Mark `POST /api/v1/refresh` as a mutating operator action, so read-only clients stay GET-only.
- Simplify installation docs and point them at the dashboard release.

## [0.8.4] - 2026-11-19

### Added

- Show Beads readiness and agent session details in the dashboard.

## [0.8.3] - 2026-11-19

### Changed

- Show compact run rows, stack the inspector, and give run titles more space in the dashboard.

## [0.8.2] - 2026-11-19

### Added

- Route Beads tasks to named workflows.

### Changed

- Make dashboard views visible in the header.

## [0.8.1] - 2026-11-18

### Changed

- Polish release installation and CLI help; the install and first-run walkthrough now work from a fresh setup.

### Fixed

- Batch Beads attempt lookups during hub recovery.

## [0.8.0] - 2026-11-18

### Added

- Add an Attention view for retries and failed gates, with the latest rejection visible in the inspector.
- Add optional Rex actions for opening the dashboard and demo.
- Expose the current issue ID to shell gates.

### Changed

- Make agent output easier to scan with tool-result markers and fewer repeated tool-start lines.

### Fixed

- Keep dashboard controls visible on narrow terminals and keep filtered selection and follow mode stable across refreshes and resizes.
- Bound optional Rex detection and retry timed-out process-binding reads and writes once.

## [0.1.0] - 2026-11-16

- Publish tagged release archives and checksums; keep local development binaries and state separate from production.
- Explain how to view an existing daemon and that quitting the TUI does not stop it.

- Resolve mise-managed Codex adapters before selecting and checking their Node runtime.

- Complete gate bookkeeping when Beads omits closed records from default reads, and reject changed workspace roots before restoring saved work.

- Allow a separate `workspace.root` so trial and production instances can keep their coding directories isolated.

- Bare CLI commands load the configuration written by init and share the configured tracker’s live-view namespace.

- Show live supervisor phases and agent output with `lambe tui` and `lambe logs`, and use the current Rex status protocol and CLI.
- Select and validate the npm Codex adapter’s Node runtime before claiming work.
- Pin generated workflow paths, provide a native Beads starter with automatic triggering disabled during setup, and show upstream module versions in `lambe version`.
- Re-arm recurring responsibilities after their recorded root closes, decode native Beads status arrays, and persist pour intent to prevent duplicate work after ambiguous failures.


### Fixed

- Restart recovery restores owned attempts, turns, retry deadlines, pinned workflows,
  and gate output from private atomic checkpoints. Surviving agents are replaced
  only after verifying their boot and process identity; unprompted persistence
  failures preserve the attempt, and internal records cannot become agent tasks.

- Polling and reconciliation continue while independent agent workers run, with a workflow-configured concurrency limit and bounded worker shutdown. Standard `agent.max_turns` and `agent.max_concurrent_agents` settings are validated.

- Agent turns now use their configured turn and silence limits instead of inheriting the daemon polling deadline. Formula and gate timeouts remain bounded; timed-out triggers do not create work and timed-out gates retry without consuming an agent attempt.

### Development

- Setup tests isolate platform-specific configuration directories on macOS and
  Linux, and duplicated formula test statements no longer prevent compilation.

### Added

- Codex through the maintained ACP adapter, configurable ACP agent commands,
  harness selection during init, and startup checks for missing executables.
  ACP restores advertised saved sessions and records native backend thread IDs
  before prompting; replayed history is excluded from new turn output.

- Project scaffold: configuration loading with precedence and env flattening
  (`internal/config`), structured logging (`internal/logging`), and mise-pinned
  Go toolchain.
- Beads tracker adapter supporting hub, repo, and in-repo layouts
  (`internal/tracker`).
- Process supervision primitives with a test-only child helper
  (`internal/proc`, `internal/testchild`).
- Symphony core supervisor loop encoding the Symphony specification contract
  (`internal/symphony`, `internal/daemon`).
- Pi agent harness driver (`internal/harness`).
- Verified-completion gates: shell, `gh:run`, and `gh:pr` (`internal/gate`).
- Fault-injection test suite covering kill-mid-reconcile, agent-kill
  resume, limit lockout, and fake-done scenarios.
- MCP server surface (`internal/mcp`): `lambe_spawn`/`status`/`output`/
  `cancel`/`list` over the official go-sdk, with a recursion depth guard.
- ACP harness driver (`internal/harness`): 40+ agents via
  coder/acp-go-sdk, stop-response completion, permission auto-deny.
- Rex terminal surface (`internal/surface/rex`): OSC 7501 status badges
  and labeled sessions with graceful degradation when Rex is absent.
- HTTP state surface (`internal/httpstate`): Symphony §13.7-shaped
  `/api/v1/state`, issue, and refresh endpoints over a typed StateSource.
- Daemon lifecycle: single-instance lock, run loop, and status snapshots,
  exposed via the `lambe` binary (`run`, `status`, `version`).
- Documentation and CI.

[Unreleased]: https://github.com/andrew-bierman/lambe/compare/v0.15.1...HEAD
[0.15.1]: https://github.com/andrew-bierman/lambe/compare/v0.15.0...v0.15.1
[0.15.0]: https://github.com/andrew-bierman/lambe/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/andrew-bierman/lambe/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/andrew-bierman/lambe/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/andrew-bierman/lambe/compare/v0.11.1...v0.12.0
[0.11.1]: https://github.com/andrew-bierman/lambe/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/andrew-bierman/lambe/compare/v0.10.1...v0.11.0
[0.10.1]: https://github.com/andrew-bierman/lambe/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/andrew-bierman/lambe/compare/v0.9.2...v0.10.0
[0.9.2]: https://github.com/andrew-bierman/lambe/compare/v0.9.1...v0.9.2
[0.9.1]: https://github.com/andrew-bierman/lambe/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/andrew-bierman/lambe/compare/v0.8.4...v0.9.0
[0.8.4]: https://github.com/andrew-bierman/lambe/compare/v0.8.3...v0.8.4
[0.8.3]: https://github.com/andrew-bierman/lambe/compare/v0.8.2...v0.8.3
[0.8.2]: https://github.com/andrew-bierman/lambe/compare/v0.8.1...v0.8.2
[0.8.1]: https://github.com/andrew-bierman/lambe/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/andrew-bierman/lambe/compare/v0.7.0...v0.8.0
[0.1.0]: https://github.com/andrew-bierman/lambe/releases/tag/v0.1.0
