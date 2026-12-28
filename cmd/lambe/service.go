package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"

	kservice "github.com/kardianos/service"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/ops"
)

const (
	launchdLabel       = "com.lambe.daemon"
	systemdUnit        = "lambe.service"
	windowsServiceName = "lambe"
)

// nopServiceProgram satisfies kardianos/service.Interface for management
// operations (Install, Uninstall, Start, Stop, Status) that never call Run.
type nopServiceProgram struct{}

func (nopServiceProgram) Start(kservice.Service) error { return nil }
func (nopServiceProgram) Stop(kservice.Service) error  { return nil }

// sysEnv is the slice of the host that service management touches. Tests
// swap Run (and OpenService for Windows) for fakes so no real launchctl,
// systemctl, or Windows SCM calls ever execute.
type sysEnv struct {
	GOOS string
	Home string
	UID  int
	// Label overrides the launchd label / systemd unit name (without
	// ".service") / Windows service name, so an isolated unit never collides
	// with the real one.
	Label string
	// StopWait bounds how long install and uninstall wait for launchd to finish
	// stopping the job (its kill ladder takes up to the unit's ExitTimeOut).
	// Zero skips the wait.
	StopWait time.Duration
	// Run executes a command and returns its combined output.
	Run func(ctx context.Context, name string, args ...string) (string, error)
	// OpenService opens a kardianos/service handle for Windows SCM operations.
	// Nil defaults to kardianos/service on Windows hosts.
	OpenService func(cfg *kservice.Config) (kservice.Service, error)
}

func hostEnv() sysEnv {
	home, _ := os.UserHomeDir()
	return sysEnv{GOOS: runtime.GOOS, Home: home, UID: os.Getuid(), Run: runCombined, StopWait: 50 * time.Second}
}

func runCombined(ctx context.Context, name string, args ...string) (string, error) {
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed service-manager argv
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.WaitDelay = probeWaitDelay
	err := ignoreHeldPipe(cmd.Run())
	return buf.String(), err
}

// probeWaitDelay bounds how long a finished or timed-out probe command may
// keep lambe waiting because a descendant, such as the real program behind a
// wrapper script, still holds its output pipe.
const probeWaitDelay = time.Second

// ignoreHeldPipe drops the error of a command that itself succeeded while a
// descendant kept its output open.
func ignoreHeldPipe(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

var labelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// unitName is the launchd label, systemd unit name, or Windows service name.
func (e sysEnv) unitName(manager string) string {
	switch manager {
	case "launchd":
		if e.Label != "" {
			return e.Label
		}
		return launchdLabel
	case "windows":
		if e.Label != "" {
			return e.Label
		}
		return windowsServiceName
	default:
		if e.Label != "" {
			return e.Label + ".service"
		}
		return systemdUnit
	}
}

// managerFor picks the init system: an explicit override wins, otherwise
// the host OS decides.
func (e sysEnv) managerFor(override string) (string, error) {
	switch override {
	case "launchd", "systemd", "windows":
		return override, nil
	case "":
	default:
		return "", usageError{fmt.Errorf("unknown service manager %q; choose launchd, systemd, or windows", override)}
	}
	switch e.GOOS {
	case "darwin":
		return "launchd", nil
	case "linux":
		return "systemd", nil
	case "windows":
		return "windows", nil
	}
	return "", fmt.Errorf("no supported service manager on %s", e.GOOS)
}

func (e sysEnv) openWindowsService(cfg *kservice.Config) (kservice.Service, error) {
	if e.OpenService != nil {
		return e.OpenService(cfg)
	}
	if runtime.GOOS != "windows" {
		return nil, errors.New("windows service management requires running on Windows (use --dry-run to preview)")
	}
	return kservice.New(nopServiceProgram{}, cfg)
}

// unitPath is where the unit lives under root (the home directory when
// root is empty).
func (e sysEnv) unitPath(manager, root string) string {
	if manager == "windows" {
		return "SCM:" + e.unitName(manager)
	}
	if root == "" {
		root = e.Home
	}
	if manager == "launchd" {
		return filepath.Join(root, "Library", "LaunchAgents", e.unitName(manager)+".plist")
	}
	return filepath.Join(root, ".config", "systemd", "user", e.unitName(manager))
}

// configHome is XDG_CONFIG_HOME when it moves the user config directory away
// from its default, else "".
func (e sysEnv) configHome() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == filepath.Join(e.Home, ".config") {
		return ""
	}
	return dir
}

func (e sysEnv) logPath() string {
	if e.GOOS == "windows" {
		return "Windows Event Log (" + e.unitName("windows") + ")"
	}
	name := "daemon"
	if e.Label != "" {
		name = e.Label
	}
	return filepath.Join(e.Home, "Library", "Logs", "lambe", name+".log")
}

// unitParams are the values interpolated into a generated unit.
type unitParams struct {
	Binary, Config, Path, Log, Label string
	// StateDir, when set, is baked in as LAMBE_STATE_DIR so the service uses
	// the same state directory as the shell that installed it.
	StateDir string
	// ConfigHome, when set, is baked in as XDG_CONFIG_HOME so the service finds
	// the same overrides.yaml. The service manager need not inherit it.
	ConfigHome string
}

var plistTemplate = template.Must(template.New("plist").Funcs(template.FuncMap{"xml": xmlEscape}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!-- Generated by lambe service install. KeepAlive restarts the daemon on any
     exit; the state lock makes a doubled start harmless (exit 3). -->
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>{{xml .Label}}</string>
    <key>ProgramArguments</key>
    <array>
        <string>{{xml .Binary}}</string>
        <string>run</string>
        <string>-config</string>
        <string>{{xml .Config}}</string>
    </array>
    <!-- launchd starts jobs with a minimal PATH; without this the daemon
         cannot find the task-store or agent executable. -->
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>{{xml .Path}}</string>
{{- if .StateDir}}
        <key>LAMBE_STATE_DIR</key>
        <string>{{xml .StateDir}}</string>
{{- end}}
    </dict>
    <key>KeepAlive</key>
    <true/>
    <key>RunAtLoad</key>
    <true/>
    <key>ProcessType</key>
    <string>Background</string>
    <!-- Room for the daemon's SIGTERM -> grace -> SIGKILL ladder; launchd's
         default of 20s would cut it short. -->
    <key>ExitTimeOut</key>
    <integer>45</integer>
    <key>StandardOutPath</key>
    <string>{{xml .Log}}</string>
    <key>StandardErrorPath</key>
    <string>{{xml .Log}}</string>
</dict>
</plist>
`))

var systemdTemplate = template.Must(template.New("unit").Parse(`# Generated by lambe service install.
# The state lock makes a doubled start harmless: the second instance exits 3.
[Unit]
Description=lambe supervisor daemon
After=network-online.target

[Service]
Type=simple
ExecStart={{.Binary}} run --config {{.Config}}
Environment={{.Path}}
{{- if .StateDir}}
Environment={{.StateDir}}
{{- end}}
{{- if .ConfigHome}}
Environment={{.ConfigHome}}
{{- end}}
Restart=on-failure
RestartSec=5
# Room for the daemon's SIGTERM -> grace -> SIGKILL ladder.
TimeoutStopSec=45
# Exit code 3 means another instance holds the lock: nothing to restart.
SuccessExitStatus=3

[Install]
WantedBy=default.target
`))

func xmlEscape(s string) string { return html.EscapeString(s) }

// systemdQuote quotes one word of a unit. systemd expands %specifiers inside
// quotes too, so they are doubled. "$" is literal in Environment= and in the
// program path of ExecStart=, and expands only in the program's arguments (see
// systemdArg).
func systemdQuote(s string) (string, error) {
	if strings.ContainsAny(s, "\"\\\n") {
		return "", fmt.Errorf("path %q contains a character systemd units cannot carry", s)
	}
	return `"` + strings.ReplaceAll(s, "%", "%%") + `"`, nil
}

// systemdArg quotes one argument of ExecStart=, where "$" must be doubled.
func systemdArg(s string) (string, error) {
	q, err := systemdQuote(s)
	return strings.ReplaceAll(q, "$", "$$"), err
}

// renderUnit generates the unit text for manager.
func renderUnit(manager string, p unitParams) (string, error) {
	var buf bytes.Buffer
	if manager == "launchd" {
		if err := plistTemplate.Execute(&buf, p); err != nil {
			return "", err
		}
		return buf.String(), nil
	}
	var err error
	q := p
	if q.Binary, err = systemdQuote(p.Binary); err != nil {
		return "", err
	}
	if q.Config, err = systemdArg(p.Config); err != nil {
		return "", err
	}
	if q.Path, err = systemdQuote("PATH=" + p.Path); err != nil {
		return "", err
	}
	if p.StateDir != "" {
		if q.StateDir, err = systemdQuote("LAMBE_STATE_DIR=" + p.StateDir); err != nil {
			return "", err
		}
	}
	if p.ConfigHome != "" {
		if q.ConfigHome, err = systemdQuote("XDG_CONFIG_HOME=" + p.ConfigHome); err != nil {
			return "", err
		}
	}
	if err := systemdTemplate.Execute(&buf, q); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// serviceState is what status (and doctor) learn about the installed unit.
type serviceState struct {
	Manager   string
	Path      string
	Installed bool
	// Queried is false when the manager was not asked (sandboxed --root).
	Queried bool
	Running bool
	Detail  string
	Unit    string // unit file contents when installed
}

// windowsServiceConfig builds the kardianos/service configuration for the
// Windows Service Control Manager.
func windowsServiceConfig(e sysEnv, bin, cfgPath, pathEnv, stateDir string) *kservice.Config {
	name := e.unitName("windows")
	displayName := "Lambe Supervisor Daemon"
	if e.Label != "" {
		displayName = "Lambe Supervisor Daemon (" + e.Label + ")"
	}
	envVars := map[string]string{
		"PATH": pathEnv,
	}
	if stateDir != "" {
		envVars["LAMBE_STATE_DIR"] = stateDir
	}
	return &kservice.Config{
		Name:        name,
		DisplayName: displayName,
		Description: "Supervises coding agents from your task queue until completion gates pass.",
		Executable:  bin,
		Arguments:   []string{"run", "--config", cfgPath},
		EnvVars:     envVars,
		Option: kservice.KeyValue{
			"StartType":              "automatic",
			"OnFailure":              "restart",
			"OnFailureDelayDuration": "5s",
			"OnFailureResetPeriod":   60,
		},
	}
}

// renderWindowsService formats a Windows Service configuration for --dry-run.
func renderWindowsService(cfg *kservice.Config) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Name:        %s\n", cfg.Name)
	fmt.Fprintf(&b, "DisplayName: %s\n", cfg.DisplayName)
	fmt.Fprintf(&b, "Description: %s\n", cfg.Description)
	fmt.Fprintf(&b, "Executable:  %s\n", cfg.Executable)
	fmt.Fprintf(&b, "Arguments:   %s\n", strings.Join(cfg.Arguments, " "))
	fmt.Fprintf(&b, "StartType:   %v\n", cfg.Option["StartType"])
	fmt.Fprintf(&b, "OnFailure:   %v (delay %v)\n", cfg.Option["OnFailure"], cfg.Option["OnFailureDelayDuration"])
	keys := make([]string, 0, len(cfg.EnvVars))
	for k := range cfg.EnvVars {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "Env:         %s=%s\n", k, cfg.EnvVars[k])
	}
	return b.String()
}

// queryService inspects the unit file (or Windows SCM) and, when query is true,
// asks the init system whether it is loaded and running. It never changes anything.
func queryService(ctx context.Context, e sysEnv, manager, root string, query bool) serviceState {
	st := serviceState{Manager: manager, Path: e.unitPath(manager, root)}
	if manager == "windows" {
		if !query {
			st.Detail = "Windows SCM not queried"
			return st
		}
		st.Queried = true
		svc, err := e.openWindowsService(&kservice.Config{Name: e.unitName(manager)})
		if err != nil {
			st.Detail = err.Error()
			return st
		}
		status, err := svc.Status()
		switch {
		case errors.Is(err, kservice.ErrNotInstalled):
			st.Detail = "Windows service " + e.unitName(manager) + " is not installed"
		case err != nil:
			st.Detail = fmt.Sprintf("query Windows service %s: %v", e.unitName(manager), err)
		case status == kservice.StatusRunning:
			st.Installed, st.Running = true, true
			st.Detail = "Windows service " + e.unitName(manager) + " is running"
		case status == kservice.StatusStopped:
			st.Installed = true
			st.Detail = "Windows service " + e.unitName(manager) + " is stopped"
		default:
			st.Installed = true
			st.Detail = "Windows service " + e.unitName(manager) + " status is unknown"
		}
		return st
	}
	data, err := os.ReadFile(st.Path) // #nosec G304 -- derived from the home directory
	if err != nil {
		st.Detail = "no unit file at " + st.Path
		return st
	}
	st.Installed, st.Unit = true, string(data)
	if !query {
		st.Detail = "unit file present (service manager not queried)"
		return st
	}
	st.Queried = true
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if manager == "launchd" {
		out, err := e.Run(ctx, "launchctl", "print", fmt.Sprintf("gui/%d/%s", e.UID, e.unitName(manager)))
		switch {
		case err != nil:
			st.Detail = "unit file present but not loaded in launchd"
		case regexp.MustCompile(`(?m)^\s*pid = \d+`).MatchString(out):
			st.Running, st.Detail = true, "loaded and running in launchd"
		default:
			st.Detail = "loaded in launchd but not running"
		}
		return st
	}
	out, _ := e.Run(ctx, "systemctl", "--user", "is-active", e.unitName(manager))
	state := strings.TrimSpace(out)
	st.Running = state == "active"
	st.Detail = "systemd user unit is " + state
	return st
}

// serviceStatusInfo is the machine-readable form of `lambe service status --json`.
type serviceStatusInfo struct {
	Manager   string `json:"manager"`
	Unit      string `json:"unit"`
	Installed bool   `json:"installed"`
	Queried   bool   `json:"queried"`
	Running   bool   `json:"running"`
	Detail    string `json:"detail"`
}

// runService dispatches `lambe service install|render|validate|status|uninstall`.
func runService(args []string, e sysEnv, out io.Writer) error {
	commands := []string{"install", "render", "validate", "status", "uninstall"}
	if len(args) == 0 || !slices.Contains(commands, args[0]) {
		return usageError{errors.New("usage: lambe service install|status|uninstall [flags] (also render, validate)")}
	}
	sub := args[0]
	fs := flag.NewFlagSet("lambe service "+sub, flag.ContinueOnError)
	configFile := fs.String("config", "", "config file the service runs with (install/render/validate; env LAMBE_CONFIG; default: the default config path)")
	root := fs.String("root", "", "write the unit under this directory instead of $HOME and never call launchctl/systemctl")
	manager := fs.String("manager", "", "launchd, systemd, or windows (default: by OS, or by --host)")
	host := fs.String("host", "", "canonical host profile: nucbox, nzxt, or macmini-andrew")
	binaryPath := fs.String("binary", "", "lambe binary path baked into the rendered unit (render/validate; install uses this executable)")
	home := fs.String("home", "", "home directory for rendered unit paths (render/validate; default $HOME)")
	unitFile := fs.String("file", "", "validate this unit file instead of rendering a fresh one (validate)")
	output := fs.String("output", "", "write the rendered unit to FILE instead of stdout (render)")
	stateDirFlag := fs.String("state-dir", "", "state directory baked in as LAMBE_STATE_DIR (install/render/validate)")
	dryRun := fs.Bool("dry-run", false, "print the unit and its destination without writing anything (install)")
	noStart := fs.Bool("no-start", false, "write/register the service but do not load/start it (install)")
	force := fs.Bool("force", false, "replace a different existing unit or service (install)")
	extraPath := fs.String("path", "", "extra directories appended to the service's PATH (install/render/validate)")
	label := fs.String("label", "", "launchd label / systemd unit name / Windows service name instead of "+launchdLabel+" / lambe (isolated installs)")
	asJSON := fs.Bool("json", false, "print service status as JSON (status)")
	if err := parseFlags(fs, args[1:]); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *asJSON && sub != "status" {
		return usageError{errors.New("--json is only supported on `lambe service status`")}
	}
	renderOnly := *binaryPath != "" || *home != "" || *output != "" || *unitFile != ""
	if (sub == "status" || sub == "uninstall") && (renderOnly || *stateDirFlag != "") {
		return usageError{fmt.Errorf("--binary, --home, --file, --output, and --state-dir are not supported on `lambe service %s`", sub)}
	}
	if sub == "install" && renderOnly {
		return usageError{errors.New("--binary, --home, --file, and --output are only supported on `lambe service render` or `lambe service validate`")}
	}
	if sub == "render" && *unitFile != "" {
		return usageError{errors.New("--file is only supported on `lambe service validate`")}
	}
	if sub == "validate" && *output != "" {
		return usageError{errors.New("--output is only supported on `lambe service render`")}
	}
	if (sub == "render" || sub == "validate") && *label != "" {
		return usageError{errors.New("--label is not supported for canonical host rendering; omit --label")}
	}
	if *label != "" && !labelPattern.MatchString(*label) {
		return usageError{fmt.Errorf("invalid --label %q: use letters, digits, '.', '_' and '-'", *label)}
	}
	if *host != "" && *label != "" {
		return usageError{errors.New("--label cannot be combined with --host; canonical host units use fixed names")}
	}
	if (sub == "render" || sub == "validate") && *host == "" {
		return usageError{fmt.Errorf("--host is required for `lambe service %s`; choose one of nucbox, nzxt, or macmini-andrew", sub)}
	}
	e.Label = *label
	mgr, profile, err := resolveServiceManager(e, *host, *manager)
	if err != nil {
		return err
	}
	live := *root == ""
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch sub {
	case "install":
		if *host != "" && live && !*dryRun {
			if err := requireHostOS(e, profile); err != nil {
				return err
			}
		}
		return serviceInstall(ctx, e, out, serviceInstallOptions{
			Manager:    mgr,
			Root:       *root,
			ConfigFile: *configFile,
			ExtraPath:  *extraPath,
			Host:       *host,
			StateDir:   *stateDirFlag,
			DryRun:     *dryRun,
			NoStart:    *noStart || !live,
			Force:      *force,
		})
	case "render":
		return serviceRender(e, *host, *home, *configFile, *binaryPath, *extraPath, *stateDirFlag, *output, out)
	case "validate":
		return serviceValidate(e, *host, *home, *configFile, *binaryPath, *extraPath, *stateDirFlag, *unitFile, out)
	case "status":
		st := queryService(ctx, e, mgr, *root, live)
		if *asJSON {
			if err := writeJSONOut(out, serviceStatusInfo{
				Manager:   st.Manager,
				Unit:      st.Path,
				Installed: st.Installed,
				Queried:   st.Queried,
				Running:   st.Running,
				Detail:    st.Detail,
			}); err != nil {
				return err
			}
		} else {
			say(out, "manager: %s\nunit:    %s\nstatus:  %s\n", st.Manager, st.Path, st.Detail)
		}
		if !st.Installed || (st.Queried && !st.Running) {
			return errors.New("lambe service is not running; run `lambe service install`")
		}
		return nil
	case "uninstall":
		return serviceUninstall(ctx, e, out, mgr, *root, live)
	}
	return fmt.Errorf("unknown service command %q; choose install, status, or uninstall", sub)
}

func resolveServiceManager(e sysEnv, host, override string) (string, ops.HostServiceProfile, error) {
	if host == "" {
		mgr, err := e.managerFor(override)
		return mgr, ops.HostServiceProfile{}, err
	}
	profile, err := ops.LookupHostProfile(host)
	if err != nil {
		return "", ops.HostServiceProfile{}, usageError{err}
	}
	if override != "" {
		mgr, err := e.managerFor(override)
		if err != nil {
			return "", ops.HostServiceProfile{}, err
		}
		if mgr != string(profile.Manager) {
			return "", ops.HostServiceProfile{}, usageError{fmt.Errorf("host %s uses %s, not %s", profile.Host, profile.Manager, mgr)}
		}
	}
	return string(profile.Manager), profile, nil
}

func requireHostOS(e sysEnv, profile ops.HostServiceProfile) error {
	want := ""
	switch profile.Manager {
	case ops.ManagerSystemd:
		want = "linux"
	case ops.ManagerLaunchd:
		want = "darwin"
	}
	if want != "" && e.GOOS != want {
		return fmt.Errorf("host %s uses %s on %s; run on %s or pass --dry-run or --root", profile.Host, profile.Manager, want, want)
	}
	return nil
}

func serviceRender(e sysEnv, host, homeFlag, configFile, binaryPath, extraPath, stateDir, output string, out io.Writer) error {
	opts, err := hostRenderOptions(e, host, homeFlag, configFile, binaryPath, extraPath, stateDir)
	if err != nil {
		return err
	}
	rendered, err := ops.RenderService(host, opts)
	if err != nil {
		return err
	}
	if output == "" {
		_, err := io.WriteString(out, rendered.Content)
		return err
	}
	path, err := filepath.Abs(output)
	if err != nil {
		return fmt.Errorf("resolve --output: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { // #nosec G703 -- operator-supplied output path
		return err
	}
	if err := os.WriteFile(path, []byte(rendered.Content), 0o600); err != nil { // #nosec G703 -- operator-supplied output path
		return err
	}
	say(out, "wrote %s\n", path)
	return nil
}

func serviceValidate(e sysEnv, host, homeFlag, configFile, binaryPath, extraPath, stateDir, file string, out io.Writer) error {
	profile, err := ops.LookupHostProfile(host)
	if err != nil {
		return usageError{err}
	}
	var content, source string
	if file != "" {
		data, err := os.ReadFile(file) // #nosec G304 G703 -- operator-supplied unit file
		if err != nil {
			return fmt.Errorf("read %s: %w", file, err)
		}
		content, source = string(data), file
	} else {
		opts, err := hostRenderOptions(e, host, homeFlag, configFile, binaryPath, extraPath, stateDir)
		if err != nil {
			return err
		}
		rendered, err := ops.RenderService(host, opts)
		if err != nil {
			return err
		}
		content, source = rendered.Content, "rendered unit"
	}
	if err := ops.ValidateService(host, content); err != nil {
		return fmt.Errorf("invalid %s unit for host %s (%s): %w", profile.Manager, profile.Host, source, err)
	}
	_, err = fmt.Fprintf(out, "valid %s unit for host %s (%s): %s\n", profile.Manager, profile.Host, profile.UnitName, source)
	return err
}

func hostRenderOptions(e sysEnv, host, homeFlag, configFile, binaryPath, extraPath, stateDir string) (ops.ServiceRenderOptions, error) {
	profile, err := ops.LookupHostProfile(host)
	if err != nil {
		return ops.ServiceRenderOptions{}, usageError{err}
	}
	home := homeFlag
	if home == "" {
		home = e.Home
	}
	if home == "" || !filepath.IsAbs(home) {
		return ops.ServiceRenderOptions{}, usageError{errors.New("--home must be an absolute path")}
	}
	configPath := configFile
	if configPath == "" {
		configPath = os.Getenv("LAMBE_CONFIG")
	}
	if configPath != "" && (profile.Manager != ops.ManagerSystemd || !strings.HasPrefix(configPath, "%h/")) {
		abs, err := filepath.Abs(configPath)
		if err != nil {
			return ops.ServiceRenderOptions{}, fmt.Errorf("resolve config path: %w", err)
		}
		configPath = abs
		if profile.Manager == ops.ManagerSystemd && filepath.Clean(configPath) == profile.DefaultConfigPath(home) {
			configPath = "%h/.config/lambe/config.yaml"
		}
	}
	if binaryPath == "" && profile.Manager == ops.ManagerSystemd {
		binaryPath = "%h/.local/bin/lambe"
	}
	return ops.ServiceRenderOptions{
		Home:      home,
		Binary:    binaryPath,
		Config:    configPath,
		ExtraPath: extraPath,
		StateDir:  stateDir,
	}, nil
}

func hostExtraPath(cfg *config.Config, extra string) string {
	var dirs []string
	for _, tool := range serviceTools(cfg) {
		if p, err := exec.LookPath(tool); err == nil {
			dirs = append(dirs, filepath.Dir(p))
		}
	}
	if extra != "" {
		dirs = append(dirs, filepath.SplitList(extra)...)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// serviceInstallOptions are the inputs to `lambe service install`.
type serviceInstallOptions struct {
	Manager    string
	Root       string
	ConfigFile string
	ExtraPath  string
	Host       string
	StateDir   string
	DryRun     bool
	NoStart    bool
	Force      bool
}

func serviceInstall(ctx context.Context, e sysEnv, out io.Writer, opts serviceInstallOptions) error {
	mgr := opts.Manager
	var profile ops.HostServiceProfile
	var err error
	if opts.Host != "" {
		if profile, err = ops.LookupHostProfile(opts.Host); err != nil {
			return err
		}
	}
	bin, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate lambe binary: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	var cfgPath string
	if opts.ConfigFile != "" || os.Getenv("LAMBE_CONFIG") != "" {
		cfgPath, err = cliConfigPath(opts.ConfigFile)
	} else if opts.Host != "" {
		cfgPath = profile.DefaultConfigPath(e.Home)
	} else {
		cfgPath, err = cliConfigPath("")
	}
	if err != nil {
		return err
	}
	if cfgPath == "" {
		cfgPath, err = filepath.Abs(config.DefaultPath())
	} else if !filepath.IsAbs(cfgPath) {
		cfgPath, err = filepath.Abs(cfgPath)
	}
	if err != nil {
		return err
	}
	var cfg *config.Config
	if _, err := os.Stat(cfgPath); err == nil { // #nosec G703 -- operator-supplied config path
		cfg, err = config.Load(config.Options{File: cfgPath})
		if err != nil {
			return fmt.Errorf("config %s: %w", cfgPath, err)
		}
	} else if !opts.DryRun || !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("config %s: %w; run `lambe init` first (or pass -config FILE)", cfgPath, err)
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = os.Getenv("LAMBE_STATE_DIR")
	}
	if stateDir != "" {
		// The service starts in another directory than this shell.
		if stateDir, err = filepath.Abs(stateDir); err != nil {
			return fmt.Errorf("resolve LAMBE_STATE_DIR: %w", err)
		}
	}
	if mgr == "windows" {
		return serviceInstallWindows(e, out, opts.Root, bin, cfgPath, cfg, opts.ExtraPath, stateDir, opts.DryRun, opts.NoStart, opts.Force)
	}
	var unit string
	if opts.Host != "" {
		renderBin, renderCfg := bin, cfgPath
		if profile.Manager == ops.ManagerSystemd {
			if filepath.Clean(renderBin) == filepath.Join(filepath.Clean(e.Home), ".local", "bin", "lambe") {
				renderBin = "%h/.local/bin/lambe"
			}
			if filepath.Clean(renderCfg) == profile.DefaultConfigPath(e.Home) {
				renderCfg = "%h/.config/lambe/config.yaml"
			}
		}
		rendered, renderErr := ops.RenderService(opts.Host, ops.ServiceRenderOptions{
			Home:      e.Home,
			Binary:    renderBin,
			Config:    renderCfg,
			ExtraPath: hostExtraPath(cfg, opts.ExtraPath),
			Log:       e.logPath(),
			StateDir:  stateDir,
		})
		if renderErr != nil {
			return renderErr
		}
		unit = rendered.Content
	} else {
		unit, err = renderUnit(mgr, unitParams{Binary: bin, Config: cfgPath, Path: servicePATHFor(e.GOOS, e.Home, cfg, opts.ExtraPath), Log: e.logPath(), Label: e.unitName("launchd"), StateDir: stateDir, ConfigHome: e.configHome()})
		if err != nil {
			return err
		}
	}
	path := e.unitPath(mgr, opts.Root)
	if opts.DryRun {
		say(out, "# would write %s\n%s", path, unit)
		return nil
	}
	existing, readErr := os.ReadFile(path) // #nosec G304 G703 -- derived from the home directory or operator --root
	if readErr == nil && string(existing) != unit && !opts.Force {
		return fmt.Errorf("%s exists with different content; re-run with --force to replace it", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { // #nosec G703 -- derived from the home directory or operator --root
		return err
	}
	if opts.Host != "" {
		tmpDir := filepath.Join(e.Home, ".cache", "lambe", "tmp")
		if err := os.MkdirAll(tmpDir, 0o750); err != nil { // #nosec G703 -- derived from the home directory
			return err
		}
	}
	if mgr == "launchd" {
		// launchd does not create the log directory; a missing one fails the job silently.
		if err := os.MkdirAll(filepath.Dir(e.logPath()), 0o750); err != nil { // #nosec G703 -- derived from the home directory
			return err
		}
	}
	if err := os.WriteFile(path, []byte(unit), 0o600); err != nil { // #nosec G703 -- derived from the home directory or operator --root
		return err
	}
	say(out, "wrote %s\n", path)
	if opts.NoStart {
		say(out, "not started; load it with `lambe service install` (without --root/--no-start)\n")
		return nil
	}
	// Replacing a unit waits for the old daemon's kill ladder first.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second+e.StopWait)
	defer cancel()
	if mgr == "launchd" && readErr == nil {
		// A replaced unit is booted out so launchd picks up the new
		// definition. Failure is fine: it may not have been loaded.
		e.bootout(ctx)
	}
	for _, c := range startCommands(e, mgr, path, readErr == nil && string(existing) != unit) {
		if o, err := e.Run(ctx, c[0], c[1:]...); err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(c, " "), err, strings.TrimSpace(o))
		}
	}
	say(out, "started; check with `lambe service status` and `lambe doctor`\n")
	return nil
}

// startCommands is the load sequence. changed reports that the unit replaced
// a different one: systemd leaves a running daemon on its old definition
// until it is restarted.
func startCommands(e sysEnv, mgr, path string, changed bool) [][]string {
	if mgr == "launchd" {
		return [][]string{{"launchctl", "bootstrap", fmt.Sprintf("gui/%d", e.UID), path}}
	}
	cmds := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", e.unitName(mgr)},
	}
	if changed {
		cmds = append(cmds, []string{"systemctl", "--user", "restart", e.unitName(mgr)})
	}
	return cmds
}

// bootout unloads the launchd job and waits up to StopWait for it to stop:
// bootout returns while the daemon is still shutting down, and launchd
// refuses to bootstrap a label that is still loaded.
func (e sysEnv) bootout(ctx context.Context) {
	target := fmt.Sprintf("gui/%d/%s", e.UID, e.unitName("launchd"))
	_, _ = e.Run(ctx, "launchctl", "bootout", target)
	for deadline := time.Now().Add(e.StopWait); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if _, err := e.Run(ctx, "launchctl", "print", target); err != nil {
			return
		}
	}
}

func serviceInstallWindows(e sysEnv, out io.Writer, root, bin, cfgPath string, cfg *config.Config, extraPath, stateDir string, dryRun, noStart, force bool) error {
	if root != "" {
		return usageError{errors.New("--root is not supported for Windows services (Windows SCM stores services in the registry); use --dry-run to preview")}
	}
	svcCfg := windowsServiceConfig(e, bin, cfgPath, servicePATHFor(e.GOOS, e.Home, cfg, extraPath), stateDir)
	if dryRun {
		say(out, "# would register Windows service %s\n%s", svcCfg.Name, renderWindowsService(svcCfg))
		return nil
	}
	svc, err := e.openWindowsService(svcCfg)
	if err != nil {
		return err
	}
	status, statusErr := svc.Status()
	switch {
	case statusErr == nil:
		if !force {
			return fmt.Errorf("windows service %s already exists; re-run with --force to replace it", svcCfg.Name)
		}
		if status == kservice.StatusRunning {
			_ = svc.Stop()
		}
		if err := svc.Uninstall(); err != nil {
			return fmt.Errorf("remove existing Windows service %s: %w", svcCfg.Name, err)
		}
	case !errors.Is(statusErr, kservice.ErrNotInstalled):
		return fmt.Errorf("query Windows service %s: %w", svcCfg.Name, statusErr)
	}
	if err := svc.Install(); err != nil {
		return fmt.Errorf("install Windows service %s: %w", svcCfg.Name, err)
	}
	say(out, "installed Windows service %s\n", svcCfg.Name)
	if noStart {
		say(out, "not started; start it with `lambe service install --force` or Services (services.msc)\n")
		return nil
	}
	if err := svc.Start(); err != nil {
		return fmt.Errorf("start Windows service %s: %w", svcCfg.Name, err)
	}
	say(out, "started; check with `lambe service status` and `lambe doctor`\n")
	return nil
}

func serviceUninstall(ctx context.Context, e sysEnv, out io.Writer, mgr, root string, live bool) error {
	if mgr == "windows" {
		if root != "" {
			return usageError{errors.New("--root is not supported for Windows services (Windows SCM stores services in the registry)")}
		}
		name := e.unitName(mgr)
		svc, err := e.openWindowsService(&kservice.Config{Name: name})
		if err != nil {
			return err
		}
		status, err := svc.Status()
		if errors.Is(err, kservice.ErrNotInstalled) {
			say(out, "Windows service %s is not installed\n", name)
			return nil
		}
		if err == nil && status == kservice.StatusRunning {
			_ = svc.Stop()
		}
		if err := svc.Uninstall(); err != nil {
			return fmt.Errorf("uninstall Windows service %s: %w", name, err)
		}
		say(out, "removed Windows service %s\n", name)
		return nil
	}
	path := e.unitPath(mgr, root)
	if live {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		// Best effort: the unit may never have been loaded.
		if mgr == "launchd" {
			// The wait makes "uninstalled" mean the agent is really gone.
			e.bootout(ctx)
		} else {
			_, _ = e.Run(ctx, "systemctl", "--user", "disable", "--now", e.unitName(mgr))
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- derived from the home directory or operator --root
		return err
	}
	if live && mgr == "systemd" {
		_, _ = e.Run(ctx, "systemctl", "--user", "daemon-reload")
	}
	say(out, "removed %s\n", path)
	return nil
}

// servicePATH is the PATH baked into the unit. It is deliberately not a
// copy of the installer's PATH (which carries session-specific temp
// directories): just the system and user bin directories, plus wherever the
// tools the daemon shells out to are installed right now.
func servicePATH(home string, cfg *config.Config, extra string) string {
	return servicePATHFor(runtime.GOOS, home, cfg, extra)
}

func servicePATHFor(goos, home string, cfg *config.Config, extra string) string {
	var dirs []string
	sep := string(os.PathListSeparator)
	if goos == "windows" {
		sep = ";"
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
		if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
			dirs = append(dirs, filepath.Join(sysRoot, "System32"), sysRoot)
		}
	} else {
		dirs = []string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
		if shims := filepath.Join(home, ".local", "share", "mise", "shims"); dirExists(shims) {
			dirs = append(dirs, shims)
		}
	}
	for _, tool := range serviceTools(cfg) {
		if p, err := exec.LookPath(tool); err == nil {
			dirs = append(dirs, filepath.Dir(p))
		}
	}
	if goos == "windows" {
		dirs = append(dirs, strings.Split(extra, ";")...)
	} else {
		dirs = append(dirs, filepath.SplitList(extra)...)
	}
	seen := map[string]bool{}
	var uniq []string
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if !seen[d] {
			seen[d] = true
			uniq = append(uniq, d)
		}
	}
	return strings.Join(uniq, sep)
}

func serviceTools(cfg *config.Config) []string {
	tools := []string{"codex", "node", "git", "gh"}
	if cfg == nil {
		return append(tools, "bd", "pi", "codex-acp")
	}
	for _, name := range storeHarnesses(cfg) {
		harness := *cfg
		harness.Harness = name
		if argv, err := daemon.HarnessCommand(&harness); err == nil {
			tools = append(tools, argv[0])
		}
	}
	for _, source := range cfg.Trackers {
		if source.Type == "command" {
			executable := source.Command[0]
			if strings.ContainsRune(executable, filepath.Separator) && !filepath.IsAbs(executable) {
				executable = filepath.Join(source.Path, executable)
			}
			tools = append(tools, executable)
		} else {
			tools = append(tools, "bd")
		}
	}
	if len(cfg.WakeCommand) > 0 {
		tools = append(tools, cfg.WakeCommand[0])
	}
	return tools
}

var (
	unitConfigRe = regexp.MustCompile(`(?s)-{1,2}config(?:</string>\s*<string>|\s+)"?([^"<\n]+)`)
	unitPathRe   = regexp.MustCompile(`(?s)(?:<key>PATH</key>\s*<string>|Environment="?PATH=)([^"<\n]+)`)
)

// parseUnit extracts the config file and PATH a generated or hand-written
// launchd/systemd unit runs the daemon with; either is "" when absent.
func parseUnit(unit string) (config, path string) {
	unesc := func(m []string) string {
		if len(m) < 2 {
			return ""
		}
		return strings.ReplaceAll(html.UnescapeString(strings.TrimSpace(m[1])), "%%", "%")
	}
	// Only an ExecStart argument doubles "$"; see systemdArg.
	config = strings.ReplaceAll(unesc(unitConfigRe.FindStringSubmatch(unit)), "$$", "$")
	return config, unesc(unitPathRe.FindStringSubmatch(unit))
}

// lookPathIn finds an executable on an explicit PATH list, as the service
// manager's minimal environment would.
func lookPathIn(file, pathList string) bool {
	if strings.ContainsRune(file, filepath.Separator) {
		return true
	}
	for _, dir := range filepath.SplitList(pathList) {
		if info, err := os.Stat(filepath.Join(dir, file)); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
