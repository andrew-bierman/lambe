package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/surface/rex"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// Check outcomes. Only fail makes `lambe doctor` exit non-zero.
const (
	statusOK   = "ok"
	statusWarn = "warn"
	statusFail = "fail"
	statusSkip = "skip"
)

// errDoctorFailed is returned when at least one check failed; the report
// itself is the message, so main exits 1 without logging it again.
var errDoctorFailed = errors.New("doctor found problems")

// githubDoctorTimeout covers a paged GitHub Project read; a board with
// hundreds of items takes several GraphQL pages. It is a variable so tests
// can exercise the timeout path without waiting minutes.
var githubDoctorTimeout = 2 * time.Minute

// checkResult is one line of the doctor report.
type checkResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// doctorEnv holds the host seams doctor reads, so tests can run against
// temp dirs and fake commands.
type doctorEnv struct {
	sys      sysEnv
	stateDir string
	now      func() time.Time
	lookPath func(string) (string, error)
	getenv   func(string) string
	// rexRunner probes the rex CLI.
	rexRunner rex.CommandRunner
	// hostname resolves the machine name; nil uses os.Hostname.
	hostname func() (string, error)
	// timeBD runs one read-only bd command in dir and reports how long it
	// took; nil skips the latency check.
	timeBD func(ctx context.Context, bin, dir string, args ...string) (time.Duration, error)
	// ghAuth fails when the gh executable bin has no GitHub login; nil skips
	// the login check.
	ghAuth func(ctx context.Context, bin string) error
	// diskFree reports the free and total bytes of the filesystem holding
	// path; nil skips the disk check.
	diskFree func(path string) (free, total uint64, err error)
}

func hostDoctorEnv() doctorEnv {
	return doctorEnv{
		sys:       hostEnv(),
		stateDir:  daemon.DefaultStateDir(),
		now:       time.Now,
		lookPath:  exec.LookPath,
		getenv:    os.Getenv,
		rexRunner: rexExec,
		hostname:  os.Hostname,
		timeBD:    timeBDCommand,
		ghAuth:    ghAuthCommand,
		diskFree:  diskFreeSpace,
	}
}

// timeBDCommand runs bd read-only in dir and returns the wall time.
func timeBDCommand(ctx context.Context, bin, dir string, args ...string) (time.Duration, error) {
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- fixed read-only bd probe argv
	cmd.Dir = dir
	start := time.Now()
	err := cmd.Run()
	return time.Since(start), err
}

func rexExec(ctx context.Context, name string, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed rex probe argv
	cmd.WaitDelay = probeWaitDelay
	out, err := cmd.Output()
	err = ignoreHeldPipe(err)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode(), err
	}
	return string(out), 0, err
}

// runDoctor implements `lambe doctor`: it checks everything that can make
// agents silently stop and prints what to do about each problem.
func runDoctor(args []string, e doctorEnv, out io.Writer) error {
	fs := flag.NewFlagSet("lambe doctor", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	asJSON := fs.Bool("json", false, "print the report as JSON")
	label := fs.String("label", "", "check the service installed with 'lambe service install --label NAME'")
	oldLabel := fs.String("service-label", "", "deprecated alias of --label")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *oldLabel != "" {
		fmt.Fprintln(os.Stderr, "lambe: note: -service-label is deprecated; use --label")
		if *label == "" {
			*label = *oldLabel
		}
	}
	e.sys.Label = *label
	results := diagnose(context.Background(), e, *configFile)

	failed := false
	counts := map[string]int{}
	for _, r := range results {
		counts[r.Status]++
		failed = failed || r.Status == statusFail
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			return err
		}
	} else {
		say(out, "lambe doctor\n\n")
		for _, r := range results {
			say(out, "  %-4s  %-10s %s\n", r.Status, r.Name, r.Detail)
			if r.Fix != "" {
				say(out, "                   fix: %s\n", r.Fix)
			}
		}
		say(out, "\n%d ok, %d warn, %d fail\n", counts[statusOK], counts[statusWarn], counts[statusFail])
	}
	if failed {
		return errDoctorFailed
	}
	return nil
}

// diagnose runs every check in dependency order. A config that cannot load
// ends the run early: everything else is derived from it.
func diagnose(ctx context.Context, e doctorEnv, configFile string) []checkResult {
	var rs []checkResult
	add := func(name, status, detail, fix string) {
		rs = append(rs, checkResult{Name: name, Status: status, Detail: detail, Fix: fix})
	}

	path, err := cliConfigPath(configFile)
	if err == nil && path == "" {
		err = fmt.Errorf("no config at %s", config.DefaultPath())
	}
	var cfg *config.Config
	if err == nil {
		cfg, err = config.Load(config.Options{File: path})
	}
	if err != nil {
		add("config", statusFail, err.Error(), "run `lambe init` (or pass -config FILE)")
		return rs
	}
	add("config", statusOK, fmt.Sprintf("%s (harness %s)", path, cmpOr(cfg.Harness, "pi")), "")

	stores := cfg.Stores(os.Hostname)
	rs = append(rs, checkStores(stores, func(store *config.Config) []checkResult {
		return append([]checkResult{checkWorkflow(store), checkOverrides(store)}, checkTracker(ctx, store)...)
	})...)
	// Every Beads store uses the same bd, and one probe shows its latency.
	if i := slices.IndexFunc(stores, usesBeads); i >= 0 {
		bdResult := checkBD(ctx, e)
		rs = append(rs, bdResult)
		if bdResult.Status == statusOK {
			rs = append(rs, checkBDLatency(ctx, e, stores[i])...)
		}
	}
	if len(cfg.WakeCommand) != 0 {
		path, err := e.lookPath(cfg.WakeCommand[0])
		if err != nil {
			add("wake", statusFail, err.Error(), "install the notification command or clear wake_command")
		} else {
			add("wake", statusOK, path, "")
		}
	}
	rs = append(rs, checkHarness(cfg))
	rs = append(rs, checkGateTools(ctx, e, serviceUnitPATH(ctx, e, path), stores)...)
	rs = append(rs, checkWorkerHosts(ctx, cfg)...)
	rs = append(rs, checkIdentity(e, cfg))
	rs = append(rs, checkDaemon(e, cfg)...)
	rs = append(rs, checkDisk(ctx, e, cfg)...)
	rs = append(rs, checkOrphanClaims(e, stores)...)
	rs = append(rs, checkService(ctx, e, path, cfg))
	rs = append(rs, checkStores(openStores(e, cfg, stores), func(store *config.Config) []checkResult {
		return []checkResult{checkStateAPI(ctx, e, store)}
	})...)
	rs = append(rs, checkRex(ctx, e))
	return rs
}

// genericHostname matches names many machines share ("localhost",
// "MacBook-Pro", cloud "ip-10-0-0-1"): two hosts using one as their actor
// would both "win" the same claim.
var genericHostname = regexp.MustCompile(`(?i)^(localhost|unknown|host|server|desktop|laptop|ubuntu|debian|fedora|raspberrypi|imac|macbook([-_ ]?(air|pro))?|mac([-_ ]?(mini|studio|pro))?|ip-\d.*)$`)

// checkIdentity prints the actor this daemon claims as and warns about the
// two identity mistakes that break multi-host setups: a generic machine
// name, and a bd node_id set against a shared server.
func checkIdentity(e doctorEnv, cfg *config.Config) checkResult {
	host := e.hostname
	if host == nil {
		host = os.Hostname
	}
	machine, actor := cfg.Identity(host)
	r := checkResult{Name: "identity", Status: statusOK, Detail: fmt.Sprintf("machine %s, actor %s", machine, actor)}
	var warns []string
	// An explicit actor already keeps claims distinct; only an actor derived
	// from the machine name inherits a generic name's collision risk.
	if genericHostname.MatchString(machine) && cfg.Actor == "" {
		warns = append(warns, fmt.Sprintf("machine name %q is generic and likely collides with another host", machine))
		r.Fix = "set a distinct `machine:` (or LAMBE_MACHINE) in the config on every host"
	}
	var id string
	stores := cfg.Stores(host)
	if slices.ContainsFunc(stores, usesBeads) {
		id = beadsNodeID(e)
	}
	if id != "" && slices.ContainsFunc(stores, sharedServer) {
		warns = append(warns, fmt.Sprintf("bd node_id %q is set but the tracker uses a shared server: hosts are one replica, and a per-host node_id makes `bd reclaim` skip other hosts' leases", id))
		r.Fix = strings.TrimSpace(r.Fix + " Unset node_id (BEADS_NODE_ID, ~/.config/bd/config.yaml) or use one value on every host.")
	}
	if len(warns) > 0 {
		r.Status = statusWarn
		r.Detail += "; " + strings.Join(warns, "; ")
	}
	return r
}

// sharedServer reports whether the primary tracker's bd database is served
// by a dolt sql-server rather than embedded in the directory.
func sharedServer(cfg *config.Config) bool {
	if len(cfg.Trackers) == 0 {
		return false
	}
	data, err := os.ReadFile(filepath.Join(cfg.Trackers[0].Path, ".beads", "metadata.json")) // #nosec G304 -- configured tracker directory
	if err != nil {
		return false
	}
	var meta struct {
		Mode string `json:"dolt_mode"`
	}
	return json.Unmarshal(data, &meta) == nil && meta.Mode != "" && meta.Mode != "embedded"
}

// beadsNodeID returns the bd node_id from BEADS_NODE_ID or the per-machine
// bd config file, empty when unset.
func beadsNodeID(e doctorEnv) string {
	if v := strings.TrimSpace(e.getenv("BEADS_NODE_ID")); v != "" {
		return v
	}
	data, err := os.ReadFile(filepath.Join(e.sys.Home, ".config", "bd", "config.yaml")) // #nosec G304 -- fixed per-user bd config path
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "node_id:"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func cmpOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// checkWorkflow validates the store's workflow and every named workflow,
// including their stage graphs.
func checkWorkflow(cfg *config.Config) checkResult {
	r := checkResult{Name: "workflow", Status: statusOK, Detail: cfg.WorkflowPath}
	paths := []string{cfg.WorkflowPath}
	for _, named := range cfg.Workflows {
		if !slices.Contains(paths, named.Path) {
			paths = append(paths, named.Path)
		}
	}
	for _, path := range paths {
		order, err := checkWorkflowFile(cfg, path)
		if err != nil {
			r.Status, r.Detail = statusFail, err.Error()
			if path != cfg.WorkflowPath {
				r.Detail = path + ": " + r.Detail
			}
			r.Fix = "fix " + path + "; `lambe init` writes a starter WORKFLOW.md"
			if isStageError(err) {
				r.Fix = "fix the stages in " + path + "; see \"Multi-stage workflows\" in docs/REFERENCE.md"
			}
			return r
		}
		if len(order) > 0 {
			if path != cfg.WorkflowPath {
				r.Detail += "; " + path
			}
			noun := "stages"
			if len(order) == 1 {
				noun = "stage"
			}
			r.Detail += fmt.Sprintf(" (%d %s: %s)", len(order), noun, strings.Join(order, ", "))
		}
	}
	return r
}

// errStages marks a stage whose harness or gates cannot be used.
var errStages = errors.New("workflow stages")

func isStageError(err error) bool {
	return errors.Is(err, errStages) || errors.Is(err, symphony.ErrStageID) ||
		errors.Is(err, symphony.ErrStageDependency) || errors.Is(err, symphony.ErrStageCycle)
}

// checkWorkflowFile loads one workflow and returns its stages in the order
// they become ready, or nothing for a single-stage workflow.
func checkWorkflowFile(cfg *config.Config, path string) ([]string, error) {
	data, err := symphony.ReadWorkflow(path)
	if err != nil {
		return nil, err
	}
	wf, err := symphony.ParseWorkflow(data, symphony.OSEnv)
	if err != nil {
		return nil, err
	}
	if err := daemon.CheckStages(cfg, path, wf); err != nil {
		return nil, fmt.Errorf("%w: %w", errStages, err)
	}
	return symphony.StageOrder(wf.Stages)
}

// checkTracker verifies the tracker directory and that completion gates
// exist: without a gate the daemon refuses to start.
func checkTracker(ctx context.Context, cfg *config.Config) []checkResult {
	if len(cfg.Trackers) == 0 {
		return []checkResult{{Name: "tracker", Status: statusFail, Detail: "no trackers configured", Fix: "add a trackers entry to the config"}}
	}
	tr := cfg.Trackers[0]
	location := tr.Path
	switch tr.Type {
	case "command":
		_, actor := hostIdentity(cfg)
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := daemon.CheckTracker(probe, tr, actor)
		cancel()
		if err != nil {
			return []checkResult{{Name: "tracker", Status: statusFail, Detail: fmt.Sprintf("%s: %v", tr.Name, err), Fix: "verify the configured tracker command and its protocol capabilities"}}
		}
	case "github-project", "github":
		_, actor := hostIdentity(cfg)
		probe, cancel := context.WithTimeout(ctx, githubDoctorTimeout)
		store, err := daemon.OpenTracker(tr, "", actor)
		if err == nil {
			err = store.Init(probe)
		}
		cancel()
		if err != nil {
			return []checkResult{{Name: "tracker", Status: statusFail, Detail: fmt.Sprintf("%s: %v", tr.Name, err), Fix: "verify gh is installed and authenticated and the project owner/number and repo are correct"}}
		}
		location = fmt.Sprintf("%s/#%d", tr.Owner, tr.ProjectNumber)
		if src, ok := store.(interface{ StatusOptions() []string }); ok {
			statusResult := checkGitHubStatusNames(tr, src.StatusOptions())
			rs := []checkResult{{Name: "tracker", Status: statusOK, Detail: fmt.Sprintf("%s (%s) at %s", tr.Name, tr.Type, location)}}
			if statusResult != nil {
				rs = append(rs, *statusResult)
			}
			return append(rs, checkGates(cfg))
		}
	default:
		if _, err := os.Stat(filepath.Join(tr.Path, ".beads")); err != nil {
			return []checkResult{{Name: "tracker", Status: statusFail, Detail: fmt.Sprintf("%s: %v", tr.Name, err), Fix: "run `bd init` in " + tr.Path}}
		} else if !isBeadsStore(tr.Path) {
			return []checkResult{{Name: "tracker", Status: statusFail, Detail: fmt.Sprintf("%s: %s/.beads is not an initialized Beads store", tr.Name, tr.Path), Fix: "run `bd init` in " + tr.Path}}
		}
	}
	rs := []checkResult{{Name: "tracker", Status: statusOK, Detail: fmt.Sprintf("%s (%s) at %s", tr.Name, tr.Type, location)}}
	return append(rs, checkGates(cfg))
}

func checkGates(cfg *config.Config) checkResult {
	gates := checkResult{Name: "gates"}
	if err := requireGates(cfg); err != nil {
		gates.Status, gates.Detail = statusFail, err.Error()
		if errors.Is(err, errNoGatesConfigured) || errors.Is(err, daemon.ErrNoGates) {
			gates.Fix = "add a [gate] table with type = \"shell\" and command = \"...\" to a formula in the directory reported above"
		} else {
			gates.Fix = "correct the gate declaration: " + err.Error()
		}
	} else {
		gates.Status, gates.Detail = statusOK, describeGates(cfg)
	}
	return gates
}

// checkGitHubStatusNames compares configured status names with the board's
// status options. Matching is trimmed and case-insensitive, the same rule the
// tracker uses when it reads and writes statuses. It returns nil when the
// board did not expose its options or every configured name matches.
func checkGitHubStatusNames(tr config.Tracker, options []string) *checkResult {
	if len(options) == 0 {
		return nil
	}
	byNorm := make(map[string]string, len(options))
	for _, opt := range options {
		byNorm[normalizeStatusName(opt)] = opt
	}
	var missing []string
	for _, s := range []struct{ field, name string }{
		{"status_todo", tr.StatusTodo},
		{"status_in_progress", tr.StatusInProgress},
		{"status_in_review", tr.StatusInReview},
		{"status_needs_human", tr.StatusNeedsHuman},
		{"status_done", tr.StatusDone},
	} {
		if _, ok := byNorm[normalizeStatusName(s.name)]; ok {
			continue
		}
		detail := fmt.Sprintf("%s %q", s.field, s.name)
		if s.field == "status_needs_human" {
			if actual, ok := byNorm[normalizeStatusName("Blocked")]; ok {
				detail += fmt.Sprintf(" (not on the board; parking falls back to %q)", actual)
			} else {
				detail += " (and no \"Blocked\" option to fall back to)"
			}
		}
		missing = append(missing, detail)
	}
	if len(missing) == 0 {
		return nil
	}
	return &checkResult{
		Name:   "tracker-status",
		Status: statusWarn,
		Detail: "configured status name(s) not on the board: " + strings.Join(missing, "; "),
		Fix:    "set each status_* to an option on the project's status field, or add the missing options to the board",
	}
}

func normalizeStatusName(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// describeGates counts the completion gates of each route.
func describeGates(cfg *config.Config) string {
	_, plans, _ := planRuns(cfg) // requireGates just reported any error
	var details []string
	for _, plan := range plans {
		specs, where := plan.Gates, ""
		if specs == nil {
			specs, _ = gate.LoadDir(cfg.Trackers[0].FormulasDir())
			where = " in the tracker formulas"
		}
		detail := fmt.Sprintf("%d completion gate(s)%s", len(specs), where)
		if plan.Role != "" {
			detail = plan.Role + ": " + detail
		}
		details = append(details, detail)
	}
	return strings.Join(details, "; ")
}

func checkBD(ctx context.Context, e doctorEnv) checkResult {
	r := checkResult{Name: "bd"}
	bd, err := e.lookPath("bd")
	if err != nil {
		r.Status, r.Detail = statusFail, "bd not found on PATH"
		r.Fix = "install Beads (https://github.com/gastownhall/beads); a service needs it on the unit's PATH too"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ver, err := e.sys.Run(ctx, bd, "--version")
	if err != nil {
		r.Status, r.Detail = statusFail, fmt.Sprintf("%s --version failed: %v", bd, err)
		r.Fix = "reinstall bd"
		return r
	}
	r.Status, r.Detail = statusOK, strings.TrimSpace(ver)+" at "+bd
	return r
}

// slowBDThreshold is the single-call latency above which an embedded hub is
// slow enough to starve the daemon: every tick fans out several bd calls and
// they serialize behind one writer lock.
const slowBDThreshold = 5 * time.Second

// checkBDLatency times one trivial read and one metadata query on an
// embedded tracker (the metadata scan is the expensive query attempt records
// used to depend on) and warns when either is slow, recommending Dolt server
// mode. Server-mode and unreadable trackers are skipped.
func checkBDLatency(ctx context.Context, e doctorEnv, cfg *config.Config) []checkResult {
	if e.timeBD == nil || len(cfg.Trackers) == 0 || sharedServer(cfg) {
		return nil
	}
	dir := cfg.Trackers[0].Path
	if !isBeadsStore(dir) {
		return nil
	}
	bd, err := e.lookPath("bd")
	if err != nil {
		return nil
	}
	r := checkResult{Name: "bd-latency"}
	probes := []struct {
		name string
		args []string
	}{
		{"list", []string{"list", "--limit", "1", "--json"}},
		{"metadata query", []string{"list", "--limit", "1", "--json", "--metadata-field", "lambe_kind=attempt"}},
	}
	var parts, slow []string
	for _, p := range probes {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		d, err := e.timeBD(pctx, bd, dir, p.args...)
		cancel()
		if err != nil {
			r.Status, r.Detail = statusWarn, fmt.Sprintf("bd %s failed: %v", p.name, err)
			return []checkResult{r}
		}
		parts = append(parts, fmt.Sprintf("%s %s", p.name, d.Round(10*time.Millisecond)))
		if d > slowBDThreshold {
			slow = append(slow, p.name)
		}
	}
	r.Detail = strings.Join(parts, ", ")
	if len(slow) == 0 {
		r.Status = statusOK
		return []checkResult{r}
	}
	r.Status = statusWarn
	r.Detail += fmt.Sprintf(" (over %s: %s)", slowBDThreshold, strings.Join(slow, ", "))
	r.Fix = "run Dolt in server mode (`bd init --server`), or raise supervisor.bd_timeout and lower supervisor.bd_max_concurrency; see docs/solutions/slow-embedded-dolt.md"
	return []checkResult{r}
}

// checkConfiguredHarnesses checks the harnesses runs would really start on. A
// store whose overrides do not resolve is checked by its configuration; the
// overrides check reports the rest.
func checkConfiguredHarnesses(cfg *config.Config) error {
	for _, store := range cfg.Stores(os.Hostname) {
		_, plans, err := planRuns(store)
		if err != nil {
			err = daemon.CheckHarness(store)
		} else {
			err = daemon.CheckRuns(store, plans, nil)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func checkHarness(cfg *config.Config) checkResult {
	r := checkResult{Name: "harness"}
	if err := checkConfiguredHarnesses(cfg); err != nil {
		r.Status, r.Detail = statusFail, err.Error()
		r.Fix = "install the agent or change `harness` in the config; a service needs it on the unit's PATH too"
		return r
	}
	r.Status, r.Detail = statusOK, cmpOr(cfg.Harness, "pi")+" backend is runnable"
	if !cfg.Worker.Local && len(cfg.WorkerHosts()) > 0 {
		r.Detail = cmpOr(cfg.Harness, "pi") + " backend runs only on worker hosts"
	}
	return r
}

// checkWorkerHosts contacts every worker host at once. A host that is offline
// is a warning, because runs go elsewhere; one without the agent is a failure,
// because runs sent there cannot start.
func checkWorkerHosts(ctx context.Context, cfg *config.Config) []checkResult {
	hosts := cfg.WorkerHosts()
	rs := make([]checkResult, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			r := checkResult{Name: "host " + h.Name, Status: statusOK, Detail: "reachable"}
			health, err := daemon.CheckWorkerHost(ctx, cfg, h)
			switch {
			case errors.Is(err, daemon.ErrHarnessMissing):
				r.Status, r.Detail = statusFail, err.Error()
				r.Fix = "install the agent there, or set PATH in this host's `env`; its login shell is `sh -lc`"
			case err != nil:
				r.Status, r.Detail = statusWarn, err.Error()
				r.Fix = "check that `ssh " + h.Target + " true` works without a prompt"
			case health.CPUs > 0:
				r.Detail += fmt.Sprintf(", load %.2f on %d CPUs", health.Load, health.CPUs)
			}
			rs[i] = r
		})
	}
	wg.Wait()
	return rs
}

// lockHeld reports whether another process holds the daemon's state lock.
// It probes with a shared non-blocking lock and releases it immediately.
func lockHeld(path string) (held, exists bool) {
	fl := flock.New(path, flock.SetFlag(os.O_RDONLY))
	locked, err := fl.TryRLock()
	if err != nil {
		return false, false
	}
	if !locked {
		return true, true
	}
	_ = fl.Unlock()
	return false, true
}

// runFinished reports whether a live-snapshot run has reached a terminal phase
// ("stopped: gate green", "stopped: closed externally", ...). The daemon keeps
// finished runs in its snapshot, so they must not count as active or silent.
func runFinished(run daemon.LiveRun) bool {
	return strings.HasPrefix(run.Phase, "stopped")
}

// checkDaemon is the stall detector: is the supervisor alive, and is any
// run it owns past the silence timeout without output?
func checkDaemon(e doctorEnv, cfg *config.Config) []checkResult {
	lockFile := filepath.Join(e.stateDir, daemon.InstanceLockName(cfg))
	held, exists := lockHeld(lockFile)
	snap, alive, snapErr := daemon.ReadLive(daemon.LivePath(e.stateDir, cfg))
	hasSnap := snapErr == nil
	orphans := 0
	if hasSnap && !alive {
		for _, run := range snap.Runs {
			if run.WakeAt.IsZero() && !runFinished(run) {
				orphans++
			}
		}
	}

	d := checkResult{Name: "daemon"}
	switch {
	case held && alive:
		d.Status, d.Detail = statusOK, fmt.Sprintf("running (pid %d), state lock held in %s", snap.PID, e.stateDir)
	case held:
		d.Status = statusWarn
		d.Detail = "a daemon holds the state lock but publishes no live snapshot for this config"
		d.Fix = "it may be an older lambe or use a different LAMBE_STATE_DIR; restart it with the current binary"
	case orphans > 0:
		d.Status = statusFail
		d.Detail = fmt.Sprintf("daemon is not running but its last snapshot shows %d unfinished run(s): work is stalled", orphans)
		d.Fix = "start it again: `lambe service install` (supervised) or `lambe run`"
	default:
		d.Status = statusWarn
		if exists {
			d.Detail = "daemon is not running (lock file present, not held)"
		} else {
			d.Detail = "daemon has never run here (no state lock)"
		}
		d.Fix = "start it: `lambe service install` (supervised) or `lambe run`"
	}
	rs := []checkResult{d}
	if !held || !alive {
		return rs
	}

	silence := cfg.Supervisor.SilenceTimeout
	stall := cfg.Supervisor.StallAfter
	if stall <= 0 {
		stall = config.DefaultStallAfter
	}
	p := checkResult{Name: "progress", Status: statusOK, Detail: "no active runs"}
	var worst time.Duration
	var worstIssue string
	active := 0
	for _, run := range snap.Runs {
		if !run.WakeAt.IsZero() || runFinished(run) {
			continue // waiting on a scheduled retry, or already finished: not silent
		}
		active++
		last := run.UpdatedAt
		if run.LastOutputAt.After(last) {
			last = run.LastOutputAt
		}
		if run.LastActivityAt.After(last) {
			last = run.LastActivityAt
		}
		if age := e.now().Sub(last); age > worst {
			worst, worstIssue = age, run.IssueID
		}
	}
	if active > 0 {
		p.Detail = fmt.Sprintf("%d active run(s); quietest is %s, quiet for %s (watchdog reclaims at %s)", active, worstIssue, worst.Round(time.Second), silence)
		switch {
		case worst > silence:
			p.Status = statusFail
			p.Detail = fmt.Sprintf("%s has been silent for %s, past the %s silence timeout: the watchdog should have reclaimed it", worstIssue, worst.Round(time.Second), silence)
			p.Fix = "check `lambe logs -issue " + worstIssue + "` and the daemon log; restart the daemon if it is wedged"
		case worst > stall:
			p.Status = statusWarn
			p.Detail += fmt.Sprintf("; past the %s stall threshold", stall)
		}
	}
	rs = append(rs, p, checkLoop(e, cfg, snap))
	return append(rs, checkStoreStates(snap)...)
}

// checkLoop reads the loop heartbeat the daemon stamps on every cycle. A
// live PID whose heartbeat stopped is a wedged tick loop: the process looks
// healthy while nothing is dispatched, heartbeated, or flushed.
func checkLoop(e doctorEnv, cfg *config.Config, snap daemon.LiveSnapshot) checkResult {
	r := checkResult{Name: "loop"}
	if snap.TickAt.IsZero() {
		r.Status, r.Detail = statusSkip, "daemon predates the loop heartbeat (no tick_at in its snapshot)"
		return r
	}
	tick := time.Duration(cfg.Supervisor.TickSeconds) * time.Second
	// One cycle can legitimately spend a bounded pull and a bounded flush
	// before it stamps again.
	bound := daemon.ControlTimeout(cfg)
	warnAt, failAt := bound+3*tick, 2*bound+3*tick
	age := e.now().Sub(snap.TickAt)
	r.Detail = fmt.Sprintf("last loop tick %s ago", age.Round(time.Second))
	switch {
	case age > failAt:
		r.Status = statusFail
		r.Detail += fmt.Sprintf(", past %s: the daemon is alive but its loop is wedged", failAt)
		r.Fix = "check the daemon log, then restart it (`lambe service install --force` or restart `lambe run`)"
	case age > warnAt:
		r.Status = statusWarn
		r.Detail += fmt.Sprintf(", past %s: a cycle is slow or hung", warnAt)
		r.Fix = "check the daemon log for hub sync or gate timeouts"
	default:
		r.Status = statusOK
	}
	return r
}

// checkService reports whether the OS keeps the daemon alive and whether
// the installed unit still matches this config.
func checkService(ctx context.Context, e doctorEnv, configPath string, cfg *config.Config) checkResult {
	r := checkResult{Name: "service"}
	mgr, err := e.sys.managerFor("")
	if err != nil {
		r.Status, r.Detail = statusSkip, err.Error()
		return r
	}
	st := queryService(ctx, e.sys, mgr, "", true)
	switch {
	case !st.Installed:
		r.Status = statusWarn
		r.Detail = "not installed: if the daemon crashes or the machine reboots, nothing restarts it"
		r.Fix = "`lambe service install`"
	case !st.Running:
		r.Status, r.Detail = statusFail, st.Detail
		r.Fix = "`lambe service install --force` to reload it, then check " + e.sys.logPath()
	default:
		unitConfig, unitPATH := parseUnit(st.Unit)
		if unitConfig != "" && filepath.Clean(unitConfig) != filepath.Clean(configPath) {
			r.Status = statusWarn
			r.Detail = st.Detail + ", but the unit runs " + unitConfig + " and this check used " + configPath
			r.Fix = "if the unit's config is the intended one, check it with `lambe doctor --config " + unitConfig + "`; otherwise `lambe service install --force --config " + configPath + "`"
			return r
		}
		r.Status, r.Detail = statusOK, st.Detail+" ("+st.Path+")"
		if cfg == nil || unitPATH == "" {
			return r
		}
		for _, name := range storeHarnesses(cfg) {
			one := *cfg
			one.Harness = name
			argv, err := daemon.HarnessCommand(&one)
			if err == nil && !lookPathIn(argv[0], unitPATH) {
				r.Status = statusWarn
				r.Detail = fmt.Sprintf("%s, but %q is not on the unit's PATH (%s)", st.Detail, argv[0], unitPATH)
				r.Fix = "`lambe service install --force` from a shell where it works, or add its directory with `--path DIR`"
				break
			}
		}
	}
	return r
}

// checkStateAPI contacts the opt-in state API the same way the dashboard
// does: via the discovery descriptor, loopback only, no redirects.
func checkStateAPI(ctx context.Context, e doctorEnv, cfg *config.Config) checkResult {
	r := checkResult{Name: "stateapi"}
	if !cfg.StateAPI.Enable {
		r.Status, r.Detail = statusSkip, "disabled (optional; set stateapi.enable: true for the dashboard)"
		return r
	}
	data, err := os.ReadFile(daemon.StateAPIPath(e.stateDir, cfg)) // #nosec G304 -- derived from the state directory
	if err != nil {
		r.Status, r.Detail = statusWarn, "enabled but no descriptor found (daemon not running?)"
		r.Fix = "start the daemon, then re-run doctor"
		if ln, lerr := net.Listen("tcp", cfg.StateAPI.Addr); lerr != nil && isAddrInUse(lerr) {
			// A fixed port that something else holds makes the daemon run without the API.
			r.Detail = "enabled but " + cfg.StateAPI.Addr + " is already in use, so the daemon runs without the state API"
			r.Fix = "stop the process holding the port or change stateapi.addr (port 0 picks a free one)"
		} else if lerr == nil {
			_ = ln.Close()
		}
		return r
	}
	var d daemon.StateAPIDescriptor
	if err := json.Unmarshal(data, &d); err != nil {
		r.Status, r.Detail = statusFail, "descriptor unreadable: "+err.Error()
		return r
	}
	host := d.Addr
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	if host != "127.0.0.1" {
		r.Status, r.Detail = statusFail, "descriptor address is not loopback; refusing to send the token"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	u := url.URL{Scheme: "http", Host: d.Addr, Path: "/api/v1/state"}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("Authorization", "Bearer "+d.BearerToken)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req) // #nosec G704 -- loopback address validated above
	if err != nil {
		r.Status, r.Detail = statusFail, fmt.Sprintf("descriptor says %s but nothing answers (stale descriptor from a crashed daemon?)", d.Addr)
		r.Fix = "restart the daemon"
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		r.Status, r.Detail = statusFail, fmt.Sprintf("GET /api/v1/state returned %s", resp.Status)
		return r
	}
	r.Status, r.Detail = statusOK, "answering on "+d.Addr
	return r
}

func checkRex(ctx context.Context, e doctorEnv) checkResult {
	av := rex.Detector{Env: e.getenv, Runner: e.rexRunner}.Detect(ctx)
	r := checkResult{Name: "rex"}
	switch {
	case av.Available:
		r.Status, r.Detail = statusOK, "Rex detected ("+av.Reason.String()+")"
	case av.Reason == rex.ReasonAbsent:
		r.Status, r.Detail = statusSkip, "Rex not running (optional)"
	default:
		r.Status, r.Detail = statusSkip, "Rex not detected (optional): "+av.Reason.String()
	}
	return r
}

// checkOrphanClaims warns about recorded claims that recovery cannot resume.
// It reads checkpoints only, so it costs no tracker call; it reports nothing
// when there are none.
func checkOrphanClaims(e doctorEnv, stores []*config.Config) []checkResult {
	var rs []checkResult
	for _, cfg := range stores {
		claims, err := symphony.ScanOrphanClaims(daemon.CheckpointDir(e.stateDir, cfg))
		if err != nil || len(claims) == 0 {
			continue
		}
		prefix, flag := "", ""
		if len(stores) > 1 {
			prefix, flag = cfg.Store+": ", " --store "+cfg.Store
		}
		rs = append(rs, checkResult{
			Name:   "claims",
			Status: statusWarn,
			Detail: prefix + fmt.Sprintf("%d orphaned claim(s) with no continuation state; the oldest is %s (%s)", len(claims), claims[0].Issue, e.now().Sub(claims[0].Since).Round(time.Minute)),
			Fix:    fmt.Sprintf("review with `lambe claims list%s`; release each with `lambe claims release%s ISSUE` once its agent is confirmed gone", flag, flag),
		})
	}
	return rs
}
