package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/hostqueue"
	"github.com/andrew-bierman/lambe/internal/logging"
)

// Exit codes: the contract documented in docs/REFERENCE.md.
const (
	exitOK       = 0 // success
	exitFailure  = 1 // the command ran and failed (runtime problem)
	exitUsage    = 2 // bad command line: unknown command/flag, missing argument
	exitLockHeld = 3 // `lambe run` only: another daemon holds the instance lock
)

// configFlagHelp is the one wording of the shared --config flag.
const configFlagHelp = "path to the lambe config file (env LAMBE_CONFIG; default: ./.lambe/config.yaml or a parent project, else the user config path)"

// helpTopic is one `lambe help` page.
type helpTopic struct {
	name    string // "init", "service install"
	summary string // one line, shown in the top-level listing
	body    string // usage, flags and examples
}

const globalFooter = `
exit codes:
  0  success
  1  the command ran and failed (runtime problem; doctor: a check failed)
  2  usage error (unknown command or flag, missing argument)
  3  lambe run: another lambe daemon already holds the instance lock

environment:
  LAMBE_CONFIG     default for --config (beats a project .lambe/config.yaml)
  LAMBE_STATE_DIR  state directory (see lambe state-dir)
  NO_COLOR         lambe prints plain text; it never emits color escapes

Flags accept one or two dashes (-json and --json are the same).
Run 'lambe help COMMAND' for details and examples.
`

// helpTopics lists every command in display order. Subcommand pages
// ("service install") follow their parent and are not listed at top level.
var helpTopics = []helpTopic{
	{"init", "set up config, workflow, and starter formula", `usage:
  lambe init [--config FILE | --project | --global] [--harness pi|codex|acp|codex-app-server|claude|agy|opencode|grok|amp|kiro] [--acp-agent NAME] [--acp-command JSON] [--tracker PATH] [--tracker-command JSON] [--overrides] [--non-interactive]

Writes the Lambe config, WORKFLOW.md, and a starter formula, and keeps files
that already exist. Interactive setup detects installed harnesses and a local
Beads store, and accepts custom ACP and task-store adapter commands. A chosen
harness or task store that is missing is listed with its install command.

flags:
  --config FILE       where to write the config (default: the user config path)
  --project           write ./.lambe/config.yaml, this project only
  --global            write the user config path even inside a project
  --harness pi|codex|acp|codex-app-server|claude|agy|opencode|grok|amp|kiro  agent backend (non-interactive default: pi)
  --acp-agent NAME    use a named ACP agent
  --acp-command JSON  use a custom ACP command (JSON argv array)
  --tracker PATH      adopt the Beads tracker at PATH
  --tracker-command JSON  use a task-store adapter command (JSON argv array)
  --overrides         also write a commented starter overrides.yaml in the user config directory
  --non-interactive   never prompt; refuse instead of asking

examples:
  lambe init
  lambe init --harness claude --overrides
  lambe init --harness codex --non-interactive
  lambe init --tracker ~/work/shared-repo
`},
	{"run", "run the supervisor daemon until SIGTERM/SIGINT", `usage:
  lambe run [--config FILE] [--symphony] [OVERRIDES] [WORKFLOW.md]

Runs the supervisor loop in the foreground. Logs are JSON lines on stderr.
Normally started by 'lambe service install' rather than by hand.
An explicit workflow path takes precedence over workflow_path. Named workflows
use the configured paths. Without Lambe configuration the default is ./WORKFLOW.md.
With multiplex.enable every tracker is supervised, and a store that cannot start
is retried while the others run.

Run settings are resolved for each new claim, highest first: override flags,
overrides.yaml beside the user config (re-read while running), .lambe.local.yaml
in the task-store directory, WORKFLOW.md, then the config file.

flags:
  --config FILE   ` + configFlagHelp + `
  --symphony      use the workflow-owned tracker and Codex app-server
  --harness-override NAME  run every task on this harness
  --model-override MODEL  model for the primary harness
  --fallback-harness-override LIST  ordered failover list, such as 'agy -> claude -> pi'
  --max-turns-override N  turn limit per attempt
  --override KEY=VALUE  set any run setting, such as supervisor.turn_timeout=2h (repeatable)

examples:
  lambe run
  lambe run --config ./lambe.yaml
  lambe run --config ./lambe.yaml ./workflows/REVIEW.md
  lambe run --harness-override claude --fallback-harness-override 'agy, pi'
`},
	{"global", "show queues from Lambe instances here and on other hosts", `usage:
  lambe global [--json] [--project] [--state-dir DIR ...]
  lambe global [--json] [--state-dir DIR ...] [--peer URL ...] [--all-hosts | --host NAME ...] [--timeout DURATION] [--config FILE]

Read active work from live snapshots and ready or blocked tasks from the
state API under the selected state directories, plus any configured
global.peers or --peer remote stateapi endpoints (/api/v1/status). Instances
without a live state API still show active work. This is the machine-wide
view; --project narrows it to the daemons that loaded this project's
.lambe/config.yaml. JSON queues carry config_path and, for
project-level configs, project_dir.

Other hosts are read via configured global.peers / --peer HTTP endpoints
or on request with --all-hosts and --host (which run each configured host's
own 'lambe global' over ssh or rex). A host or peer that cannot be read is
one unavailable row and the exit code stays 0.

flags:
  --json              emit queues as JSON
  --project           only queues of the project that holds the current directory (this machine only)
  --state-dir DIR     search this state directory on this machine (repeatable, defaults to the current state directory)
  --peer SPEC         also query this remote stateapi peer URL or NAME=URL (repeatable)
  --all-hosts         also query every host in the config's hosts list
  --host NAME         also query this configured host (repeatable)
  --timeout DURATION  longest wait for each host or peer (default 10s)
  --config FILE       ` + configFlagHelp + `

examples:
  lambe global
  lambe global --peer nzxt=http://nzxt:8080 --peer macmini=http://macmini:8080
  lambe global --all-hosts
  lambe global --host studio --timeout 20s --json
  lambe global --state-dir ~/.local/state/lambe --state-dir ~/work/queue-state
`},
	{"quota", "show Claude account headroom here and on other hosts", `usage:
  lambe quota [--config FILE] [--store NAME] [--spend] [--peer SPEC ...] [--all-peers] [--timeout DURATION] [--json]

Prints how much of each Claude account's 5-hour and 7-day window is used and
when it resets, as reported by 'cswap list'. The active account is marked
with *. --spend adds the last 7 days' cost and tokens per harness from an
offline ccusage scan.

This machine's numbers come from the running daemon's local state API when
available, which caches them for 30s, and from cswap itself otherwise. No
daemon, config, or task store is needed. Other hosts are read from the state
API (/api/v1/quota) of --peer and, with --all-peers, of the config's
global.peers, which is also where a peer's token is set. A peer that cannot be
read is one unavailable row and the exit code stays 0.

flags:
  --config FILE       ` + configFlagHelp + `
  --store NAME        ask the daemon of this task store (a trackers name); the numbers are the host's either way
  --spend             also show offline ccusage spend per harness
  --peer SPEC         also query this remote stateapi peer URL or NAME=URL (repeatable)
  --all-peers         also query every peer in the config's global.peers list
  --timeout DURATION  longest wait for each peer (default 15s)
  --json              print a state API QuotaResponse as JSON; with peers, one object with schema_version and a hosts list

examples:
  lambe quota
  lambe quota --spend
  lambe quota --all-peers
  lambe quota --peer nzxt=http://nzxt:8080 --json
`},
	{"status", "print the morning report", `usage:
  lambe status [--config FILE] [--store NAME] [--live] [--json]

Prints what ran, what is running, and what needs a human, read from the
tracker. By default it never contacts a daemon, so it works whether or not
one runs; --live queries the running daemon's local state API when available
for live phases, stall verdicts, tick heartbeat, and usage totals.
With multiplex.enable it reads every store: stores with nothing to report share
one line, and an unreadable store is reported in place and makes the exit code 1.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
  --live          query the running daemon's live state API when available
  --json          print a state API snapshot as JSON

examples:
  lambe status
  lambe status --store api
  lambe status --live --json
  lambe status --json | jq '.needs_human'
`},
	{"queue", "show ready and blocked tasks in the dispatch queue", `usage:
  lambe queue [--config FILE] [--store NAME] [--json]

Prints ready tasks first and blocked tasks with their reasons and blockers.
Reads from the running daemon's local state API when available, falling back
to a direct tracker readiness read offline.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print the queue as a state API QueueResponse JSON document

examples:
  lambe queue
  lambe queue --json
`},
	{"history", "show recent finished and archived run history", `usage:
  lambe history [--config FILE] [--store NAME] [--json]

Prints finished and restart-archived attempts grouped per issue, newest first,
bounded at 100 entries. Reads from the running daemon's state API when
available, falling back to the on-disk live projection offline.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print run history as a state API HistoryResponse JSON document

examples:
  lambe history
  lambe history --json
`},
	{"issue", "inspect one supervised issue's run detail", `usage:
  lambe issue [--config FILE] [--store NAME] [--json] ISSUE_ID

Prints state, operator phase, attempt, turn, session, workspace, workflow,
last gate output, stall verdict, and bounded tail for one issue. Reads from
the running daemon's state API when available, falling back to the live
projection and tracker offline.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print issue detail as a state API IssueResponse JSON document

examples:
  lambe issue lambe-abc
  lambe issue --json lambe-abc
`},
	{"refresh", "trigger one immediate supervision cycle on a live daemon", `usage:
  lambe refresh [--config FILE] [--store NAME] [--json]

Requests one immediate background supervision cycle via the running daemon's
local state API (POST /api/v1/refresh). Overlapping requests coalesce.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print the refresh result as JSON

examples:
  lambe refresh
  lambe refresh --json
`},
	{"runs", "inspect, spawn, or cancel supervised runs", `usage:
  lambe runs list [--config FILE] [--store NAME] [--json]
  lambe runs status [--config FILE] [--store NAME] [--json] HANDLE
  lambe runs output [--config FILE] [--store NAME] [--json] HANDLE
  lambe runs spawn [--config FILE] [--store NAME] [--prompt TEXT] [--workspace DIR] [--json] ISSUE_ID
  lambe runs cancel [--config FILE] [--store NAME] [--json] HANDLE

subcommands:
  list      list all supervised runs
  status    get status for one run handle
  output    get artifact paths and bounded 4KB output tail
  spawn     register a new supervised run
  cancel    request best-effort cancel of a supervised run

examples:
  lambe runs list --json
  lambe runs status lambe-abc
  lambe runs spawn --prompt "Fix tests" lambe-abc
`},
	{"runs list", "", `usage:
  lambe runs list [--config FILE] [--store NAME] [--json]

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print runs as JSON

examples:
  lambe runs list
  lambe runs list --json
`},
	{"runs status", "", `usage:
  lambe runs status [--config FILE] [--store NAME] [--json] HANDLE

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print run status as JSON

examples:
  lambe runs status lambe-abc
`},
	{"runs output", "", `usage:
  lambe runs output [--config FILE] [--store NAME] [--json] HANDLE

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print run output as JSON

examples:
  lambe runs output lambe-abc --json
`},
	{"runs spawn", "", `usage:
  lambe runs spawn [--config FILE] [--store NAME] [--prompt TEXT] [--workspace DIR] [--json] ISSUE_ID

flags:
  --config FILE      ` + configFlagHelp + `
  --store NAME       ` + storeFlagHelp + `
                     (required when multiplex.enable supervises several)
  --prompt TEXT      initial prompt for the spawned agent
  --workspace DIR    working directory for the run
  --json             print spawn result as JSON

examples:
  lambe runs spawn --prompt "Investigate CI failure" lambe-abc
`},
	{"runs cancel", "", `usage:
  lambe runs cancel [--config FILE] [--store NAME] [--json] HANDLE

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print cancel result as JSON

examples:
  lambe runs cancel lambe-abc
`},
	{"config", "show which config file is in effect (project or user level)", `usage:
  lambe config path [--config FILE] [--json]
  lambe config show [--global | --project | --config FILE] [--json]

Lambe reads one config file. Highest precedence first: --config, then
LAMBE_CONFIG, then a project file (.lambe/config.yaml at or above the working
directory, never at or above your home), then the user file. The chosen file is
used whole; a project file replaces the user file, it does not merge with it.
A project file must be a regular file you own that nobody else can write.

path prints the paths and which level chose the file. show also loads it and
prints its summary. --global and --project look at one level only. Both are
read-only. Create a project config with: lambe init --project

flags:
  --global        use only the user-level file
  --project       use only the project-level file
  --config FILE   ` + configFlagHelp + `
  --json          print JSON

examples:
  lambe config path
  lambe config show --project --json
`},
	{"config path", "print the config file paths and the level in effect", `usage:
  lambe config path [--config FILE] [--json]

examples:
  lambe config path
`},
	{"config show", "load the config in effect and print its summary", `usage:
  lambe config show [--global | --project | --config FILE] [--json]

examples:
  lambe config show --project
`},
	{"state-dir", "print the state directory and live state API descriptors", `usage:
  lambe state-dir [--json]

flags:
  --json   print JSON

examples:
  lambe state-dir
  lambe state-dir --json
`},
	{"claims", "inspect or release orphaned claims", `usage:
  lambe claims list [--config FILE] [--store NAME] [--json]
  lambe claims release [--config FILE] [--store NAME] [--force] [--json] ISSUE

subcommands:
  list      show claims whose run is gone
  release   release one orphaned claim

examples:
  lambe claims list --json
  lambe claims release lambe-abc
`},
	{"claims list", "", `usage:
  lambe claims list [--config FILE] [--store NAME] [--json]

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --json          print orphaned claims as JSON

examples:
  lambe claims list
  lambe claims list --json
`},
	{"claims release", "", `usage:
  lambe claims release [--config FILE] [--store NAME] [--force] [--json] ISSUE

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)
  --force         release without checking the workspace and agent
  --json          print the release result as JSON

examples:
  lambe claims release lambe-abc
  lambe claims release --force --json lambe-abc
`},
	{"doctor", "check for anything that could stall your agents", `usage:
  lambe doctor [--config FILE] [--json] [--label NAME]

Prints ok/warn/fail/skip per check with a fix: line for each problem.
Exits 1 if any check failed.

flags:
  --config FILE   ` + configFlagHelp + `
  --json          print the report as JSON
  --label NAME    check the service installed with 'lambe service install --label NAME'
                  (-service-label is a deprecated alias)

examples:
  lambe doctor
  lambe doctor --json
`},
	{"service", "keep the daemon alive under launchd, systemd, or Windows SCM", `usage:
  lambe service install  [--host HOST] [--config FILE] [--dry-run] [--no-start] [--force] [--label NAME] [--root DIR] [--manager launchd|systemd|windows]
  lambe service render   --host HOST [--binary FILE] [--config FILE] [--home DIR] [--path DIRS] [--state-dir DIR] [--output FILE]
  lambe service validate --host HOST [--file FILE] [--binary FILE] [--config FILE] [--home DIR] [--path DIRS] [--state-dir DIR]
  lambe service status   [--host HOST] [--label NAME] [--root DIR] [--manager launchd|systemd|windows] [--json]
  lambe service uninstall [--host HOST] [--label NAME] [--root DIR] [--manager launchd|systemd|windows]

Canonical host profiles: nucbox and nzxt (Linux systemd user units) and
macmini-andrew (macOS launchd agent). Host units set Nice=10, a per-user
TMPDIR, Restart=on-failure / KeepAlive, and enable the loopback http state
API for abacus. Use 'mise run bootstrap -- HOST' to build and install one.

examples:
  lambe service render --host nucbox
  lambe service validate --host nucbox
  lambe service install --host nucbox --dry-run
  lambe service install --dry-run
  lambe service status
`},
	{"service install", "", `usage:
  lambe service install [--host HOST] [--config FILE] [--dry-run] [--no-start] [--force] [--label NAME] [--root DIR] [--manager launchd|systemd|windows] [--path DIRS] [--state-dir DIR]

Writes the launchd/systemd unit (or registers a Windows Service via SCM) and
starts it. Unlike 'setup rex' and 'enqueue', install writes by default;
--dry-run previews.

With --host, install renders and validates the canonical unit for nucbox,
nzxt, or macmini-andrew: Nice=10, TMPDIR under the user cache, restart on
failure, and LAMBE_STATEAPI_ENABLE=true so abacus can discover the daemon's
http state descriptor. --host cannot be combined with --label.

flags:
  --host HOST     canonical profile: nucbox, nzxt, or macmini-andrew
  --config FILE   config file the service runs with (default: the default config path)
  --dry-run       print the unit/service config without writing or registering anything
  --no-start      write/register the service but do not load/start it
  --force         replace a different existing unit or service
  --label NAME    launchd label / systemd unit name / Windows service name (isolated installs)
  --root DIR      write the unit under DIR instead of $HOME; never call launchctl/systemctl (launchd/systemd only)
  --manager launchd|systemd|windows  service manager (default: by OS, or by --host)
  --path DIRS     extra directories appended to the service's PATH
  --state-dir DIR bake DIR in as LAMBE_STATE_DIR instead of env LAMBE_STATE_DIR

examples:
  lambe service install --host nucbox --dry-run
  lambe service install --host nucbox
  lambe service install --dry-run
  lambe service install
`},
	{"service render", "", `usage:
  lambe service render --host HOST [--binary FILE] [--config FILE] [--home DIR] [--path DIRS] [--state-dir DIR] [--output FILE]

Renders the canonical unit for a fleet host without touching the service
manager. Prints the unit to stdout, or writes it with --output (0o600, parent
directories 0o750).

Hosts: nucbox and nzxt render a systemd user unit (Restart=on-failure, Nice=10,
TMPDIR=%h/.cache/lambe/tmp); macmini-andrew renders a launchd agent (KeepAlive,
Nice=10, TMPDIR under ~/.cache/lambe/tmp). Both enable LAMBE_STATEAPI_ENABLE
for abacus and set LAMBE_MACHINE to the canonical machine name. The macmini
agent keeps the runner/xcode slot lock out of the long-lived daemon and puts
the factory xcode guard ahead of ~/.local/bin in PATH so agent builds serialize
through the same lock as xcode-run and runner jobs.

flags:
  --host HOST      canonical profile: nucbox, nzxt, or macmini-andrew (required)
  --binary FILE    lambe binary path baked into the unit (default: profile path)
  --config FILE    config file baked into the unit (default: profile path, or env LAMBE_CONFIG)
  --home DIR       home directory for rendered paths (default: $HOME)
  --path DIRS      extra directories appended to the unit's PATH
  --state-dir DIR  bake DIR in as LAMBE_STATE_DIR
  --output FILE    write the unit to FILE instead of stdout

examples:
  lambe service render --host nucbox
  lambe service render --host macmini-andrew --output ~/Library/LaunchAgents/com.lambe.daemon.plist
  lambe service render --host nucbox --output ~/.config/systemd/user/lambe.service
`},
	{"service validate", "", `usage:
  lambe service validate --host HOST [--file FILE] [--binary FILE] [--config FILE] [--home DIR] [--path DIRS] [--state-dir DIR]

Validates a rendered or hand-maintained canonical unit against the host
profile. Without --file, renders a fresh unit from the same options as
'service render' and validates it. Exits 1 with the failing directive or plist
key when the unit is not canonical.

flags:
  --host HOST      canonical profile: nucbox, nzxt, or macmini-andrew (required)
  --file FILE      validate FILE instead of rendering a fresh unit
  --binary FILE    lambe binary path used when rendering
  --config FILE    config file used when rendering
  --home DIR       home directory used when rendering (default: $HOME)
  --path DIRS      extra directories used when rendering
  --state-dir DIR  state directory used when rendering

examples:
  lambe service validate --host nucbox
  lambe service validate --host nucbox --file ~/.config/systemd/user/lambe.service
  lambe service validate --host macmini-andrew --file ~/Library/LaunchAgents/com.lambe.daemon.plist
`},
	{"service status", "", `usage:
  lambe service status [--label NAME] [--root DIR] [--manager launchd|systemd|windows] [--json]

Exits 1 if the service is not installed or not running.

flags:
  --label NAME    launchd label / systemd unit name / Windows service name
  --root DIR      look under DIR instead of $HOME (launchd/systemd only)
  --manager launchd|systemd|windows  service manager (default: by OS)
  --json          print service status as JSON

examples:
  lambe service status
  lambe service status --json
`},
	{"service uninstall", "", `usage:
  lambe service uninstall [--label NAME] [--root DIR] [--manager launchd|systemd|windows]

flags:
  --label NAME    launchd label / systemd unit name / Windows service name
  --root DIR      remove from under DIR instead of $HOME (launchd/systemd only)
  --manager launchd|systemd|windows  service manager (default: by OS)

examples:
  lambe service uninstall
`},
	{"setup", "install editor/terminal integrations (rex)", `usage:
  lambe setup rex [--apply] [--uninstall] [--force] [--no-init] [--keys] [--json] [--dir DIR]

Dry run by default: nothing is written without --apply.

flags:
  --apply       write the changes
  --uninstall   remove the managed lambe.lua and the init.lua block
  --force       replace or remove a lambe.lua you modified
  --no-init     leave init.lua alone (print the line to add instead)
  --keys        bind suggested keys under a prefix (skips keys already bound)
  --json        print the plan or result as JSON
  --dir DIR     Rex config directory (default: Rex's own)

examples:
  lambe setup rex
  lambe setup rex --apply
`},
	{"setup rex", "", `usage:
  lambe setup rex [--apply] [--uninstall] [--force] [--no-init] [--keys] [--json] [--dir DIR]

Dry run by default: nothing is written without --apply.

flags:
  --apply       write the changes
  --uninstall   remove the managed lambe.lua and the init.lua block
  --force       replace or remove a lambe.lua you modified
  --no-init     leave init.lua alone (print the line to add instead)
  --keys        bind suggested keys under a prefix (skips keys already bound)
  --json        print the plan or result as JSON
  --dir DIR     Rex config directory (default: Rex's own)

examples:
  lambe setup rex
  lambe setup rex --apply
`},
	{"mcp", "serve lambe's MCP tools over stdio", `usage:
  lambe mcp [--config FILE] [--store NAME]

Exposes lambe's supervised run control and operator parity tools (state,
queue, history, issue, config, claims, refresh, enqueue, instances, plus
spawn/status/output/cancel/list) over stdio JSON-RPC 2.0. Proxies through
the running daemon's local state API when available and falls back to the
local tracker and live projection offline.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
                  (required when multiplex.enable supervises several)

examples:
  lambe mcp --config ./lambe.yaml
`},
	{"logs", "show agent output", `usage:
  lambe logs [--config FILE] [--store NAME] [--issue ID] [--follow] [--json [--brief]]

With multiplex.enable, output from every store is shown and issues are named
STORE/ISSUE. With --store NAME, issues keep their own IDs.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
  --issue ID      show one issue
  --follow        follow live output
  --json          print the shared live snapshot as JSON
  --brief         with --json: leave out agent output (far smaller) and add each
                  run's AgeSec and Attention {Reason, AgeSec}, plus LambeVersion

examples:
  lambe logs --issue lambe-abc --follow
  lambe logs --json
  lambe logs --json --brief
`},
	{"act", "add, retry or stop one task through a running daemon", `usage:
  lambe act add ID --workflow NAME [flags]
  lambe act retry ID [flags]
  lambe act stop ID [--reason TEXT] [flags]

Previews unless --apply is given. add queues an existing open task; retry
returns a needs-human, deferred or lambe-parked task to open; stop parks a task
as needs-human and cancels its agent. The daemon records every applied or
refused action in <state-dir>/actions.jsonl. With no daemon running, act
refuses: it never writes to the tracker itself.

With multiplex.enable, act finds the store that has the task. It refuses when
several stores have that ID; choose one with --store.

Exit status is 1 when the action is refused or fails; with --json the error is
on stdout with its code and whether it was applied ("not_applied" or
"unknown"). After "unknown", resend with the same key.

flags:
  --workflow NAME         workflow to run (add only)
  --reason TEXT           why the task is stopped (stop only)
  --host NAME             act on this configured host, over ssh or rex
  --store NAME            ` + storeFlagHelp + `
  --instance NAME         daemon instance, when more than one is live; with
                          multiplex.enable each store is one
  --state-dir DIR         state directory to search (repeatable)
  --apply                 perform the action
  --idempotency-key KEY   required with --apply; reuse it to resend
  --expect-state S        refuse unless the task is in this state
  --via LABEL             label recorded in the audit line
  --timeout DURATION      longest wait (default 2m0s)
  --config FILE           ` + configFlagHelp + `
  --json                  print abacus.action.v1 JSON

examples:
  lambe act stop proj-42 --reason "wrong branch"
  lambe act stop proj-42 --apply --idempotency-key k-1 --expect-state in_progress
  lambe act retry proj-42 --store api
  lambe act retry proj-42 --host mini --apply --idempotency-key k-2 --json
`},
	{"enqueue", "queue a task onto a named workflow", `usage:
  lambe enqueue [--config FILE] [--store NAME] --workflow NAME [--apply] [--idempotency-key KEY] [--json] ISSUE_ID

Preview by default: the task is only labeled with --apply.

flags:
  --config FILE          ` + configFlagHelp + `
  --store NAME           ` + storeFlagHelp + `
                         (required when multiplex.enable supervises several)
  --workflow NAME        named workflow to run
  --apply                add the workflow label to the task
  --idempotency-key KEY  replay-safe key routed through the running daemon's state API (requires --apply)
  --json                 print one object with schema_version, issue, workflow,
                         applied, would_add_label, and optional receipt_id

examples:
  lambe enqueue --workflow review lambe-abc
  lambe enqueue --workflow review --apply lambe-abc
  lambe enqueue --workflow review --apply --idempotency-key ev-1 --json lambe-abc
`},
	{"tui", "interactive dashboard (split panes, scrollback)", `usage:
  lambe tui [--config FILE] [--store NAME]
  lambe tui --snapshot FILE

Needs an interactive terminal for display. Use --snapshot - to pipe in a
read-only JSON snapshot, or 'lambe logs --follow' for piped log output.
With multiplex.enable the dashboard spans every store and is view-only for
tasks; --store NAME opens one store with its queue and task actions.

flags:
  --config FILE   ` + configFlagHelp + `
  --store NAME    ` + storeFlagHelp + `
  --snapshot FILE open a read-only snapshot; use - to read JSON from stdin

examples:
  lambe tui
`},
	{"version", "print build information", `usage:
  lambe version [--json]
  lambe --version

flags:
  --json   print JSON

examples:
  lambe version
  lambe version --json
`},
	{"completion", "print a shell completion script (bash, zsh, fish)", `usage:
  lambe completion bash|zsh|fish

Prints the completion script for your shell on stdout. Homebrew and the
deb/rpm/apk packages install it for you; see docs/REFERENCE.md for manual
installation.

examples:
  source <(lambe completion bash)
  lambe completion zsh > "${fpath[1]}/_lambe"
  lambe completion fish > ~/.config/fish/completions/lambe.fish
`},
	{"help", "show help for a command", `usage:
  lambe help [COMMAND [SUBCOMMAND]]

examples:
  lambe help
  lambe help service install
`},
}

// usageText is the top-level help.
func usageText() string {
	var b strings.Builder
	b.WriteString("lambe keeps autonomous coding agents working and verifies the work is done.\n\nusage:\n  lambe COMMAND [flags]\n  lambe help COMMAND\n\ncommands:\n")
	for _, t := range helpTopics {
		if t.summary != "" {
			fmt.Fprintf(&b, "  %-10s %s\n", t.name, t.summary)
		}
	}
	b.WriteString(globalFooter)
	return b.String()
}

// findTopic returns the most specific help page for words.
func findTopic(words []string) (helpTopic, bool) {
	for n := min(len(words), 2); n >= 1; n-- {
		name := strings.Join(words[:n], " ")
		for _, t := range helpTopics {
			if t.name == name {
				return t, true
			}
		}
	}
	return helpTopic{}, false
}

func topicText(t helpTopic) string {
	head := "lambe " + t.name
	if t.summary != "" {
		head += " - " + t.summary
	}
	return head + "\n\n" + t.body + "\nexit codes: 0 ok, 1 failure, 2 usage error (see 'lambe help').\n"
}

func isHelpFlag(a string) bool { return a == "-h" || a == "--help" || a == "-help" }

// helpRequested reports whether args ask for help before any "--".
func helpRequested(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if isHelpFlag(a) {
			return true
		}
	}
	return false
}

// isCommand reports whether name is a dispatchable command.
func isCommand(name string) bool {
	switch name {
	case "init", "run", "status", "queue", "history", "issue", "refresh", "runs", "global", "quota", "state-dir", "config", "claims", "doctor", "service", "setup", "mcp", "logs", "enqueue", "act", "tui", "version", "completion":
		return true
	}
	return false
}

// execute is the whole CLI behind main: it returns the process exit code.
// Help, version and usage errors are handled here; commands report
// failures through errors it prints as one human line.
func execute(args []string, in io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportUsage(stderr, errors.New("a command is required"), "")
	}
	switch args[0] {
	case "-h", "--help", "-help":
		say(stdout, "%s", usageText())
		return exitOK
	case "--version", "-version":
		say(stdout, "%s\n", buildVersion())
		return exitOK
	case "help":
		return runHelp(args[1:], stdout, stderr)
	}
	name := args[0]
	if !isCommand(name) {
		return reportUsage(stderr, fmt.Errorf("unknown command %q", name), "")
	}
	if helpRequested(args[1:]) {
		words := append([]string{name}, nonFlagPrefix(args[1:])...)
		if t, ok := findTopic(words); ok {
			say(stdout, "%s", topicText(t))
			return exitOK
		}
	}
	err := dispatch(name, args[1:], in, stdout)
	return report(name, args[1:], err, stderr)
}

// nonFlagPrefix returns the leading non-flag words of args (a subcommand).
func nonFlagPrefix(args []string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			break
		}
		out = append(out, a)
	}
	return out
}

func runHelp(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		say(stdout, "%s", usageText())
		return exitOK
	}
	if t, ok := findTopic(args); ok {
		say(stdout, "%s", topicText(t))
		return exitOK
	}
	return reportUsage(stderr, fmt.Errorf("no help for %q", strings.Join(args, " ")), "")
}

func dispatch(name string, args []string, in io.Reader, out io.Writer) error {
	switch name {
	case "version":
		return runVersion(args, out)
	case "init":
		return runInit(args, in, out)
	case "run":
		return runDaemon(args)
	case "enqueue":
		return runEnqueue(args, out)
	case "act":
		return runAct(args, out, hostqueue.Dial)
	case "logs", "tui":
		return runLive(args, name == "tui", in, out)
	case "doctor":
		return runDoctor(args, hostDoctorEnv(), out)
	case "claims":
		return runClaims(args, out)
	case "service":
		return runService(args, hostEnv(), out)
	case "setup":
		return runSetup(args, hostRexSetupEnv(), out)
	case "status":
		return runStatus(args, out)
	case "queue":
		return runQueue(args, out)
	case "history":
		return runHistory(args, out)
	case "issue":
		return runIssue(args, out)
	case "refresh":
		return runRefresh(args, out)
	case "runs":
		return runRuns(args, out)
	case "global":
		return runGlobal(args, out)
	case "quota":
		return runQuota(args, out)
	case "config":
		return runConfig(args, out)
	case "state-dir":
		dir, source := daemon.ResolveStateDir()
		return runStateDir(args, dir, source, out)
	case "mcp":
		return runMCP(args)
	case "completion":
		return runCompletion(args, out)
	}
	return usageError{fmt.Errorf("unknown command %q", name)}
}

// flagErrorPrefixes are the messages of the flag package's own parse
// errors, for commands (logs, tui) that do not wrap them in usageError.
var flagErrorPrefixes = []string{"flag provided but not defined", "invalid value ", "flag needs an argument", "invalid boolean"}

func isFlagError(err error) bool {
	if errors.Is(err, flag.ErrHelp) {
		return true
	}
	for _, p := range flagErrorPrefixes {
		if strings.HasPrefix(err.Error(), p) || strings.Contains(err.Error(), ": "+p) {
			return true
		}
	}
	return false
}

// report prints err the way its command's audience wants and returns the
// exit code. The daemon commands (run, mcp) keep structured JSON logs for
// runtime failures; every one-shot command prints a plain "lambe: ..." line.
func report(name string, args []string, err error, stderr io.Writer) int {
	if err == nil {
		return exitOK
	}
	if errors.Is(err, errDoctorFailed) || errors.Is(err, errActFailed) {
		return exitFailure
	}
	var usage usageError
	if errors.As(err, &usage) || isFlagError(err) {
		return reportUsage(stderr, err, usageTopic(name, args))
	}
	if name == "run" || name == "mcp" {
		logging.Default().Error("lambe "+name+" failed", "error", err.Error())
	} else {
		say(stderr, "lambe: %s\n", err)
	}
	return exitCodeFor(err)
}

// usageTopic is the command name to suggest in a usage-error hint.
func usageTopic(name string, args []string) string {
	words := append([]string{name}, nonFlagPrefix(args)...)
	if t, ok := findTopic(words); ok {
		return t.name
	}
	return name
}

func reportUsage(stderr io.Writer, err error, topic string) int {
	msg := strings.TrimPrefix(err.Error(), "usage: ")
	say(stderr, "lambe: %s\n", firstLine(msg))
	if topic == "" {
		say(stderr, "run 'lambe help' for usage\n")
	} else {
		say(stderr, "run 'lambe help %s' for usage\n", topic)
	}
	return exitUsage
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// parseFlags parses args into fs with the flag package's own output
// silenced; failures come back as usageError.
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return usageError{err}
	}
	return nil
}

// noArgs rejects leftover positional arguments.
func noArgs(fs *flag.FlagSet) error {
	if fs.NArg() != 0 {
		return usageError{fmt.Errorf("unexpected arguments: %v", fs.Args())}
	}
	return nil
}
