// Command lambe is the supervisor daemon for autonomous coding agents.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/ops"
	"github.com/andrew-bierman/lambe/internal/overrides"
)

// Build information, overridable at link time via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	os.Exit(execute(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// loadConfig resolves and loads the configuration for an explicit -config
// value (empty means the default path, if present).
func loadConfig(explicit string) (*config.Config, string, error) {
	path, err := cliConfigPath(explicit)
	if err != nil {
		return nil, "", err
	}
	cfg, err := config.Load(config.Options{File: path})
	if err != nil {
		return nil, "", fmt.Errorf("configuration invalid: %w", err)
	}
	return cfg, path, nil
}

func cliConfigPath(explicit string) (string, error) {
	path, _, err := resolveConfigPath(explicit)
	return path, err
}

// Config levels, highest precedence first. A level's file is used whole: the
// project file replaces the user file, it does not merge with it, so one file
// always says which trackers and harness a daemon serves.
const (
	configFromFlag    = "flag"
	configFromEnv     = "env"
	configFromProject = "project"
	configFromUser    = "user"
	configFromNone    = "none"
)

// resolveConfigPath picks the config file: --config, then LAMBE_CONFIG, then a
// project file (.lambe/config.yaml at or above the working directory), then
// the user file if it exists. source names the level; path is "" for none.
func resolveConfigPath(explicit string) (path, source string, err error) {
	source = configFromFlag
	if explicit == "" {
		explicit, source = os.Getenv("LAMBE_CONFIG"), configFromEnv
	}
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", "", fmt.Errorf("resolve config path %s: %w", explicit, err)
		}
		return abs, source, nil
	}
	if cwd, err := os.Getwd(); err == nil {
		home, _ := os.UserHomeDir()
		project, err := config.FindProject(cwd, home)
		if err != nil {
			return "", "", err
		}
		if project != "" {
			return project, configFromProject, nil
		}
	}
	path = config.DefaultPath()
	if _, err := os.Stat(path); err != nil {
		// A link whose target is gone is a broken configuration, not a missing one.
		if _, linkErr := os.Lstat(path); errors.Is(linkErr, os.ErrNotExist) {
			return "", configFromNone, nil
		}
		return "", "", fmt.Errorf("read default configuration %s: %w", path, err)
	}
	return path, configFromUser, nil
}

// runDaemon assembles and runs the daemon until a terminating signal (or a
// Windows SCM stop request when launched as a Windows Service).
func runDaemon(args []string) error {
	// Go kills a process that writes to a broken stderr unless it asked for
	// SIGPIPE. Losing the log reader must not take the agents down with it.
	ignoreBrokenPipe()
	return runDaemonMaybeService(args, runDaemonWithContext)
}

func runDaemonWithContext(ctx context.Context, args []string) error {
	cfg, configPath, err := parseRunConfig(args)
	if err != nil {
		return err
	}
	if cfg.SymphonyMode {
		return runSymphony(ctx, cfg, configPath)
	}
	if cfg.Multiplexed() {
		if err := requireAnyHarness(cfg); err != nil {
			return err
		}
		m, err := newMux(cfg, configPath)
		if err != nil {
			return err
		}
		return m.Run(ctx)
	}
	if len(cfg.Trackers) > 1 {
		logging.Default().Warn("only the first tracker is supervised; set multiplex.enable to supervise all of them",
			"supervised", cfg.Trackers[0].Name, "ignored", len(cfg.Trackers)-1)
	}
	if err := requireLocalTracker(cfg); err != nil {
		return err
	}

	set, plans, err := planRuns(cfg)
	if err != nil {
		return err
	}
	if err := checkRuns(cfg, plans); err != nil {
		return err
	}
	if err := requireGates(cfg); err != nil {
		return err
	}
	opts := daemonOptions(cfg, configPath)
	opts.Overrides = set
	d, err := daemon.New(opts)
	if err != nil {
		return err
	}

	return d.Run(ctx)
}

func parseRunConfig(args []string) (*config.Config, string, error) {
	fs := flag.NewFlagSet("lambe run", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	symphonyMode := fs.Bool("symphony", false, "run the workflow-owned Symphony profile")
	overridePairs := addOverrideFlags(fs)
	if err := parseFlags(fs, args); err != nil {
		return nil, "", err
	}
	if fs.NArg() > 1 {
		return nil, "", usageError{fmt.Errorf("expected one workflow path, got %v", fs.Args())}
	}
	if err := overridePairs.check(*symphonyMode); err != nil {
		return nil, "", err
	}
	cfg, configPath, err := loadConfig(*configFile)
	if err != nil {
		return nil, "", err
	}
	cfg.Overrides = *overridePairs
	if cfg.Multiplexed() && *symphonyMode {
		return nil, "", usageError{errors.New("--symphony runs one workflow-owned tracker and cannot be combined with multiplex.enable")}
	}
	if fs.NArg() == 1 {
		if len(cfg.Workflows) != 0 {
			return nil, "", usageError{fmt.Errorf("a positional workflow path cannot be combined with configured named workflows")}
		}
		cfg.WorkflowPath = fs.Arg(0)
	} else if cfg.Multiplexed() {
		// Each store resolves and checks its own workflow.
		return cfg, configPath, nil
	} else if configPath == "" {
		cfg.WorkflowPath = "WORKFLOW.md"
	}
	workflowPath, err := filepath.Abs(cfg.WorkflowPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve workflow path %q: %w", cfg.WorkflowPath, err)
	}
	if err := requireWorkflowFile(workflowPath); err != nil {
		return nil, "", err
	}
	cfg.WorkflowPath = workflowPath
	if fs.NArg() == 1 {
		cfg.UseWorkflow(workflowPath)
	}
	cfg.SymphonyMode = *symphonyMode
	return cfg, configPath, nil
}

// requireConfig reports missing explicitly initialized configuration for
// subcommands that depend on it.
func requireConfig(configPath string) error {
	if configPath != "" {
		return nil
	}
	path := config.DefaultPath()
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("no lambe configuration at %s: %w; run `lambe init` to create one (or pass -config FILE)", path, err)
	}
	return nil
}

func daemonOptions(cfg *config.Config, configPath string) daemon.Options {
	machine, actor := hostIdentity(cfg)
	return daemon.Options{
		Config:       cfg,
		ConfigPath:   configPath,
		StateDir:     daemon.DefaultStateDir(),
		Machine:      machine,
		Actor:        actor,
		WorkflowPath: cfg.WorkflowPath,
		LockName:     daemon.InstanceLockName(cfg),
		Version:      buildVersion().Version,
		Log:          logging.Default(),
		Wire:         daemon.DefaultWire(cfg, "", actor),
	}
}

// hostIdentity resolves this host's dispatch machine and tracker actor from
// config (file, LAMBE_MACHINE / LAMBE_ACTOR) with the hostname as fallback.
func hostIdentity(cfg *config.Config) (machine, actor string) {
	return cfg.Identity(os.Hostname)
}

// runStatus prints the morning report from the local tracker, or with -json
// a state-API snapshot built from that same tracker read. By default it never
// contacts a daemon, so it answers whether or not one is running; --live opts
// in to reading the running daemon's live state API when available.
func runStatus(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe status", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	asJSON := fs.Bool("json", false, "print a state API snapshot as JSON")
	live := fs.Bool("live", false, "query the running daemon's live state API when available")
	store := storeFlag(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	cfg, path, err := loadConfig(*configFile)
	if err != nil {
		return err
	}
	if *live {
		if cfg, err = requireStore(cfg, *store); err != nil {
			return err
		}
		if err := requireLocalTracker(cfg); err != nil {
			return err
		}
		machine, actor := hostIdentity(cfg)
		stateDir, source := daemon.ResolveStateDir()
		svc := ops.New(ops.Options{
			Config:         cfg,
			ConfigPath:     path,
			StateDir:       stateDir,
			StateDirSource: source,
			Machine:        machine,
			Actor:          actor,
			Version:        buildVersion().Version,
			Log:            logging.Default(),
		})
		defer svc.Close()
		snap, err := svc.StateWithMode(context.Background(), true)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSONOut(out, snap)
		}
		return printSnapshotText(out, snap)
	}
	if cfg, err = selectStore(cfg, *store); err != nil {
		return err
	}
	machine, actor := hostIdentity(cfg)
	id := httpstate.Daemon{Machine: machine, Version: buildVersion().Version, ConfigPath: path, Actor: actor}
	if cfg.Multiplexed() {
		stores := daemon.StoresStatus{Stores: cfg.Stores(os.Hostname), Check: requireLocalTracker}
		if *asJSON {
			return stores.JSON(out, id, time.Now())
		}
		return stores.Text(out, machine)
	}
	if err := requireLocalTracker(cfg); err != nil {
		return err
	}
	if *asJSON {
		return daemon.StatusJSON(out, cfg, id, time.Now())
	}
	return daemon.Status(out, cfg, machine)
}

// usageError marks a command-line mistake, which exits 2 (like `lambe
// version`) rather than the 1 of a real problem.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

// readExitCode maps a read command's error to its exit code: 0 ok, 1 a
// problem (unreadable config or tracker), 2 usage.
func readExitCode(err error) int {
	var usage usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usage):
		return 2
	default:
		return 1
	}
}

// runMCP serves lambe's MCP tools over stdio: it wires the unified ops.Service
// so tool calls proxy through a running daemon's local state API when one is
// available and fall back to the local tracker and live projection offline.
func runMCP(args []string) error {
	fs := flag.NewFlagSet("lambe mcp", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	cfg, path, err := loadConfig(*configFile)
	if err != nil {
		return err
	}
	if cfg, err = requireStore(cfg, *store); err != nil {
		return err
	}
	if err := requireLocalTracker(cfg); err != nil {
		return err
	}
	ctx, stop := signalStopContext(context.Background())
	defer stop()
	machine, actor := hostIdentity(cfg)
	stateDir, source := daemon.ResolveStateDir()
	svc := ops.New(ops.Options{
		Config:         cfg,
		ConfigPath:     path,
		StateDir:       stateDir,
		StateDirSource: source,
		Machine:        machine,
		Actor:          actor,
		Version:        buildVersion().Version,
		Log:            logging.Default(),
	})
	defer svc.Close()
	if err := svc.Prepare(ctx); err != nil {
		return err
	}
	err = mcp.New(svc, mcp.Options{
		Env:        os.Environ(),
		Version:    buildVersion().Version,
		Operations: svc,
	}).ServeStdio(ctx, os.Stdin, os.Stdout)
	if ctx.Err() != nil {
		return nil // a signal is how a client stops the server
	}
	return err
}

func requireLocalTracker(cfg *config.Config) error {
	if len(cfg.Trackers) == 0 {
		return errors.New("no trackers configured; run `lambe init` to create a config")
	}
	dir := cfg.Trackers[0].Path
	switch cfg.Trackers[0].Type {
	case "command", "github-project", "github":
		return nil
	}
	if dir == "" {
		dir = "."
	}
	if _, err := os.Stat(filepath.Join(dir, ".beads")); err != nil { // #nosec G703 -- operator-configured tracker path
		return fmt.Errorf("read tracker %s: %w; run `bd init` in that project root, or pass -config FILE to select another tracker", cfg.Trackers[0].Name, err)
	}
	return nil
}

// exitCodeFor maps daemon errors to process exit codes: lock contention is
// an immediate, clean exit so service managers do not restart-loop.
func exitCodeFor(err error) int {
	if errors.Is(err, daemon.ErrLockHeld) {
		return 3
	}
	return 1
}

// workflowTemplate is the WORKFLOW.md `lambe init` drops into a tracker
// directory that has none. It mirrors the repository's root WORKFLOW.md.
const workflowTemplate = `---
# lambe WORKFLOW.md template.
#
# Front matter configures the supervisor for one responsibility; the body is
# the agent prompt, rendered with strict templating over {issue, attempt}.
# String values support $VAR, ${VAR}, and ${VAR:-default} environment
# resolution; a variable that is unset without a default is a load error.
#
# This file hot-reloads: a valid edit applies from the next claim; an
# invalid edit is logged and the last-good copy keeps serving. In-flight
# runs always finish under the revision they claimed.
#
# Optional, for everyone who uses this file (docs/OVERRIDES.md):
#   harness: claude
#   fallback_harness: [agy, pi]   # tried in order at a provider limit
hooks:
  timeout_ms: 60000
  # Runs once, only when the workspace directory is first created.
  # Failure is fatal to creation; creation is retried on a later tick.
  after_create: "git init -q . || true"
  # Runs before each attempt. Failure aborts the attempt.
  before_run: "echo workspace ready"
  # Runs after every attempt, including timeouts and cancellations.
  # Failures are logged and ignored.
  after_run: "echo attempt finished"
  # Runs before workspace deletion. Failures are ignored; cleanup proceeds.
  before_remove: "echo workspace removed"
max_turns: 20
---

You are an autonomous coding agent working the issue "{{ issue }}".

This is attempt {{ attempt }}. Previous attempts, claims, and gate results
are recorded in the tracker; read them before repeating work.

Working rules:

1. Work only inside this workspace; it is your per-issue workspace.
2. Read the tracker for the issue's current state before acting.
3. Write progress to the tracker as you go.
4. When you believe the work is finished, post your final progress comment
   and stop; an external gate verifies completion.
5. If you cannot continue, hand the issue off: leave the workspace and the
   tracker in a state a human or the next attempt can pick up.
`

// formulaTemplate is the starter formula `lambe init` writes to the
// selected task store's formulas directory.
const formulaTemplate = `# Starter responsibility. Enable its trigger only after configuring the
# workflow workspace hooks, a repository-specific check, and completion gate.
# Exit 0 keeps automatic materialization disabled during setup.

formula = "keep-tests-green"
version = 1
type = "workflow"
description = "Diagnose a failing repository check and submit a verified fix"

[trigger]
command = "exit 0"

[[steps]]
id = "diagnose"
title = "Diagnose the failing repository check"
description = "Run the configured check and identify the cause in the issue workspace."

[[steps]]
id = "fix"
title = "Fix and verify the failing repository check"
description = "Implement the smallest fix, run local checks, and create a pull request."
needs = ["diagnose"]

# Add a [gate] table here or in a separate *.formula.toml before running
# Lambe. All configured gates apply to every issue in this tracker.
# A gate must verify the task independently of the agent's final message.
# Example (replace the command with your test/check):
#
# [gate]
# type = "shell"
# command = "go test ./..."
`

// say prints init progress output; a broken terminal pipe is not a setup
// failure, so write errors are deliberately ignored.
func say(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, format, args...)
}

// runInit is the setup wizard: it detects (or asks for) the tracker
// directory, writes the default config, seeds a WORKFLOW.md and a starter
// formula, and prints next steps. With --non-interactive it never prompts
// and never runs external commands; every choice falls back to a default.
func runInit(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("lambe init", flag.ContinueOnError)
	configFile := fs.String("config", "", "path to write the lambe config to (env LAMBE_CONFIG)")
	harness := fs.String("harness", "", "agent backend: pi, codex, acp, codex-app-server, claude, agy, opencode, grok, amp, or kiro (default pi)")
	acpAgent := fs.String("acp-agent", "", "known ACP agent executable")
	acpCommand := fs.String("acp-command", "", "custom ACP launch command as a JSON argv array")
	nonInteractive := fs.Bool("non-interactive", false, "skip all prompts and use defaults")
	trackerFlag := fs.String("tracker", "", "adopt the Beads tracker at this path (required to use one above the current directory)")
	trackerCommand := fs.String("tracker-command", "", "custom task-store adapter command as a JSON argv array")
	withOverrides := fs.Bool("overrides", false, "also write a starter overrides.yaml in the user config directory")
	toProject := fs.Bool("project", false, "write the config to ./"+config.ProjectConfigRel+" (this project only)")
	toUser := fs.Bool("global", false, "write the config to the user config path")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *toProject && *toUser || (*toProject || *toUser) && *configFile != "" {
		return usageError{errors.New("--project, --global and --config are mutually exclusive")}
	}

	configPath, err := cliConfigPath(*configFile)
	switch {
	case *toProject:
		var cwd string
		if cwd, err = os.Getwd(); err == nil {
			if home, homeErr := os.UserHomeDir(); homeErr == nil && sameDir(cwd, home) {
				return usageError{errors.New("a project config in your home directory is never read; use --global, or run lambe init --project in a project folder")}
			}
			configPath = filepath.Join(cwd, config.ProjectConfigRel)
		}
	case *toUser:
		configPath, err = config.DefaultPath(), nil
	}
	if err != nil {
		return err
	}
	if configPath == "" {
		configPath = config.DefaultPath()
	}
	if _, err := os.Lstat(configPath); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return fmt.Errorf("check config path: %w", err)
		}
		return fmt.Errorf("config already exists at %s; edit it directly or pass -config FILE to initialize a different one", configPath)
	}

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	reader := bufio.NewReader(in)
	acpOpts := config.ACP{Agent: *acpAgent}
	if *acpAgent != "" && *acpCommand != "" {
		return usageError{errors.New("--acp-agent and --acp-command are mutually exclusive")}
	}
	if *acpCommand != "" {
		acpOpts.Command, err = initCommand(*acpCommand)
		if err != nil {
			return usageError{fmt.Errorf("--acp-command: %w", err)}
		}
	}
	if *acpAgent != "" || *acpCommand != "" {
		if *harness != "" && *harness != "acp" {
			return usageError{errors.New("--acp-agent and --acp-command require the acp harness")}
		}
		*harness = "acp"
	}
	detected, err := detectInitHarnesses()
	if err != nil {
		return err
	}
	if *harness == "" && !*nonInteractive {
		*harness, acpOpts, err = chooseInitHarness(detected, reader, out)
		if err != nil {
			return usageError{err}
		}
	}
	if *harness == "" {
		*harness = "pi"
	}
	resolveInitExecutable(cwd, acpOpts.Command)
	harnessArgv, err := daemon.HarnessCommand(&config.Config{Harness: *harness, ACP: acpOpts})
	if err != nil {
		return usageError{err}
	}

	if *trackerFlag != "" && *trackerCommand != "" {
		return usageError{errors.New("--tracker and --tracker-command are mutually exclusive")}
	}
	var trackerArgv []string
	if *trackerCommand != "" {
		trackerArgv, err = initCommand(*trackerCommand)
	} else if *trackerFlag == "" && !*nonInteractive {
		trackerArgv, err = chooseInitTracker(cwd, reader, out)
	}
	if err != nil {
		return usageError{err}
	}

	resolveInitExecutable(cwd, trackerArgv)
	trackerDir, trackerType, found := cwd, "command", true
	formulaSubdir := ".lambe"
	if len(trackerArgv) == 0 {
		trackerType, formulaSubdir = "repo", ".beads"
		trackerDir, found, err = resolveInitTracker(cwd, *trackerFlag, *nonInteractive, reader, out)
		if err != nil {
			return err
		}
		if !found {
			trackerDir, found, err = maybeInitTracker(trackerDir, *nonInteractive, reader, out)
			if err != nil {
				return err
			}
		}
	}
	absTracker, err := filepath.Abs(trackerDir)
	if err != nil {
		return err
	}

	overridesDst := overrides.UserPath()
	_, statErr := os.Lstat(overridesDst)
	hasOverrides := statErr == nil
	if !*withOverrides && !*nonInteractive && !hasOverrides {
		*withOverrides = chooseInitOverrides(overridesDst, reader, out)
	}

	cfgYAML := fmt.Sprintf("# lambe configuration written by lambe init.\n"+
		"# See https://github.com/andrew-bierman/lambe for every key.\n"+
		"harness: %s\n", *harness)
	switch {
	case len(acpOpts.Command) > 0:
		argv, _ := json.Marshal(acpOpts.Command) //nolint:errchkjson // A slice of strings always marshals.
		cfgYAML += fmt.Sprintf("acp:\n  command: %s\n", argv)
	case acpOpts.Agent != "":
		cfgYAML += fmt.Sprintf("acp:\n  agent: %q\n", acpOpts.Agent)
	}
	cfgYAML += fmt.Sprintf("workflow_path: %q\n"+
		"trackers:\n"+
		"  - name: local\n"+
		"    type: %s\n"+
		"    path: %q\n", filepath.Join(absTracker, "WORKFLOW.md"), trackerType, absTracker)
	if len(trackerArgv) > 0 {
		argv, _ := json.Marshal(trackerArgv) //nolint:errchkjson // A slice of strings always marshals.
		cfgYAML += fmt.Sprintf("    command: %s\n", argv)
	}

	workflowDst := filepath.Join(absTracker, "WORKFLOW.md")
	if _, err := os.Stat(workflowDst); err == nil {
		say(out, "kept existing %s\n", workflowDst)
	} else if err := writeInitFile(workflowDst, workflowTemplate); err != nil {
		return fmt.Errorf("write WORKFLOW.md: %w", err)
	} else {
		say(out, "wrote %s\n", workflowDst)
	}

	formulaDir := filepath.Join(absTracker, formulaSubdir, "formulas")
	formulaDst := filepath.Join(formulaDir, "keep-tests-green.formula.toml")
	if found {
		if err := os.MkdirAll(formulaDir, 0o750); err != nil {
			return fmt.Errorf("create formulas directory: %w", err)
		}
		if _, err := os.Stat(formulaDst); err == nil {
			say(out, "kept existing %s\n", formulaDst)
		} else if err := writeInitFile(formulaDst, formulaTemplate); err != nil {
			return fmt.Errorf("write starter formula: %w", err)
		} else {
			say(out, "wrote %s\n", formulaDst)
		}
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o750); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := writeInitFile(configPath, cfgYAML); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	say(out, "wrote config %s\n", configPath)
	if *withOverrides {
		if hasOverrides {
			say(out, "kept existing %s\n", overridesDst)
		} else {
			if err := os.MkdirAll(filepath.Dir(overridesDst), 0o750); err != nil {
				return fmt.Errorf("create user config directory: %w", err)
			}
			if err := writeInitFile(overridesDst, starterOverrides(*harness, detected)); err != nil {
				return fmt.Errorf("write overrides.yaml: %w", err)
			}
			say(out, "wrote %s (every setting is commented out)\n", overridesDst)
		}
	}

	say(out, "\nnext steps:\n")
	install := harnessInstalls[cmp.Or(acpOpts.Agent, *harness)]
	if len(acpOpts.Command) > 0 {
		install = ""
	}
	if step := installStep(harnessArgv[0], install, "install it or correct acp.command in "+configPath); step != "" {
		say(out, "  %s\n", step)
	}
	if trackerType == "repo" {
		if step := installStep("bd", beadsInstall, ""); step != "" {
			say(out, "  %s\n", step)
		}
	} else if step := installStep(trackerArgv[0], "", "create the adapter there or correct trackers[0].command in "+configPath+" (see docs/TASK-STORE-ADAPTERS.md)"); step != "" {
		say(out, "  %s\n", step)
	}
	if !found {
		gatePath := filepath.Join(formulaDir, "gate.formula.toml")
		say(out, "  cd %s && bd init   # create the tracker `lambe init` could not find\n", shellQuote(absTracker))
		say(out, "  mkdir -p %s && printf \"[gate]\\ntype = \\\"shell\\\"\\ncommand = \\\"echo 'lambe: replace this gate with your test/check command' >&2; exit 1\\\"\\n\" > %s   # fail-closed starter gate; replace with your test/check command (all gates apply to every task)\n", shellQuote(formulaDir), shellQuote(gatePath))
	}
	say(out, "  edit %s to taste (prompt, hooks, gates)\n", workflowDst)
	if found {
		say(out, "  add a [gate] table with type = \"shell\" and command = \"...\" to %s (or a separate formula); all gates apply to every task\n", formulaDst)
	}
	say(out, "  configure the gate before starting: existing ready issues are dispatched automatically; the starter trigger is disabled\n")
	say(out, "  lambe doctor   # check config, the task store, the agent, and stall risks\n")
	say(out, "  lambe service install   # keep the daemon alive across crashes and reboots (or: lambe run)\n")
	if trackerType == "repo" {
		say(out, "  bd create \"Your task, with acceptance criteria\" --type task  # queue work after configuring the gate\n")
	} else {
		say(out, "  queue a task through your configured task store after configuring the gate\n")
	}
	say(out, "  lambe status   # print the morning report\n")
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeInitFile(path, contents string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- operator-selected setup destination, created exclusively.
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(file, contents)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// hasBeadsDir reports whether dir/.beads exists as a directory.
func hasBeadsDir(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".beads"))
	return err == nil && info.IsDir()
}

// isBeadsStore reports whether dir/.beads holds a real Beads store rather
// than a stub: bd creates metadata.json, config.yaml or a database there,
// while a global ~/.beads only carries machine bookkeeping.
func isBeadsStore(dir string) bool {
	for _, marker := range []string{"metadata.json", "config.yaml", "dolt", "beads.db", "issues.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, ".beads", marker)); err == nil {
			return true
		}
	}
	return false
}

// sameDir reports whether a and b name the same directory.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// resolveInitTracker picks the tracker directory for `lambe init` without
// ever writing outside cwd on its own. A .beads in cwd is used (a bare one
// is fine, except the home directory's, which must be a real store). A real
// store in an ancestor is adopted only with --tracker PATH, or after an
// interactive confirmation that names the path (never for $HOME). With
// nothing found it returns cwd and found=false. Nothing is written here.
func resolveInitTracker(cwd, explicit string, nonInteractive bool, in io.Reader, out io.Writer) (dir string, found bool, err error) {
	home, _ := os.UserHomeDir()
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", false, err
		}
		if !hasBeadsDir(abs) {
			return "", false, usageError{fmt.Errorf("--tracker %s: no .beads directory there; run `bd init` in it first", abs)}
		}
		return abs, true, nil
	}
	if hasBeadsDir(cwd) && (home == "" || !sameDir(cwd, home) || isBeadsStore(cwd)) {
		return cwd, true, nil
	}
	if home != "" && sameDir(cwd, home) {
		return cwd, false, nil
	}
	for dir := filepath.Dir(cwd); ; dir = filepath.Dir(dir) {
		if hasBeadsDir(dir) && isBeadsStore(dir) {
			return adoptAncestor(cwd, dir, home, nonInteractive, in, out)
		}
		if (home != "" && sameDir(dir, home)) || dir == filepath.Dir(dir) {
			return cwd, false, nil
		}
	}
}

func adoptAncestor(cwd, ancestor, home string, nonInteractive bool, in io.Reader, out io.Writer) (string, bool, error) {
	refuse := usageError{fmt.Errorf("found a Beads tracker at %s, outside %s; lambe init will not write there on its own. Re-run with --tracker %s to adopt it, or run `bd init` here for a separate tracker", ancestor, cwd, ancestor)}
	if nonInteractive || (home != "" && sameDir(ancestor, home)) {
		return "", false, refuse
	}
	say(out, "found a Beads tracker at %s, outside %s.\nadopt it and write WORKFLOW.md and .beads/formulas under %s? [y/N] ", ancestor, cwd, ancestor)
	line, _ := bufio.NewReader(in).ReadString('\n')
	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		say(out, "\n")
		return "", false, refuse
	}
	return ancestor, true, nil
}

// maybeInitTracker offers to create a missing tracker with bd init. It
// returns the tracker directory and whether a tracker now exists. In
// non-interactive mode it never runs anything and reports not-found.
func maybeInitTracker(dir string, nonInteractive bool, in io.Reader, out io.Writer) (string, bool, error) {
	if nonInteractive {
		say(out, "no .beads tracker found at or above %s; using it as the tracker path anyway (run `bd init` there)\n", dir)
		return dir, false, nil
	}
	bd, err := exec.LookPath("bd")
	if err != nil {
		say(out, "no .beads tracker found at or above %s and no `bd` on PATH.\n", dir)
		return dir, false, nil
	}
	say(out, "no .beads tracker found at or above %s.\ninitialize one now with `%s init`? [y/N] ", dir, bd)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		say(out, "\nno answer (stdin is not a terminal); run `bd init` in %s, add a [gate] formula, then run `lambe doctor`, or pass -non-interactive\n", dir)
		return dir, false, nil
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer != "y" && answer != "yes" {
		say(out, "skipping bd init; using %s as the tracker path anyway\n", dir)
		return dir, false, nil
	}
	cmd := exec.Command(bd, "init", "--non-interactive") //nolint:gosec // G204: bd path comes from LookPath; argv is fixed.
	cmd.Dir = dir
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return dir, false, fmt.Errorf("bd init: %w", err)
	}
	say(out, "initialized tracker in %s\n", dir)
	return dir, true, nil
}

func requireGates(cfg *config.Config) error {
	if len(cfg.Trackers) == 0 {
		return errors.New("no trackers configured; run lambe init or configure a local tracker")
	}
	_, plans, err := planRuns(cfg)
	if err != nil {
		return err
	}
	for _, plan := range plans {
		if plan.Gates == nil {
			return requireGateDir(cfg.Trackers[0].FormulasDir())
		}
	}
	return nil
}

// errNoGatesConfigured marks a store with no completion gate at all. Only
// this gate error suggests adding a formula.
var errNoGatesConfigured = errors.New("no completion gate configured")

func requireGateDir(dir string) error {
	specs, err := gate.LoadDir(dir)
	if err != nil {
		return fmt.Errorf("completion gates invalid: %w", err)
	}
	if len(specs) == 0 {
		return fmt.Errorf("%w in %s; add a [gate] table with a check that proves completion before starting Lambe", errNoGatesConfigured, dir)
	}
	return nil
}
