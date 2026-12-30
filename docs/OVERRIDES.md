# Run-setting overrides and failover

Override files change how Lambe runs tasks (harness, model, hooks, gates,
environment, timeouts) without editing the shared `WORKFLOW.md` or restarting
the daemon. `fallback_harness` lists the harnesses to try when a provider
limit stops the current one or it cannot start.

## Where settings come from

Highest precedence first:

| Source | Scope |
| --- | --- |
| `lambe run` flags | Every task of that daemon |
| `overrides.yaml`, beside `config.yaml` in the user config directory (`lambe config path`) | Yours, across projects |
| `.lambe.local.yaml` in the task-store directory | One checkout |
| `WORKFLOW.local.md` front matter, beside `WORKFLOW.md` | One checkout's copy of the workflow |
| `WORKFLOW.md` front matter | Everyone who uses the workflow |
| Config file, environment and defaults | The daemon |

`overrides.yaml` is always read from the user config directory, even when
`--config` or a project file selects another config.

Inside `overrides.yaml`, from lowest to highest: `global`, `projects.X`,
`stores.X`, `roles.X`, `projects.X.roles.Y`, `stores.X.roles.Y`. In
`.lambe.local.yaml`, `roles.Y` beats the top-level settings.

- **Store**: the `name` of an entry in the config's `trackers`.
- **Project**: that store's directory, by path (`~` works) or by its last
  element. A key containing `/` is a path, and a path match beats a name match.
- **Role**: the `name` of an entry in the config's `workflows`. A daemon
  without named workflows has no roles.

## overrides.yaml

`lambe init --overrides` writes a commented starter file; interactive `lambe init`
asks. An existing file is kept.

```yaml
global:
  harness: claude
  model: opus                      # for the primary harness
  fallback_harness: [agy, pi]      # or "agy -> pi"
  supervisor:
    silence_timeout: 15m
    turn_timeout: 2h

projects:
  ~/code/api:                      # by path; "api" would match by name
    env:
      GOFLAGS: -p=3
      API_URL: ${API_URL:-http://localhost:8080}
    gates:
      check_timeout: 10m
      checks:                      # replaces the formula gates
        - {name: tests, type: shell, command: go test ./...}
    roles:
      Review:
        max_turns: 5

stores:
  web:
    hooks:
      before_run: npm ci
      after_run: ""                # disables an inherited hook
      timeout_ms: 300000
    fallback_harness: []           # no failover for this store

roles:
  Review:
    harness: agy
    fallback_harness:
      - {harness: claude, model: sonnet}
      - pi
```

## .lambe.local.yaml

The same settings at the top level, plus an optional `roles` mapping:

```yaml
harness: pi
env: {LOG_LEVEL: debug}
roles:
  Review:
    model: my-review-model
```

Add `.lambe.local.yaml` to the repository's `.gitignore`.

## WORKFLOW.local.md

An untracked `WORKFLOW.local.md` beside a `WORKFLOW.md` (or `review.local.md`
beside a named workflow's `review.md`) changes that workflow's front matter
for your checkout only. Any front-matter key works, including Symphony keys
such as `agent.max_turns` and `hooks`:

```markdown
---
harness: claude
model: opus
gates:
  checks:
    - {name: quick, type: shell, command: go vet ./...}
---
```

- Mappings merge key by key, so the example keeps the tracked `gates.dir`.
  Lists, such as `gates.checks`, `fallback_harness` and `stages`, replace the
  tracked list whole. A key left empty keeps the tracked value.
- A different `harness` drops the tracked `model`, as between the other layers.
  `stages` and its alias `dag` replace each other.
- Only the front matter is read. The prompt always comes from `WORKFLOW.md`;
  a local file with a prompt body is rejected.
- Edits to either file, and a permission fix to the local one, reload from the
  next claim. A bad edit is logged and the
  last good workflow stays in force.
- The merged result is still a workflow layer: `.lambe.local.yaml`,
  `overrides.yaml` and flags override it.
- `--symphony` reads `WORKFLOW.md` exactly as written and ignores the local file.
- The same safety rules as `.lambe.local.yaml` apply. Add `WORKFLOW.local.md`
  to the repository's `.gitignore`.

## Keys

| Key | Value |
| --- | --- |
| `harness` | A built-in harness or a [profile](REFERENCE.md#harness-profiles-and-git-identity) name |
| `model` | Model for the primary harness |
| `fallback_harness` | List of names or `{harness, model}` entries, or a string such as `agy -> claude -> pi` |
| `agent.max_turns` (or `max_turns`) | Turn limit per attempt |
| `agent.max_retry_backoff_ms` | Longest delay between failure retries |
| `hooks.after_create`, `before_run`, `after_run`, `before_remove` | Shell command, or `""` to disable |
| `hooks.timeout_ms` | Time limit for each hook |
| `gates.dir` | Directory of TOML gate files |
| `gates.checks` | Non-empty list of gates: `type` (`shell`, `gh:run`, `gh:pr`, `review`), its `command`, `ref`, `pr` or review fields (`reviewer`, `builder`, `edits`, `max_cycles`, `contract_files`), and an optional `name` |
| `gates.check_timeout` | Time limit for each gate check |
| `env.NAME` | Variable for the agent process |
| `supervisor.silence_timeout`, `turn_timeout`, `probe_window` | Durations such as `30m` |
| `supervisor.attempt_cap` | Attempts before needs-human, 1 to 100 |

Unknown keys, invalid values and a second YAML document in one file are errors.
`turn_timeout` must exceed `silence_timeout` after merging. Only `env` values
expand `$VAR`, `${VAR}` and `${VAR:-default}` in the override files; an unset
variable without a default is an error. A relative `gates.dir` resolves from
the file that sets it, or from the working directory for a flag.

`WORKFLOW.md` accepts the same keys at the top level. Its `agent`, `hooks` and
`max_turns` keep their [existing rules](REFERENCE.md#configuration).

## How layers merge

- A single value replaces the one below it.
- `hooks` and `env` merge per key.
- `fallback_harness` is replaced as a whole. `[]` disables failover.
- `gates.dir` and `gates.checks` replace each other, and one layer cannot set
  both. Gates can be replaced but not removed.
- A layer that picks a different harness drops the model from the layers below
  it, because a model name belongs to the harness it was chosen for.
- A `harness` on a [stage](REFERENCE.md#multi-stage-workflows) is not part of
  these layers. It wins over every one of them for that stage, and
  `fallback_harness` still applies after it.

## Models

Lambe can pass a model to the `pi`, `claude`, `agy` and `codex-app-server`
drivers. A model on a `codex` or `acp` harness is an error; choose it in the
profile's `command` instead.

## Editing while Lambe runs

Lambe re-reads both files before each scan for work. A change applies from the
next claim. Tasks already claimed, including retried and deferred ones, keep
the settings they were claimed with. A task whose harness was not overridden
follows the config file after a restart, as before. Creating a file applies it, and deleting
it removes its overrides.

An invalid edit is logged once as `overrides reload rejected, keeping
last-good`, and the last valid version stays in force. At startup there is no
earlier version, so an invalid file is an error; with
[many stores](OPERATIONS.md#many-stores) it keeps down only the stores it
affects. Harness profiles come from the config file and still need a restart.

`lambe doctor` has an `overrides` row for each store that has an override file.
It shows the resulting harness chain. A claim with any overridden setting
logs `run settings resolved` with the source of each one.

## Flags

```sh
lambe run --harness-override claude --model-override opus \
  --fallback-harness-override 'agy -> pi' --max-turns-override 10
lambe run --override supervisor.turn_timeout=2h --override env.LOG_LEVEL=debug
```

`--override KEY=VALUE` accepts any key above as a dotted path and can be
repeated. A value starting with `[` or `{` is parsed as YAML. Flags last until
the daemon exits, including across a config reload.

## Failover

The primary harness and `fallback_harness` form an ordered chain. When a turn
ends on a provider limit:

1. Lambe marks that harness limited until its reset time, or for a default wait
   when the provider gives none.
2. It switches to the first harness in the chain that has not been tried this
   round and is not limited. One that cannot be launched is skipped with a
   warning.
3. The new harness gets the full task prompt in the same workspace. The switch
   does not use up an attempt, but the conversation does not carry over.

Each harness is tried at most once per round. A successful turn or a new
attempt starts a new round. If none is left, the task is deferred until the
earliest reset, again without using up an attempt.

A task stays on the harness it switched to for the rest of the attempt. A new
attempt, or a task waking from that deferral, picks from the start of the chain,
so it returns to the primary once its limit has passed.

A provider outage switches harness in the same way: a server error (HTTP 500,
502 to 504 or 520 to 529), or no connection to the provider, that the agent gave
up on. Without a usable fallback the task is deferred for 1 minute, then 2, 4, 8
and 15. After 10 outages in a row without a successful turn, further ones use up
attempts, in case the task's own request causes the error.

Limits are tracked per harness and model: two models on one harness are
separate entries. A fallback that repeats the primary harness without a model
is ignored.

### Shared limits

A limit that one task hits applies to every task of the daemon, in all of its
stores. This also covers a daemon with a single harness and no fallback.

- A new task starts on the first harness in its chain that is not known to be
  limited, without starting an agent on the ones that are.
- When every harness it could use is limited, a new task stays in the queue,
  unclaimed. Other machines can still take it.
- Lambe does not trust the reset time blindly, because you may have switched
  accounts or bought credit. It lets one task try the limited harness after one
  minute, then after 2, 4, 8 and every 15 minutes. The first turn that succeeds
  opens the harness to all tasks again.

Worker hosts are limited separately, as are tasks with different `env`
settings, because they may use other accounts. Multi-stage workflows skip
limited harnesses that have a fallback, but are always claimed. Shared limits
are not saved, so restarting the daemon clears them.

The log lines are `harness limited; new tasks will not start on it`, `provider
down; new tasks will not start on it`, `trying a
limited or failing harness with one task` and `harness works again; resuming dispatch to
it`.

A provider outage is shared in the same way. The harness is closed to new tasks
for 15 minutes, with the same early tries by one task.

### Harnesses that cannot start

An agent that fails before it receives the prompt says nothing about the task:
its program is missing or broken, or its login has expired. Lambe treats the
harness as out for 15 minutes:

- The run switches to the next harness in its chain, as it does for a limit,
  without using up an attempt. When none is left the attempt fails and is
  retried with the usual backoff.
- New tasks of the same store skip the harness, or stay unclaimed in the queue
  when they have no other. One task tries it after 1 minute, then after 2, 4 and
  8. The first agent that starts opens it to all tasks again.

Other stores are not affected, because a project's own agent settings can be the
cause. A lost worker host is handled by [moving the run](MULTI-MACHINE.md), not
by failover.

The log lines are `harness cannot start; failing over`, `harness cannot start;
new tasks will not start on it` and `harness starts again; resuming dispatch to
it`.

### What failover logs

The log lines of a switch are `harness limit reached; failing over` or `provider
down; failing over` (with `from`, `to` and
`limited_until`), `fallback harness unavailable; skipping it` and `every harness
in the fallback chain is limited; deferring`. The task's session
checkpoint, under `sessions/` in the state directory, keeps the last 20 switches
in `failover.history`.

### Limits of failover

- The `codex` and `acp` drivers recognize limits and outages only by the text of
  the agent's error. `codex-app-server` reports them as structured codes.
- Only a reported limit, a provider outage or a failure to start triggers failover. An agent that
  fails after it received the prompt uses up the attempt. A CLI that waits silently for its
  quota is stopped by the silence watchdog, which counts as a failed attempt.
- `--symphony` does not use overrides or failover. It ignores the files and
  rejects the flags.

## Safety

- `.lambe.local.yaml` and `WORKFLOW.local.md` can run commands through hooks and gates. Lambe reads it
  from the task-store directory, never from an agent's per-issue workspace. It
  must be a regular file, not a symlink, that you own and nobody else can write.
- Keep `.lambe.local.yaml` out of Git. Lambe trusts it like the gate files in the
  same directory, so a committed copy that you pull in would change the gates and
  hooks of later tasks.
- Resolved `env` values are stored in the private session checkpoint. For
  secrets, let the agent inherit the variable from the daemon's environment
  instead of listing it under `env`.
