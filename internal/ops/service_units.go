package ops

import (
	"errors"
	"fmt"
	"html"
	"path/filepath"
	"strings"
)

// ServiceManager identifies the per-user service manager a host uses.
type ServiceManager string

const (
	// ManagerSystemd is the Linux systemd user manager.
	ManagerSystemd ServiceManager = "systemd"
	// ManagerLaunchd is the macOS launchd user agent manager.
	ManagerLaunchd ServiceManager = "launchd"
)

// HostServiceProfile is the canonical packaging contract for one fleet host.
type HostServiceProfile struct {
	Host     string
	Machine  string
	Manager  ServiceManager
	UnitName string
}

var hostServiceProfiles = []HostServiceProfile{
	{Host: "nucbox", Machine: "nucbox", Manager: ManagerSystemd, UnitName: "lambe.service"},
	{Host: "nzxt", Machine: "nzxt", Manager: ManagerSystemd, UnitName: "lambe.service"},
	{Host: "macmini-andrew", Machine: "macmini-andrew", Manager: ManagerLaunchd, UnitName: "com.lambe.daemon"},
}

// HostProfiles returns the canonical host profiles in stable order.
func HostProfiles() []HostServiceProfile {
	out := make([]HostServiceProfile, len(hostServiceProfiles))
	copy(out, hostServiceProfiles)
	return out
}

// LookupHostProfile resolves a canonical host name such as nucbox, nzxt, or
// macmini-andrew.
func LookupHostProfile(host string) (HostServiceProfile, error) {
	name := strings.TrimSpace(host)
	if name == "" {
		return HostServiceProfile{}, fmt.Errorf("host is required; choose one of %s", strings.Join(profileHosts(), ", "))
	}
	for _, p := range hostServiceProfiles {
		if p.Host == name {
			return p, nil
		}
	}
	return HostServiceProfile{}, fmt.Errorf("unknown host %q; choose one of %s", name, strings.Join(profileHosts(), ", "))
}

func profileHosts() []string {
	out := make([]string, len(hostServiceProfiles))
	for i, p := range hostServiceProfiles {
		out[i] = p.Host
	}
	return out
}

// UnitPath returns the canonical user service file path under home.
func (p HostServiceProfile) UnitPath(home string) string {
	home = filepath.Clean(home)
	if p.Manager == ManagerLaunchd {
		return filepath.Join(home, "Library", "LaunchAgents", p.UnitName+".plist")
	}
	return filepath.Join(home, ".config", "systemd", "user", p.UnitName)
}

// DefaultConfigPath returns the host's default lambe config path under home.
func (p HostServiceProfile) DefaultConfigPath(home string) string {
	home = filepath.Clean(home)
	if p.Manager == ManagerLaunchd {
		return filepath.Join(home, "Library", "Application Support", "lambe", "config.yaml")
	}
	return filepath.Join(home, ".config", "lambe", "config.yaml")
}

// ServiceRenderOptions overrides the host defaults when rendering a unit.
// Empty fields use the canonical profile defaults.
type ServiceRenderOptions struct {
	Home      string
	Binary    string
	Config    string
	Path      string
	ExtraPath string
	Log       string
	StateDir  string
}

// RenderedService is a rendered, validated canonical user unit.
type RenderedService struct {
	Host       string
	Profile    HostServiceProfile
	Manager    ServiceManager
	UnitName   string
	UnitPath   string
	ConfigPath string
	Content    string
}

// Validate checks a rendered unit against its host contract.
func (r RenderedService) Validate() error {
	return ValidateService(r.Host, r.Content)
}

// RenderService renders the canonical user unit for host and options, then
// validates it against the host profile. The result is deterministic for a
// given host and options.
func RenderService(host string, opts ServiceRenderOptions) (RenderedService, error) {
	profile, err := LookupHostProfile(host)
	if err != nil {
		return RenderedService{}, err
	}
	home := strings.TrimSpace(opts.Home)
	if home == "" || !filepath.IsAbs(home) {
		return RenderedService{}, errors.New("service render: home must be an absolute path")
	}
	home = filepath.Clean(home)
	if err := validateRenderOptions(profile, opts); err != nil {
		return RenderedService{}, err
	}

	var rendered RenderedService
	switch profile.Manager {
	case ManagerSystemd:
		rendered, err = renderSystemdService(profile, home, opts)
	case ManagerLaunchd:
		rendered = renderLaunchdService(profile, home, opts)
	default:
		err = fmt.Errorf("unsupported service manager %q", profile.Manager)
	}
	if err != nil {
		return RenderedService{}, err
	}
	if err := rendered.Validate(); err != nil {
		return RenderedService{}, fmt.Errorf("rendered %s unit for %s failed validation: %w", profile.Manager, profile.Host, err)
	}
	return rendered, nil
}

func validateRenderOptions(profile HostServiceProfile, opts ServiceRenderOptions) error {
	for name, value := range map[string]string{
		"binary":     opts.Binary,
		"config":     opts.Config,
		"path":       opts.Path,
		"extra path": opts.ExtraPath,
		"log":        opts.Log,
		"state dir":  opts.StateDir,
	} {
		if err := checkNoControl("service render: "+name, value); err != nil {
			return err
		}
	}
	if opts.StateDir != "" && !filepath.IsAbs(opts.StateDir) {
		return errors.New("service render: state dir must be an absolute path")
	}
	if opts.Log != "" && !filepath.IsAbs(opts.Log) {
		return errors.New("service render: log must be an absolute path")
	}
	allowHomePrefix := profile.Manager == ManagerSystemd
	isPath := func(value string) bool {
		return value == "" || filepath.IsAbs(value) || (allowHomePrefix && strings.HasPrefix(value, "%h/"))
	}
	if !isPath(opts.Binary) {
		return errors.New("service render: binary must be an absolute path")
	}
	if !isPath(opts.Config) {
		return errors.New("service render: config must be an absolute path")
	}
	return nil
}

func checkNoControl(name, value string) error {
	if strings.ContainsAny(value, "\x00\n\r") {
		return fmt.Errorf("%s must not contain NUL or newlines", name)
	}
	return nil
}

func renderSystemdService(profile HostServiceProfile, home string, opts ServiceRenderOptions) (RenderedService, error) {
	binary := opts.Binary
	if binary == "" {
		binary = "%h/.local/bin/lambe"
	}
	configPath := opts.Config
	if configPath == "" {
		configPath = "%h/.config/lambe/config.yaml"
	}
	pathEnv := opts.Path
	if pathEnv == "" {
		pathEnv = defaultSystemdPath(opts.ExtraPath)
	} else if opts.ExtraPath != "" {
		pathEnv = appendUniquePath(pathEnv, opts.ExtraPath)
	}
	execStart, err := systemdExecStart(binary, configPath)
	if err != nil {
		return RenderedService{}, err
	}
	env, err := systemdEnv(pathEnv, opts.StateDir, profile.Machine)
	if err != nil {
		return RenderedService{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by lambe service render for host %s.\n", profile.Host)
	b.WriteString("# Canonical systemd user unit: Restart=on-failure, Nice=10, per-user TMPDIR,\n")
	b.WriteString("# and the loopback http state API enabled for abacus discovery.\n")
	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=lambe supervisor daemon (%s)\n", profile.Host)
	b.WriteString("Documentation=https://github.com/andrew-bierman/lambe/blob/master/docs/OPERATIONS.md\n")
	b.WriteString("After=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	b.WriteString("Nice=10\n")
	for _, kv := range env {
		fmt.Fprintf(&b, "Environment=\"%s=%s\"\n", kv.key, kv.value)
	}
	b.WriteString("ExecStartPre=/usr/bin/mkdir -p \"%h/.cache/lambe/tmp\"\n")
	fmt.Fprintf(&b, "ExecStart=%s\n", execStart)
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("# Room for the daemon's SIGTERM to grace to SIGKILL ladder.\n")
	b.WriteString("TimeoutStopSec=45\n")
	b.WriteString("# Exit code 3 means another instance holds the state lock: nothing to restart.\n")
	b.WriteString("SuccessExitStatus=3\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return RenderedService{
		Host:       profile.Host,
		Profile:    profile,
		Manager:    profile.Manager,
		UnitName:   profile.UnitName,
		UnitPath:   profile.UnitPath(home),
		ConfigPath: configPath,
		Content:    b.String(),
	}, nil
}

func renderLaunchdService(profile HostServiceProfile, home string, opts ServiceRenderOptions) RenderedService {
	binary := opts.Binary
	if binary == "" {
		binary = filepath.Join(home, ".local", "bin", "lambe")
	}
	configPath := opts.Config
	if configPath == "" {
		configPath = profile.DefaultConfigPath(home)
	}
	logPath := opts.Log
	if logPath == "" {
		logPath = filepath.Join(home, "Library", "Logs", "lambe", "daemon.log")
	}
	pathEnv := opts.Path
	if pathEnv == "" {
		pathEnv = defaultLaunchdPath(home, opts.ExtraPath)
	} else if opts.ExtraPath != "" {
		pathEnv = appendUniquePath(pathEnv, opts.ExtraPath)
	}
	tmpDir := filepath.Join(home, ".cache", "lambe", "tmp")
	env := launchdEnv(home, pathEnv, tmpDir, profile.Machine, opts.StateDir)
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	fmt.Fprintf(&b, "<!-- Generated by lambe service render for host %s.\n", profile.Host)
	b.WriteString("     KeepAlive restarts the daemon after crashes or reboot; Nice=10 and\n")
	b.WriteString("     ProcessType=Background keep it below interactive work. Serialization:\n")
	b.WriteString("     xcode-run and GitHub runner jobs share gh-runner-slot-lock.sh / mac-xcode's\n")
	b.WriteString("     lock. This long-lived daemon job must not wrap itself in that lock or hold\n")
	b.WriteString("     GC_MAC_XCODE_LOCK: that would block every build while lambe idles. Instead\n")
	b.WriteString("     PATH puts the factory xcode guard directory ahead of ~/.local/bin so agent\n")
	b.WriteString("     builds go through the same slot lock as runners and xcode-run. -->\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("    <key>Label</key>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", html.EscapeString(profile.UnitName))
	b.WriteString("    <key>ProgramArguments</key>\n    <array>\n")
	fmt.Fprintf(&b, "        <string>%s</string>\n", html.EscapeString(binary))
	b.WriteString("        <string>run</string>\n")
	b.WriteString("        <string>--config</string>\n")
	fmt.Fprintf(&b, "        <string>%s</string>\n", html.EscapeString(configPath))
	b.WriteString("    </array>\n")
	b.WriteString("    <key>EnvironmentVariables</key>\n    <dict>\n")
	for _, kv := range env {
		fmt.Fprintf(&b, "        <key>%s</key>\n        <string>%s</string>\n", html.EscapeString(kv.key), html.EscapeString(kv.value))
	}
	b.WriteString("    </dict>\n")
	b.WriteString("    <key>RunAtLoad</key>\n    <true/>\n")
	b.WriteString("    <key>KeepAlive</key>\n    <true/>\n")
	b.WriteString("    <key>ThrottleInterval</key>\n    <integer>10</integer>\n")
	b.WriteString("    <key>Nice</key>\n    <integer>10</integer>\n")
	b.WriteString("    <key>LowPriorityIO</key>\n    <true/>\n")
	b.WriteString("    <key>ProcessType</key>\n    <string>Background</string>\n")
	b.WriteString("    <key>ExitTimeOut</key>\n    <integer>45</integer>\n")
	b.WriteString("    <key>StandardOutPath</key>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", html.EscapeString(logPath))
	b.WriteString("    <key>StandardErrorPath</key>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", html.EscapeString(logPath))
	b.WriteString("</dict>\n</plist>\n")
	return RenderedService{
		Host:       profile.Host,
		Profile:    profile,
		Manager:    profile.Manager,
		UnitName:   profile.UnitName,
		UnitPath:   profile.UnitPath(home),
		ConfigPath: configPath,
		Content:    b.String(),
	}
}

type envKV struct {
	key   string
	value string
}

func systemdEnv(pathEnv, stateDir, machine string) ([]envKV, error) {
	pathValue, err := systemdEnvValue("PATH", pathEnv)
	if err != nil {
		return nil, err
	}
	env := []envKV{
		{key: "PATH", value: pathValue},
		{key: "TMPDIR", value: "%h/.cache/lambe/tmp"},
		{key: "LAMBE_STATEAPI_ENABLE", value: "true"},
		{key: "LAMBE_MACHINE", value: machine},
	}
	if stateDir != "" {
		value, err := systemdEnvValue("LAMBE_STATE_DIR", stateDir)
		if err != nil {
			return nil, err
		}
		env = append(env, envKV{key: "LAMBE_STATE_DIR", value: value})
	}
	return env, nil
}

func launchdEnv(home, pathEnv, tmpDir, machine, stateDir string) []envKV {
	env := []envKV{
		{key: "HOME", value: home},
		{key: "PATH", value: pathEnv},
		{key: "TMPDIR", value: tmpDir},
		{key: "LAMBE_STATEAPI_ENABLE", value: "true"},
		{key: "LAMBE_MACHINE", value: machine},
	}
	if stateDir != "" {
		env = append(env, envKV{key: "LAMBE_STATE_DIR", value: stateDir})
	}
	return env
}

func systemdEnvValue(name, value string) (string, error) {
	if strings.ContainsAny(value, "\"\\\n\r\x00") {
		return "", fmt.Errorf("systemd Environment %s must not contain quotes, backslashes, NUL, or newlines", name)
	}
	return escapeSystemdPercent(value), nil
}

func escapeSystemdPercent(value string) string {
	const homeToken = "\x00lambe-home\x00"
	value = strings.ReplaceAll(value, "%h", homeToken)
	value = strings.ReplaceAll(value, "%", "%%")
	return strings.ReplaceAll(value, homeToken, "%h")
}

func systemdExecStart(binary, config string) (string, error) {
	binArg, err := systemdExecQuote("binary", binary, false)
	if err != nil {
		return "", err
	}
	cfgArg, err := systemdExecQuote("config", config, true)
	if err != nil {
		return "", err
	}
	return binArg + " run --config " + cfgArg, nil
}

func systemdExecQuote(name, value string, escapeDollar bool) (string, error) {
	if strings.ContainsAny(value, "\"\\\n\r\x00") {
		return "", fmt.Errorf("systemd %s must not contain quotes, backslashes, NUL, or newlines", name)
	}
	escaped := escapeSystemdPercent(value)
	if escapeDollar {
		escaped = strings.ReplaceAll(escaped, "$", "$$")
	}
	return `"` + escaped + `"`, nil
}

func defaultSystemdPath(extra string) string {
	parts := []string{
		"%h/.local/bin",
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
		"%h/.local/share/mise/shims",
	}
	return appendUniquePath(strings.Join(parts, ":"), extra)
}

func defaultLaunchdPath(home, extra string) string {
	parts := []string{
		filepath.Join(home, "Code", "gascity-config", "runtime", "mac-tools", "bin"),
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
		filepath.Join(home, ".local", "share", "mise", "shims"),
	}
	return appendUniquePath(strings.Join(parts, ":"), extra)
}

func appendUniquePath(base, extra string) string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(strings.Split(base, ":"))+4)
	add := func(value string) {
		for _, part := range strings.Split(value, ":") {
			part = strings.TrimSpace(part)
			if part == "" || seen[part] {
				continue
			}
			seen[part] = true
			out = append(out, part)
		}
	}
	add(base)
	add(extra)
	return strings.Join(out, ":")
}
