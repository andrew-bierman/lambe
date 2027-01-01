package config

import (
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

// EnvPrefix is the prefix every lambe environment variable carries.
const EnvPrefix = "LAMBE_"

// DefaultStallAfter is the stall threshold when none is configured.
const DefaultStallAfter = 5 * time.Minute

// Defaults for every tunable the supervisor reads. The heartbeat default is
// one third of the assumed 450s heartbeat TTL. The state surface binds an
// ephemeral loopback port and stays disabled until the operator opts in.
const (
	defaultTickSeconds        = 10
	defaultAttemptCap         = 8
	defaultSilenceTimeout     = 10 * time.Minute
	defaultTurnTimeout        = 1 * time.Hour
	defaultHeartbeatInterval  = 150 * time.Second
	defaultHeartbeatTTLSecond = 450
	defaultStallAfter         = DefaultStallAfter
	defaultReclaimGrace       = 10 * time.Minute
	defaultOrphanClaimTTL     = time.Hour
	defaultStateAPIAddr       = "127.0.0.1:0"
)

// Supervisor holds the watchdog tuning knobs.
type Supervisor struct {
	TickSeconds        int
	AttemptCap         int
	SilenceTimeout     time.Duration
	TurnTimeout        time.Duration
	HeartbeatInterval  time.Duration
	HeartbeatTTLSecond int
	// AutoReclaim makes the daemon run `bd reclaim` every tick, reverting
	// in_progress issues whose lease expired more than ReclaimGrace ago back
	// to open. Default off: enable it only for a multi-host deployment
	// sharing one Dolt server (see docs/MULTI-MACHINE.md).
	AutoReclaim  bool
	ReclaimGrace time.Duration
	// OrphanClaimTTL is how long a recovered claim with no continuation
	// state may stay blocked before the daemon stops heartbeating it, so
	// its lease expires. The claim is never released automatically. Zero
	// heartbeats such claims forever (the pre-0.11 behavior).
	OrphanClaimTTL time.Duration
	// BdTimeout bounds one bd subprocess run for reads and heartbeats; the
	// clock starts when the process does, not while it queues. BdWriteTimeout
	// bounds writes (claim, attempt record, close); zero uses BdTimeout.
	// Raise them on a hub whose bd calls are slow (docs/solutions/slow-embedded-dolt.md).
	BdTimeout      time.Duration
	BdWriteTimeout time.Duration
	// BdMaxConcurrency caps simultaneous bd subprocesses; BdQueueWait bounds
	// how long a call may wait for a free slot.
	BdMaxConcurrency int
	BdQueueWait      time.Duration
	// StallAfter is the single stall threshold: a running run with no agent
	// activity for this long is "stalled" to the state API, dashboard,
	// TUI, and doctor. It is observation only; the watchdog still acts at
	// SilenceTimeout.
	StallAfter time.Duration
	// ProbeWindow bounds the wait for any response after the Pi steer
	// probe; zero uses the driver default (30s). Pi harness only.
	ProbeWindow time.Duration
}

// Gate holds completion-gate tuning.
type Gate struct {
	// CheckTimeout bounds each external gate check (a test run, a CI
	// poll). Zero derives it from silence_timeout/2, floored at one minute.
	CheckTimeout time.Duration
}

// Tracker names one configured task store.
type Tracker struct {
	Name       string
	Type       string // "hub", "repo", "command", "github-project", or "github"
	Path       string
	Command    []string
	FormulaDir string
	// Watch lists files of a command store that change when its tasks do. A
	// multiplexed daemon scans the store when one changes instead of polling
	// it. Entries are as written; WatchPaths resolves them.
	Watch []string
	// WorkflowPath is this store's own WORKFLOW.md, used only by a
	// multiplexed daemon; empty follows the search order of Config.Stores.
	WorkflowPath string
	// GitHub Project tracker settings. Only used by github-project/github.
	Owner            string
	ProjectNumber    int
	Repo             string
	StatusField      string
	StatusTodo       string
	StatusInProgress string
	StatusInReview   string
	StatusNeedsHuman string
	StatusDone       string
	// ReadOnly refuses every tracker mutation. Only used by github-project.
	ReadOnly bool
	// Statuses is a derived map of workflow status names by slot.
	Statuses map[string]string
}

// FormulasDir resolves the configured formulas directory or the backend default.
func (t Tracker) FormulasDir() string {
	if t.FormulaDir != "" {
		if filepath.IsAbs(t.FormulaDir) {
			return t.FormulaDir
		}
		return filepath.Join(t.Path, t.FormulaDir)
	}
	if t.Type == "command" {
		return filepath.Join(t.Path, ".lambe", "formulas")
	}
	return filepath.Join(t.Path, ".beads", "formulas")
}

// WatchPaths resolves the watched files in configured order. Relative entries
// belong to the tracker's directory.
func (t Tracker) WatchPaths() []string {
	paths := make([]string, len(t.Watch))
	for i, path := range t.Watch {
		if !filepath.IsAbs(path) {
			path = filepath.Join(t.Path, path)
		}
		paths[i] = path
	}
	return paths
}

// StateAPI configures the optional local HTTP state surface (Symphony
// §13.7). The surface is an explicit opt-in: until Enable is true the
// daemon serves nothing, exactly as before.
type StateAPI struct {
	// Enable serves the bearer-guarded API on loopback. The default is
	// false: no listener exists until the operator asks for one.
	Enable bool
	// Addr is the loopback host:port to bind; port 0 selects an ephemeral
	// port. Only loopback IP literals are accepted; validation rejects
	// anything wider or routable.
	Addr string
	// Actions lets that API add, retry and stop tasks. It is a separate
	// opt-in: enabling the API alone does not allow operator actions.
	Actions bool
}

// ACP selects a known ACP agent or an explicit argv (command takes precedence).
type ACP struct {
	Agent   string
	Command []string
}

// GitIdentity overrides the author and committer for agent subprocesses.
type GitIdentity struct {
	Name  string
	Email string
}

// NamedWorkflow maps a Beads routing label to a workflow file.
type NamedWorkflow struct {
	Name    string
	Label   string
	Path    string
	GateDir string
	// Harness optionally overrides the top-level harness for this workflow
	// with a built-in harness or a named profile. Empty inherits it.
	Harness string
}

// Config is the fully resolved daemon configuration.
type Config struct {
	// SymphonyMode selects the workflow-owned profile for this daemon invocation.
	SymphonyMode bool

	// WorkspaceRoot overrides the per-issue workspace directory; empty uses the state directory.
	WorkspaceRoot string

	// WakeCommand waits for a task-store change and exits zero to request a scan.
	WakeCommand []string

	// Machine names this host for dispatch affinity (lambe/machine:<name>
	// labels). Empty falls back to the hostname's first label; see Identity.
	Machine string
	// Actor is the Beads identity stamped on claims and heartbeats. Every
	// host sharing one tracker MUST have a distinct actor: bd treats a
	// repeated claim by the same actor as idempotent, so two hosts with the
	// same actor would both "win" the same issue. Empty derives
	// "lambe@<machine>"; see Identity.
	Actor string

	// Capabilities describe this host for lambe/requires:<capability> and
	// lambe/prefers:<capability> labels.
	Capabilities []string
	// Hosts lists the other machines this one can reach, in preference order.
	Hosts []Host
	// Global configures multi-host `lambe global` aggregation.
	Global Global
	// Worker tunes placement of runs across this host and the worker Hosts.
	Worker Worker

	Supervisor Supervisor
	Gate       Gate
	// Harness selects a built-in driver or a named harness profile.
	Harness string
	ACP     ACP
	Git     GitIdentity
	// HarnessProfiles maps user-defined names to agent backends.
	HarnessProfiles map[string]HarnessProfile
	Trackers        []Tracker
	// WorkflowPath is the resolved WORKFLOW.md location: an explicit
	// workflow_path override if set, otherwise the first existing candidate
	// from DefaultWorkflowPath's search order.
	WorkflowPath string
	Workflows    []NamedWorkflow
	// StateAPI configures the local HTTP state surface; disabled by
	// default.
	StateAPI StateAPI
	// RexEnabled opts in to daemon-side Rex sessions and status badges.
	RexEnabled bool
	// Multiplex makes one daemon supervise every configured tracker.
	Multiplex Multiplex
	// Store names the tracker this configuration was narrowed to by Stores;
	// empty for a whole configuration.
	Store string
	// sharedWorkflow is an operator-selected workflow that every multiplexed
	// store without its own workflow_path uses.
	sharedWorkflow string
	// chosenWorkflow is the workflow UseWorkflow selected; empty when the
	// file decides.
	chosenWorkflow string
	// Labels is the opt-in work lane: when non-empty, the daemon claims
	// only issues that carry every listed label. An empty slice (the
	// default) dispatches every ready issue, preserving the pre-filter
	// behavior. On a shared tracker this keeps lambe's workflow isolated
	// from other agents' tasks.
	Labels []string
	// Overrides holds the KEY=VALUE run settings given to `lambe run`. They
	// outrank every file and survive a configuration reload.
	Overrides []string
	// LocalFile is the untracked local config file that was layered over the
	// config file, or empty when there was none.
	LocalFile string
}

// Options controls where Load reads overrides from. Env and Flags are
// injectable for testability; when Env is nil the process environment is
// used. Flags maps dotted config keys (supervisor.tick_seconds) to raw
// string values exactly as parsed from the command line.
type Options struct {
	File  string
	Env   []string
	Flags map[string]string
}

// errorCollection aggregates every validation problem found in one pass.
type errorCollection struct {
	errs []error
}

func (e *errorCollection) Error() string {
	parts := make([]string, len(e.errs))
	for i, err := range e.errs {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}

// MaxConfigBytes bounds the config file. Duplicate-key handling in the YAML
// parser is quadratic, so a malformed or hostile file must not be able to hang
// startup; operator configs are far smaller than this.
const MaxConfigBytes = 1 << 20

// Load resolves configuration as defaults < file < local file < env < flags
// and validates the result, reporting every problem at once. The local file is
// the untracked sibling LocalPath(opts.File) (config.local.yaml beside
// config.yaml); it is read only when it exists.
func Load(opts Options) (*Config, error) {
	k := koanf.New(".")
	localFile := ""

	if err := k.Load(defaultsProvider(), nil); err != nil {
		return nil, err
	}

	if opts.File != "" {
		values, err := readLayer(opts.File)
		if err != nil {
			return nil, err
		}
		if err := k.Load(confmap.Provider(values, ""), nil); err != nil {
			return nil, fmt.Errorf("config file: %w", err)
		}
		local, err := findLocal(opts.File)
		if err != nil {
			return nil, err
		}
		if local != "" {
			values, err := readLayer(local)
			if err != nil {
				return nil, err
			}
			if err := k.Load(confmap.Provider(values, ""), nil); err != nil {
				return nil, fmt.Errorf("local config file: %w", err)
			}
			localFile = local
		}
	}

	envVars := opts.Env
	if envVars == nil {
		envVars = os.Environ()
	}
	if err := k.Load(envProvider(envVars), nil); err != nil {
		return nil, err
	}

	if len(opts.Flags) > 0 {
		if err := k.Load(flagProvider(opts.Flags), nil); err != nil {
			return nil, err
		}
	}

	if errs := checkValueTypes(k); len(errs) > 0 {
		return nil, &errorCollection{errs: errs}
	}

	harness := k.String("harness")
	if harness == "" {
		harness = "pi"
	}

	cfg := &Config{
		Harness: harness,
		ACP:     ACP{Agent: k.String("acp.agent")},
		Git: GitIdentity{
			Name:  strings.TrimSpace(k.String("git.name")),
			Email: strings.TrimSpace(k.String("git.email")),
		},
		Supervisor: Supervisor{
			TickSeconds:        k.Int("supervisor.tick_seconds"),
			AttemptCap:         k.Int("supervisor.attempt_cap"),
			SilenceTimeout:     k.Duration("supervisor.silence_timeout"),
			TurnTimeout:        k.Duration("supervisor.turn_timeout"),
			HeartbeatInterval:  k.Duration("supervisor.heartbeat_interval"),
			HeartbeatTTLSecond: k.Int("supervisor.heartbeat_ttl_second"),
			StallAfter:         k.Duration("supervisor.stall_after"),
			ProbeWindow:        k.Duration("supervisor.probe_window"),
			AutoReclaim:        k.Bool("supervisor.auto_reclaim"),
			ReclaimGrace:       k.Duration("supervisor.reclaim_grace"),
			OrphanClaimTTL:     k.Duration("supervisor.orphan_claim_ttl"),
			BdTimeout:          k.Duration("supervisor.bd_timeout"),
			BdWriteTimeout:     k.Duration("supervisor.bd_write_timeout"),
			BdMaxConcurrency:   k.Int("supervisor.bd_max_concurrency"),
			BdQueueWait:        k.Duration("supervisor.bd_queue_wait"),
		},
		Gate: Gate{CheckTimeout: k.Duration("gate.check_timeout")},
		Worker: Worker{
			Local:              k.Bool("worker.local"),
			LocalMaxConcurrent: k.Int("worker.local_max_concurrent"),
			OfflineGrace:       k.Duration("worker.offline_grace"),
			ProbeInterval:      k.Duration("worker.probe_interval"),
			ProbeTimeout:       k.Duration("worker.probe_timeout"),
		},
		LocalFile:     localFile,
		Machine:       strings.TrimSpace(k.String("machine")),
		Actor:         strings.TrimSpace(k.String("actor")),
		WorkflowPath:  strings.TrimSpace(k.String("workflow_path")),
		WorkspaceRoot: strings.TrimSpace(k.String("workspace.root")),
		RexEnabled:    k.Bool("rex.enable"),
		Multiplex: Multiplex{
			Enable:     k.Bool("multiplex.enable"),
			MaxWorkers: k.Int("multiplex.max_workers"),
			IdlePoll:   k.Duration("multiplex.idle_poll"),
		},
		StateAPI: StateAPI{
			Enable:  k.Bool("stateapi.enable"),
			Addr:    strings.TrimSpace(k.String("stateapi.addr")),
			Actions: k.Bool("stateapi.actions"),
		},
	}

	if cfg.ACP.Agent == "" {
		cfg.ACP.Agent = "opencode"
	}
	if raw := k.Get("wake_command"); raw != nil {
		command, err := commandArgs("wake_command", raw, opts.File)
		if err != nil {
			return nil, err
		}
		cfg.WakeCommand = command
	}
	if raw := k.Get("acp.command"); raw != nil {
		argv, err := commandArgs("acp.command", raw, opts.File)
		if err != nil {
			return nil, err
		}
		cfg.ACP.Command = argv
	}
	profiles, err := loadHarnessProfiles(k, opts.File)
	if err != nil {
		return nil, err
	}
	cfg.HarnessProfiles = profiles

	if cfg.Capabilities, err = stringList("capabilities", k.Get("capabilities")); err != nil {
		return nil, err
	}
	if cfg.Hosts, err = loadHosts(k); err != nil {
		return nil, err
	}
	if cfg.Global.Peers, err = loadGlobalPeers(k); err != nil {
		return nil, err
	}

	trackers := k.Slices("trackers")
	if raw := k.Get("trackers"); raw != nil {
		// Slices skips anything that is not a mapping.
		if items, ok := raw.([]any); !ok || len(items) != len(trackers) {
			return nil, fmt.Errorf("trackers must be a YAML list of tracker mappings")
		}
	}
	var watchErrs []error // reported together with validate's findings
	for i, raw := range trackers {
		var command []string
		if raw.Exists("command") {
			items, ok := raw.Get("command").([]any)
			if !ok {
				return nil, fmt.Errorf("trackers[%d].command must be a YAML list of strings", i)
			}
			for j, item := range items {
				arg, ok := item.(string)
				if !ok || strings.ContainsRune(arg, 0) {
					return nil, fmt.Errorf("trackers[%d].command[%d] must be a string without NUL", i, j)
				}
				command = append(command, arg)
			}
		}
		if raw.Exists("formula_dir") {
			dir, ok := raw.Get("formula_dir").(string)
			if !ok || strings.TrimSpace(dir) == "" || strings.ContainsRune(dir, 0) {
				return nil, fmt.Errorf("trackers[%d].formula_dir must be a non-empty path", i)
			}
		}
		watch, errs := loadWatch(raw, i)
		watchErrs = append(watchErrs, errs...)
		kind, path := raw.String("type"), raw.String("path")
		if kind == "github-project" || kind == "github" {
			if strings.TrimSpace(path) == "" {
				if opts.File != "" {
					path = filepath.Dir(opts.File)
				} else {
					path = "."
				}
			}
		}
		if kind == "command" && path != "" {
			if strings.ContainsRune(path, 0) {
				return nil, fmt.Errorf("trackers[%d].path must be a path without NUL", i)
			}
			if opts.File != "" && !filepath.IsAbs(path) {
				path = filepath.Join(filepath.Dir(opts.File), path)
			}
			var err error
			path, err = filepath.Abs(path)
			if err != nil {
				return nil, fmt.Errorf("resolve trackers[%d].path: %w", i, err)
			}
		}
		storeWorkflow := strings.TrimSpace(raw.String("workflow_path"))
		if storeWorkflow != "" && !filepath.IsAbs(storeWorkflow) && opts.File != "" {
			storeWorkflow = filepath.Join(filepath.Dir(opts.File), storeWorkflow)
		}
		tr := Tracker{
			Name:         raw.String("name"),
			Type:         kind,
			Path:         path,
			Command:      command,
			FormulaDir:   raw.String("formula_dir"),
			Watch:        watch,
			WorkflowPath: storeWorkflow,
		}
		if kind == "github-project" || kind == "github" {
			if err := loadGitHubTracker(&tr, raw, i); err != nil {
				return nil, err
			}
		}
		cfg.Trackers = append(cfg.Trackers, tr)
	}

	if raw := k.Get("labels"); raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("labels must be a YAML list of strings")
		}
		for i, item := range items {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("labels[%d] must be a non-empty string", i)
			}
			cfg.Labels = append(cfg.Labels, strings.TrimSpace(s))
		}
	}

	routes := k.Slices("workflows")
	if raw := k.Get("workflows"); raw != nil {
		items, ok := raw.([]any)
		if !ok || len(items) == 0 || len(items) != len(routes) {
			return nil, fmt.Errorf("workflows must be a non-empty YAML list of workflow mappings")
		}
	}
	workflowNames, workflowLabels := map[string]bool{}, map[string]bool{}
	for _, raw := range routes {
		name := strings.TrimSpace(raw.String("name"))
		label := strings.ToLower(strings.TrimSpace(raw.String("label")))
		path := strings.TrimSpace(raw.String("path"))
		if name == "" || label == "" || path == "" || strings.ContainsAny(label, ", \t\n\r") {
			return nil, fmt.Errorf("each workflow requires a name, a single label, and a path")
		}
		if workflowNames[name] || workflowLabels[label] {
			return nil, fmt.Errorf("duplicate workflow name or label: %s (%s)", name, label)
		}
		if opts.File != "" && !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(opts.File), path)
		}
		gateDir := strings.TrimSpace(raw.String("gate_dir"))
		if gateDir != "" && opts.File != "" && !filepath.IsAbs(gateDir) {
			gateDir = filepath.Join(filepath.Dir(opts.File), gateDir)
		}
		workflowHarness := strings.TrimSpace(raw.String("harness"))
		if !cfg.HasHarness(workflowHarness) && workflowHarness != "" {
			return nil, fmt.Errorf("workflow %q: harness must be %s, or a configured profile; got %q", name, formatHarnessList("or"), workflowHarness)
		}
		workflowNames[name], workflowLabels[label] = true, true
		cfg.Workflows = append(cfg.Workflows, NamedWorkflow{Name: name, Label: label, Path: path, GateDir: gateDir, Harness: workflowHarness})
	}
	if len(cfg.Workflows) > 0 && len(cfg.Labels) > 0 {
		return nil, fmt.Errorf("use workflow labels instead of top-level labels when workflows are configured")
	}

	if cfg.WorkspaceRoot != "" {
		if strings.IndexByte(cfg.WorkspaceRoot, 0) >= 0 {
			return nil, fmt.Errorf("workspace.root must not contain NUL")
		}
		if !filepath.IsAbs(cfg.WorkspaceRoot) && opts.File != "" {
			cfg.WorkspaceRoot = filepath.Join(filepath.Dir(opts.File), cfg.WorkspaceRoot)
		}
		absolute, err := filepath.Abs(cfg.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
		cfg.WorkspaceRoot = absolute
	}

	cfg.sharedWorkflow = cfg.WorkflowPath
	if cfg.WorkflowPath == "" {
		if len(cfg.Workflows) > 0 {
			cfg.WorkflowPath = cfg.Workflows[0].Path
			cfg.sharedWorkflow = cfg.WorkflowPath
		} else {
			cfg.WorkflowPath = DefaultWorkflowPath(cfg.Trackers)
		}
	}

	errs := slices.Concat(watchErrs, validate(cfg))
	if len(errs) > 0 {
		return nil, &errorCollection{errs: errs}
	}
	return cfg, nil
}

func defaultsProvider() *confmap.Confmap {
	return confmap.Provider(map[string]any{
		"workspace": map[string]any{"root": ""},
		"trackers":  []any{map[string]any{"name": "local", "type": "repo", "path": "."}},
		"multiplex": map[string]any{
			"enable":      false,
			"max_workers": defaultMultiplexWorkers,
			"idle_poll":   defaultMultiplexIdlePoll.String(),
		},
		"stateapi": map[string]any{
			"enable": false,
			"addr":   defaultStateAPIAddr,
		},
		"worker": map[string]any{
			"local":                true,
			"local_max_concurrent": 0,
			"offline_grace":        defaultOfflineGrace.String(),
			"probe_interval":       defaultProbeInterval.String(),
			"probe_timeout":        defaultProbeTimeout.String(),
		},
		"supervisor": map[string]any{
			"tick_seconds":         defaultTickSeconds,
			"attempt_cap":          defaultAttemptCap,
			"silence_timeout":      defaultSilenceTimeout.String(),
			"turn_timeout":         defaultTurnTimeout.String(),
			"heartbeat_interval":   defaultHeartbeatInterval.String(),
			"heartbeat_ttl_second": defaultHeartbeatTTLSecond,
			"stall_after":          defaultStallAfter.String(),
			"auto_reclaim":         false,
			"reclaim_grace":        defaultReclaimGrace.String(),
			"orphan_claim_ttl":     defaultOrphanClaimTTL.String(),
			"bd_timeout":           "60s",
			"bd_write_timeout":     "0s",
			"bd_max_concurrency":   3,
			"bd_queue_wait":        "10m",
		},
	}, ".")
}

// envProvider reads "KEY=VALUE" strings through the flattening rule
// documented in the package comment.
func envProvider(vars []string) koanf.Provider {
	m := make(map[string]string)
	for _, kv := range vars {
		key, value, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(key, EnvPrefix) {
			continue
		}
		confKey := envKeyToConfigKey(key)
		// LAMBE_MULTIPLEX names a section, not a key: loading it would
		// replace every setting under multiplex.
		if confKey == "" || sections[confKey] {
			continue
		}
		m[confKey] = value
	}
	values := dotify(m)
	dropUnset(values)
	return confmap.Provider(values, ".")
}

// envKeyToConfigKey implements the documented flattening rule: drop the
// LAMBE_ prefix, lowercase, and replace only the first underscore with the
// section delimiter.
func envKeyToConfigKey(envVar string) string {
	key := strings.ToLower(strings.TrimPrefix(envVar, EnvPrefix))
	if i := strings.Index(key, "_"); i >= 0 {
		return key[:i] + "." + key[i+1:]
	}
	return key
}

func flagProvider(flags map[string]string) koanf.Provider {
	return confmap.Provider(dotify(flags), ".")
}

// dotify converts dotted keys into a nested map.
func dotify(flags map[string]string) map[string]any {
	root := map[string]any{}
	for key, value := range flags {
		nested := root
		parts := strings.Split(key, ".")
		for _, part := range parts[:len(parts)-1] {
			next, ok := nested[part].(map[string]any)
			if !ok {
				next = map[string]any{}
				nested[part] = next
			}
			nested = next
		}
		nested[parts[len(parts)-1]] = value
	}
	return root
}

// DefaultPath returns the default configuration file location,
// <user config dir>/lambe/config.yaml. It is the file `lambe init` writes
// and the implicit fallback for every subcommand's -config flag.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "config.yaml"
	}
	return filepath.Join(dir, "lambe", "config.yaml")
}

// DefaultWorkflowPath resolves the WORKFLOW.md location when the
// configuration does not set workflow_path explicitly. Candidates are
// checked in order: WORKFLOW.md in the current directory, in the first
// tracker's path, and in <user config dir>/lambe/. When none exists the
// cwd-relative "WORKFLOW.md" is returned so callers can report a
// missing-file error against a stable path.
func DefaultWorkflowPath(trackers []Tracker) string {
	candidates := []string{"WORKFLOW.md"}
	if len(trackers) > 0 {
		candidates = append(candidates, filepath.Join(trackers[0].Path, "WORKFLOW.md"))
	}
	if dir, err := os.UserConfigDir(); err == nil {
		candidates = append(candidates, filepath.Join(dir, "lambe", "WORKFLOW.md"))
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			if abs, absErr := filepath.Abs(candidate); absErr == nil {
				return abs
			}
			return candidate
		}
	}
	return "WORKFLOW.md"
}

// Identity resolves this host's dispatch machine name and Beads actor.
// Precedence per field: config (file, LAMBE_MACHINE / LAMBE_ACTOR env,
// flags), then the hostname's first label, with the actor defaulting to
// "lambe@<machine>". hostname is injectable for tests.
func (c *Config) Identity(hostname func() (string, error)) (machine, actor string) {
	machine = c.Machine
	if machine == "" {
		host, err := hostname()
		if err != nil || host == "" {
			host = "unknown"
		}
		machine, _, _ = strings.Cut(host, ".")
	}
	actor = c.Actor
	if actor == "" {
		actor = "lambe@" + machine
	}
	return machine, actor
}

// validIdentityToken rejects empty-after-trim, whitespace, and control
// characters: the value rides in bd argv, labels, and the audit trail.
func validIdentityToken(v string) bool {
	return !strings.ContainsFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

func validHarness(name string) bool {
	_, ok := LookupPreset(name)
	return ok
}

// HarnessFor returns the harness for an issue carrying the given labels: the
// matching named workflow's override, else the top-level harness.
func (c *Config) HarnessFor(labels []string) string {
	for _, w := range c.Workflows {
		if w.Harness == "" {
			continue
		}
		for _, l := range labels {
			if strings.EqualFold(l, w.Label) {
				return w.Harness
			}
		}
	}
	return c.Harness
}

// Harnesses lists every distinct harness the configuration can select.
func (c *Config) Harnesses() []string {
	seen, out := map[string]bool{}, []string(nil)
	for _, h := range append([]string{c.Harness}, workflowHarnesses(c.Workflows)...) {
		if h != "" && !seen[h] {
			seen[h], out = true, append(out, h)
		}
	}
	return out
}

func workflowHarnesses(ws []NamedWorkflow) []string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Harness)
	}
	return out
}

func validate(cfg *Config) []error {
	var errs []error
	if !validIdentityToken(cfg.Machine) {
		errs = append(errs, fmt.Errorf("machine must not contain whitespace or control characters, got %q", cfg.Machine))
	}
	if !validIdentityToken(cfg.Actor) {
		errs = append(errs, fmt.Errorf("actor must not contain whitespace or control characters, got %q", cfg.Actor))
	}
	if !cfg.HasHarness(cfg.Harness) {
		errs = append(errs, fmt.Errorf("harness must be %s, or a configured profile; got %q", formatHarnessList("or"), cfg.Harness))
	}
	if strings.ContainsFunc(cfg.Git.Name, unicode.IsControl) {
		errs = append(errs, fmt.Errorf("git.name must not contain control characters"))
	}
	if strings.ContainsFunc(cfg.Git.Email, unicode.IsControl) {
		errs = append(errs, fmt.Errorf("git.email must not contain control characters"))
	}

	s := cfg.Supervisor
	if s.TickSeconds <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.tick_seconds must be > 0, got %d", s.TickSeconds))
	}
	if time.Duration(s.TickSeconds) > math.MaxInt64/time.Second {
		errs = append(errs, fmt.Errorf("supervisor.tick_seconds is too large, got %d", s.TickSeconds))
	}
	if s.AttemptCap < 1 {
		errs = append(errs, fmt.Errorf("supervisor.attempt_cap must be >= 1, got %d", s.AttemptCap))
	}
	if s.AttemptCap > 100 {
		errs = append(errs, fmt.Errorf("supervisor.attempt_cap must be <= 100, got %d", s.AttemptCap))
	}
	if s.SilenceTimeout <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.silence_timeout must be positive, got %s", s.SilenceTimeout))
	}
	if s.TurnTimeout <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.turn_timeout must be positive, got %s", s.TurnTimeout))
	}
	if s.TurnTimeout <= s.SilenceTimeout {
		errs = append(errs, fmt.Errorf("supervisor.turn_timeout (%s) must exceed silence_timeout (%s)", s.TurnTimeout, s.SilenceTimeout))
	}
	if s.StallAfter <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.stall_after must be positive, got %s", s.StallAfter))
	}
	if s.ProbeWindow < 0 {
		errs = append(errs, fmt.Errorf("supervisor.probe_window must not be negative, got %s", s.ProbeWindow))
	}
	if cfg.Gate.CheckTimeout < 0 {
		errs = append(errs, fmt.Errorf("gate.check_timeout must not be negative, got %s", cfg.Gate.CheckTimeout))
	}
	if s.HeartbeatInterval <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.heartbeat_interval must be positive, got %s", s.HeartbeatInterval))
	}
	if s.HeartbeatTTLSecond < 1 {
		errs = append(errs, fmt.Errorf("supervisor.heartbeat_ttl_second must be >= 1, got %d", s.HeartbeatTTLSecond))
	} else if s.HeartbeatInterval > 0 && s.HeartbeatInterval >= time.Duration(s.HeartbeatTTLSecond)*time.Second {
		// A lease that lapses before its renewal lets another host reclaim live work.
		errs = append(errs, fmt.Errorf("supervisor.heartbeat_interval (%s) must be shorter than heartbeat_ttl_second (%ds)", s.HeartbeatInterval, s.HeartbeatTTLSecond))
	}
	if s.OrphanClaimTTL < 0 {
		errs = append(errs, fmt.Errorf("supervisor.orphan_claim_ttl must not be negative, got %s", s.OrphanClaimTTL))
	}
	if s.BdTimeout <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.bd_timeout must be positive, got %s", s.BdTimeout))
	}
	if s.BdWriteTimeout < 0 {
		errs = append(errs, fmt.Errorf("supervisor.bd_write_timeout must not be negative, got %s", s.BdWriteTimeout))
	}
	if s.BdMaxConcurrency < 1 {
		errs = append(errs, fmt.Errorf("supervisor.bd_max_concurrency must be >= 1, got %d", s.BdMaxConcurrency))
	}
	if s.BdQueueWait <= 0 {
		errs = append(errs, fmt.Errorf("supervisor.bd_queue_wait must be positive, got %s", s.BdQueueWait))
	}
	if s.AutoReclaim && s.ReclaimGrace <= time.Duration(s.TickSeconds)*time.Second {
		errs = append(errs, fmt.Errorf("supervisor.reclaim_grace (%s) must exceed the tick interval (%ds): a slow sync must not read as a dead worker", s.ReclaimGrace, s.TickSeconds))
	}

	errs = append(errs, validateHosts(cfg)...)
	errs = append(errs, validateGlobalPeers(cfg)...)

	if cfg.StateAPI.Enable {
		if err := validateLoopbackAddr(cfg.StateAPI.Addr); err != nil {
			errs = append(errs, fmt.Errorf("stateapi.addr: %w", err))
		}
	}

	names := make(map[string]bool, len(cfg.Trackers))
	for i, tr := range cfg.Trackers {
		if tr.Name == "" {
			errs = append(errs, fmt.Errorf("trackers[%d]: name is required", i))
		} else if names[tr.Name] {
			errs = append(errs, fmt.Errorf("trackers[%d]: duplicate tracker name %q", i, tr.Name))
		} else {
			names[tr.Name] = true
		}
		switch tr.Type {
		case "hub", "repo":
			if len(tr.Command) != 0 || tr.FormulaDir != "" {
				errs = append(errs, fmt.Errorf("tracker %q: command and formula_dir require type command", tr.Name))
			}
		case "command":
			if len(tr.Command) == 0 || strings.TrimSpace(tr.Command[0]) == "" {
				errs = append(errs, fmt.Errorf("tracker %q: command must start with an executable", tr.Name))
			}
		case "github-project", "github":
			if len(tr.Command) != 0 || tr.FormulaDir != "" {
				errs = append(errs, fmt.Errorf("tracker %q: command and formula_dir require type command", tr.Name))
			}
			if strings.TrimSpace(tr.Owner) == "" {
				errs = append(errs, fmt.Errorf("tracker %q: owner is required for github-project", tr.Name))
			}
			if tr.ProjectNumber < 1 {
				errs = append(errs, fmt.Errorf("tracker %q: project_number is required for github-project and must be a positive integer", tr.Name))
			}
			if strings.TrimSpace(tr.Repo) == "" {
				errs = append(errs, fmt.Errorf("tracker %q: repo is required for github-project", tr.Name))
			}
		default:
			errs = append(errs, fmt.Errorf("tracker %q: type must be \"hub\", \"repo\", \"command\", \"github-project\", or \"github\", got %q", tr.Name, tr.Type))
		}
		if len(tr.Watch) != 0 && tr.Type != "command" {
			errs = append(errs, fmt.Errorf("tracker %q: watch requires type command", tr.Name))
		}
		if tr.Path == "" {
			errs = append(errs, fmt.Errorf("tracker %q: path is required", tr.Name))
		}
	}

	return append(errs, validateMultiplex(cfg)...)
}

// maxWatchedFiles bounds one tracker's watch list, because an idle store
// checks every entry once per tick.
const maxWatchedFiles = 16

// loadWatch reads trackers[index].watch and reports every bad entry.
func loadWatch(raw *koanf.Koanf, index int) ([]string, []error) {
	if !raw.Exists("watch") {
		return nil, nil
	}
	items, ok := raw.Get("watch").([]any)
	if !ok {
		return nil, []error{fmt.Errorf("trackers[%d].watch must be a YAML list of file paths", index)}
	}
	var errs []error
	if len(items) > maxWatchedFiles {
		errs = append(errs, fmt.Errorf("trackers[%d].watch must list at most %d files, got %d", index, maxWatchedFiles, len(items)))
	}
	var watch []string
	for i, item := range items {
		path, ok := item.(string)
		if !ok || strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
			errs = append(errs, fmt.Errorf("trackers[%d].watch[%d] must be a non-empty path without NUL", index, i))
			continue
		}
		watch = append(watch, path)
	}
	return watch, errs
}

const (
	defaultGitHubStatusField    = "Status"
	defaultGitHubStatusTodo     = "Todo"
	defaultGitHubStatusProgress = "In Progress"
	defaultGitHubStatusReview   = "In Review"
	defaultGitHubStatusHuman    = "Needs Human"
	defaultGitHubStatusDone     = "Done"
)

func loadGitHubTracker(tr *Tracker, raw *koanf.Koanf, index int) error {
	if raw.Exists("read_only") {
		readOnly, ok := raw.Get("read_only").(bool)
		if !ok {
			return fmt.Errorf("trackers[%d].read_only must be true or false", index)
		}
		tr.ReadOnly = readOnly
	}
	tr.Owner = strings.TrimSpace(raw.String("owner"))
	if raw.Exists("project_number") || raw.Exists("project") {
		key := "project_number"
		if !raw.Exists("project_number") {
			key = "project"
		}
		n, ok := intFromKoanf(raw.Get(key))
		if !ok {
			return fmt.Errorf("trackers[%d].%s must be a positive integer", index, key)
		}
		tr.ProjectNumber = n
	}
	tr.Repo = strings.TrimSpace(raw.String("repo"))
	tr.StatusField = firstNonEmpty(raw.String("status_field"), defaultGitHubStatusField)
	tr.StatusTodo = firstNonEmpty(raw.String("status_todo"), defaultGitHubStatusTodo)
	tr.StatusInProgress = firstNonEmpty(raw.String("status_in_progress"), defaultGitHubStatusProgress)
	tr.StatusInReview = firstNonEmpty(raw.String("status_in_review"), defaultGitHubStatusReview)
	tr.StatusNeedsHuman = firstNonEmpty(raw.String("status_needs_human"), defaultGitHubStatusHuman)
	tr.StatusDone = firstNonEmpty(raw.String("status_done"), defaultGitHubStatusDone)
	tr.Statuses = map[string]string{
		"todo":        tr.StatusTodo,
		"in_progress": tr.StatusInProgress,
		"in_review":   tr.StatusInReview,
		"needs_human": tr.StatusNeedsHuman,
		"done":        tr.StatusDone,
	}
	return nil
}

func firstNonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

func intFromKoanf(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if x == float64(int(x)) {
			return int(x), true
		}
		return 0, false
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

// validateLoopbackAddr accepts only the exact loopback literal 127.0.0.1
// in host:port form. The state surface must never bind a routable,
// wildcard, or alternate loopback address: the Swift discovery contract
// and the middleware's strict Host check both pin the bound host to this
// one literal.
func validateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("must be host:port, got %q", addr)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("must be the loopback IP address 127.0.0.1, got %q", host)
	}
	// Reject here, at load, what the listener would only refuse at bind time,
	// when the daemon logs a warning and runs without its state surface.
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("port must be a number from 0 to 65535, got %q", port)
	}
	return nil
}

// Summary renders the resolved config for startup logs.
func (c *Config) Summary() string {
	var b strings.Builder
	b.WriteString("tick_seconds=" + strconv.Itoa(c.Supervisor.TickSeconds))
	b.WriteString(" attempt_cap=" + strconv.Itoa(c.Supervisor.AttemptCap))
	b.WriteString(" silence_timeout=" + c.Supervisor.SilenceTimeout.String())
	b.WriteString(" turn_timeout=" + c.Supervisor.TurnTimeout.String())
	b.WriteString(" heartbeat_interval=" + c.Supervisor.HeartbeatInterval.String())
	b.WriteString(" stall_after=" + c.Supervisor.StallAfter.String())
	b.WriteString(" auto_reclaim=" + strconv.FormatBool(c.Supervisor.AutoReclaim))
	b.WriteString(" trackers=" + strconv.Itoa(len(c.Trackers)))
	if c.Multiplexed() {
		b.WriteString(" multiplex=on max_workers=" + strconv.Itoa(c.Multiplex.MaxWorkers))
		b.WriteString(" idle_poll=" + c.Multiplex.IdlePoll.String())
	}
	if c.StateAPI.Enable {
		b.WriteString(" stateapi=on addr=" + c.StateAPI.Addr)
	} else {
		b.WriteString(" stateapi=off")
	}
	return b.String()
}
