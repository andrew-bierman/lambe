# Reference

Configuration, harnesses, workflows, restart behavior, and the adapter seams.
For a first run, start with the [README](../README.md).

## Agent harnesses

`lambe run` starts and supervises the configured agent itself. You do not need
to start a separate Pi or Codex session. `lambe status` reads the tracker; it
does not start another agent.

Pi remains the default. To select Codex during setup:

```sh
npm install -g @agentclientprotocol/codex-acp
lambe init -harness codex
```

For an npm-installed Codex adapter, Lambe uses the Node executable beside
the adapter when available, then checks the required runtime API before
claiming work. An older shell Node cannot silently break the first prompt.
Native adapters and explicit custom commands retain their own runtime.

Authenticate Codex before running Lambe, then review the generated workflow
and completion gate. Existing configurations can set `harness: codex` instead
of running init again. Codex runs through the maintained
[Codex ACP adapter](https://github.com/agentclientprotocol/codex-acp); it uses
the bundled Codex executable unless `CODEX_PATH` selects another one.

Select `harness: codex-app-server` to use Codex's app-server protocol over
stdio. Lambe launches `codex app-server` in the task workspace, requests a
workspace-write sandbox and disables interactive approvals. An unattended
turn that requests user input fails instead of waiting for a response.

Select `harness: claude` for Claude Code or `harness: agy` for the Antigravity
CLI. Lambe starts the CLI in the task workspace in its stream-json mode and
keeps it open for the whole session. Sign in with the CLI itself first.

Lambe adds no permission flags. The CLI's own settings decide what the agent
may do, and a tool call that would need approval is denied because nobody is
there to answer. Claude Code asks before most shell commands and edits by
default, so an unattended task usually needs a wider policy. Set one in the
CLI's settings or in a profile:

```yaml
harness: claude-auto
harnesses:
  - name: claude-auto
    driver: claude
    command: [claude, --permission-mode, auto]
```

Lambe appends the protocol and session flags to a custom `claude` or `agy`
command. Leave out `--print`, `--input-format`, `--output-format`, `--resume`,
`--session-id` and `--conversation`. Denied Claude Code calls appear in the run
log as `permission auto-denied`.

Other ACP agents can use a known agent name or an explicit argv:

```yaml
harness: acp
acp:
  agent: opencode
  # Alternatively, command overrides agent. Arguments are never shell-split.
  # command: ["/absolute/path/to/my-agent", "--acp"]
```

Relative executable paths containing a slash resolve from the config file's
directory. Missing executables and unknown harness names fail startup before
claiming work. Backends advertising `session/resume` reopen without replaying old history;
`loadSession` is the fallback. A backend without either capability restarts
only when Lambe can supply the full task prompt, with a diagnostic. Lambe records the actual
backend thread before prompting. Pi reopens its saved workspace session.

### Harness profiles and Git identity

Define named profiles when workflows need different commands or settings.
Set `harness` to a profile name at the top level or on an individual workflow.

```yaml
harness: review-agent
harnesses:
  - name: review-agent
    driver: acp
    command: [./bin/review-agent, "--acp"]
    env: ["REVIEW_MODE=strict"]
git:
  name: Lambe Agent
  email: lambe-agent@example.com
```

Each profile uses the `pi`, `codex`, `acp`, `codex-app-server`, `claude`, or `agy`
driver. Omit `command` to
use the driver's default executable. A custom Pi command receives Lambe's
RPC mode and session flags before extra arguments. A custom ACP command must
speak ACP over stdin and stdout. Relative executable paths containing a slash
resolve from the config file's directory.

The optional `git.name` and `git.email` set both author and committer
fields for future Git commands run by agents. Profile `env` entries can
override individual Git environment variables. The daemon inherits the
process environment, applies the Git settings, then applies profile
overrides. Restart the daemon after editing these settings. Your Git
configuration and existing commits are unaffected.

To keep coding workspaces separate from application state, configure a root
before starting work:

```yaml
workspace:
  root: /absolute/path/to/your/code/lambe-workspaces
```

Relative roots resolve from the configuration file’s directory.
`LAMBE_WORKSPACE_ROOT` overrides the file setting. Configure it before starting
work; if saved checkpoints use another root, startup names both paths and
refuses to resume until the previous root is restored or the workspace and
checkpoint are deliberately migrated.

## Named workflows

Configure multiple workflows in one daemon to use a shared task store.
Give each workflow a distinct label and a `WORKFLOW.md` file. Use `gate_dir`
to select a separate directory of TOML completion gates for each workflow.

```yaml
workflows:
  - name: Repo tasks
    label: lambe:repo
    path: workflows/REPO.md
    gate_dir: workflows/repo-gates
  - name: Fleet
    label: lambe:babysit
    path: workflows/FLEET.md
    gate_dir: workflows/fleet-gates
```

Paths are relative to the config file. With named workflows, put routing labels
on the workflows instead of configuring top-level `labels`. An issue with zero
or multiple matching routes is skipped. The command palette has a
**Queue task** action for each workflow, and applies the correct label when
you submit. For an existing ready issue, preview the route and then queue it:

```sh
lambe enqueue -workflow 'Repo tasks' ISSUE_ID
lambe enqueue -workflow 'Repo tasks' -apply ISSUE_ID
```

`lambe enqueue -json` prints one object for a client instead of prose:

```json
{"schema_version":1,"issue":"lambe-abc","workflow":"Repo tasks","applied":false,"would_add_label":true}
```

`applied` is false for a preview; `would_add_label` says whether the workflow
label is still missing. Exit codes match the other one-shot commands (0 ok,
1 problem, 2 usage).

Named workflows share the daemon's workspace root and use its top-level
`harness` unless a workflow sets its own. This sends repo tasks to Pi and
fleet babysitting to Codex from one daemon:

```yaml
harness: pi            # default for workflows that do not name one
workflows:
  - name: Repo tasks
    label: lambe:repo
    path: workflows/REPO.md
  - name: Fleet
    label: lambe:babysit
    path: workflows/FLEET.md
    harness: codex     # a built-in harness or a named profile
```

A `harness` in the workflow's `WORKFLOW.md` or in an [override](OVERRIDES.md)
replaces the one set here.

Startup checks every harness a workflow names before claiming work. A saved
conversation stays with the harness that created it.
Their instructions, hooks, and completion gates are saved in the run
checkpoint at claim time. Edits apply to new runs. When `gate_dir` is omitted,
the workflow uses the primary tracker's formula directory. The default workflow
works the same way.

## Operator actions

`lambe act` adds, retries or stops one task through the running daemon, which
needs `stateapi.enable` and `stateapi.actions`. It previews unless `--apply` and `--idempotency-key`
are given:

```sh
lambe act stop ISSUE_ID --reason 'wrong branch'
lambe act stop ISSUE_ID --apply --idempotency-key stop-1
lambe act retry ISSUE_ID --host mini --apply --idempotency-key retry-1 --json
```

With [many stores](OPERATIONS.md#many-stores), `lambe act` finds the store that
has the task. If several stores have that ID it refuses; choose one with
`--store NAME`.

`--host` runs the same command on a configured host over SSH or Rex. See
`lambe help act`, and [the state API](api/state-api.md#post-apiv1actions) for
eligibility, errors and the audit log.

## Multi-stage workflows

A `WORKFLOW.md` can split an issue into stages that depend on each other. Each
stage is a separate agent conversation with its own prompt, and can have its own
harness and gates. A file without `stages` runs one agent on the prompt body, as
before.

```markdown
---
harness: pi
stages:
  - id: plan
    harness: claude/opus
    prompt: Write a plan to PLAN.md. Do not change any code.
  - id: build
    depends_on: [plan]
    prompt: |
      Implement this plan:
      {{ upstream.plan.output }}
    gates:
      checks:
        - {name: tests, type: shell, command: go test ./...}
  - id: review
    depends_on: [build]
    parallel: true
    prompt: Review the diff. Write findings to REVIEW.md.
  - id: docs
    depends_on: [build]
    parallel: true
    prompt: Update the files in docs/ to match the change.
  - id: ship
    depends_on: [review, docs]
    prompt: |
      Fix the review findings and commit.
      {% for s in upstream %}
      ## {{ s.id }}
      {{ s.summary }}
      {% endfor %}
---
You are working on {{ issue.identifier }}: {{ issue.title }}
```

`dag` is an alias for `stages`. It takes the same list, or a mapping with the
list under `stages`. Setting both keys is an error.

### Stage fields

| Field | Default | Meaning |
| --- | --- | --- |
| `id` | required | Unique name: up to 64 letters, digits, `-` and `_`, starting with a letter or `_` |
| `depends_on` | none | List of stage IDs that must complete first |
| `harness` | the run's harness | A built-in harness or [profile](#harness-profiles-and-git-identity), optionally with a model: `claude` or `claude/opus`. The name ends at the first `/`, so `pi/vendor/model` works. Expands `$VAR` |
| `prompt` | the body alone | Liquid template, added after the `WORKFLOW.md` body |
| `gates` | none | `dir` or `checks`, and `check_timeout`, as in [`gates`](OVERRIDES.md#keys). Without it, the stage completes when its agent finishes |
| `when` | always run | Shell command run in the workspace, like a `shell` gate, just before the stage starts: exit 0 runs the stage, 1 skips it, and anything else fails it |
| `parallel` | `false` | Lets the stage run at the same time as other parallel stages |

Lambe rejects the file when an ID is missing, malformed or repeated, a
dependency does not exist or is listed twice, stages form a cycle, a field is
unknown, or there are more than 100 stages. A stage harness must be configured.
`lambe doctor` runs the same checks on the default and named workflows and
prints the stages in the order they become ready. A bad edit to a running
daemon's workflow is logged and the last good copy stays in force.

`$VAR` is not expanded in stage prompts or gate commands, so the shell sees gate
commands as written.

### Order and concurrency

All stages of an issue run in one attempt and share its claim and workspace.
`before_run` runs once before the first stage and `after_run` once after the
last. `max_turns` applies to each stage separately.

- A stage starts when everything in its `depends_on` has completed.
- Stages that are ready together start in the order the file declares them.
- A stage without `parallel: true` runs alone. Parallel stages overlap only with
  each other, up to `agent.max_concurrent_agents` in one run. With
  [many stores](OPERATIONS.md#many-stores), each extra agent also takes a
  `multiplex.max_workers` slot; without a free one the stage waits.
- On an SSH worker host, stages always run one at a time.

`when` chooses between stages at run time. A skipped stage counts as completed
with an empty output, so the stages after it run. This sends hard tasks to
another model, as decided by an earlier stage that wrote `hard` or `easy`:

```yaml
stages:
  - id: triage
    harness: claude/sonnet
    prompt: Write easy or hard to .git/difficulty.
    gates: {checks: [{type: shell, command: "grep -qxE 'easy|hard' .git/difficulty"}]}
  - {id: build, depends_on: [triage], prompt: Solve it., when: grep -qx easy .git/difficulty}
  - {id: build-hard, depends_on: [build], harness: claude/opus, prompt: Solve it., when: grep -qx hard .git/difficulty}
```

A stage that `when` has started is finished without asking again, even if its
own work would change the answer or another stage's failure ends the attempt.
After a rejection it is asked again. If it then says no, the stage's own gates
do not run again, so only later stages and the run's gates judge that work. Chain the alternatives with `depends_on`, as above: a gate of the
first can then hand the task to the second on the next attempt, whose prompt
includes that gate's output. If the last stage is skipped, the run's gates get
the output of the stages before it. A `when` that still decides neither way at
`supervisor.attempt_cap` sends the issue to needs-human.

Parallel stages edit the same files without isolation. Mark stages parallel only
when they do not write to the same paths or run conflicting Git commands. A stage
gate also runs while parallel siblings may still be working.

### Prompts and upstream results

A stage's prompt is the `WORKFLOW.md` body, a blank line, then its `prompt`. Both
can use:

| Variable | Contents |
| --- | --- |
| `issue`, `attempt` | As in a single-stage prompt |
| `stage` | `id` and `depends_on` of the stage being prompted |
| `upstream` | The stages in its `depends_on` |
| `stages` | Every stage it depends on, directly or through another stage |

Each entry in `upstream` and `stages` has:

| Field | Contents |
| --- | --- |
| `id` | Stage ID |
| `status` | Always `completed`, because a stage never starts after a failed dependency |
| `output` | The agent's final message, cut at 64 KiB |
| `summary` | The first 2 KiB of `output` |

Read one with `{{ upstream.plan.summary }}`, or loop with
`{% for s in upstream %}`, which goes in dependency order. Naming a stage that
this one does not depend on is an error when the file loads. Rendering is strict,
so other unknown variables fail the stage.

The body is shared by all stages. Put stage-specific references in the stage's
own prompt: a first stage has no `upstream.plan`.

### Failure and completion

A stage fails when its agent fails, it reaches `max_turns`, or its gate rejects
the output. No further stage starts, stages already running finish, and
everything downstream is skipped. The run then fails and names the cause, for
example `skipped review, docs, ship; stage "build" failed: gate rejected the stage`.

The next attempt keeps completed stages and runs the rest. A rejected stage
gets its gate output in the prompt. Failures count toward
`supervisor.attempt_cap`, like those of a single-stage run.

A turn the provider refuses for good, such as a model the key does not allow or
an invalid API key, does not count as an ordinary stage failure. The issue goes
to needs-human with the provider's message, that stage's conversation is set
aside, no further stage starts, and the run is not retried.

A gate that cannot be evaluated is retried without running the agent again.
After 5 errors in a row, the issue goes to a human.

Stage gates never close the issue. When every stage has completed, the
workflow's normal [gates](OVERRIDES.md#keys) decide that, so they are still
required. They see the output of the stages that nothing depends on. If they
reject it, the next attempt runs every stage again.

A daemon restart resumes the graph: completed stages are kept and interrupted
turns are replayed.

### Harness and overrides

A stage's `harness` replaces the primary harness for that stage, even when an
[override](OVERRIDES.md) or flag sets another one. The run's `fallback_harness`
still applies after it. Stages without a `harness` use the run's. The
[Symphony profile](SYMPHONY.md) checks `stages` but ignores them, with a
warning at startup, and runs the body alone.

`lambe logs -json` shows the running stages in `Stage`.

## Review gate

A *review* gate verifies completion with a fresh, read-only reviewer session
instead of local test output. It is defined like any other native gate, in
`WORKFLOW.md` front matter under `gates.checks` or in a formula `[gate]` table:

```yaml
gates:
  checks:
    - name: review
      type: review
      reviewer: claude/opus      # codex, claude, ce-code-review, or harness/model
      builder: pi/vendor/model   # builder harness or harness/model
      edits: false               # read-only enforcement; true is rejected
      max_cycles: 3              # failed build-review cycles before NeedsHuman
      contract_files: [REVIEW.md, WORKFLOW.md]
```

Inline tables (`reviewer: {harness: claude, model: opus}`) and split keys
(`reviewer_harness`, `reviewer_model`, `builder_harness`, `builder_model`) are
also accepted. `builder` may be omitted when the runner supplies the attempt's
harness: the loop passes the active failover choice or the runner's configured
default harness, and a custom runner can implement `symphony.AgentHarnessResolver`
or set `gate.Runner.ReviewBuilder`. When both are set and the reviewer matches
the builder, parsing fails as self-review. Reviewer harnesses without built-in
read-only command resolution (`codex`, `claude`, `ce-code-review`) are rejected
at parse time.

The reviewer executes a separate session against the HEAD-pinned copies of
`contract_files` (repository-relative paths; defaults `REVIEW.md` and
`WORKFLOW.md`), so uncommitted working-tree edits cannot weaken the gate. A
non-clean verdict retries the build with the findings; after `max_cycles`
failed cycles the issue moves to needs-human and its findings are readable
through the state API. Every completed review records its verdict and summary
in the task's `lambe_review_verdict` and `lambe_review_summary` metadata, and
the daemon logs one `review gate checked` line with the gate name, reviewer,
model, result and duration. `edits` must be `false` and `max_cycles` must be at
least 1; both are validated when the gate is parsed.

## Watching agent work

Queue includes ready and blocked tasks for the configured labels.
Attention surfaces blockers alongside failed or retrying runs. Open a
blocked task to see the reason and dependency IDs.

A run needs you (Attention tab and count, the `Attention` field of
`lambe logs -json -brief`, and the Rex "Needs You" picker) when its phase is
`retry`, `deferred`, `interrupted`, `stopped: gate escalation` or
`stopped: gate red`, or when it is active (`running`, `gating`, `preparing`,
`claiming`) but silent longer than `supervisor.stall_after`. Silence is the
age of the freshest agent output or event; the reason reads
`stalled · silent 4m`, and its `AgeSec` is that silence. The Queue shows the
same run in red as `stalled`. A stopped daemon's rows are history and are never
stalled. Snapshots from older daemons carry the same fields, so they need no
migration; `lambe tui` and `lambe logs` read the threshold from your config.

Keep `lambe run` running, then open another terminal:

```sh
lambe tui                       # supervisor phase, attempts, tools, assistant output
lambe logs -follow              # follow recent agent output
lambe logs -issue ISSUE_ID      # inspect one issue
lambe logs -json                # shared read-only snapshot for scripts and other clients
lambe logs -json -brief         # the same without agent output, plus per-run AgeSec, Attention {Reason, AgeSec} and LambeVersion
```

Read a saved dashboard capture with `lambe tui --snapshot capture.json`, or
pipe the live JSON into a separate read-only view:

```sh
lambe logs --json | lambe tui --snapshot -
```

Snapshot mode uses the capture's timestamp for ages. It keeps navigation and
filtering available while disabling workspace, queue, and clipboard actions.
The input limit is 4 MiB and 1,000 run and history entries combined.

Pass the same `-config FILE` to these commands when using a custom configuration.

When one daemon supervises [many stores](OPERATIONS.md#many-stores), these
commands show all of them and name issues `STORE/ISSUE`; `--store NAME` narrows
them to one store with plain issue IDs. The JSON snapshot then has a `Stores`
list with each store's `Name`, `Instance`, `Path`, `State` (`starting`, `down`,
`failing`, `idle`, `active` or `waiting`), `Active` run count, `Error` and
`ScannedAt`.

### Shell completions

`lambe completion bash|zsh|fish` prints a completion script for commands,
subcommands and flags, generated from the same help text as `lambe help`.
Homebrew and the deb/rpm/apk packages install it for you; the release archives
carry the scripts under `completions/`. To install by hand:

```sh
# bash (add to ~/.bashrc)
source <(lambe completion bash)
# zsh (any directory on your $fpath, then restart the shell)
lambe completion zsh > "${fpath[1]}/_lambe"
# fish
lambe completion fish > ~/.config/fish/completions/lambe.fish
```

### Help and exit codes

`lambe help`, `lambe help COMMAND [SUBCOMMAND]`, `lambe COMMAND -h` and
`lambe --version` print to stdout and exit 0. Every command exits with one
of these codes:

| Code | Meaning |
| --- | --- |
| 0 | Success. |
| 1 | The command ran and failed (unreadable config or tracker, a failed `doctor` check, a service that is not running). |
| 2 | Usage error: unknown command or flag, missing argument. Stderr has one `lambe: reason` line and a `run 'lambe help CMD'` hint. |
| 3 | `lambe run` only: another daemon holds the instance lock. |

One-shot commands print failures as a plain `lambe: message` line on stderr.
`lambe run` and `lambe mcp` keep structured JSON logs on stderr. Flags accept
one or two dashes (`-json` and `--json` are the same); the `--long` form is
canonical. `LAMBE_CONFIG` sets the default for `--config`. lambe prints plain
text and never emits color escapes, so `NO_COLOR` and pipes need no handling.

### Project and user config

Lambe reads one config file. Highest precedence first: `--config FILE`, then
`LAMBE_CONFIG`, then a **project file** `.lambe/config.yaml` at or above the
working directory, then the **user file** (`lambe config path` prints it). The
search never reaches your home directory or above (from a folder outside home
it checks only that folder). The chosen file is used whole: a project file
replaces the user file and does not merge with it, so one file always says
which trackers a daemon serves and its default harness. Run settings such as the
harness, hooks and timeouts can be layered on top with
[override files](OVERRIDES.md). A project file must be a regular
file you own that nobody else can write; otherwise Lambe refuses it with an
error instead of quietly using another config. `lambe service install` pins
the file in effect, so the service keeps using it from any directory.

```sh
lambe init --project            # write ./.lambe/config.yaml (this project only)
lambe init --global             # write the user file even inside a project
lambe init --overrides          # also write a starter overrides.yaml
lambe config path [-json]       # both paths, and which level is in effect
lambe config show [-global|-project] [-json]   # load it and print its summary
```

Project configs hold absolute paths (`init` writes them), so a project config
is also how `lambe global` ties a queue to a folder (see
[One view across queues](OPERATIONS.md#one-view-across-queues)).

### Global queue listing

`lambe global` lists the queues of this machine's daemons. With `--all-hosts`
or `--host NAME` (repeatable) it also reads machines from the config's
[`hosts` list](OPERATIONS.md#queues-on-other-hosts).

| Flag | Meaning |
| --- | --- |
| `--json` | Print a JSON array of queues. |
| `--project` | Only queues of the current project. This machine only: a usage error with the host flags. |
| `--state-dir DIR` | State directory to search on this machine; repeatable. |
| `--all-hosts` | Also query every configured host. A usage error when none is configured. |
| `--host NAME` | Also query this host; repeatable. An unknown name is a usage error. |
| `--timeout DURATION` | Longest wait for each host; default `10s`, must be positive. |
| `--config FILE` | Config that holds the `hosts` list. The config is read only with `--all-hosts` or `--host`. |

Each JSON element has `state_dir`, `instance`, and `rows`, and when known
`machine`, `config_path`, `project_dir`, `runs`, and `error`. Two more fields
appear only for other hosts:

- `host`: the configured host name. It is absent for this machine.
- `error_kind`: set when a whole host is unavailable. The element then has
  `host`, `error`, empty `rows`, and an empty `state_dir` and `instance`.

| `error_kind` | Meaning |
| --- | --- |
| `offline` | The host could not be reached, or refused the login. |
| `timeout` | No answer within `--timeout`. |
| `lambe_missing` | `lambe` is not on the host's login `PATH`, or cannot run. |
| `incompatible` | The host's `lambe` rejected the query, or its output could not be read. |
| `failed` | Anything else, such as a broken shell profile. |

Treat unknown values as `failed`. An unavailable host does not change the exit
code. An `error` without `error_kind` concerns one instance, as it does locally.

### Status and state directory

For scripts and tools that compose Lambe, two read-only commands print JSON
and share the exit codes above:

```sh
lambe status -json [-config FILE]   # state API snapshot, read from the tracker
lambe state-dir [-json]             # resolved state dir and live descriptors
```

`lambe status -json` emits the `GET /api/v1/state` document
([`SnapshotResponse`](api/state-api.md#snapshotresponse--get-apiv1state)),
built by the same conversion, but it only reads the tracker and never contacts
a daemon, so it works with the state API off or no daemon running. It is a
documented subset: `runs` are the tracker's in-progress claims (`state`
`running`, no phase or event times) and `needs_human` comes from the tracker.
`gate_rejections`, `tick_at`, and per-run phases exist only in a running
daemon's projection, so they are empty or absent. The `daemon` block has `pid` 0
and no `identity`; never signal it. Read the API for those.

`lambe state-dir` prints the state directory (`LAMBE_STATE_DIR` or the
`~/.local/state/lambe` default, and which one applied) and the live state API
descriptors under `<state-dir>/live/`: path, instance, address, pid, start
time. It never prints the bearer token; read the descriptor file itself for
that, as the state API's client rules describe. See
[Discovery](api/state-api.md#the-state-dir-command).

Press `n` or choose **Queue an agent task** in the command palette to create a
task with the selected workflow's labels. Enter a title and press Enter to
queue it for the supervisor's next poll. To update the title of an open,
unassigned task, select it in the ready queue and choose **Rename selected
task**. The command tracker must advertise guarded rename support.
Pick **Show activity chart** for a breakdown
of current runs and recent attempt outcomes.

The TUI exits with Ctrl-C or `q` (from run details, `q` first returns to the list). Press `?` for a scrollable help overlay listing every key and command for the current view; it is generated from the same key table as the footer hints. Keybindings:

- `j`/`k` or `↑`/`↓` — move through the run list
- `?` — help overlay for the current view (`Esc` closes it)
- `:` or `Ctrl-P` — fuzzy-search commands (each shows its key hint), inspect a run, or open a shell in its workspace or the Beads tracker
- `1` / `2` / `3` — open Queue, Attention, or History directly
- `a` — show retries, deferred or interrupted runs, and failed gates
- `r` — refresh now: re-read the live snapshot without waiting for the next poll
- `y` then `y`/`i`, `w`, or `o` — copy the issue ID, workspace path, or last output to the clipboard (OSC 52). The prefix lapses after 3 seconds without a second key and says so
- `o` / `O` — open the selected run's workspace in the file manager / `$EDITOR`
- `h` — switch between the run queue and recent attempt history
- `Tab` — switch focus between the run list and the detail pane
- `/` — filter runs. While filtering, `Esc` clears the filter.
- `u`/`d` or `Ctrl-U`/`Ctrl-D` — half-page up/down in the detail pane
- `g`/`G` — jump to top/bottom of the detail pane
- mouse wheel — scroll the pane under the pointer

On narrow terminals and Rex splits, the TUI shows one pane at a time and fits more runs per page. Press `Enter` to open
the selected run, `Esc` from its details to return to the run list, or `Tab`
to switch between panes.

Copying uses OSC 52, so the terminal must allow clipboard writes. Inside tmux (`$TMUX` set) lambe wraps the sequence in
tmux's DCS passthrough; enable it with `set -g allow-passthrough on` (tmux 3.3 or newer) in `tmux.conf`, or use
`set -g set-clipboard on`. GNU screen is not wrapped. In run details of a stopped daemon the Phase row reads
`◌ (running)`, dimmed, like the list rows.

The palette follows the terminal background. `LAMBE_THEME=light|dark|auto` overrides it, `COLORFGBG` is honoured, and
`NO_COLOR` disables color. When the terminal does not answer the background query, lambe waits at most 200 ms.

### Operator commands

These commands read or steer a supervised store. Each one asks the running
daemon through its [local state API](#local-state-api-opt-in) first, so set
`stateapi.enable: true` to get the live answers. Without a daemon that serves
it, a command falls back as listed:

| Command | With a live daemon | Without one |
| --- | --- | --- |
| `lambe queue` | The daemon's cached readiness rows. | Reads readiness from the tracker. |
| `lambe history` | Finished and archived attempts, newest first, at most 100 issues. | Reads the last live projection file; empty when there is none. |
| `lambe issue ID` | Phase, attempt, last gate output and output tail of one issue. | Reads the projection file, then the tracker, which knows less. |
| `lambe refresh` | Runs one supervision cycle now. It can write to the tracker and hub. | Fails with exit code 1. |
| `lambe runs list` | Every supervised run. | Active runs of a daemon whose projection file is current. |
| `lambe runs status HANDLE` | State, attempt and outcome. | From the projection file or tracker. |
| `lambe runs output HANDLE` | The last 4 KiB of agent output. | From the projection file. |
| `lambe runs spawn ID` | Creates the task if it is missing and registers a run for it with the daemon. | Creates the task in the tracker if it is missing, and starts nothing. `--prompt` and `--workspace` are not kept for a later daemon. |
| `lambe runs cancel HANDLE` | Stops a run whose agent process is recorded. A run that the supervisor loop owns is refused with exit code 1: change its state in the tracker instead. | Fails with exit code 1. |
| `lambe quota` | Claude account headroom from the daemon's 30-second cache. | Runs `cswap` and, with `--spend`, `ccusage` directly. |

```sh
lambe queue                                      # what is ready, what is blocked and why
lambe history --json | jq '.runs[0]'             # the latest finished issue
lambe issue lambe-abc                            # one issue in detail
lambe refresh                                    # do not wait for the next tick
lambe runs list                                  # handles for the commands below
lambe runs status lambe-abc
lambe runs output lambe-abc
lambe runs spawn --prompt "Fix the tests" lambe-abc
lambe runs cancel lambe-abc
lambe quota --all-peers                          # which account has headroom on which host
```

All of them take `--config FILE`, `--store NAME` and `--json`. `--store` is
required when one daemon supervises several stores, except for `quota`. The JSON
of `queue`, `history`, `issue`, `refresh` and `quota` is the matching
[state API response](api/state-api.md#dto-reference); `runs` prints its own
smaller documents. Flags go before the issue or handle.

#### Account quota

`lambe quota` shows how much of each Claude account's 5-hour and 7-day windows
is used and when they reset. `*` marks the active account. The numbers belong to
the machine, so the command needs no config, task store or daemon, only
`cswap` on `PATH` (or `LAMBE_CSWAP_BIN`).

| Flag | Meaning |
| --- | --- |
| `--spend` | Add 7 days of cost and tokens per harness, from an offline `ccusage` scan (`LAMBE_CCUSAGE_BIN` names another binary). |
| `--peer SPEC` | Also ask this state API, given as a URL or `NAME=URL`; repeatable. Sends no token. |
| `--all-peers` | Also ask every peer in the config's `global.peers`, with its token. A usage error when none is configured. |
| `--timeout DURATION` | Longest wait for each peer; default `15s`, must be positive. |
| `--store NAME` | Ask this store's daemon. The numbers are the same for every store of a machine. |
| `--json` | Print a [`QuotaResponse`](api/state-api.md#quotaresponse--get-apiv1quota), or the document below with peers. |

With `--peer` or `--all-peers` the JSON is one entry per host, this machine
first. An entry has either `quota` or `error` and `error_kind`:

```json
{"schema_version":1,"hosts":[
  {"host":"nucbox","quota":{"schema_version":1}},
  {"host":"nzxt","error":"stateapi: unauthorized: status 401","error_kind":"unauthorized"}
]}
```

`quota` is the full response (shortened here). `error_kind` is `offline`,
`timeout`, `unauthorized`, `incompatible` or `failed`; treat unknown values as
`failed`. In the table such a host is one `unavailable` row. As with
`lambe global`, an unavailable peer does not change the exit code. A host
without `cswap` is not an error: it answers with `cswap.available` false and a
`note`.

### Local state API (opt-in)

A daemon can serve its supervised state as JSON on loopback for apps that
render it, including [Abacus](https://github.com/andrew-bierman/abacus).
The surface is opt-in and binds only to loopback:

```yaml
# lambe.yaml
stateapi:
  enable: true       # off by default
  addr: 127.0.0.1:0  # ephemeral loopback port; loopback IP literals only
```

When enabled, every route — the refresh POST included — requires a per-start
bearer token, and the daemon publishes a per-instance descriptor file
(`<state-dir>/live/stateapi-<instance>.json`, mode 0600) carrying the bound
address, the token, and the daemon identity. Clients enumerate those
descriptors; nothing needs to be parsed from configuration or logs.

- Routes include `GET /api/v1/state`, `GET /api/v1/queue`,
  `GET /api/v1/history`, `GET /api/v1/quota`, `GET /api/v1/{issue}`, and
  `POST /api/v1/refresh`; the contract below lists them all.
- `POST /api/v1/refresh` is an operator action, not an advisory refresh: it
  triggers a full supervision cycle and can write to the hub. Dashboards and
  other read-only clients must stay GET-only.
- The versioned wire contract — routes, field semantics, freshness,
  evolution policy, error envelopes, discovery — is documented in
  [docs/api/state-api.md](api/state-api.md) and pinned by the committed
  fixtures in [testdata/contract/v1/](../testdata/contract/v1/).

### Rex integration

Open the live dashboard from the Rex command palette.
On Rex clients with custom UI, **Lambe: Open Run…** searches live and
archived runs and opens the selected output in its own tab.
Set `rex.enable: true` in Lambe's config and restart the daemon to opt in to
Rex sessions and terminal status badges. The palette actions can read state
and open output independently. [Install the actions and check compatibility](../contrib/rex/README.md).

The private live snapshot keeps owned work visible and trims completed history
when it reaches 100 issues,
up to 4 KiB per issue. It contains tool names and completed assistant messages;
it is a progress view, not a full transcript archive. The tracker and restart
checkpoints remain the scheduling authority. Future clients can use the same
projection without starting another scheduler.

## Adapter seams

lambe is built around a small set of seams. What exists today:

| Seam | Default | Alternatives |
| --- | --- | --- |
| Tracker | Beads or a [command adapter](TASK-STORE-ADAPTERS.md) | Bundled Linear, GitHub, and Jira adapters |
| Harness | Pi | Codex through ACP, configurable ACP agents |
| Store | Embedded Beads local store | — |
| Gates | `shell`, `gh:run`, `gh:pr` | — |
| Surfaces | terminal logs/TUI and JSON progress | MCP, optional Rex badges, opt-in local state API with the SwiftUI dashboard |

Orphaned claims (see [OPERATIONS.md](OPERATIONS.md#orphaned-claims)) are
listed by `lambe status` and managed with `lambe claims list` and
`lambe claims release [--force] ISSUE`. `release` is the only path that frees
one, and only on explicit operator action. Exit codes match `lambe status`.

## Configuration

The full key list (type, default, environment variable, meaning) is the
generated [configuration reference](reference/config.md). Precedence is
defaults, then the config file, then environment variables. Config keys have no
command-line flags. Run settings (harness, model, hooks, gates, agent environment
and timeouts) do, and can also come from `WORKFLOW.md` and override files; see
[run-setting overrides](OVERRIDES.md). Config files inherit the local tracker default
unless they set `trackers`.

On a shared tracker, set `labels` so lambe claims only issues explicitly
marked for its workflow (for example `lambe:babysit`). Other hub tasks stay
available to their own agents, and `lambe status` shows only lambe's own work.

The supervisor dispatches agent workers without waiting for their turns. Set
`agent.max_concurrent_agents` in `WORKFLOW.md` to cap active workers (default 10);
`agent.max_turns` sets the turn limit (default 20). The optional
`agent.max_concurrent_agents_by_state` map adds limits by provider-native state.
State names are trimmed and case-insensitive, and invalid cap entries are ignored.
Beads claims move into `in_progress`, so use that state to limit active Beads work.
Reloading the workflow changes future dispatch decisions and leaves existing workers running.
`agent.max_retry_backoff_ms` sets the failure-retry cap (default 300000, or
five minutes). Reloading it affects newly scheduled retries.
The older top-level `max_turns` remains accepted, with `agent.max_turns` taking precedence.

Agent turns use the turn and silence limits above. Hub synchronization, formula
evaluation, and gate evaluation have separate control deadlines (half the silence
timeout, with a one-minute minimum). Tracker subprocesses also have a one-minute
per-command bound. A gate timeout retries the gate on the same settled output;
it does not consume another agent attempt.

To supervise several trackers from one daemon, set `multiplex.enable`; see
[many stores](OPERATIONS.md#many-stores).

## Keeping the daemon running

The recommended production setup is to let the operating system keep `lambe
run` alive so a supervisor crash is handled by the platform, not by Lambe.
Canonical per-host units are rendered and validated from built-in profiles:

| Host | OS | Manager | Unit | Key settings |
|---|---|---|---|---|
| `nucbox` | Linux | systemd user | `~/.config/systemd/user/lambe.service` | `Restart=on-failure`, `Nice=10`, `TMPDIR=%h/.cache/lambe/tmp`, `LAMBE_STATEAPI_ENABLE=true` |
| `nzxt` | Linux | systemd user | `~/.config/systemd/user/lambe.service` | same as `nucbox` |
| `macmini-andrew` | macOS | launchd agent | `~/Library/LaunchAgents/com.lambe.daemon.plist` | `KeepAlive`, `Nice=10`, `TMPDIR` under `~/.cache/lambe/tmp`, xcode/runner slot serialization |

```sh
lambe service render --host nucbox
lambe service validate --host nucbox
lambe service install --host nucbox                # on Linux; use --dry-run to preview elsewhere
lambe service install --host macmini-andrew        # on the Mac
mise run bootstrap -- nucbox                       # build + install binary + enable service
```

The rendered units set `LAMBE_MACHINE` to the host profile, enable the loopback
http state API so abacus can read live worker/gate/PR state, and bake a PATH
that reaches mise shims and the agent tools. `lambe service render|validate`
accept `--home`, `--binary`, `--config`, `--path`, and `--state-dir`;
`validate --file FILE` checks a hand-edited unit against the profile.
On `macmini-andrew` the launchd agent does not hold the runner/xcode slot lock
itself; it orders the factory xcode guard ahead of `~/.local/bin` in `PATH` so
builds serialize through the same `gh-runner-slot-lock.sh` contract as
`xcode-run` and GitHub runner jobs. See
[service management](OPERATIONS.md#service-management) and
[multi-machine packaging](MULTI-MACHINE.md#daemon-packaging).

Generic example units still ship in [examples/services](../examples/services/)
for custom, non-fleet installs; copy and adjust them, or use
`lambe service install --dry-run` to generate a unit matching your paths:

- **macOS (launchd):** `KeepAlive` restarts the daemon on exit. Copy the
  plist, adjust paths, then `launchctl bootstrap "gui/$(id -u)" FILE`.
- **Linux (systemd user):** `Restart=on-failure`. Copy the unit, adjust paths,
  then `systemctl --user enable --now lambe`.

Lambe keeps private session checkpoints under its state directory. Restarting
with the same state directory, tracker, and actor restores the pinned workflow,
attempt, turn, thread, and retry deadline. Interrupted turns replay within the
same attempt; pending gate checks reuse the settled output. Workspace files
remain available. Keep the state directory across upgrades.

Before replacing a surviving agent, recovery verifies the tracker claim and
the process's kernel identity on macOS or Linux. Lambe sets no parent-death
signal, so an agent that outlives a SIGKILLed daemon keeps running until the
next daemon life reaps it; an agent that exits when its stdin closes leaves
nothing to reap. A foreign claim or unverifiable
process is left alone. Recovery errors are logged and retain the workspace;
transient tracker failures are retried on subsequent ticks. Claims from older
versions without checkpoints require inspection before releasing them for a
fresh run. Do not release one while its old agent is still working. Use
`lambe claims list` and `lambe claims release ISSUE`, which checks for you; after
`supervisor.orphan_claim_ttl` the daemon also stops heartbeating such a claim
(only if its agent is provably gone) so its lease can expire.

Checkpoints preserve Lambe's continuation state. Backend conversation resumption
also depends on the harness: Pi reopens its workspace session; ACP reopens the
recorded backend session when the agent advertises resume or load support.
Switching harnesses preserves workspace files and starts a new conversation
at a full-task boundary; conversation content is not translated between agents. A replay can repeat an interrupted
tool operation, so tasks with external side effects still need idempotent steps.

## Symphony conformance and divergence

Lambe targets the OpenAI Symphony specification at `8001b52`. See the
[conformance audit](SYMPHONY.md) for implemented behavior, known gaps, and
validation requirements. Lambe adds durable state and tracker-backed claims
for deployments that share a queue across supervisors.

## Recurring responsibilities

Recurring responsibilities are checked each tick. The materialization ledger
keeps one recorded root active per formula and permits another cycle after
that root closes and the refire interval expires. A corrupt ledger or a pour
whose result is unknown stops that formula from issuing duplicates. Inspect
the tracker before repairing `.beads/lambe-materialized.json`: stop the daemon,
then either set that formula’s `root_id` to the root that was actually created
and clear `pending` (keeping its valid `poured_at`), or delete only that formula’s
entry after confirming no root was created. Preserve other entries, then restart.
Restarting alone does not discard that safety record.

## Development builds

Keep development builds out of the production PATH. From this checkout:

```sh
go build -ldflags='-X main.version=dev-local' -o .dev/bin/lambe-dev ./cmd/lambe
LAMBE_STATE_DIR="$PWD/.dev/state" LAMBE_WORKSPACE_ROOT="$PWD/.dev/workspaces" \
  ./.dev/bin/lambe-dev run -config /absolute/path/to/dev-config.yaml
```

Use a disposable Beads tracker and an explicit development configuration. A
separate state directory still allows mutations to the configured tracker.


## Roadmap

See [ROADMAP.md](../ROADMAP.md) for shipped capabilities, upcoming work, and open decisions.
